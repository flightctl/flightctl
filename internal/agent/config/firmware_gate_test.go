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
	t.Run("When firmware is enabled it should turn the gate on", func(t *testing.T) {
		cfg := loadConfigLayers(t, base+"firmware:\n  enabled: true\n")
		require.True(t, cfg.Firmware.Enabled)
	})
	t.Run("When a drop-in enables firmware it should turn the gate on", func(t *testing.T) {
		cfg := loadConfigLayers(t, base, "firmware:\n  enabled: true\n")
		require.True(t, cfg.Firmware.Enabled)
	})
	t.Run("When updater access is invalid it should keep the gate setting", func(t *testing.T) {
		cfg := loadConfigLayers(t, base+"firmware:\n  enabled: true\n  updater-access:\n    apply:\n      network-repositories: [vendor-firmware]\n")
		require.True(t, cfg.Firmware.Enabled)
		require.Empty(t, cfg.Firmware.UpdaterAccess)
		require.Len(t, firmwareWarnings(cfg), 1)
	})
}
