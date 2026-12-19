package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistrySeedConfig(t *testing.T) {
	const enabled = "registryCredentials:\n  seed:\n    enabled: true\n"
	const secret = "      secretRef:\n        namespace: install\n        name: pull-secret\n        key: .dockerconfigjson\n"
	const file = "      authFile: /unmounted/auth.json\n"
	const source = "    source:\n"
	for _, tt := range []struct {
		name      string
		yaml      string
		want      string
		wantError string
	}{
		{name: "When omitted it should default to disabled", yaml: "{}"},
		{name: "When disabled it should ignore source selection", yaml: "registryCredentials:\n  seed:\n    enabled: false\n" + source + secret + file},
		{name: "When enabled with a named Secret it should load the reference", yaml: enabled + source + secret, want: "secret"},
		{name: "When enabled with a file path it should load without opening the file", yaml: enabled + source + file, want: "file"},
		{name: "When enabled without a source it should reject the config", yaml: enabled, wantError: "exactly one"},
		{name: "When enabled with both source kinds it should reject the config", yaml: enabled + source + secret + file, wantError: "exactly one"},
		{name: "When enabled with a partial Secret reference it should reject the config", yaml: enabled + source + "      secretRef: {name: pull-secret}", wantError: "namespace, name, and key"},
		{name: "When enabled with a blank file path it should reject the config", yaml: enabled + source + "      authFile: ' '", wantError: "authFile must be nonblank"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.yaml), 0600))
			cfg, err := NewFromFile(path)
			if tt.wantError != "" {
				require.ErrorContains(t, err, "registryCredentials.seed.source")
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			if tt.want == "" {
				require.False(t, cfg.RegistryCredentials != nil && cfg.RegistryCredentials.Seed.Enabled)
				return
			}
			require.NotNil(t, cfg.RegistryCredentials)
			seed := cfg.RegistryCredentials.Seed
			require.True(t, seed.Enabled)
			if tt.want == "secret" {
				require.Equal(t, &RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: ".dockerconfigjson"}, seed.Source.SecretRef)
				require.Nil(t, seed.Source.AuthFile)
			} else {
				require.Nil(t, seed.Source.SecretRef)
				require.NotNil(t, seed.Source.AuthFile)
				require.Equal(t, "/unmounted/auth.json", *seed.Source.AuthFile)
			}
		})
	}
}

func TestRegistrySeedRegistries(t *testing.T) {
	const configYAML = "registryCredentials:\n  seed:\n    enabled: true\n    source: {authFile: /run/auth.json}\n"
	for _, tt := range []struct {
		name, value string
		want        []string
	}{
		{name: "When omitted it should select the Red Hat registry", want: []string{"registry.redhat.io"}},
		{name: "When configured it should replace the default", value: "[quay.io, mirror.example:5000]", want: []string{"quay.io", "mirror.example:5000"}},
		{name: "When empty it should reject the list", value: "[]"},
		{name: "When a host is repeated it should reject the list", value: "[quay.io, quay.io]"},
		{name: "When an entry has a path it should reject the list", value: "[quay.io/team]"},
		{name: "When an entry has a scheme it should reject the list", value: "[https://quay.io]"},
		{name: "When an entry has uppercase characters it should reject the list", value: "[QUAY.IO]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			yml := configYAML
			if tt.value != "" {
				yml += "    registries: " + tt.value + "\n"
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(yml), 0600))
			cfg, err := NewFromFile(path)
			if tt.want == nil {
				require.ErrorContains(t, err, "registryCredentials.seed.registries")
				return
			}
			require.NoError(t, err)
			registries, err := cfg.RegistryCredentials.Seed.RegistriesToSeed()
			require.NoError(t, err)
			require.Equal(t, tt.want, registries)
		})
	}
}
