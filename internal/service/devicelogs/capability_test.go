package devicelogs

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deviceReporting(version string) *domain.Device {
	return &domain.Device{
		Status: &domain.DeviceStatus{
			SystemInfo: domain.DeviceSystemInfo{AgentVersion: version},
		},
	}
}

func TestAgentCapability(t *testing.T) {
	testCases := []struct {
		name     string
		version  string
		expected capability
	}{
		{
			name:     "When the agent reports the minimum release it should be supported",
			version:  "v1.5.0",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports a patch of the minimum release it should be supported",
			version:  "v1.5.3",
			expected: capabilitySupported,
		},
		{
			// The builds that introduce the feature are pre-releases of it.
			// Ordering them below the release would refuse exactly the agents
			// the minimum was chosen to admit.
			name:     "When the agent reports a release candidate of the minimum release it should be supported",
			version:  "v1.5.0-rc1",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports a developer build between tags it should be supported",
			version:  "v1.5.0-15-gabcdef123",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports an unclean tree at the minimum release it should be supported",
			version:  "v1.5.0-dirty",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports a later minor it should be supported",
			version:  "v1.6.0",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports a later major it should be supported",
			version:  "v2.0.0",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports a major.minor tag with no patch it should be supported",
			version:  "v1.5",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports no leading v it should still be read",
			version:  "1.5.0",
			expected: capabilitySupported,
		},
		{
			name:     "When the agent reports the previous minor it should be too old",
			version:  "v1.4.9",
			expected: capabilityTooOld,
		},
		{
			name:     "When the agent reports a release candidate of the previous minor it should be too old",
			version:  "v1.4.0-rc1",
			expected: capabilityTooOld,
		},
		{
			name:     "When the agent reports an earlier major it should be too old",
			version:  "v0.9.0",
			expected: capabilityTooOld,
		},
		{
			name:     "When the agent reports nothing it should be unknown",
			version:  "",
			expected: capabilityUnknown,
		},
		{
			// The literal default of an unstamped build.
			name:     "When the agent reports the unstamped default it should be unknown",
			version:  "unknown",
			expected: capabilityUnknown,
		},
		{
			name:     "When the agent reports something unparseable it should be unknown",
			version:  "not-a-version",
			expected: capabilityUnknown,
		},
		{
			name:     "When the agent reports only whitespace it should be unknown",
			version:  "   ",
			expected: capabilityUnknown,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, agentCapability(deviceReporting(tc.version)))
		})
	}
}

func TestAgentCapabilityWithoutAStatus(t *testing.T) {
	// A device whose status has not been reported yet says nothing about its
	// agent, and saying nothing is not saying no.
	assert.Equal(t, capabilityUnknown, agentCapability(nil))
	assert.Equal(t, capabilityUnknown, agentCapability(&domain.Device{}))
}

func TestAgentCapabilityNeverRefusesAnUnknownVersion(t *testing.T) {
	// The rule that matters most, stated as its own test because it is the
	// one a future change is most likely to break: whatever cannot be read
	// must not come out as a refusal. Only a version that is readable and
	// below the minimum does.
	unreadable := []string{"", "   ", "unknown", "not-a-version", "v", "vvv", "1.5.0.0.0.0-", "latest", "main"}
	for _, version := range unreadable {
		t.Run("When the agent reports "+version, func(t *testing.T) {
			assert.NotEqual(t, capabilityTooOld, agentCapability(deviceReporting(version)),
				"an unreadable version must never be presented as unsupported")
		})
	}
}

func TestParseAgentVersionReadsTheReleaseLine(t *testing.T) {
	// Every spelling of the same release line must parse to the same
	// major.minor, because that is the only part the comparison reads.
	for _, version := range []string{"v1.5.0", "1.5.0", "v1.5.0-rc1", "v1.5.0-dirty", "v1.5.0-15-gabcdef123", "v1.5"} {
		t.Run(version, func(t *testing.T) {
			parsed, ok := parseAgentVersion(version)
			require.True(t, ok, "failed to parse %q", version)
			assert.Equal(t, int64(1), parsed.Major)
			assert.Equal(t, int64(5), parsed.Minor)
		})
	}
}

func TestStatusCapabilityUnsupported(t *testing.T) {
	status := statusCapabilityUnsupported("dev-01", "v1.4.0")

	assert.Equal(t, int32(501), status.Code)
	assert.Equal(t, ReasonCapabilityUnsupported, status.Reason)
	assert.Contains(t, status.Message, "dev-01")
	assert.Contains(t, status.Message, "v1.4.0", "an operator needs to see what the device actually reported")
	assert.Contains(t, status.Message, "1.5")
}

func TestStatusCapabilityUnsupportedBoundsTheReportedVersion(t *testing.T) {
	// The version is device-supplied, so it is bounded before it is placed in
	// a message the caller reads.
	long := make([]byte, 4096)
	for i := range long {
		long[i] = 'x'
	}
	status := statusCapabilityUnsupported("dev-01", string(long))
	assert.Less(t, len(status.Message), 512)
}
