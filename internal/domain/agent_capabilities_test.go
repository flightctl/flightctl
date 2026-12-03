package domain

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSupportedAgentCapabilitiesSortsNames(t *testing.T) {
	yes := func(*DeviceSystemInfo) bool { return true }
	no := func(*DeviceSystemInfo) bool { return false }
	definitions := []AgentCapabilityDefinition{{Name: "zeta", Supported: yes}, {Name: "omitted", Supported: no}, {Name: "alpha", Supported: yes}}
	require.Equal(t, []AgentCapability{"alpha", "zeta"}, supportedAgentCapabilities(&DeviceSystemInfo{}, definitions))
}

func TestSupportedAgentCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *DeviceStatus
		want   []AgentCapability
	}{
		{name: "no status"},
		{name: "an omitted report", status: &DeviceStatus{SystemInfo: DeviceSystemInfo{AgentVersion: "99.0.0"}}},
		{name: "an explicit false", status: &DeviceStatus{SystemInfo: DeviceSystemInfo{ConfigResourcesSupported: lo.ToPtr(false)}}},
		{name: "an explicit true", status: &DeviceStatus{SystemInfo: DeviceSystemInfo{ConfigResourcesSupported: lo.ToPtr(true), AgentVersion: "1.0.0"}}, want: []AgentCapability{AgentCapabilityConfigResources}},
	} {
		t.Run("When the agent has "+tc.name+" it should report only explicit capabilities", func(t *testing.T) {
			require.Equal(t, tc.want, SupportedAgentCapabilities(tc.status))
		})
	}
}

func TestSupportedAgentCapabilitiesIncludesOneTimeWindows(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value *bool
		want  []AgentCapability
	}{
		{name: "an omitted report"},
		{name: "an explicit false", value: lo.ToPtr(false)},
		{name: "an explicit true", value: lo.ToPtr(true), want: []AgentCapability{AgentCapabilityOneTimeWindows}},
	} {
		t.Run("When one-time window support is "+tc.name+" it should be reported", func(t *testing.T) {
			status := &DeviceStatus{SystemInfo: DeviceSystemInfo{OneTimeWindowsEligible: tc.value}}
			require.Equal(t, tc.want, SupportedAgentCapabilities(status))
		})
	}
}
