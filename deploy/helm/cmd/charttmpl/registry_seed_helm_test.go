package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	rbacv1 "k8s.io/api/rbac/v1"
	k8syaml "sigs.k8s.io/yaml"
)

func TestRegistrySeedProfileDefaults(t *testing.T) {
	for _, tt := range []struct {
		profile string
		enabled bool
	}{
		{"community-el9", false},
		{"community-el10", false},
		{"rhem-el9", true},
		{"rhem-el10", true},
	} {
		t.Run(tt.profile, func(t *testing.T) {
			values, err := os.ReadFile(renderSeedProfile(t, tt.profile))
			require.NoError(t, err)
			var cfg config.Config
			require.NoError(t, k8syaml.Unmarshal(values, &cfg))
			require.NotNil(t, cfg.RegistryCredentials)
			require.Equal(t, tt.enabled, cfg.RegistryCredentials.Seed.Enabled)
			require.Equal(t, []string{"registry.redhat.io"}, cfg.RegistryCredentials.Seed.Registries)
		})
	}
}

func TestRegistrySeedHelmRendering(t *testing.T) {
	helmPath, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	downstream := renderSeedProfile(t, "rhem-el9")
	const seed = "registryCredentials.seed."
	for _, tt := range []struct {
		name            string
		profile         string
		openShift       bool
		extensions      string
		values          []string
		ref             *config.RegistrySeedSecretRef
		file            string
		registries      []string
		wantError       string
		workerNamespace string
		broadAccess     bool
	}{
		{name: "When upstream defaults are used on OpenShift it should stay disabled", openShift: true},
		{name: "When registry seed values are absent it should stay disabled", values: []string{"registryCredentials=null"}},
		{
			name: "When RHEM defaults are used on OpenShift it should select the installation Secret", profile: downstream, openShift: true,
			ref: &config.RegistrySeedSecretRef{Namespace: "openshift-config", Name: "pull-secret", Key: ".dockerconfigjson"},
		},
		{
			name: "When a cross-namespace Secret is supplied it should use that ref on OpenShift", profile: downstream, openShift: true,
			values:          []string{seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth", "global.internalNamespace=worker-system"},
			ref:             &config.RegistrySeedSecretRef{Namespace: "install", Name: "custom", Key: "pull-auth"},
			workerNamespace: "worker-system",
		},
		{
			name:   "When enabled with a Secret on Kubernetes it should use the explicit ref",
			values: []string{seed + "enabled=true", seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth"},
			ref:    &config.RegistrySeedSecretRef{Namespace: "install", Name: "custom", Key: "pull-auth"},
		},
		{
			name: "When an allowlist is configured it should replace the default in the worker config", profile: downstream, openShift: true,
			values:     []string{seed + "registries={quay.io,mirror.example:5000}"},
			ref:        &config.RegistrySeedSecretRef{Namespace: "openshift-config", Name: "pull-secret", Key: ".dockerconfigjson"},
			registries: []string{"quay.io", "mirror.example:5000"},
		},
		{
			name: "When explicitly disabled it should omit acquisition config", profile: downstream, openShift: true,
			values: []string{seed + "enabled=false", seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth"},
		},
		{
			name:   "When unrelated worker Secret access is enabled it should stay independent of seeding",
			values: []string{"worker.clusterLevelSecretAccess=true"}, broadAccess: true,
		},
		{
			name: "When a file path is configured it should render the file as the worker source", profile: downstream, openShift: true,
			values: []string{seed + "source.authFile=/run/auth.json"}, file: "/run/auth.json",
		},
		{
			name: "When enabled on Kubernetes without a source it should fail", profile: downstream,
			wantError: "requires exactly one of secretRef or authFile",
		},
		{
			name: "When OpenShift extensions are forced on without API discovery it should select the installation Secret", profile: downstream,
			extensions: "true", ref: &config.RegistrySeedSecretRef{Namespace: "openshift-config", Name: "pull-secret", Key: ".dockerconfigjson"},
		},
		{
			name: "When OpenShift extensions are off and no source is supplied it should fail", profile: downstream, openShift: true,
			extensions: "false", wantError: "requires exactly one of secretRef or authFile",
		},
		{
			name: "When OpenShift extensions are off an explicit installation Secret should still work", profile: downstream, openShift: true,
			extensions: "false",
			values:     []string{seed + "source.secretRef.namespace=openshift-config", seed + "source.secretRef.name=pull-secret", seed + "source.secretRef.key=.dockerconfigjson"},
			ref:        &config.RegistrySeedSecretRef{Namespace: "openshift-config", Name: "pull-secret", Key: ".dockerconfigjson"},
		},
		{
			name: "When an incomplete Secret is configured on OpenShift it should fail rather than default", profile: downstream, openShift: true,
			values: []string{seed + "source.secretRef.name=custom"}, wantError: "requires nonblank namespace, name, and key",
		},
		{
			name: "When both sources are configured it should fail", profile: downstream, openShift: true,
			values:    []string{seed + "source.secretRef.namespace=install", seed + "source.secretRef.name=custom", seed + "source.secretRef.key=pull-auth", seed + "source.authFile=/run/auth.json"},
			wantError: "requires exactly one of secretRef or authFile",
		},
		{
			name: "When an empty file path is configured it should fail rather than default", profile: downstream, openShift: true,
			values: []string{seed + "source.authFile="}, wantError: "authFile must be nonblank",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chart := filepath.Join("..", "..", "flightctl")
			args := []string{"template", "flightctl", chart, "--namespace", "runtime"}
			if tt.profile != "" {
				args = append(args, "--values", tt.profile)
			}
			args = append(args, "--values", filepath.Join(chart, "lint-values.yaml"), "--set", "global.auth.type=none")
			if tt.extensions != "" {
				args = append(args, "--set-string", "global.enableOpenShiftExtensions="+tt.extensions)
			}
			if tt.openShift {
				args = append(args, "--api-versions", "config.openshift.io/v1")
			}
			for _, value := range tt.values {
				args = append(args, "--set", value)
			}
			output, err := exec.CommandContext(t.Context(), helmPath, args...).CombinedOutput()
			if tt.wantError != "" {
				require.Error(t, err)
				require.Contains(t, string(output), tt.wantError)
				return
			}
			require.NoError(t, err, "%s", output)
			workerNamespace := tt.workerNamespace
			if workerNamespace == "" {
				workerNamespace = "runtime"
			}
			assertRegistrySeedManifests(t, string(output), tt.ref, tt.file, tt.registries, workerNamespace, tt.broadAccess)
		})
	}
}

func renderSeedProfile(t *testing.T, profile string) string {
	t.Helper()
	helmDir := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(helmDir, optsPath))
	require.NoError(t, err)
	var profiles map[string]templateContext
	require.NoError(t, yaml.Unmarshal(raw, &profiles))
	require.Contains(t, profiles, profile)
	ctx, err := selectProfile(profiles, "", profile)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, runTemplate(filepath.Join(helmDir, "flightctl", "values.yaml.gotmpl"), path, ctx))
	return path
}

