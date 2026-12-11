package protocol

import (
	"errors"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// scope is the expected outcome of decoding a message: either it is accepted,
// or it fails one request, or it fails the link.
type scope int

const (
	accepted scope = iota
	requestScoped
	linkScoped
)

func requireScope(t *testing.T, want scope, closeCode int, env *Envelope, err error) {
	t.Helper()
	require := require.New(t)

	switch want {
	case accepted:
		require.NoError(err)
		require.NotNil(env)
	case requestScoped:
		require.Error(err)
		var rv *RequestViolation
		require.True(errors.As(err, &rv), "expected a request violation, got %v", err)
		var lv *LinkViolation
		require.False(errors.As(err, &lv))
	case linkScoped:
		require.Error(err)
		var lv *LinkViolation
		require.True(errors.As(err, &lv), "expected a link violation, got %v", err)
		if closeCode != 0 {
			require.Equal(closeCode, lv.CloseCode)
		}
	}
}

func TestDecodeRoutingMembers(t *testing.T) {
	okRequest := &wirepb.Request{Kind: &wirepb.Request_Log{Log: &wirepb.LogRequest{
		Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}},
	}}}

	testCases := []struct {
		name      string
		envelope  *wirepb.Envelope
		raw       []byte
		want      scope
		closeCode int
	}{
		{
			name: "When the version and request id are present it should be accepted",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "abc",
				Body: &wirepb.Envelope_Request{Request: okRequest}},
			want: accepted,
		},
		{
			name: "When the version is absent it should fail the link",
			envelope: &wirepb.Envelope{RequestId: "abc",
				Body: &wirepb.Envelope_Request{Request: okRequest}},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name: "When the version is not 1 it should fail the link rather than be answered per request",
			envelope: &wirepb.Envelope{Version: 2, RequestId: "abc",
				Body: &wirepb.Envelope_Request{Request: okRequest}},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name: "When the request id is empty it should fail the link",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "",
				Body: &wirepb.Envelope_Request{Request: okRequest}},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name: "When the request id exceeds its bound it should fail the link before any reply is composed",
			envelope: &wirepb.Envelope{Version: Version, RequestId: strings.Repeat("i", MaxIDLen+1),
				Body: &wirepb.Envelope_Request{Request: okRequest}},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the envelope carries no body it should fail the link because the kind is unknown",
			envelope:  &wirepb.Envelope{Version: Version, RequestId: "abc"},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the bytes are not a protobuf message at all it should fail the link",
			raw:       []byte{0xff, 0xff, 0xff, 0xff},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the message is empty it should fail the link",
			raw:       []byte{},
			want:      linkScoped,
			closeCode: websocket.CloseProtocolError,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.raw
			if tc.envelope != nil {
				var err error
				msg, err = proto.Marshal(tc.envelope)
				require.NoError(t, err)
			}
			env, err := Decode(msg)
			requireScope(t, tc.want, tc.closeCode, env, err)
		})
	}
}

func TestDecodeRejectsAMessageOverTheReadBound(t *testing.T) {
	require := require.New(t)

	oversized := make([]byte, MaxMessageBytes+1)
	env, err := Decode(oversized)
	require.Nil(env)

	var lv *LinkViolation
	require.True(errors.As(err, &lv))
	require.Equal(websocket.CloseMessageTooBig, lv.CloseCode)
}

func TestDecodeResolvesTheRequestArm(t *testing.T) {
	require := require.New(t)

	msg, err := EncodeRequest("req-1", &wirepb.Request{Kind: &wirepb.Request_Log{
		Log: &wirepb.LogRequest{Source: &wirepb.LogRequest_File{
			File: &wirepb.FileParams{Path: "/var/log/messages"}}},
	}})
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Equal(KindRequest, env.Kind)
	require.Equal(ArmLog, env.Arm)
	require.False(env.FutureArm)
	require.Equal("/var/log/messages", env.Request.GetLog().GetFile().GetPath())
	require.False(env.IsTerminal())
}

func TestDecodeRejectsARequestThatSelectsNoOperation(t *testing.T) {
	// proto3 gives an absent oneof no default, and this profile assigns none:
	// a request naming no operation is malformed, never a silent no-op.
	require := require.New(t)

	msg, err := proto.Marshal(&wirepb.Envelope{
		Version: Version, RequestId: "req-1",
		Body: &wirepb.Envelope_Request{Request: &wirepb.Request{}},
	})
	require.NoError(err)

	env, err := Decode(msg)
	require.Equal(KindRequest, env.Kind)

	var rv *RequestViolation
	require.True(errors.As(err, &rv))
	require.Equal("req-1", rv.ID)
	require.Equal(KindRequest, rv.Kind)
	require.Equal(CodeRetrievalFailed, rv.Code)
}

