package protocol

import (
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func logRequest() *wirepb.Request {
	return &wirepb.Request{Kind: &wirepb.Request_Log{Log: &wirepb.LogRequest{
		Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}},
	}}}
}

func TestEncodeRejectsIdentifiersThatCannotRoute(t *testing.T) {
	// The rejection has to happen in encoding, which is before the request is
	// registered or enqueued: an identifier the peer cannot echo back
	// unchanged is a routing key the requester could never match a reply
	// against.
	badID := string([]byte{0x61, 0xff, 0x62})

	testCases := []struct {
		name string
		id   string
		want string
	}{
		{
			name: "When the id is empty it should refuse to compose",
			id:   "",
			want: "non-empty",
		},
		{
			name: "When the id exceeds its bound it should refuse to compose",
			id:   strings.Repeat("i", MaxIDLen+1),
			want: "at most",
		},
		{
			name: "When the id is not valid UTF-8 it should refuse to compose",
			id:   badID,
			want: "not valid UTF-8",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			_, err := EncodeRequest(tc.id, logRequest())
			require.Error(err)
			require.Contains(err.Error(), tc.want)

			_, err = EncodeResult(tc.id, CodeOK, "")
			require.Error(err)

			_, err = EncodeCancel(tc.id, "Cancelled", "")
			require.Error(err)
		})
	}
}

func TestEncodeRequestKeepsAValidIdentifierByteForByte(t *testing.T) {
	require := require.New(t)

	msg, err := EncodeRequest("req-ü-1", logRequest())
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Equal("req-ü-1", env.RequestID)
	require.Equal(ArmLog, env.Arm)
}

func TestEncodeRequestRefusesARequestThatNamesNoOperation(t *testing.T) {
	require := require.New(t)

	_, err := EncodeRequest("req-1", &wirepb.Request{})
	require.Error(err)
	require.Contains(err.Error(), "selects no operation")

	_, err = EncodeRequest("req-1", nil)
	require.Error(err)
}

func TestEncodeResponseRefusesToFuseAnOutcomeOntoContent(t *testing.T) {
	// Result and content are distinct arms, so a failing outcome can never
	// arrive attached to payload bytes. Routing every outcome through
	// EncodeResult is what keeps the one-result-each rule in one place.
	require := require.New(t)

	_, err := EncodeResponse("req-1", &wirepb.Response{Kind: &wirepb.Response_Result{
		Result: &wirepb.Result{Code: CodeOK}}})
	require.Error(err)
	require.Contains(err.Error(), "terminal result")

	_, err = EncodeResponse("req-1", &wirepb.Response{})
	require.Error(err)

	_, err = EncodeResponse("req-1", nil)
	require.Error(err)
}

func TestEncodeResultRefusesAnUndefinedCode(t *testing.T) {
	require := require.New(t)

	_, err := EncodeResult("req-1", wirepb.ResultCode_RESULT_CODE_UNSPECIFIED, "")
	require.Error(err)
	require.Contains(err.Error(), "unrecognised result code")

	_, err = EncodeResult("req-1", wirepb.ResultCode(99), "")
	require.Error(err)
}

func TestEncodeResultTruncatesItsDiagnosticToTheBound(t *testing.T) {
	// A responder never echoes unbounded input back to its peer, and an
	// oversized diagnostic must not push the message past the composing bound.
	require := require.New(t)

	msg, err := EncodeResult("req-1", CodeRetrievalFailed, strings.Repeat("m", MaxStatusMessageLen*2))
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Len(env.Result().GetMessage(), MaxStatusMessageLen)
}

func TestEncodeCancelTruncatesItsMembersToTheirBounds(t *testing.T) {
	require := require.New(t)

	msg, err := EncodeCancel("req-1",
		strings.Repeat("r", MaxReasonLen*2), strings.Repeat("m", MaxStatusMessageLen*2))
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Len(env.Cancel.GetReason(), MaxReasonLen)
	require.Len(env.Cancel.GetMessage(), MaxStatusMessageLen)
}

func TestEncodeRefusesAMessageOverTheComposingBound(t *testing.T) {
	// Caught before the write rather than by the peer's link-fatal read limit.
	require := require.New(t)

	_, err := EncodeResponse("req-1", &wirepb.Response{Kind: &wirepb.Response_Log{
		Log: &wirepb.LogResponse{Content: proto.String(strings.Repeat("x", MaxComposedMessageBytes+1))}}})
	require.Error(err)
	require.Contains(err.Error(), "composing bound")
}

