package client

import (
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/stretchr/testify/assert"
)

// The filter vocabulary is shared with the REST service, which rejects an
// unknown priority or boot selector before the request is dispatched. If this
// package came to accept a value the wire schema does not, or stopped
// accepting one it does, nothing would fail loudly: a caller would be refused
// a filter the agent supports, or accepted into a request the agent then
// answered with an opaque device-side failure. These tests are what makes
// either drift a build failure instead.

func TestJournalPriorityMatchesWireVocabulary(t *testing.T) {
	t.Run("When every wire priority is resolved it should have a syslog level here", func(t *testing.T) {
		for _, name := range devicelogs.Priorities() {
			_, ok := JournalPriority(name).Level()
			assert.True(t, ok, "priority %q is in the wire schema but not resolved here", name)
		}
	})

	t.Run("When a priority resolves here it should be one the wire schema names", func(t *testing.T) {
		for priority := range journalPriorityLevels {
			assert.True(t, devicelogs.ValidPriority(string(priority)),
				"priority %q resolves here but is not in the wire schema", priority)
		}
	})

	t.Run("When the levels are read they should be the syslog severities in order", func(t *testing.T) {
		// Each priority selects its own level and every more severe one, so
		// the ordering is part of the contract and not an implementation
		// detail of the map.
		for want, name := range devicelogs.Priorities() {
			level, ok := JournalPriority(name).Level()
			assert.True(t, ok)
			assert.Equal(t, want, level, "priority %q", name)
		}
	})
}

func TestJournalBootMatchesWireVocabulary(t *testing.T) {
	t.Run("When every wire boot selector is resolved it should have a journalctl offset", func(t *testing.T) {
		for _, name := range devicelogs.Boots() {
			_, ok := JournalBoot(name).Offset()
			assert.True(t, ok, "boot selector %q is in the wire schema but not resolved here", name)
		}
	})

	t.Run("When a selector this API does not name is resolved it should be refused", func(t *testing.T) {
		for _, name := range []string{"", "0", "-1", "all"} {
			_, ok := JournalBoot(name).Offset()
			assert.False(t, ok, "boot selector %q should not resolve", name)
			assert.False(t, devicelogs.ValidBoot(name))
		}
	})
}
