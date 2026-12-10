package protocol

import (
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// These tests build wire bytes by hand. A conflicting oneof and an
// unrecognised field number are exactly the two shapes the generated
// marshaller refuses to produce, so a peer that sends them can only be
// reproduced at this level.

func msgField(num protowire.Number, sub []byte) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendBytes(b, sub)
}

func strField(num protowire.Number, s string) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendString(b, s)
}

func varintField(num protowire.Number, v uint64) []byte {
	b := protowire.AppendTag(nil, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func fixed64Field(num protowire.Number, v uint64) []byte {
	b := protowire.AppendTag(nil, num, protowire.Fixed64Type)
	return protowire.AppendFixed64(b, v)
}

func join(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// envelopeBytes wraps body arms around the version and request id every
// envelope carries.
func envelopeBytes(id string, body ...[]byte) []byte {
	return join(append([][]byte{varintField(1, uint64(Version)), strField(2, id)}, body...)...)
}

var (
	logArm     = msgField(2, msgField(1, nil))           // request.log.journal
	fileArm    = msgField(2, msgField(2, nil))           // request.log.file
	resultArm  = msgField(1, varintField(1, 1))          // response.result{code:OK}
	logRespArm = msgField(2, strField(1, "a line\n"))    // response.log{content}
	cancelBody = join(strField(1, "x"), strField(2, "")) // cancel{reason,message}
)

func TestInspectEnvelopeRejectsConflictingUnionArms(t *testing.T) {
	// protobuf keeps the last arm a oneof carried and discards the rest. A
	// receiver that let the decoder resolve this would act on a request its
	// peer never composed, so every conflict is refused before the decode.
	testCases := []struct {
		name       string
		msg        []byte
		wantInBody bool
	}{
		{
			name:       "When the envelope sets both a request and a cancel it should be unattributable",
			msg:        envelopeBytes("req-1", msgField(3, logArm), msgField(5, cancelBody)),
			wantInBody: true,
		},
		{
			name:       "When the envelope sets both a request and a response it should be unattributable",
			msg:        envelopeBytes("req-1", msgField(3, logArm), msgField(4, msgField(1, varintField(1, 1)))),
			wantInBody: true,
		},
		{
			name:       "When the envelope repeats the same body arm it should be unattributable",
			msg:        envelopeBytes("req-1", msgField(3, logArm), msgField(3, logArm)),
			wantInBody: true,
		},
		{
			name: "When a log request names both a journal and a file source it should be attributable",
			msg: envelopeBytes("req-1", msgField(3, msgField(2,
				join(msgField(1, nil), msgField(2, strField(1, "/var/log/x")))))),
			wantInBody: false,
		},
		{
			name: "When journal params set both since arms it should be attributable",
			msg: envelopeBytes("req-1", msgField(3, msgField(2, msgField(1,
				join(varintField(4, 60), strField(5, "2026-01-01T00:00:00.000000Z")))))),
			wantInBody: false,
		},
		{
			name:       "When a response sets both a result and a log chunk it should be attributable",
			msg:        envelopeBytes("req-1", msgField(4, join(resultArm, logRespArm))),
			wantInBody: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			report := inspectEnvelope(tc.msg)
			require.False(report.ok(), "the conflict must be reported, not resolved")
			require.NotEmpty(report.conflict)
			require.Equal(tc.wantInBody, report.conflictInBody)
			require.Equal(tc.wantInBody, report.unattributable())
		})
	}
}

func TestInspectEnvelopeAcceptsExactlyOneArmPerUnion(t *testing.T) {
	testCases := []struct {
		name string
		msg  []byte
	}{
		{
			name: "When a request names one journal source it should be accepted",
			msg:  envelopeBytes("req-1", msgField(3, logArm)),
		},
		{
			name: "When a request names one file source it should be accepted",
			msg:  envelopeBytes("req-1", msgField(3, fileArm)),
		},
		{
			name: "When a response carries one log chunk it should be accepted",
			msg:  envelopeBytes("req-1", msgField(4, logRespArm)),
		},
		{
			name: "When a response carries one result it should be accepted",
			msg:  envelopeBytes("req-1", msgField(4, resultArm)),
		},
		{
			name: "When a cancel carries its diagnostics it should be accepted",
			msg:  envelopeBytes("req-1", msgField(5, cancelBody)),
		},
		{
			name: "When journal params omit the since arm entirely it should be accepted",
			msg:  envelopeBytes("req-1", msgField(3, msgField(2, msgField(1, strField(2, "info"))))),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			report := inspectEnvelope(tc.msg)
			require.True(report.ok(), "malformed=%q conflict=%q", report.malformed, report.conflict)
			require.Equal(1, report.bodyArms)
			require.False(report.futureRequestArm)
			require.False(report.futureResponseArm)
		})
	}
}

func TestInspectEnvelopeClassifiesUnknownFieldNumbers(t *testing.T) {
	testCases := []struct {
		name             string
		msg              []byte
		wantFutureReq    bool
		wantFutureResp   bool
		wantMalformed    bool
		wantUnattributed bool
	}{
		{
			name:          "When a request carries one unrecognised arm it should be a future arm",
			msg:           envelopeBytes("req-1", msgField(3, msgField(9, strField(1, "something")))),
			wantFutureReq: true,
		},
		{
			name:           "When a response carries one unrecognised arm it should be a future arm",
			msg:            envelopeBytes("req-1", msgField(4, msgField(7, nil))),
			wantFutureResp: true,
		},
		{
			name:          "When a request carries an unrecognised arm beside a known one it should be malformed",
			msg:           envelopeBytes("req-1", msgField(3, join(logArm, msgField(9, nil)))),
			wantMalformed: true,
		},
		{
			name:          "When a request carries two unrecognised arms it should be malformed",
			msg:           envelopeBytes("req-1", msgField(3, join(msgField(9, nil), msgField(10, nil)))),
			wantMalformed: true,
		},
		{
			name:             "When the envelope itself carries an unrecognised member it should be unattributable",
			msg:              envelopeBytes("req-1", msgField(3, logArm), strField(9, "extra")),
			wantMalformed:    true,
			wantUnattributed: true,
		},
		{
			name:          "When a cancel carries an unrecognised member it should be malformed",
			msg:           envelopeBytes("req-1", msgField(5, join(cancelBody, strField(9, "extra")))),
			wantMalformed: true,
		},
		{
			name:          "When a log response carries an unrecognised member it should be malformed",
			msg:           envelopeBytes("req-1", msgField(4, msgField(2, join(strField(1, "x"), strField(9, "y"))))),
			wantMalformed: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			report := inspectEnvelope(tc.msg)
			require.Equal(tc.wantFutureReq, report.futureRequestArm)
			require.Equal(tc.wantFutureResp, report.futureResponseArm)
			require.Equal(tc.wantMalformed, report.malformed != "", "malformed=%q", report.malformed)
			require.Equal(tc.wantUnattributed, report.unattributable())
		})
	}
}

