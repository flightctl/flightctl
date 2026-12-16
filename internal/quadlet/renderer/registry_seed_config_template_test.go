package renderer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestInstallationRegistrySeedPodmanRendering(t *testing.T) {
	podmanDir := filepath.Join(repositoryRoot(t), "deploy", "podman")
	defaults, err := os.ReadFile(filepath.Join(podmanDir, "service-config.yaml"))
	require.NoError(t, err)
	workerTemplate := filepath.Join(podmanDir, "flightctl-worker", "flightctl-worker-config", "config.yaml.template")
	apiTemplate := filepath.Join(podmanDir, "flightctl-api", "flightctl-api-config", "config.yaml.template")

	for _, tc := range []struct {
		name       string
		set        bool
		value      any
		registries []string
		wantAuth   bool
		wantErr    bool
	}{
		{name: "When using the packaged default it should omit the startup credential source"},
		{name: "When the setting is absent it should omit the startup credential source", set: true},
		{name: "When explicitly disabled it should omit the startup credential source", set: true, value: false},
		{name: "When enabled it should use only the runtime auth file", set: true, value: true, wantAuth: true},
		{name: "When an allowlist is specified it should pass each registry to the worker", set: true, value: true, registries: []string{"quay.io", "registry.example.com:5000"}, wantAuth: true},
		{name: "When the allowlist is empty it should preserve the explicit list", set: true, value: true, registries: []string{}, wantAuth: true},
		{name: "When set to a non-boolean it should reject the configuration", set: true, value: "false", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data map[string]any
			require.NoError(t, yaml.Unmarshal(defaults, &data))
			if tc.set {
				if tc.value == nil {
					delete(data, "registryCredentials")
				} else {
					seed := map[string]any{"enabled": tc.value}
					if tc.registries != nil {
						seed["registries"] = tc.registries
					}
					data["registryCredentials"] = map[string]any{"seed": seed}
				}
			}

			outputPath := filepath.Join(t.TempDir(), "config.yaml")
			err := template.RenderWithData(data, workerTemplate, outputPath)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			contents, err := os.ReadFile(outputPath)
			require.NoError(t, err)
			var cfg struct {
				RegistryCredentials *config.RegistryCredentialsConfig `json:"registryCredentials"`
			}
			require.NoError(t, yaml.Unmarshal(contents, &cfg))
			if !tc.wantAuth {
				require.Nil(t, cfg.RegistryCredentials)
				return
			}
			require.NotNil(t, cfg.RegistryCredentials)
			seed := cfg.RegistryCredentials.Seed
			require.True(t, seed.Enabled)
			require.Nil(t, seed.Source.SecretRef)
			require.NotNil(t, seed.Source.AuthFile)
			require.Equal(t, "/run/secrets/flightctl-installation-pull-auth", *seed.Source.AuthFile)
			require.Equal(t, tc.registries, seed.Registries)

			require.NoError(t, template.RenderWithData(data, apiTemplate, outputPath))
			apiContents, err := os.ReadFile(outputPath)
			require.NoError(t, err)
			require.NotContains(t, string(apiContents), "registryCredentials:")
		})
	}
}
