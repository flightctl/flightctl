package flightctl_test

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestAlertmanagerProxyQueueConfig(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the chart")
	}
	tests := []struct {
		name           string
		internal       string
		secretName     string
		wantNamespace  string
		wantSecretName string
	}{
		{name: "When using chart defaults it should use the release namespace and generated Secret", wantNamespace: "public", wantSecretName: "flightctl-kv-secret"},
		{name: "When configured it should use the internal namespace and supplied Secret", internal: "private", secretName: "custom-kv", wantNamespace: "private", wantSecretName: "custom-kv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := catalogChart(t, "global.internalNamespace="+tt.internal, "kv.passwordSecretName="+tt.secretName)
			require.NoError(t, err, output)
			docs := catalogDocuments(t, output)
			proxy := "flightctl-alertmanager-proxy"
			config := docs["ConfigMap/"+proxy+"-config"]
			require.NotNil(t, config)
			var runtimeConfig map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(config["data"].(map[string]any)["config.yaml"].(string)), &runtimeConfig))
			require.Equal(t, map[string]any{"hostname": "flightctl-kv." + tt.wantNamespace + ".svc.cluster.local", "port": 6379}, runtimeConfig["kv"])
			require.NotContains(t, runtimeConfig, "registryCredentials")

			deployment := docs["Deployment/"+proxy]
			require.NotNil(t, deployment)
			pod := deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			container := namedEntry(pod["containers"], "alertmanager-proxy")
			require.NotNil(t, container)
			password := namedEntry(container["env"], "KV_PASSWORD")
			require.Equal(t, map[string]any{"secretKeyRef": map[string]any{"name": tt.wantSecretName, "key": "password"}}, password["valueFrom"])
		})
	}
}
