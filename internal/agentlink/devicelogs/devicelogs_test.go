package devicelogs_test

import (
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func journalArm(j *wirepb.JournalParams) *wirepb.LogRequest {
	return &wirepb.LogRequest{Source: &wirepb.LogRequest_Journal{Journal: j}}
}

func fileArm(path string) *wirepb.LogRequest {
	return &wirepb.LogRequest{Source: &wirepb.LogRequest_File{File: &wirepb.FileParams{Path: path}}}
}

func TestDecodeRequestAcceptsWellFormedRequests(t *testing.T) {
	sinceTime := time.Date(2026, 11, 17, 9, 14, 2, 481913000, time.UTC)
	untilTime := time.Date(2026, 11, 17, 9, 20, 0, 0, time.UTC)
	offset := int64(5)
	zeroOffset := int64(0)

	testCases := []struct {
		name string
		req  *wirepb.LogRequest
		want devicelogs.Params
	}{
		{
			name: "When only the source arm is present it should default everything else",
			req:  journalArm(&wirepb.JournalParams{}),
			want: devicelogs.Params{Source: "journal", Journal: &devicelogs.JournalParams{}},
		},
		{
			name: "When every journal filter is present it should decode all of them",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{
					Units:     []string{"flightctl-agent.service", "crio.*"},
					Priority:  "info",
					Boot:      "previous",
					Since:     &wirepb.JournalParams_SinceTime{SinceTime: devicelogs.FormatTimestamp(sinceTime)},
					UntilTime: proto.String(devicelogs.FormatTimestamp(untilTime)),
				})
				r.TailLines = proto.Int64(100)
				r.LineOffset = proto.Int64(5)
				return r
			}(),
			want: devicelogs.Params{
				Source:     "journal",
				TailLines:  100,
				LineOffset: &offset,
				Journal: &devicelogs.JournalParams{
					Units:     []string{"flightctl-agent.service", "crio.*"},
					Priority:  "info",
					Boot:      "previous",
					SinceTime: &sinceTime,
					UntilTime: &untilTime,
				},
			},
		},
		{
			name: "When the since arm is a duration it should decode as seconds",
			req: journalArm(&wirepb.JournalParams{
				Since: &wirepb.JournalParams_SinceSeconds{SinceSeconds: 60}}),
			want: devicelogs.Params{Source: "journal",
				Journal: &devicelogs.JournalParams{SinceSeconds: 60}},
		},
		{
			name: "When a follow is requested it should decode without an offset",
			req:  func() *wirepb.LogRequest { r := journalArm(&wirepb.JournalParams{}); r.Follow = true; return r }(),
			want: devicelogs.Params{Source: "journal", Follow: true, Journal: &devicelogs.JournalParams{}},
		},
		{
			name: "When the offset is an explicit zero it should stay present rather than absent",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.LineOffset = proto.Int64(0)
				return r
			}(),
			want: devicelogs.Params{Source: "journal", LineOffset: &zeroOffset,
				Journal: &devicelogs.JournalParams{}},
		},
		{
			name: "When the service sets a line cap it should decode",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.MaxLines = proto.Int64(1000)
				return r
			}(),
			want: devicelogs.Params{Source: "journal", Journal: &devicelogs.JournalParams{}, MaxLines: 1000},
		},
		{
			name: "When the source arm names a file it should decode its path",
			req: func() *wirepb.LogRequest {
				r := fileArm("/var/log/flightctl-agent.log")
				r.TailLines = proto.Int64(2)
				return r
			}(),
			want: devicelogs.Params{
				Source:    "file",
				TailLines: 2,
				File:      &devicelogs.FileParams{Path: "/var/log/flightctl-agent.log"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			got, err := devicelogs.DecodeRequest(tc.req)
			require.NoError(err)
			require.Equal(tc.want, *got)
		})
	}
}

