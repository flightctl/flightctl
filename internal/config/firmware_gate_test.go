package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func loadFirmwareGateConfig(t *testing.T, content string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	cfg, err := LoadOrGenerate(path)
	require.NoError(t, err)
	return cfg
}

func TestFirmwareGateConfiguration(t *testing.T) {
	t.Run("When the config file sets firmware.enabled it should be ignored", func(t *testing.T) {
		t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", "")
		cfg := loadFirmwareGateConfig(t, "firmware:\n  enabled: true\n")
		require.False(t, cfg.Firmware.Enabled)
	})

	for _, tc := range []struct {
		name    string
		value   string
		enabled bool
	}{
		{name: "When the internal env var is true it should enable the gate", value: "true", enabled: true},
		{name: "When the internal env var is 1 it should enable the gate", value: "1", enabled: true},
		{name: "When the internal env var is false it should keep the gate off", value: "false", enabled: false},
		{name: "When the internal env var is 0 it should keep the gate off", value: "0", enabled: false},
		{name: "When the internal env var is invalid it should keep the gate off", value: "yes", enabled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", tc.value)
			cfg := loadFirmwareGateConfig(t, "{}")
			require.Equal(t, tc.enabled, cfg.Firmware.Enabled)
		})
	}
}