func assertRegistrySeedManifests(t *testing.T, output string, ref *config.RegistrySeedSecretRef, file string, registries []string, workerNamespace string, broadAccess bool) {
	t.Helper()
	var apiConfig, workerConfig string
	var roles []rbacv1.Role
	var bindings []rbacv1.RoleBinding
	var broadWorkerAccess bool
	decoder := yaml.NewDecoder(strings.NewReader(output))
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		var resource helmManifestResource
		require.NoError(t, doc.Decode(&resource))
		switch {
		case resource.Kind == "ConfigMap" && resource.Metadata.Name == "flightctl-api-config":
			apiConfig = resource.Data["config.yaml"]
		case resource.Kind == "ConfigMap" && resource.Metadata.Name == "flightctl-worker-config":
			workerConfig = resource.Data["config.yaml"]
		case resource.Kind == "Role" && strings.Contains(resource.Metadata.Name, "registry-seed"):
			var role rbacv1.Role
			decodeKubernetesManifest(t, &doc, &role)
			roles = append(roles, role)
		case resource.Kind == "RoleBinding" && strings.Contains(resource.Metadata.Name, "registry-seed"):
			var binding rbacv1.RoleBinding
			decodeKubernetesManifest(t, &doc, &binding)
			bindings = append(bindings, binding)
		case resource.Kind == "ClusterRole" && resource.Metadata.Name == "flightctl-worker-runtime":
			var role rbacv1.ClusterRole
			decodeKubernetesManifest(t, &doc, &role)
			require.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list"}}}, role.Rules)
			broadWorkerAccess = true
		case resource.Kind == "ClusterRole" && resource.Metadata.Name == "flightctl-api-runtime":
			var role rbacv1.ClusterRole
			decodeKubernetesManifest(t, &doc, &role)
			for _, rule := range role.Rules {
				require.NotContains(t, rule.Resources, "secrets")
				require.NotContains(t, rule.Resources, "*")
			}
		}
	}

	require.Equal(t, broadAccess, broadWorkerAccess)
	if ref == nil {
		require.Empty(t, roles)
		require.Empty(t, bindings)
	} else {
		require.Len(t, roles, 1)
		require.Len(t, bindings, 1)
		role, binding := roles[0], bindings[0]
		require.Equal(t, ref.Namespace, role.Namespace)
		require.Equal(t, ref.Namespace, binding.Namespace)
		require.Equal(t, []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{ref.Name}, Verbs: []string{"get"},
		}}, role.Rules)
		require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, binding.RoleRef)
		require.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "flightctl-worker", Namespace: workerNamespace}}, binding.Subjects)
	}

	require.NotEmpty(t, apiConfig)
	require.NotContains(t, apiConfig, "registryCredentials:")
	require.NotEmpty(t, workerConfig)
	cfg, err := config.NewFromFile(writeHelmValues(t, workerConfig))
	require.NoError(t, err)
	if ref == nil && file == "" {
		require.Nil(t, cfg.RegistryCredentials)
	} else {
		require.NotNil(t, cfg.RegistryCredentials)
		require.True(t, cfg.RegistryCredentials.Seed.Enabled)
		if registries == nil {
			registries = []string{"registry.redhat.io"}
		}
		require.Equal(t, registries, cfg.RegistryCredentials.Seed.Registries)
		require.Equal(t, ref, cfg.RegistryCredentials.Seed.Source.SecretRef)
		if file != "" {
			require.NotNil(t, cfg.RegistryCredentials.Seed.Source.AuthFile)
			require.Equal(t, file, *cfg.RegistryCredentials.Seed.Source.AuthFile)
		} else {
			require.Nil(t, cfg.RegistryCredentials.Seed.Source.AuthFile)
		}
	}
}

func decodeKubernetesManifest(t *testing.T, node *yaml.Node, obj any) {
	t.Helper()
	raw, err := yaml.Marshal(node)
	require.NoError(t, err)
	require.NoError(t, k8syaml.Unmarshal(raw, obj))
}
