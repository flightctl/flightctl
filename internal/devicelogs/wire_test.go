package devicelogs

import (
	"strings"
	"testing"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/stretchr/testify/require"
)

func int64Ptr(v int64) *int64 { return &v }

func TestEncodeDecodeRequestRoundTrip(t *testing.T) {
	since := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

	testCases := []struct {
		name string
		in   Params
	}{
		{
			name: "When every journal filter is set it should survive the round trip",
			in: Params{
				Source: SourceJournal,
				Journal: &JournalParams{
					Units:     []string{"a.service", "b-*.service"},
					Priority:  PriorityWarning,
					Boot:      BootCurrent,
					SinceTime: &since,
					UntilTime: &until,
				},
				TailLines:  10,
				LineOffset: int64Ptr(2),
				MaxLines:   1000,
			},
		},
		{
			name: "When a relative lower bound is used it should survive the round trip",
			in: Params{
				Source:   SourceJournal,
				Journal:  &JournalParams{SinceSeconds: 3600},
				MaxLines: 1000,
			},
		},
		{
			name: "When a file is named it should survive the round trip",
			in: Params{
				Source:   SourceFile,
				File:     &FileParams{Path: "/var/log/messages"},
				Follow:   true,
				MaxLines: 1000,
			},
		},
		{
			name: "When a zero offset is present it should stay present",
			in: Params{
				Source:     SourceJournal,
				Journal:    &JournalParams{},
				LineOffset: int64Ptr(0),
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			encoded, err := EncodeRequest(&tc.in)
			require.NoError(err)
			decoded, err := DecodeRequest(encoded)
			require.NoError(err)
			require.Equal(tc.in.Source, decoded.Source)
			require.Equal(tc.in.Follow, decoded.Follow)
			require.Equal(tc.in.TailLines, decoded.TailLines)
			require.Equal(tc.in.MaxLines, decoded.MaxLines)
			require.Equal(tc.in.LineOffset, decoded.LineOffset)
			if tc.in.Journal != nil {
				require.NotNil(decoded.Journal)
				require.Equal(tc.in.Journal.Units, decoded.Journal.Units)
				require.Equal(tc.in.Journal.Priority, decoded.Journal.Priority)
				require.Equal(tc.in.Journal.Boot, decoded.Journal.Boot)
				require.Equal(tc.in.Journal.SinceSeconds, decoded.Journal.SinceSeconds)
				if tc.in.Journal.SinceTime != nil {
					require.True(tc.in.Journal.SinceTime.Equal(*decoded.Journal.SinceTime))
				}
				if tc.in.Journal.UntilTime != nil {
					require.True(tc.in.Journal.UntilTime.Equal(*decoded.Journal.UntilTime))
				}
			}
			if tc.in.File != nil {
				require.NotNil(decoded.File)
				require.Equal(tc.in.File.Path, decoded.File.Path)
			}
		})
	}
}

func TestEncodeRequestRefusals(t *testing.T) {
	since := time.Now()
	testCases := []struct {
		name string
		in   *Params
	}{
		{name: "When the parameters are absent it should be refused"},
		{name: "When the source is unknown it should be refused", in: &Params{Source: "syslog"}},
		{name: "When journal parameters are missing it should be refused", in: &Params{Source: SourceJournal}},
		{name: "When file parameters are missing it should be refused", in: &Params{Source: SourceFile}},
		{name: "When the path is empty it should be refused", in: &Params{Source: SourceFile, File: &FileParams{}}},
		{
			name: "When both lower bounds are set it should be refused",
			in:   &Params{Source: SourceJournal, Journal: &JournalParams{SinceSeconds: 1, SinceTime: &since}},
		},
		{
			name: "When too many units are named it should be refused",
			in: &Params{Source: SourceJournal, Journal: &JournalParams{
				Units: make([]string, MaxUnits+1),
			}},
		},
		{
			name: "When an offset is combined with follow it should be refused",
			in:   &Params{Source: SourceJournal, Journal: &JournalParams{}, Follow: true, LineOffset: int64Ptr(1)},
		},
		{
			name: "When the offset is negative it should be refused",
			in:   &Params{Source: SourceJournal, Journal: &JournalParams{}, LineOffset: int64Ptr(-1)},
		},
		{
			name: "When the journal lower bound is negative it should be refused",
			in:   &Params{Source: SourceJournal, Journal: &JournalParams{SinceSeconds: -1}},
		},
		{
			name: "When a negative journal lower bound accompanies a timestamp it should be refused",
			in:   &Params{Source: SourceJournal, Journal: &JournalParams{SinceSeconds: -1, SinceTime: &since}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EncodeRequest(tc.in)
			require.Error(t, err)
		})
	}
}

