package renderer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestAlertmanagerProxyQueueConfigPodmanRendering(t *testing.T) {
	podmanDir := filepath.Join(repositoryRoot(t), "deploy", "podman")
	defaults, err := os.ReadFile(filepath.Join(podmanDir, "service-config.yaml"))
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, yaml.Unmarshal(defaults, &data))

	proxy := "flightctl-alertmanager-proxy"
	proxyDir := filepath.Join(podmanDir, proxy)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, template.RenderWithData(data, filepath.Join(proxyDir, proxy+"-config", "config.yaml.template"), configPath,
		template.WithFuncMap(v1beta1.GetGoTemplateFuncMap())))
	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, yaml.Unmarshal(contents, &config))
	require.Equal(t, map[string]any{"hostname": "flightctl-kv", "port": float64(6379)}, config["kv"])
	require.NotContains(t, config, "registryCredentials")

	unitPath := filepath.Join(t.TempDir(), proxy+".container")
	require.NoError(t, template.RenderWithData(NewRendererConfig(), filepath.Join(proxyDir, proxy+".container"), unitPath))
	contents, err = os.ReadFile(unitPath)
	require.NoError(t, err)
	lines := strings.Split(string(contents), "\n")
	require.Contains(t, lines, "Secret=flightctl-kv-password,type=env,target=KV_PASSWORD")
	for _, key := range []string{"After=", "Wants="} {
		var units []string
		for _, line := range lines {
			if value, ok := strings.CutPrefix(line, key); ok {
				units = append(units, strings.Fields(value)...)
			}
		}
		require.Contains(t, units, "flightctl-kv.service", key)
	}
}