func TestComposingBoundStaysBelowTheReadLimit(t *testing.T) {
	// Each endpoint's read limit must exceed the largest message its peer may
	// compose; an implementation that cannot state this has not implemented
	// the profile.
	require.Less(t, int64(MaxComposedMessageBytes), MaxMessageBytes)
}

func TestEncodedMessagesRoundTripThroughDecode(t *testing.T) {
	testCases := []struct {
		name     string
		encode   func() ([]byte, error)
		wantKind Kind
		check    func(*testing.T, *Envelope)
	}{
		{
			name:     "request",
			encode:   func() ([]byte, error) { return EncodeRequest("req-1", logRequest()) },
			wantKind: KindRequest,
			check: func(t *testing.T, env *Envelope) {
				require.Equal(t, ArmLog, env.Arm)
				require.NotNil(t, env.Request.GetLog().GetJournal())
			},
		},
		{
			name: "log response",
			encode: func() ([]byte, error) {
				return EncodeResponse("req-1", &wirepb.Response{Kind: &wirepb.Response_Log{
					Log: &wirepb.LogResponse{Content: proto.String("line\n"), Rotated: true}}})
			},
			wantKind: KindResponse,
			check: func(t *testing.T, env *Envelope) {
				require.False(t, env.IsTerminal())
				require.Equal(t, "line\n", env.LogChunk().GetContent())
				require.True(t, env.LogChunk().GetRotated())
			},
		},
		{
			name:     "result",
			encode:   func() ([]byte, error) { return EncodeResult("req-1", CodeSourceNotFound, "no such unit") },
			wantKind: KindResponse,
			check: func(t *testing.T, env *Envelope) {
				require.True(t, env.IsTerminal())
				require.Equal(t, CodeSourceNotFound, env.Result().GetCode())
				require.Equal(t, "no such unit", env.Result().GetMessage())
			},
		},
		{
			name:     "cancel",
			encode:   func() ([]byte, error) { return EncodeCancel("req-1", "Cancelled", "caller went away") },
			wantKind: KindCancel,
			check: func(t *testing.T, env *Envelope) {
				require.Equal(t, "Cancelled", env.Cancel.GetReason())
			},
		},
	}

	for _, tc := range testCases {
		t.Run("When a "+tc.name+" is composed it should decode back to the same contract", func(t *testing.T) {
			require := require.New(t)

			msg, err := tc.encode()
			require.NoError(err)

			env, err := Decode(msg)
			require.NoError(err)
			require.Equal("req-1", env.RequestID)
			require.Equal(tc.wantKind, env.Kind)
			tc.check(t, env)
		})
	}
}

func TestIsValidCodeExcludesTheUnspecifiedZeroValue(t *testing.T) {
	// proto3 cannot distinguish an absent scalar from one set to zero, so
	// accepting the unspecified code would turn a result whose code never
	// arrived into a definite outcome.
	require := require.New(t)

	require.False(IsValidCode(wirepb.ResultCode_RESULT_CODE_UNSPECIFIED))
	require.False(IsValidCode(wirepb.ResultCode(99)))

	for _, code := range []Code{
		CodeOK, CodeCancelled, CodeMethodNotSupported, CodeRetrievalFailed,
		CodeSourceNotFound, CodeBootUnavailable, CodeDeviceTimeout,
		CodeResponseTooLarge, CodeSourceNotPermitted, CodeSourceNotRegularFile,
		CodeSourceNotTextEncoded, CodeSourceNotReadable,
	} {
		require.True(IsValidCode(code), "%s must be a defined outcome", code)
	}
}

func TestCodeNameKeepsAnUnrecognisedCodeReadable(t *testing.T) {
	require := require.New(t)

	require.Equal("RESULT_CODE_OK", CodeName(CodeOK))
	require.Equal("UNRECOGNISED(99)", CodeName(wirepb.ResultCode(99)))
	require.Equal("UNRECOGNISED(0)", CodeName(wirepb.ResultCode_RESULT_CODE_UNSPECIFIED))
}

func TestRoleOppositeNamesTheOtherEndpoint(t *testing.T) {
	require := require.New(t)

	require.Equal(RoleAgent, RoleService.Opposite())
	require.Equal(RoleService, RoleAgent.Opposite())
}