func TestDecodeRequestRefusals(t *testing.T) {
	testCases := []struct {
		name string
		in   *pb.DeviceLogRequest
	}{
		{name: "When the request is absent it should be refused"},
		{name: "When no source is named it should be refused", in: &pb.DeviceLogRequest{}},
		{
			name: "When the tail is not positive it should be refused",
			in: &pb.DeviceLogRequest{
				Source:    &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
				TailLines: int64Ptr(0),
			},
		},
		{
			name: "When the cap is not positive it should be refused",
			in: &pb.DeviceLogRequest{
				Source:   &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
				MaxLines: int64Ptr(0),
			},
		},
		{
			name: "When the offset is negative it should be refused",
			in: &pb.DeviceLogRequest{
				Source:     &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
				LineOffset: int64Ptr(-1),
			},
		},
		{
			name: "When an offset accompanies follow it should be refused",
			in: &pb.DeviceLogRequest{
				Source:     &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
				Follow:     true,
				LineOffset: int64Ptr(1),
			},
		},
		{
			name: "When the relative lower bound is not positive it should be refused",
			in: &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{
				Since: &pb.JournalLogParams_SinceSeconds{SinceSeconds: 0},
			}}},
		},
		{
			name: "When the lower bound is not a wire timestamp it should be refused",
			in: &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{
				Since: &pb.JournalLogParams_SinceTime{SinceTime: "2026-11-17T09:00:00Z"},
			}}},
		},
		{
			name: "When too many units arrive it should be refused",
			in: &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{
				Units: make([]string, MaxUnits+1),
			}}},
		},
		{
			name: "When the file path is empty it should be refused",
			in:   &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_File{File: &pb.FileLogParams{}}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeRequest(tc.in)
			require.Error(t, err)
		})
	}
}

func TestDecodeRequestBoundsAreRecheckedOnTheDevice(t *testing.T) {
	require := require.New(t)

	// A sender that skipped its own checks must not be trusted by the device.
	_, err := DecodeRequest(&pb.DeviceLogRequest{
		Source:    &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}},
		TailLines: int64Ptr(-5),
	})
	require.Error(err)
	require.Contains(err.Error(), "tail_lines")
}

func TestEncodeDecodeResponse(t *testing.T) {
	testCases := []struct {
		name string
		in   Payload
	}{
		{name: "When content is empty it should still be carried", in: Payload{}},
		{name: "When content is text it should survive", in: Payload{Content: "a\nb\n"}},
		{name: "When the backlog ends the flag should survive", in: Payload{BacklogComplete: true}},
		{name: "When the cap bit the flag should survive", in: Payload{Content: "a\n", Truncated: true}},
		{name: "When a rotation happened the flag should survive", in: Payload{Content: "a\n", Rotated: true}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			decoded, err := DecodeResponse(EncodeResponse(tc.in))
			require.NoError(err)
			require.Equal(tc.in, decoded)
		})
	}
}

func TestDecodeResponseRefusals(t *testing.T) {
	require := require.New(t)

	_, err := DecodeResponse(nil)
	require.Error(err)

	_, err = DecodeResponse(&pb.DeviceLogContent{})
	require.Error(err, "when content is absent the message should be refused")
	require.Contains(err.Error(), "content")
}

func TestEncodeResponseAlwaysWritesContent(t *testing.T) {
	require := require.New(t)

	encoded := EncodeResponse(Payload{BacklogComplete: true})
	require.NotNil(encoded.Content, "when a marker carries no text content should still be present and empty")
	require.Equal("", encoded.GetContent())
}

func TestResultCodesAreNamed(t *testing.T) {
	require := require.New(t)

	for code, name := range pb.DeviceLogResultCode_name {
		if code == 0 {
			continue
		}
		require.True(strings.HasPrefix(name, "DEVICE_LOG_RESULT_CODE_"),
			"when a result code is added it should keep the shared prefix")
	}
	require.Equal("DEVICE_LOG_RESULT_CODE_UNSPECIFIED", pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_UNSPECIFIED.String())
}
