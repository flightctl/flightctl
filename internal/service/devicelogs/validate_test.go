package devicelogs

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestValidateRejections(t *testing.T) {
	testCases := []struct {
		name     string
		req      Request
		reason   string
		contains []string
	}{
		{name: "When no source is named it should be refused", req: Request{}, reason: devicelogs.ReasonInvalidParameters, contains: []string{"source"}},
		{
			name:     "When the source is unknown it should be refused",
			req:      Request{Source: "syslog"},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"source", "syslog"},
		},
		{
			name:     "When a path accompanies the journal source it should be refused",
			req:      Request{Source: "journal", Path: lo.ToPtr("/var/log/messages")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"path", "journal"},
		},
		{
			name:     "When an empty path accompanies the journal source it should still be refused",
			req:      Request{Source: "journal", Path: lo.ToPtr("")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"path", "journal"},
		},
		{
			name:     "When the priority is empty it should be refused",
			req:      Request{Source: "journal", Priority: lo.ToPtr("")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"priority"},
		},
		{
			name:     "When the priority is a systemd abbreviation it should be refused",
			req:      Request{Source: "journal", Priority: lo.ToPtr("err")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"priority", "err"},
		},
		{
			name:     "When the boot selector is a journalctl offset it should be refused",
			req:      Request{Source: "journal", Boot: lo.ToPtr("0")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"boot"},
		},
		{
			name:     "When units accompany the file source they should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), Units: []string{"a.service"}},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"units", "file"},
		},
		{
			name:     "When a priority accompanies the file source it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), Priority: lo.ToPtr("")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"priority", "file"},
		},
		{
			name:     "When a boot accompanies the file source it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), Boot: lo.ToPtr("current")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"boot", "file"},
		},
		{
			name:     "When a relative lower bound accompanies the file source it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), SinceSeconds: lo.ToPtr(int64(1))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"sinceSeconds", "file"},
		},
		{
			name:     "When a lower bound accompanies the file source it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), SinceTime: lo.ToPtr("2026-11-17T09:00:00Z")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"sinceTime", "file"},
		},
		{
			name:     "When an upper bound accompanies the file source it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a"), UntilTime: lo.ToPtr("2026-11-17T09:00:00Z")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"untilTime", "file"},
		},
		{
			name:     "When the file source names no path it should be refused as incomplete",
			req:      Request{Source: "file"},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"path", "required"},
		},
		{
			name:     "When the file source names an empty path it should be refused as incomplete",
			req:      Request{Source: "file", Path: lo.ToPtr("")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"path", "required"},
		},
		{
			name:     "When both lower bounds are named they should be refused",
			req:      Request{Source: "journal", SinceSeconds: lo.ToPtr(int64(10)), SinceTime: lo.ToPtr("2026-11-17T09:00:00Z")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"sinceSeconds", "sinceTime"},
		},
		{
			name:     "When the relative lower bound is not positive it should be refused",
			req:      Request{Source: "journal", SinceSeconds: lo.ToPtr(int64(0))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"sinceSeconds"},
		},
		{
			name:     "When an offset accompanies follow it should be refused",
			req:      Request{Source: "journal", Follow: true, LineOffset: lo.ToPtr(int64(0))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"lineOffset", "follow"},
		},
		{
			name:     "When the offset is negative it should be refused",
			req:      Request{Source: "journal", LineOffset: lo.ToPtr(int64(-1))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"lineOffset"},
		},
		{
			name:     "When the tail is not positive it should be refused",
			req:      Request{Source: "journal", TailLines: lo.ToPtr(int64(0))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"tailLines"},
		},
		{
			name: "When the window overflows it should be refused",
			req: Request{Source: "journal", TailLines: lo.ToPtr(int64(2)),
				LineOffset: lo.ToPtr(int64(1<<63 - 2))},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"tailLines", "lineOffset"},
		},
		{
			name:     "When a unit opens a character class it should be refused",
			req:      Request{Source: "journal", Units: []string{"fctl-[ab]*.service"}},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"units"},
		},
		{
			name:     "When a unit carries a shell separator it should be refused",
			req:      Request{Source: "journal", Units: []string{"a.service; touch /tmp/x"}},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"units"},
		},
		{
			name:     "When a unit is empty it should be refused",
			req:      Request{Source: "journal", Units: []string{""}},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"units"},
		},
		{
			name:     "When too many units are named they should be refused",
			req:      Request{Source: "journal", Units: make([]string, devicelogs.MaxUnits+1)},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"units"},
		},
		{
			name:     "When the lower bound is prose it should be refused",
			req:      Request{Source: "journal", SinceTime: lo.ToPtr("yesterday")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"sinceTime", "yesterday"},
		},
		{
			name:     "When the upper bound is not a date it should be refused",
			req:      Request{Source: "journal", UntilTime: lo.ToPtr("2026-13-01T00:00:00Z")},
			reason:   devicelogs.ReasonInvalidParameters,
			contains: []string{"untilTime"},
		},
		{
			name:     "When the path is relative it should be refused as not permitted",
			req:      Request{Source: "file", Path: lo.ToPtr("messages")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path"},
		},
		{
			name:     "When the path is outside the permitted root it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/etc/shadow")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path", PermittedFileRoot},
		},
		{
			name:     "When the path carries a parent segment it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/../log/messages")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path", ".."},
		},
		{
			name:     "When the path escapes through parents it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/../../etc/shadow")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path"},
		},
		{
			name:     "When the path names a directory it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path"},
		},
		{
			name:     "When the path is over the length limit it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/" + strings.Repeat("a", devicelogs.MaxPathLength))},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path"},
		},
		{
			name:     "When the path carries a NUL byte it should be refused",
			req:      Request{Source: "file", Path: lo.ToPtr("/var/log/a\x00b")},
			reason:   devicelogs.ReasonSourceNotPermitted,
			contains: []string{"path"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			params, status := validate(tc.req)
			require.Nil(params, "a refused request should produce no parameters at all")
			require.Equal(int32(http.StatusBadRequest), status.Code, "every validation failure is a bad request")
			require.Equal(tc.reason, status.Reason)
			for _, fragment := range tc.contains {
				require.Contains(status.Message, fragment)
			}
		})
	}
}

