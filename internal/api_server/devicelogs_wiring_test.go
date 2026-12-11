package apiserver

import (
	"testing"

	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/stretchr/testify/require"
)

// The rendered-line cap is the one limit on a log response a deployment
// chooses; every other budget is compiled in. What a deployment writes in its
// configuration reaches the log service through this one reader, and the
// service turns an unusable value into the default rather than refusing it.
// Between the two, a cap that never arrived would look exactly like a cap
// that was never configured, and the response would quietly be bounded by
// something the operator did not pick.
//
// The reader's fallbacks are what this covers. That the service then puts the
// cap on the wire, and that the agent applies it, is established end to end
// in the agent link integration suite.

func TestDeviceLogMaxLines(t *testing.T) {
	// Each case starts from the configuration a deployment starts from and
	// takes away, or changes, exactly one thing.
	testCases := []struct {
		name      string
		configure func(*config.Config) *config.Config
		expected  int64
	}{
		{
			name: "When a deployment configures a cap it should be the one that is used",
			configure: func(cfg *config.Config) *config.Config {
				cfg.Service.DeviceLogs.MaxLines = 50
				return cfg
			},
			expected: 50,
		},
		{
			name: "When the device log section is absent it should fall back to the default",
			configure: func(cfg *config.Config) *config.Config {
				cfg.Service.DeviceLogs = nil
				return cfg
			},
			expected: wire.DefaultMaxLines,
		},
		{
			name: "When the service section is absent it should fall back to the default",
			configure: func(cfg *config.Config) *config.Config {
				cfg.Service = nil
				return cfg
			},
			expected: wire.DefaultMaxLines,
		},
		{
			// A server with no configuration at all is not a composition the
			// binary produces, which is why the reader tolerates it: the
			// fallback is what stops a nil from becoming an uncapped response.
			name:      "When there is no configuration at all it should fall back to the default",
			configure: func(*config.Config) *config.Config { return nil },
			expected:  wire.DefaultMaxLines,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefault()
			require.NotNil(t, cfg.Service)
			require.NotNil(t, cfg.Service.DeviceLogs,
				"the shipped configuration names the cap rather than leaving it to a fallback")

			server := &Server{cfg: tc.configure(cfg)}
			require.Equal(t, tc.expected, server.deviceLogMaxLines())
		})
	}
}

// TestDeviceLogMaxLinesReadsTheShippedDefault checks the untouched shipped
// configuration against the constant the fallback uses, so the two moving
// independently is a failure here rather than a surprise in a deployment
// that configured nothing.
func TestDeviceLogMaxLinesReadsTheShippedDefault(t *testing.T) {
	server := &Server{cfg: config.NewDefault()}
	require.Equal(t, wire.DefaultMaxLines, server.deviceLogMaxLines())
}
