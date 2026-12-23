package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFirmwareRuntimeGate(t *testing.T) {
	base := yamlConfig + "\n"
	t.Run("When no firmware section exists it should default the gate to off", func(t *testing.T) {
		cfg := loadConfigLayers(t, base)
		require.False(t, cfg.Firmware.Enabled)
	})
	t.Run("When the config file sets firmware.enabled it should not enable the gate", func(t *testing.T) {
		cfg := loadConfigLayers(t, base+"firmware:\n  enabled: true\n")
		require.False(t, cfg.Firmware.Enabled)
		require.NotEmpty(t, firmwareWarnings(cfg))
	})
	t.Run("When the internal env var is true it should turn the gate on", func(t *testing.T) {
		t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", "true")
		cfg := loadConfigLayers(t, base)
		require.True(t, cfg.Firmware.Enabled)
	})
	t.Run("When the internal env var is false it should keep the gate off", func(t *testing.T) {
		t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", "0")
		cfg := loadConfigLayers(t, base)
		require.False(t, cfg.Firmware.Enabled)
	})
	t.Run("When the internal env var is invalid it should keep the gate off and warn", func(t *testing.T) {
		t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", "yes")
		cfg := loadConfigLayers(t, base)
		require.False(t, cfg.Firmware.Enabled)
		require.NotEmpty(t, cfg.Warnings)
	})
	t.Run("When updater access is invalid it should keep the env gate setting", func(t *testing.T) {
		t.Setenv("FLIGHTCTL_FIRMWARE_ENABLED", "1")
		cfg := loadConfigLayers(t, base+"firmware:\n  updater-access:\n    apply:\n      network-repositories: [vendor-firmware]\n")
		require.True(t, cfg.Firmware.Enabled)
		require.Empty(t, cfg.Firmware.UpdaterAccess)
		require.Len(t, firmwareWarnings(cfg), 1)
	})
}