func TestInspectEnvelopeRejectsEncodingsTheSchemaNeverEmits(t *testing.T) {
	testCases := []struct {
		name string
		msg  []byte
	}{
		{
			name: "When a body arm is not length-delimited it should be malformed",
			msg:  join(varintField(1, uint64(Version)), strField(2, "req-1"), varintField(3, 7)),
		},
		{
			name: "When the message is truncated mid-field it should be malformed",
			msg:  envelopeBytes("req-1", msgField(3, logArm))[:6],
		},
		{
			name: "When a field uses the group encoding it should be malformed",
			msg: join(varintField(1, uint64(Version)), strField(2, "req-1"),
				protowire.AppendTag(nil, 6, protowire.StartGroupType)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			report := inspectEnvelope(tc.msg)
			require.NotEmpty(report.malformed)
		})
	}
}

func TestInspectEnvelopeReportsAnAbsentBody(t *testing.T) {
	require := require.New(t)

	report := inspectEnvelope(envelopeBytes("req-1"))
	require.True(report.ok())
	require.Equal(0, report.bodyArms)
}

func TestInspectEnvelopeAcceptsEveryMessageTheEncodersProduce(t *testing.T) {
	// The guard runs on every received message, so a shape this endpoint
	// composes must never trip it.
	req, err := EncodeRequest("req-1", &wirepb.Request{
		Trace: &wirepb.TraceContext{Traceparent: proto.String("00-a-b-01")},
		Kind: &wirepb.Request_Log{Log: &wirepb.LogRequest{
			Source:     &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{Units: []string{"a.service"}}},
			Follow:     true,
			TailLines:  proto.Int64(10),
			LineOffset: proto.Int64(0),
			MaxLines:   proto.Int64(100),
		}},
	})
	require.NoError(t, err)

	chunk, err := EncodeResponse("req-1", &wirepb.Response{
		Kind: &wirepb.Response_Log{Log: &wirepb.LogResponse{Content: proto.String("")}},
	})
	require.NoError(t, err)

	result, err := EncodeResult("req-1", CodeOK, "done")
	require.NoError(t, err)

	cancel, err := EncodeCancel("req-1", "Cancelled", "caller went away")
	require.NoError(t, err)

	for name, msg := range map[string][]byte{
		"request": req, "chunk": chunk, "result": result, "cancel": cancel,
	} {
		t.Run("When the endpoint composed a "+name+" it should pass the guard", func(t *testing.T) {
			require := require.New(t)

			report := inspectEnvelope(msg)
			require.True(report.ok(), "malformed=%q conflict=%q", report.malformed, report.conflict)
			require.Equal(1, report.bodyArms)
		})
	}
}

func TestInspectEnvelopeToleratesUnusedScalarWireTypes(t *testing.T) {
	// A fixed64 the schema never uses still has to be consumed correctly, or
	// the scan would lose alignment and misreport everything after it.
	require := require.New(t)

	report := inspectEnvelope(join(varintField(1, uint64(Version)), strField(2, "req-1"),
		fixed64Field(9, 1), msgField(3, logArm)))
	require.NotEmpty(report.malformed, "the unknown member is still rejected")
	require.True(report.unattributable())
}
