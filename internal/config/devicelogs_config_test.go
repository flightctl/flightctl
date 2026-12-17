package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/stretchr/testify/require"
)

func TestDeviceLogsShippedDefaults(t *testing.T) {
	require := require.New(t)

	cfg := NewDefault()
	require.NotNil(cfg.Service.DeviceLogs,
		"the shipped configuration should name the cap rather than relying on a fallback")
	require.Equal(devicelogs.DefaultMaxLines, cfg.Service.DeviceLogs.MaxLines)
	require.Equal(defaultDeviceLogSessionsPerDevice, cfg.Service.DeviceLogs.MaxSessionsPerDevice)
	require.NoError(Validate(cfg))
}

func TestDeviceLogsValidation(t *testing.T) {
	testCases := []struct {
		name        string
		mutate      func(*Config)
		errContains string
	}{
		{
			name:   "When the section is absent it should be accepted",
			mutate: func(c *Config) { c.Service.DeviceLogs = nil },
		},
		{
			name:   "When the cap is one it should be accepted",
			mutate: func(c *Config) { c.Service.DeviceLogs.MaxLines = 1 },
		},
		{
			name:        "When the cap is zero it should be refused",
			mutate:      func(c *Config) { c.Service.DeviceLogs.MaxLines = 0 },
			errContains: "service.deviceLogs.maxLines",
		},
		{
			name:        "When the cap is negative it should be refused",
			mutate:      func(c *Config) { c.Service.DeviceLogs.MaxLines = -1 },
			errContains: "service.deviceLogs.maxLines",
		},
		{
			name:        "When the session bound is zero it should be refused",
			mutate:      func(c *Config) { c.Service.DeviceLogs.MaxSessionsPerDevice = 0 },
			errContains: "service.deviceLogs.maxSessionsPerDevice",
		},
		{
			name:        "When the session bound is negative it should be refused",
			mutate:      func(c *Config) { c.Service.DeviceLogs.MaxSessionsPerDevice = -1 },
			errContains: "service.deviceLogs.maxSessionsPerDevice",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			cfg := NewDefault()
			tc.mutate(cfg)
			err := Validate(cfg)
			if tc.errContains == "" {
				require.NoError(err)
				return
			}
			require.Error(err)
			require.Contains(err.Error(), tc.errContains)
		})
	}
}

// loadConfig writes the snippet to a file and loads it the way the services do.
func loadConfig(t *testing.T, contents string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	return cfg
}

func TestDeviceLogsConfigFromTheRenderedServiceSection(t *testing.T) {
	require := require.New(t)

	// The shape the chart's API ConfigMap renders.
	cfg := loadConfig(t, `
service:
  address: :3443
  agentEndpointAddress: :7443
  deviceLogs:
    maxLines: 250
    maxSessionsPerDevice: 5
`)
	require.NotNil(cfg.Service.DeviceLogs)
	require.EqualValues(250, cfg.Service.DeviceLogs.MaxLines)
	require.Equal(5, cfg.Service.DeviceLogs.MaxSessionsPerDevice)
	require.NoError(Validate(cfg))
}

func TestDeviceLogsConfigKeepsTheDefaultWhenTheSectionIsOmitted(t *testing.T) {
	require := require.New(t)

	// The shape the quadlet template renders: a service section that names
	// only some keys. The omitted ones must keep their shipped defaults
	// rather than being zeroed, or a quadlet deployment would fail validation.
	cfg := loadConfig(t, `
service:
  address: flightctl-api:3080
  agentEndpointAddress: unix:///var/run/flightctl-listeners/api-agent.sock
  disableTLS: true
`)
	require.NotNil(cfg.Service.DeviceLogs,
		"a service section that omits deviceLogs should keep the shipped default")
	require.Equal(devicelogs.DefaultMaxLines, cfg.Service.DeviceLogs.MaxLines)
	require.Equal(defaultDeviceLogSessionsPerDevice, cfg.Service.DeviceLogs.MaxSessionsPerDevice)
	require.NoError(Validate(cfg))
}