func TestDecodeReportsAFutureRequestArmAsUnimplementedRatherThanMalformed(t *testing.T) {
	// A newer peer naming an operation this build does not have must learn
	// that the operation is missing, not that its message was broken.
	require := require.New(t)

	msg := envelopeBytes("req-1", msgField(3, msgField(9, strField(1, "payload"))))

	env, err := Decode(msg)
	require.NoError(err)
	require.Equal(KindRequest, env.Kind)
	require.True(env.FutureArm)
	require.Equal(ArmUnknown, env.Arm)
}

func TestDecodeReportsAFutureResponseArm(t *testing.T) {
	require := require.New(t)

	msg := envelopeBytes("req-1", msgField(4, msgField(7, nil)))

	env, err := Decode(msg)
	require.NoError(err)
	require.Equal(KindResponse, env.Kind)
	require.True(env.FutureArm)
	require.False(env.IsTerminal())
}

func TestDecodeResponseOutcomes(t *testing.T) {
	testCases := []struct {
		name       string
		response   *wirepb.Response
		want       scope
		isTerminal bool
	}{
		{
			name: "When the response carries a defined result code it should be terminal",
			response: &wirepb.Response{Kind: &wirepb.Response_Result{
				Result: &wirepb.Result{Code: CodeOK, Message: "done"}}},
			want:       accepted,
			isTerminal: true,
		},
		{
			name: "When the response carries the unspecified code it should fail that request",
			response: &wirepb.Response{Kind: &wirepb.Response_Result{
				Result: &wirepb.Result{Code: wirepb.ResultCode_RESULT_CODE_UNSPECIFIED}}},
			want: requestScoped,
		},
		{
			name: "When the response carries a code outside the enum it should fail that request",
			response: &wirepb.Response{Kind: &wirepb.Response_Result{
				Result: &wirepb.Result{Code: wirepb.ResultCode(99)}}},
			want: requestScoped,
		},
		{
			name: "When the result message exceeds its bound it should fail that request",
			response: &wirepb.Response{Kind: &wirepb.Response_Result{
				Result: &wirepb.Result{Code: CodeOK, Message: strings.Repeat("m", MaxStatusMessageLen+1)}}},
			want: requestScoped,
		},
		{
			name: "When the response carries a log chunk it should be accepted and not terminal",
			response: &wirepb.Response{Kind: &wirepb.Response_Log{
				Log: &wirepb.LogResponse{Content: proto.String("a line\n")}}},
			want: accepted,
		},
		{
			name: "When the log chunk reports backlog completion it should still not be terminal",
			response: &wirepb.Response{Kind: &wirepb.Response_Log{
				Log: &wirepb.LogResponse{Content: proto.String(""), BacklogComplete: true}}},
			want: accepted,
		},
		{
			name:     "When the response selects no arm it should fail that request",
			response: &wirepb.Response{},
			want:     requestScoped,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := proto.Marshal(&wirepb.Envelope{
				Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Response{Response: tc.response},
			})
			require.NoError(t, err)

			env, err := Decode(msg)
			requireScope(t, tc.want, 0, env, err)
			if tc.want == accepted {
				require.Equal(t, tc.isTerminal, env.IsTerminal())
			}
		})
	}
}

func TestDecodePreservesAPresentButEmptyLogContent(t *testing.T) {
	// An empty chunk is valid text, and it is not the same thing as a chunk
	// that carried no content member at all.
	require := require.New(t)

	msg, err := EncodeResponse("req-1", &wirepb.Response{Kind: &wirepb.Response_Log{
		Log: &wirepb.LogResponse{Content: proto.String("")}}})
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.NotNil(env.LogChunk())
	require.NotNil(env.LogChunk().Content, "a present-but-empty content must not read as absent")
	require.Equal("", env.LogChunk().GetContent())
}

func TestDecodePreservesAnExplicitZeroLineOffset(t *testing.T) {
	// Zero is a meaningful offset, so the schema makes it optional rather
	// than letting the proto3 default erase the caller's choice.
	require := require.New(t)

	msg, err := EncodeRequest("req-1", &wirepb.Request{Kind: &wirepb.Request_Log{
		Log: &wirepb.LogRequest{
			Source:     &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}},
			LineOffset: proto.Int64(0),
		}}})
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.NotNil(env.Request.GetLog().LineOffset)
	require.Equal(int64(0), env.Request.GetLog().GetLineOffset())

	absent, err := EncodeRequest("req-2", &wirepb.Request{Kind: &wirepb.Request_Log{
		Log: &wirepb.LogRequest{Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}}},
	}})
	require.NoError(err)

	env, err = Decode(absent)
	require.NoError(err)
	require.Nil(env.Request.GetLog().LineOffset, "an absent offset must stay distinguishable from zero")
}

