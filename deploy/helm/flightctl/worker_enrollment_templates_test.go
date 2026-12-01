package flightctl_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkerEnrollmentSigningMounts(t *testing.T) {
	for _, mode := range []string{"builtin", "cert-manager", "none", "auto"} {
		for _, namespace := range []string{"public", "internal"} {
			t.Run("When certificates use "+mode+" it should allow missing enrollment material in "+namespace, func(t *testing.T) {
				output, err := catalogChart(t, "global.generateCertificates="+mode, "global.internalNamespace="+namespace)
				require.NoError(t, err, output)
				docs := catalogDocuments(t, output)
				deployment := docs["Deployment/flightctl-worker"]
				require.Equal(t, namespace, deployment["metadata"].(map[string]any)["namespace"])
				pod := deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
				container := namedEntry(pod["containers"], "flightctl-worker")
				mount := namedEntry(container["volumeMounts"], "enrollment-signing")
				require.NotNil(t, mount)
				require.Equal(t, "/root/.flightctl/certs/enrollment", mount["mountPath"])
				require.Equal(t, true, mount["readOnly"])
				require.NotContains(t, mount, "subPath")
				require.Nil(t, namedEntry(pod["volumes"], "flightctl-api-server-tls"))
				volume := namedEntry(pod["volumes"], "enrollment-signing")["projected"].(map[string]any)
				sources := volume["sources"].([]any)
				require.Len(t, sources, 1)
				signer := sources[0].(map[string]any)["secret"].(map[string]any)
				require.Equal(t, "flightctl-client-signer-ca", signer["name"])
				require.Equal(t, true, signer["optional"])
				require.Equal(t, []any{
					map[string]any{"key": "tls.crt", "path": "client-signer.crt"},
					map[string]any{"key": "tls.key", "path": "client-signer.key"},
				}, signer["items"])
				secret := namedEntry(pod["volumes"], "flightctl-encryption-key")["secret"].(map[string]any)
				require.NotEqual(t, true, secret["optional"])
				config := docs["ConfigMap/flightctl-worker-config"]["data"].(map[string]any)["config.yaml"].(string)
				require.Contains(t, config, "certStore: /root/.flightctl/certs/enrollment")
			})
		}
	}
}

func TestWorkerOnlyConsumesSignerMaterial(t *testing.T) {
	output, err := catalogChart(t)
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)
	pod := docs["Deployment/flightctl-worker"]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	worker := namedEntry(pod["containers"], "flightctl-worker")
	require.Nil(t, namedEntry(worker["volumeMounts"], "tpm-ca"))
	config := docs["ConfigMap/flightctl-worker-config"]["data"].(map[string]any)["config.yaml"].(string)
	require.Contains(t, config, "service: {}")
}