func TestDecodeRequestRejectsIllFormedRequests(t *testing.T) {
	testCases := []struct {
		name string
		req  *wirepb.LogRequest
		want string
	}{
		{
			name: "When no source arm is set it should be rejected",
			req:  &wirepb.LogRequest{},
			want: "names no log source",
		},
		{
			name: "When the request is absent it should be rejected",
			req:  nil,
			want: "log request is absent",
		},
		{
			name: "When the journal arm carries no parameters it should be rejected",
			req:  journalArm(nil),
			want: "journal parameters are absent",
		},
		{
			name: "When the line cap is zero it should be rejected rather than read as no cap",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.MaxLines = proto.Int64(0)
				return r
			}(),
			want: `"max_lines" must be at least 1`,
		},
		{
			name: "When the line cap is negative it should be rejected",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.MaxLines = proto.Int64(-1)
				return r
			}(),
			want: `"max_lines" must be at least 1`,
		},
		{
			name: "When an offset accompanies a follow it should be rejected",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.Follow = true
				r.LineOffset = proto.Int64(0)
				return r
			}(),
			want: `"line_offset" may not be combined with "follow"`,
		},
		{
			name: "When tail_lines is zero it should be rejected rather than read as absent",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.TailLines = proto.Int64(0)
				return r
			}(),
			want: `"tail_lines" must be at least 1`,
		},
		{
			name: "When the offset is negative it should be rejected",
			req: func() *wirepb.LogRequest {
				r := journalArm(&wirepb.JournalParams{})
				r.LineOffset = proto.Int64(-1)
				return r
			}(),
			want: `"line_offset" may not be negative`,
		},
		{
			name: "When since_seconds is zero it should be rejected rather than read as absent",
			req: journalArm(&wirepb.JournalParams{
				Since: &wirepb.JournalParams_SinceSeconds{SinceSeconds: 0}}),
			want: `"since_seconds" must be at least 1`,
		},
		{
			name: "When more unit patterns are sent than the cap allows it should name the reason",
			req: journalArm(&wirepb.JournalParams{
				Units: make([]string, devicelogs.MaxUnits+1)}),
			want: "more than 128 patterns",
		},
		{
			name: "When since_time carries a numeric offset it should be rejected rather than converted",
			req: journalArm(&wirepb.JournalParams{
				Since: &wirepb.JournalParams_SinceTime{SinceTime: "2026-11-17T09:14:02.481913+01:00"}}),
			want: "not an RFC 3339 UTC instant",
		},
		{
			name: "When since_time carries sub-microsecond digits it should be rejected rather than rounded",
			req: journalArm(&wirepb.JournalParams{
				Since: &wirepb.JournalParams_SinceTime{SinceTime: "2026-11-17T09:14:02.481913123Z"}}),
			want: "not an RFC 3339 UTC instant",
		},
		{
			name: "When since_time omits the fractional part it should be rejected",
			req: journalArm(&wirepb.JournalParams{
				Since: &wirepb.JournalParams_SinceTime{SinceTime: "2026-11-17T09:14:02Z"}}),
			want: "not an RFC 3339 UTC instant",
		},
		{
			name: "When until_time is ill formed it should be rejected",
			req: journalArm(&wirepb.JournalParams{
				UntilTime: proto.String("yesterday")}),
			want: "not an RFC 3339 UTC instant",
		},
		{
			name: "When the file path is empty it should be rejected",
			req:  fileArm(""),
			want: `"path" is required`,
		},
		{
			name: "When the file arm carries no parameters it should be rejected",
			req:  &wirepb.LogRequest{Source: &wirepb.LogRequest_File{}},
			want: "file parameters are absent",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			_, err := devicelogs.DecodeRequest(tc.req)
			require.Error(err)
			require.Contains(err.Error(), tc.want)
		})
	}
}

