package config

import (
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/util"
	"github.com/stretchr/testify/require"
)

func TestValidateRendererCapability(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *RendererCapabilityConfig
		wantErr string
	}{
		{
			name: "When the section is absent it should be accepted",
		},
		{
			name: "When the topology is kubernetes it should be accepted",
			cfg:  &RendererCapabilityConfig{Topology: RendererTopologyKubernetes},
		},
		{
			name: "When the topology is single-host it should be accepted",
			cfg:  &RendererCapabilityConfig{Topology: RendererTopologySingleHost},
		},
		{
			name:    "When the topology is unrecognized it should be rejected",
			cfg:     &RendererCapabilityConfig{Topology: "swarm"},
			wantErr: "rendererCapability.topology",
		},
		{
			name:    "When the report interval is too long it should be rejected",
			cfg:     &RendererCapabilityConfig{ReportInterval: util.Duration(time.Hour)},
			wantErr: "rendererCapability.reportInterval",
		},
		{
			name:    "When the report interval is negative it should be rejected",
			cfg:     &RendererCapabilityConfig{ReportInterval: util.Duration(-time.Second)},
			wantErr: "rendererCapability.reportInterval",
		},
		{
			name:    "When the cache lifetime is too long it should be rejected",
			cfg:     &RendererCapabilityConfig{CacheTTL: util.Duration(time.Hour)},
			wantErr: "rendererCapability.cacheTTL",
		},
		{
			name:    "When the roster holds an empty role it should be rejected",
			cfg:     &RendererCapabilityConfig{Roster: []string{"flightctl-worker", " "}},
			wantErr: "rendererCapability.roster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRendererCapability(&Config{RendererCapability: tt.cfg})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// TestRendererCapabilityDefaults covers the values a deployment that sets only
// a topology ends up with.
func TestRendererCapabilityDefaults(t *testing.T) {
	var absent RendererCapabilityConfig
	require.Equal(t, RendererTopology(""), absent.ResolvedTopology(),
		"an unset topology must not resolve to one, or the gate would enumerate the wrong way")
	require.Equal(t, DefaultRendererReportInterval, absent.ResolvedReportInterval())
	require.Equal(t, DefaultRendererCacheTTL, absent.ResolvedCacheTTL())
	require.Equal(t, DefaultRendererReportInterval*rendererReportTTLFactor, absent.ReportTTL(),
		"a report must outlive several missed publications")

	configured := RendererCapabilityConfig{
		ReportInterval: util.Duration(5 * time.Second),
		CacheTTL:       util.Duration(3 * time.Second),
	}
	require.Equal(t, 5*time.Second, configured.ResolvedReportInterval())
	require.Equal(t, 3*time.Second, configured.ResolvedCacheTTL())
	require.Equal(t, 20*time.Second, configured.ReportTTL())
}

func TestRendererCapabilitySettingsOnAnAbsentSection(t *testing.T) {
	var cfg *Config
	require.Equal(t, RendererTopology(""), cfg.RendererCapabilitySettings().ResolvedTopology())
	require.Equal(t, RendererTopology(""), (&Config{}).RendererCapabilitySettings().ResolvedTopology())
}
