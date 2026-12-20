package devicelogs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPriorities(t *testing.T) {
	require := require.New(t)

	got := Priorities()
	require.Equal([]string{"emergency", "alert", "critical", "error", "warning", "notice", "info", "debug"}, got)

	got[0] = "tampered"
	require.Equal(PriorityEmergency, Priorities()[0], "when the caller mutates the result it should not reach the package")
}

func TestBoots(t *testing.T) {
	require := require.New(t)

	got := Boots()
	require.Equal([]string{"current", "previous"}, got)

	got[0] = "tampered"
	require.Equal(BootCurrent, Boots()[0], "when the caller mutates the result it should not reach the package")
}

func TestValidPriority(t *testing.T) {
	testCases := []struct {
		name     string
		priority string
		valid    bool
	}{
		{name: "When the name is the least severe it should be accepted", priority: "debug", valid: true},
		{name: "When the name is the most severe it should be accepted", priority: "emergency", valid: true},
		{name: "When the name is a systemd abbreviation it should be rejected", priority: "err", valid: false},
		{name: "When the name is a numeric level it should be rejected", priority: "3", valid: false},
		{name: "When the name is empty it should be rejected", priority: "", valid: false},
		{name: "When the name differs only in case it should be rejected", priority: "Error", valid: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.valid, ValidPriority(tc.priority))
		})
	}
}

func TestValidBoot(t *testing.T) {
	testCases := []struct {
		name  string
		boot  string
		valid bool
	}{
		{name: "When the selector is current it should be accepted", boot: "current", valid: true},
		{name: "When the selector is previous it should be accepted", boot: "previous", valid: true},
		{name: "When the selector is a journalctl offset it should be rejected", boot: "-1", valid: false},
		{name: "When the selector is empty it should be rejected", boot: "", valid: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.valid, ValidBoot(tc.boot))
		})
	}
}

func TestValidateUnit(t *testing.T) {
	testCases := []struct {
		name        string
		unit        string
		errContains string
	}{
		{name: "When the unit is a plain service name it should be accepted", unit: "flightctl-agent.service"},
		{name: "When the unit uses the star wildcard it should be accepted", unit: "fctl-*.service"},
		{name: "When the unit uses the question wildcard it should be accepted", unit: "fctl-?.service"},
		{name: "When the unit is a templated instance it should be accepted", unit: "user@1000.service"},
		{name: "When the unit is a slice it should be accepted", unit: "system.slice"},
		{name: "When the unit is at the length limit it should be accepted", unit: strings.Repeat("a", MaxUnitLength)},
		{name: "When the unit is empty it should be refused", unit: "", errContains: "empty"},
		{
			name:        "When the unit is over the length limit it should be refused",
			unit:        strings.Repeat("a", MaxUnitLength+1),
			errContains: "257 bytes",
		},
		{name: "When the unit opens a character class it should be refused", unit: "fctl-[ab]*.service", errContains: "["},
		{name: "When the unit carries a shell separator it should be refused", unit: "a.service; touch /tmp/x", errContains: ";"},
		{name: "When the unit carries a path separator it should be refused", unit: "a/b.service", errContains: "/"},
		{name: "When the unit carries a newline it should be refused", unit: "a.service\n-u\nb.service", errContains: "unsupported character"},
		{name: "When the unit carries a backtick it should be refused", unit: "a`id`.service", errContains: "unsupported character"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := ValidateUnit(tc.unit)
			if tc.errContains == "" {
				require.NoError(err)
				return
			}
			require.Error(err)
			require.Contains(err.Error(), tc.errContains)
		})
	}
}

func TestValidateUnitBoundsTheQuotedPattern(t *testing.T) {
	require := require.New(t)

	err := ValidateUnit(strings.Repeat("a", 200) + ";")
	require.Error(err)
	require.Less(len(err.Error()), 200, "when the pattern is long the message should quote a bounded prefix")
}
