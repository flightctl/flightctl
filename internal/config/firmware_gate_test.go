package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFirmwareGateConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		enabled bool
	}{
		{name: "When omitted it should keep firmware disabled", content: "{}", enabled: false},
		{name: "When enabled it should turn the firmware runtime on", content: "firmware:\n  enabled: true\n", enabled: true},
		{name: "When disabled it should keep the firmware runtime off", content: "firmware:\n  enabled: false\n", enabled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
			cfg, err := LoadOrGenerate(path)
			require.NoError(t, err)
			require.Equal(t, tc.enabled, cfg.Firmware.Enabled)
		})
	}
}
