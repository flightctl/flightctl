package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFileSourceReasonsAreInTheClosedSet pins the reasons a file retrieval can
// produce. The set is closed and compiled in, so a reason a responder sends
// that is missing from it is rejected by the decoder and reaches the
// originator as the generic failure -- which would make every distinct file
// outcome indistinguishable.
func TestFileSourceReasonsAreInTheClosedSet(t *testing.T) {
	for _, reason := range []string{
		ReasonSourceNotFound,
		ReasonSourceNotPermitted,
		ReasonSourceNotRegularFile,
		ReasonSourceNotTextEncoded,
		ReasonSourceNotReadable,
	} {
		require.True(t, IsValidReason(reason), "reason %q must be valid", reason)
	}
}

// TestReasonsAreDistinct guards the property a caller relies on: each reason
// names one condition, and no two conditions share a name.
func TestReasonsAreDistinct(t *testing.T) {
	reasons := []string{
		ReasonOK, ReasonCancelled, ReasonMethodNotSupported, ReasonRetrievalFailed,
		ReasonSourceNotFound, ReasonBootUnavailable, ReasonDeviceTimeout, ReasonResponseTooLarge,
		ReasonSourceNotPermitted, ReasonSourceNotRegularFile, ReasonSourceNotTextEncoded,
		ReasonSourceNotReadable,
	}
	seen := make(map[string]bool, len(reasons))
	for _, reason := range reasons {
		require.False(t, seen[reason], "reason %q is used twice", reason)
		require.LessOrEqual(t, len(reason), MaxReasonLen)
		seen[reason] = true
	}
}

func TestUnknownReasonIsStillRejected(t *testing.T) {
	require.False(t, IsValidReason("SourceNotSomething"))
	require.False(t, IsValidReason(""))
}