func TestValidateAcceptsAFullJournalRequest(t *testing.T) {
	require := require.New(t)

	params, status := validate(Request{
		Source:    "journal",
		Units:     []string{"a.service", "b-*.service"},
		Priority:  lo.ToPtr("warning"),
		Boot:      lo.ToPtr("current"),
		TailLines: lo.ToPtr(int64(10)),
		SinceTime: lo.ToPtr("2026-11-17T09:00:00Z"),
		UntilTime: lo.ToPtr("2026-11-17T10:00:00Z"),
	})
	require.Equal(int32(http.StatusOK), status.Code)
	require.Equal(devicelogs.SourceJournal, params.Source)
	require.Nil(params.File)
	require.NotNil(params.Journal)
	require.Equal([]string{"a.service", "b-*.service"}, params.Journal.Units)
	require.Equal("warning", params.Journal.Priority)
	require.Equal("current", params.Journal.Boot)
	require.EqualValues(10, params.TailLines)
	require.True(time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC).Equal(*params.Journal.SinceTime))
	require.True(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC).Equal(*params.Journal.UntilTime))

	// Everything validation accepts must be expressible on the wire.
	_, err := devicelogs.EncodeRequest(params)
	require.NoError(err)
}

func TestValidateAcceptsAFileRequest(t *testing.T) {
	require := require.New(t)

	params, status := validate(Request{Source: "file", Path: lo.ToPtr("/var/log/pods/app/0.log"), Follow: true})
	require.Equal(int32(http.StatusOK), status.Code)
	require.Nil(params.Journal)
	require.NotNil(params.File)
	require.Equal("/var/log/pods/app/0.log", params.File.Path)
	require.True(params.Follow)
}

func TestValidateAcceptsThePermittedRootItself(t *testing.T) {
	// The device refuses it one step later as a directory, which is a more
	// useful thing to be told than that it is forbidden.
	_, status := validate(Request{Source: "file", Path: lo.ToPtr(PermittedFileRoot)})
	require.Equal(t, int32(http.StatusOK), status.Code)
}

func TestValidateKeepsAPresentZeroOffset(t *testing.T) {
	require := require.New(t)
	params, status := validate(Request{Source: "journal", LineOffset: lo.ToPtr(int64(0))})
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(params.LineOffset)
	require.EqualValues(0, *params.LineOffset)
}

func TestValidateAcceptsEveryPriorityAndBoot(t *testing.T) {
	require := require.New(t)
	for _, priority := range devicelogs.Priorities() {
		_, status := validate(Request{Source: "journal", Priority: lo.ToPtr(priority)})
		require.Equal(int32(http.StatusOK), status.Code, priority)
	}
	for _, boot := range devicelogs.Boots() {
		_, status := validate(Request{Source: "journal", Boot: lo.ToPtr(boot)})
		require.Equal(int32(http.StatusOK), status.Code, boot)
	}
}

func TestValidateRoundsTheBoundsInwards(t *testing.T) {
	require := require.New(t)

	params, status := validate(Request{
		Source:    "journal",
		SinceTime: lo.ToPtr("2026-11-17T09:00:00.000000500Z"),
		UntilTime: lo.ToPtr("2026-11-17T12:00:00.000000500Z"),
	})
	require.Equal(int32(http.StatusOK), status.Code)
	require.Equal(1000, params.Journal.SinceTime.Nanosecond(), "an inclusive lower bound rounds up")
	require.Equal(0, params.Journal.UntilTime.Nanosecond(), "an inclusive upper bound rounds down")
}

func TestValidateNormalizesABoundWithAnOffset(t *testing.T) {
	require := require.New(t)
	params, status := validate(Request{Source: "journal", SinceTime: lo.ToPtr("2026-11-17T07:00:00-05:00")})
	require.Equal(int32(http.StatusOK), status.Code)
	require.True(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC).Equal(*params.Journal.SinceTime))
}

func TestValidateAcceptsAPathAtTheLengthLimit(t *testing.T) {
	require := require.New(t)
	path := PermittedFileRoot + "/" + strings.Repeat("a", devicelogs.MaxPathLength-len(PermittedFileRoot)-1)
	require.Len(path, devicelogs.MaxPathLength)

	_, status := validate(Request{Source: "file", Path: &path})
	require.Equal(int32(http.StatusOK), status.Code)
}
