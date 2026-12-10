package protocol

import (
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/stretchr/testify/require"
)

// TestFileSourceCodesAreInTheClosedSet pins the outcomes a file retrieval can
// produce. The set is closed and compiled in, so a code a responder sends
// that is missing from it is rejected by the decoder and reaches the
// requester as the generic failure -- which would make every distinct file
// outcome indistinguishable.
func TestFileSourceCodesAreInTheClosedSet(t *testing.T) {
	for _, code := range []Code{
		CodeSourceNotFound,
		CodeSourceNotPermitted,
		CodeSourceNotRegularFile,
		CodeSourceNotTextEncoded,
		CodeSourceNotReadable,
	} {
		require.True(t, IsValidCode(code), "code %s must be valid", CodeName(code))
	}
}

// TestCodesAreDistinct guards the property a caller relies on: each code names
// one condition, and no two conditions share a value or a name.
func TestCodesAreDistinct(t *testing.T) {
	seenCode := make(map[Code]bool)
	seenName := make(map[string]bool)
	for _, code := range DefinedCodes() {
		require.False(t, seenCode[code], "code %d is used twice", int32(code))
		name := CodeName(code)
		require.False(t, seenName[name], "name %q is used twice", name)
		seenCode[code], seenName[name] = true, true
	}
	require.Len(t, DefinedCodes(), len(seenCode))
}

// TestDefinedCodesMatchesTheValidSet keeps the enumerated set and the
// predicate from drifting apart: a caller that maps the set onto another
// representation relies on them agreeing.
func TestDefinedCodesMatchesTheValidSet(t *testing.T) {
	for _, code := range DefinedCodes() {
		require.True(t, IsValidCode(code), "%s is enumerated but not valid", CodeName(code))
	}
	for value := range wirepb.ResultCode_name {
		code := Code(value)
		if !IsValidCode(code) {
			continue
		}
		require.Contains(t, DefinedCodes(), code, "%s is valid but not enumerated", CodeName(code))
	}
}

func TestUnknownCodeIsStillRejected(t *testing.T) {
	require.False(t, IsValidCode(wirepb.ResultCode(99)))
	require.False(t, IsValidCode(wirepb.ResultCode_RESULT_CODE_UNSPECIFIED))
}

// TestDefinedCodesIsNotAliasedToItsCallers keeps a caller from mutating the
// closed set through the slice it is handed.
func TestDefinedCodesIsNotAliasedToItsCallers(t *testing.T) {
	codes := DefinedCodes()
	require.NotEmpty(t, codes)
	codes[0] = wirepb.ResultCode(99)

	require.Equal(t, CodeOK, DefinedCodes()[0])
}