func TestConflictingSourceArmsAreRefusedByTheEnvelope(t *testing.T) {
	// A request that set both source arms would have one of them erased by the
	// protobuf decoder, so the refusal has to happen before the decode. It is
	// the envelope's structural guard that does it, not this package.
	require := require.New(t)

	msg := protowire.AppendTag(nil, 1, protowire.VarintType)
	msg = protowire.AppendVarint(msg, uint64(protocol.Version))
	msg = protowire.AppendTag(msg, 2, protowire.BytesType)
	msg = protowire.AppendString(msg, "req-1")

	both := protowire.AppendTag(nil, 1, protowire.BytesType)
	both = protowire.AppendBytes(both, nil)
	both = protowire.AppendTag(both, 2, protowire.BytesType)
	both = protowire.AppendBytes(both, protowire.AppendString(
		protowire.AppendTag(nil, 1, protowire.BytesType), "/var/log/x"))

	logArm := protowire.AppendTag(nil, 2, protowire.BytesType)
	logArm = protowire.AppendBytes(logArm, both)

	msg = protowire.AppendTag(msg, 3, protowire.BytesType)
	msg = protowire.AppendBytes(msg, logArm)

	_, err := protocol.Decode(msg)
	require.Error(err)
	require.Contains(err.Error(), `"source" arm`)
}

func TestEncodeRequestRoundTripsThroughTheDecoder(t *testing.T) {
	// The requester's half and the responder's half are one schema. A request
	// the encoder builds must be one the decoder accepts unchanged, or the two
	// ends disagree about an arm neither of them versions.
	since := time.Date(2026, 11, 17, 9, 14, 2, 481913000, time.UTC)
	until := time.Date(2026, 11, 17, 9, 20, 0, 0, time.UTC)
	offset := int64(0)

	testCases := []struct {
		name   string
		params devicelogs.Params
	}{
		{
			name:   "a minimal journal read",
			params: devicelogs.Params{Source: devicelogs.SourceJournal, Journal: &devicelogs.JournalParams{}},
		},
		{
			name: "a fully filtered journal read",
			params: devicelogs.Params{
				Source:     devicelogs.SourceJournal,
				TailLines:  50,
				LineOffset: &offset,
				Journal: &devicelogs.JournalParams{
					Units:     []string{"crio.service"},
					Priority:  "warning",
					Boot:      "current",
					SinceTime: &since,
					UntilTime: &until,
				},
			},
		},
		{
			name: "a journal read bounded by a duration",
			params: devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{SinceSeconds: 900},
			},
		},
		{
			name: "a journal read with the service's line cap",
			params: devicelogs.Params{
				Source:   devicelogs.SourceJournal,
				MaxLines: devicelogs.DefaultMaxLines,
				Journal:  &devicelogs.JournalParams{},
			},
		},
		{
			name: "a followed journal read",
			params: devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Follow:  true,
				Journal: &devicelogs.JournalParams{},
			},
		},
		{
			name: "a file read",
			params: devicelogs.Params{
				Source: devicelogs.SourceFile,
				File:   &devicelogs.FileParams{Path: "/var/log/messages"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run("When the encoder builds "+tc.name+" the decoder should accept it unchanged", func(t *testing.T) {
			require := require.New(t)

			encoded, err := devicelogs.EncodeRequest(&tc.params)
			require.NoError(err)

			// Through a real envelope, so the structural guard sees it too.
			msg, err := protocol.EncodeRequest("req-1", &wirepb.Request{
				Kind: &wirepb.Request_Log{Log: encoded}})
			require.NoError(err)

			env, err := protocol.Decode(msg)
			require.NoError(err)
			require.Equal(protocol.ArmLog, env.Arm)

			got, err := devicelogs.DecodeRequest(env.Request.GetLog())
			require.NoError(err)
			require.Equal(tc.params, *got)
		})
	}
}

func TestEncodeRequestRefusesParametersTheDecoderWouldReject(t *testing.T) {
	offset := int64(0)

	testCases := []struct {
		name   string
		params *devicelogs.Params
		want   string
	}{
		{
			name:   "When the parameters are absent it should refuse",
			params: nil,
			want:   "required",
		},
		{
			name: "When an offset accompanies a follow it should refuse",
			params: &devicelogs.Params{Source: devicelogs.SourceJournal, Follow: true,
				LineOffset: &offset, Journal: &devicelogs.JournalParams{}},
			want: `"line_offset" may not be combined with "follow"`,
		},
		{
			name: "When two lower bounds are stated it should refuse rather than rank them",
			params: &devicelogs.Params{Source: devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{SinceSeconds: 60, SinceTime: &time.Time{}}},
			want: "at most one lower bound",
		},
		{
			name:   "When the source is unknown it should refuse",
			params: &devicelogs.Params{Source: "syslog"},
			want:   "unknown source",
		},
		{
			name:   "When a journal read carries no journal parameters it should refuse",
			params: &devicelogs.Params{Source: devicelogs.SourceJournal},
			want:   "requires journal parameters",
		},
		{
			name:   "When a file read carries no file parameters it should refuse",
			params: &devicelogs.Params{Source: devicelogs.SourceFile},
			want:   "requires file parameters",
		},
		{
			name: "When a file read carries an empty path it should refuse",
			params: &devicelogs.Params{Source: devicelogs.SourceFile,
				File: &devicelogs.FileParams{Path: ""}},
			want: `"path" is required`,
		},
		{
			name: "When more unit patterns are given than the cap allows it should refuse",
			params: &devicelogs.Params{Source: devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: make([]string, devicelogs.MaxUnits+1)}},
			want: "more than 128 patterns",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)

			_, err := devicelogs.EncodeRequest(tc.params)
			require.Error(err)
			require.Contains(err.Error(), tc.want)
		})
	}
}