func TestDecodeKeepsAnAbsentJournalSinceArmOptional(t *testing.T) {
	require := require.New(t)

	msg, err := EncodeRequest("req-1", &wirepb.Request{Kind: &wirepb.Request_Log{
		Log: &wirepb.LogRequest{Source: &wirepb.LogRequest_Journal{
			Journal: &wirepb.JournalParams{Priority: "info"}}},
	}})
	require.NoError(err)

	env, err := Decode(msg)
	require.NoError(err)
	require.Nil(env.Request.GetLog().GetJournal().GetSince())
}

func TestDecodeBoundsTraceAndCancelMembers(t *testing.T) {
	long := strings.Repeat("t", MaxTraceMemberLen+1)

	testCases := []struct {
		name     string
		envelope *wirepb.Envelope
		want     scope
	}{
		{
			name: "When traceparent exceeds its bound it should fail that request",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Request{Request: &wirepb.Request{
					Trace: &wirepb.TraceContext{Traceparent: proto.String(long)},
					Kind:  &wirepb.Request_Log{Log: &wirepb.LogRequest{}},
				}}},
			want: requestScoped,
		},
		{
			name: "When tracestate exceeds its bound it should fail that request",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Request{Request: &wirepb.Request{
					Trace: &wirepb.TraceContext{Tracestate: proto.String(long)},
					Kind:  &wirepb.Request_Log{Log: &wirepb.LogRequest{}},
				}}},
			want: requestScoped,
		},
		{
			name: "When a trace context is within bounds it should be accepted",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Request{Request: &wirepb.Request{
					Trace: &wirepb.TraceContext{Traceparent: proto.String("00-a-b-01")},
					Kind:  &wirepb.Request_Log{Log: &wirepb.LogRequest{}},
				}}},
			want: accepted,
		},
		{
			name: "When a cancel reason exceeds its bound it should fail that request",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Cancel{Cancel: &wirepb.Cancel{
					Reason: strings.Repeat("r", MaxReasonLen+1)}}},
			want: requestScoped,
		},
		{
			name: "When a cancel is within bounds it should be accepted",
			envelope: &wirepb.Envelope{Version: Version, RequestId: "req-1",
				Body: &wirepb.Envelope_Cancel{Cancel: &wirepb.Cancel{
					Reason: "Cancelled", Message: "caller went away"}}},
			want: accepted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := proto.Marshal(tc.envelope)
			require.NoError(t, err)

			env, err := Decode(msg)
			requireScope(t, tc.want, 0, env, err)
		})
	}
}

func TestDecodeScopesStructuralFaultsByAttributability(t *testing.T) {
	testCases := []struct {
		name string
		msg  []byte
		want scope
	}{
		{
			name: "When the envelope sets two body arms it should fail the link",
			msg:  envelopeBytes("req-1", msgField(3, logArm), msgField(5, cancelBody)),
			want: linkScoped,
		},
		{
			name: "When the envelope carries an unknown member it should fail the link",
			msg:  envelopeBytes("req-1", msgField(3, logArm), strField(9, "extra")),
			want: linkScoped,
		},
		{
			name: "When a log request sets two sources it should fail only that request",
			msg: envelopeBytes("req-1", msgField(3, msgField(2,
				join(msgField(1, nil), msgField(2, strField(1, "/var/log/x")))))),
			want: requestScoped,
		},
		{
			name: "When a response sets two arms it should fail only that request",
			msg:  envelopeBytes("req-1", msgField(4, join(resultArm, logRespArm))),
			want: requestScoped,
		},
		{
			name: "When a cancel carries an unknown member it should fail only that request",
			msg:  envelopeBytes("req-1", msgField(5, join(cancelBody, strField(9, "extra")))),
			want: requestScoped,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			env, err := Decode(tc.msg)
			requireScope(t, tc.want, 0, env, err)
		})
	}
}

func TestDecodeRejectsAStringMemberThatIsNotUTF8(t *testing.T) {
	// The decoder enforces this for every proto3 string field, so a request
	// id that is not text never reaches attribution.
	require := require.New(t)

	msg := envelopeBytes(string([]byte{0x61, 0xff, 0x62}), msgField(3, logArm))

	env, err := Decode(msg)
	require.Nil(env)

	var lv *LinkViolation
	require.True(errors.As(err, &lv))
	require.Equal(websocket.CloseProtocolError, lv.CloseCode)
}

func TestCloseTextStaysWithinAControlFrame(t *testing.T) {
	require := require.New(t)

	require.LessOrEqual(len(CloseText(strings.Repeat("x", 500))), 123)
	require.Equal("protocol error", CloseText("  protocol error  "))
}
