package flightctl_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const securityContextValues = `
global:
  tolerations:
    - key: pool
      operator: Equal
      value: flightctl
      effect: NoSchedule
  nodeSelector:
    pool: flightctl
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
          - matchExpressions:
              - key: pool
                operator: In
                values: [flightctl]
  podSecurityContext:
    runAsNonRoot: true
    runAsUser: 1001
    fsGroup: 1001
    seccompProfile:
      type: RuntimeDefault
  securityContext:
    allowPrivilegeEscalation: false
    capabilities:
      drop: [ALL]
`

var securityContextRenders = []struct {
	name string
	args []string
	jobs []string
}{
	{
		name: "builtin certificates during an upgrade",
		args: []string{"--set-string", "global.generateCertificates=builtin", "--is-upgrade"},
		jobs: []string{"Job/flightctl-cert-generator-1", "Job/flightctl-encryption-key-generator-1", "Job/flightctl-db-migration-1", "Job/flightctl-db-migration-1-dryrun", "Job/flightctl-preupgrade-scale-to-zero", "Job/flightctl-cleanup"},
	},
	{
		name: "cert-manager certificates",
		args: []string{"--set-string", "global.generateCertificates=cert-manager", "--api-versions", "cert-manager.io/v1/Certificate"},
		jobs: []string{"Job/flightctl-ca-bundle-creator-1"},
	},
}

var privilegedPods = []string{"Deployment/flightctl-delta-worker", "Deployment/flightctl-imagebuilder-worker"}

var initContainers = []string{"wait-for-database-app", "wait-for-database-admin", "wait-for-migration", "wait-for-api", "setup-database-users", "init-certs"}

func TestSecurityContextDefaults(t *testing.T) {
	ownSecurityContexts := []string{"flightctl-delta-worker", "flightctl-imagebuilder-worker", "flightctl-connection-test"}
	for _, render := range securityContextRenders {
		t.Run("When values are default with "+render.name+" it should render no security context or scheduling constraints", func(t *testing.T) {
			pods := podSpecs(securityContextChart(t, "", render.args...))
			for _, job := range render.jobs {
				require.Contains(t, pods, job)
			}
			for key, pod := range pods {
				for _, field := range []string{"tolerations", "nodeSelector", "affinity", "securityContext"} {
					require.NotContains(t, pod, field, key)
				}
				for _, container := range podContainers(pod) {
					if !slices.Contains(ownSecurityContexts, container["name"].(string)) {
						require.NotContains(t, container, "securityContext", key+" "+container["name"].(string))
					}
				}
			}
		})
	}
}

func TestSecurityContextValues(t *testing.T) {
	var values map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(securityContextValues), &values))
	global := values["global"].(map[string]any)
	for _, render := range securityContextRenders {
		t.Run("When values are set with "+render.name+" it should apply them to every pod and container", func(t *testing.T) {
			defaults := podSpecs(securityContextChart(t, "", render.args...))
			pods := podSpecs(securityContextChart(t, securityContextValues, render.args...))
			require.Len(t, pods, len(defaults))
			for _, job := range render.jobs {
				require.Contains(t, pods, job)
			}
			for _, privileged := range privilegedPods {
				require.Contains(t, pods, privileged)
			}
			var containerNames []string
			for key, pod := range pods {
				for _, field := range []string{"tolerations", "nodeSelector", "affinity"} {
					require.Equal(t, global[field], pod[field], key)
				}
				if slices.Contains(privilegedPods, key) {
					require.NotContains(t, pod, "securityContext", key)
				} else {
					require.Equal(t, global["podSecurityContext"], pod["securityContext"], key)
				}
				defaultContainers := podContainers(defaults[key])
				require.Len(t, podContainers(pod), len(defaultContainers), key)
				for i, container := range podContainers(pod) {
					expected := global["securityContext"]
					if own, ok := defaultContainers[i]["securityContext"]; ok {
						expected = own
					}
					require.Equal(t, expected, container["securityContext"], key+" "+container["name"].(string))
					containerNames = append(containerNames, container["name"].(string))
				}
			}
			for _, name := range initContainers {
				require.Contains(t, containerNames, name)
			}
		})
	}
}