func TestResponseRoundTrip(t *testing.T) {
	testCases := []struct {
		name    string
		payload devicelogs.Payload
	}{
		{name: "content only", payload: devicelogs.Payload{Content: "one\ntwo\n"}},
		{name: "an empty content chunk carrying flags", payload: devicelogs.Payload{
			Content: "", BacklogComplete: true}},
		{name: "every flag set", payload: devicelogs.Payload{
			Content: "x", BacklogComplete: true, Truncated: true, Rotated: true}},
	}

	for _, tc := range testCases {
		t.Run("When a chunk carries "+tc.name+" it should decode back unchanged", func(t *testing.T) {
			require := require.New(t)

			msg, err := protocol.EncodeResponse("req-1", devicelogs.EncodeResponse(tc.payload))
			require.NoError(err)

			env, err := protocol.Decode(msg)
			require.NoError(err)
			require.False(env.IsTerminal(), "a content chunk never fixes an outcome")

			got, err := devicelogs.DecodeResponse(env.LogChunk())
			require.NoError(err)
			require.Equal(tc.payload, *got)
		})
	}
}

func TestDecodeResponseSeparatesAbsentContentFromEmptyContent(t *testing.T) {
	// A flag-only chunk carries the empty string, so absence cannot be read
	// as empty: the two mean different things and the schema keeps them apart.
	require := require.New(t)

	empty, err := devicelogs.DecodeResponse(&wirepb.LogResponse{Content: proto.String("")})
	require.NoError(err)
	require.Equal("", empty.Content)

	_, err = devicelogs.DecodeResponse(&wirepb.LogResponse{BacklogComplete: true})
	require.Error(err)
	require.Contains(err.Error(), `"content" is required`)

	_, err = devicelogs.DecodeResponse(nil)
	require.Error(err)
}

func TestFormatTimestampTruncatesBelowMicroseconds(t *testing.T) {
	require := require.New(t)

	instant := time.Date(2026, 11, 17, 9, 14, 2, 481913999, time.UTC)
	require.Equal("2026-11-17T09:14:02.481913Z", devicelogs.FormatTimestamp(instant))
}

func TestDiagnosticsNeverEchoUnboundedInput(t *testing.T) {
	require := require.New(t)

	_, err := devicelogs.EncodeRequest(&devicelogs.Params{Source: strings.Repeat("s", 4096)})
	require.Error(err)
	require.Less(len(err.Error()), 256)
}