func TestSecurityContextTmpVolume(t *testing.T) {
	containers := map[string][]string{
		"Job/flightctl-db-migration-1":        {"setup-database-users", "run-migrations"},
		"Job/flightctl-db-migration-1-dryrun": {"run-migrations"},
		"Job/flightctl-ca-bundle-creator-1":   {"create-ca-bundle"},
	}
	for _, tc := range []struct {
		name   string
		values string
	}{
		{name: "When values are default it should not mount a writable /tmp"},
		{name: "When global.securityContext is set it should mount a writable /tmp", values: securityContextValues},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := map[string]map[string]any{}
			for _, render := range securityContextRenders {
				for key, pod := range podSpecs(securityContextChart(t, tc.values, render.args...)) {
					pods[key] = pod
				}
			}
			for job, names := range containers {
				require.Contains(t, pods, job)
				volume := namedEntry(pods[job]["volumes"], "tmp")
				var found []string
				for _, container := range podContainers(pods[job]) {
					if !slices.Contains(names, container["name"].(string)) {
						continue
					}
					found = append(found, container["name"].(string))
					mount := namedEntry(container["volumeMounts"], "tmp")
					if tc.values == "" {
						require.Nil(t, mount, job+" "+container["name"].(string))
						continue
					}
					require.NotNil(t, mount, job+" "+container["name"].(string))
					require.Equal(t, "/tmp", mount["mountPath"])
				}
				require.ElementsMatch(t, names, found, job)
				if tc.values == "" {
					require.Nil(t, volume, job)
				} else {
					require.Equal(t, map[string]any{"name": "tmp", "emptyDir": map[string]any{}}, volume, job)
				}
			}
		})
	}
}

func TestSecurityContextComponentFsGroup(t *testing.T) {
	tests := []struct {
		name     string
		values   string
		pod      string
		expected map[string]any
	}{
		{
			name:     "When only kv.fsGroup is set it should render it as the pod security context",
			values:   "kv:\n  fsGroup: \"2000\"\n",
			pod:      "Deployment/flightctl-kv",
			expected: map[string]any{"fsGroup": 2000},
		},
		{
			name:     "When kv.fsGroup and the global fsGroup are set it should take precedence",
			values:   "global:\n  podSecurityContext:\n    runAsUser: 1001\n    fsGroup: 1001\nkv:\n  fsGroup: \"2000\"\n",
			pod:      "Deployment/flightctl-kv",
			expected: map[string]any{"runAsUser": 1001, "fsGroup": 2000},
		},
		{
			name:     "When db.builtin.fsGroup and the global fsGroup are set it should take precedence",
			values:   "global:\n  podSecurityContext:\n    runAsUser: 1001\n    fsGroup: 1001\ndb:\n  builtin:\n    fsGroup: \"26\"\n",
			pod:      "Deployment/flightctl-db",
			expected: map[string]any{"runAsUser": 1001, "fsGroup": 26},
		},
		{
			name:     "When component fsGroups are set it should keep the global fsGroup for other pods",
			values:   "global:\n  podSecurityContext:\n    runAsUser: 1001\n    fsGroup: 1001\nkv:\n  fsGroup: \"2000\"\ndb:\n  builtin:\n    fsGroup: \"26\"\n",
			pod:      "Deployment/flightctl-api",
			expected: map[string]any{"runAsUser": 1001, "fsGroup": 1001},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pods := podSpecs(securityContextChart(t, tc.values, "--set-string", "global.generateCertificates=builtin"))
			require.Contains(t, pods, tc.pod)
			require.Equal(t, tc.expected, pods[tc.pod]["securityContext"])
		})
	}
}

func securityContextChart(t *testing.T, values string, settings ...string) map[string]map[string]any {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	valuesFile := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(valuesFile, []byte(values), 0o600))
	args := []string{"template", "flightctl", filepath.Dir(file), "--namespace", "public", "--set-string", "global.enableOpenShiftExtensions=false", "--set-string", "global.exposeServicesMethod=none", "--set-string", "global.auth.type=none", "--set-string", "global.baseDomain=example.test", "-f", valuesFile}
	args = append(args, settings...)
	output, err := exec.Command("helm", args...).CombinedOutput()
	require.NoError(t, err, string(output))
	return catalogDocuments(t, string(output))
}

func podSpecs(docs map[string]map[string]any) map[string]map[string]any {
	pods := map[string]map[string]any{}
	for key, doc := range docs {
		spec, _ := doc["spec"].(map[string]any)
		if doc["kind"] == "Pod" {
			pods[key] = spec
			continue
		}
		template, _ := spec["template"].(map[string]any)
		if pod, ok := template["spec"].(map[string]any); ok {
			pods[key] = pod
		}
	}
	return pods
}

func podContainers(pod map[string]any) []map[string]any {
	var containers []map[string]any
	for _, field := range []string{"initContainers", "containers"} {
		entries, _ := pod[field].([]any)
		for _, entry := range entries {
			containers = append(containers, entry.(map[string]any))
		}
	}
	return containers
}
