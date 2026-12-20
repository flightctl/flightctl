package client

import (
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
)

func TestJournalPriorityLevel(t *testing.T) {
	require := require.New(t)

	for i, name := range devicelogs.Priorities() {
		level, ok := JournalPriority(name).Level()
		require.True(ok, "when a shared priority name is used it should resolve")
		require.Equal(i, level, "when a priority resolves its level should be its severity rank")
	}

	_, ok := JournalPriority("err").Level()
	require.False(ok, "when a systemd abbreviation is used it should not resolve")
}

func TestJournalBootOffset(t *testing.T) {
	require := require.New(t)

	for _, name := range devicelogs.Boots() {
		_, ok := JournalBoot(name).Offset()
		require.True(ok, "when a shared boot selector is used it should resolve")
	}

	current, _ := JournalBootCurrent.Offset()
	require.Equal("0", current)
	previous, _ := JournalBootPrevious.Offset()
	require.Equal("-1", previous)

	for _, name := range []string{"", "0", "-1", "all"} {
		_, ok := JournalBoot(name).Offset()
		require.False(ok, "when %q is used as a boot selector it should not resolve", name)
	}
}

func TestResolveJournalSince(t *testing.T) {
	require := require.New(t)
	ref := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

	got, ok := ResolveJournalSince(ref, 3600)
	require.True(ok)
	require.True(time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC).Equal(got))

	_, ok = ResolveJournalSince(ref, 0)
	require.False(ok, "when the bound is not positive it should report unresolvable")

	_, ok = ResolveJournalSince(ref, MaxJournalSinceSeconds+1)
	require.False(ok, "when the bound would overflow it should report unresolvable rather than clamp")
}

func TestJournalTickRounding(t *testing.T) {
	require := require.New(t)
	base := time.Date(2026, 11, 17, 9, 0, 0, 1500, time.UTC)

	require.Equal(2000, JournalTickCeil(base).Nanosecond(), "when a lower bound is rounded it should move up a tick")
	require.Equal(1000, JournalTickFloor(base).Nanosecond(), "when an upper bound is rounded it should move down a tick")

	exact := time.Date(2026, 11, 17, 9, 0, 0, 2000, time.UTC)
	require.True(exact.Equal(JournalTickCeil(exact)), "when the instant is already on a tick it should not move")
}

func TestFormatJournalTimestamp(t *testing.T) {
	require := require.New(t)

	got := FormatJournalTimestamp(time.Date(2026, 11, 17, 4, 0, 0, 0, time.FixedZone("EST", -5*60*60)))
	require.Equal("2026-11-17 09:00:00.000000 UTC", got)
}

func TestSplitJournalCursor(t *testing.T) {
	testCases := []struct {
		name        string
		out         string
		wantContent string
		wantCursor  string
	}{
		{
			name:        "When a cursor marker ends the output it should be removed from the content",
			out:         "line one\nline two\n-- cursor: s=abc;i=1\n",
			wantContent: "line one\nline two\n",
			wantCursor:  "s=abc;i=1",
		},
		{
			name:        "When the marker has no trailing newline it should still be taken",
			out:         "line one\n-- cursor: s=abc",
			wantContent: "line one\n",
			wantCursor:  "s=abc",
		},
		{
			name:        "When a line resembling a marker is not last it should stay content",
			out:         "-- cursor: not-the-real-one\nline two\n",
			wantContent: "-- cursor: not-the-real-one\nline two\n",
		},
		{
			name:        "When the marker names nothing it should be left as content",
			out:         "line one\n-- cursor: \n",
			wantContent: "line one\n-- cursor: \n",
		},
		{name: "When the output is empty there should be no cursor", out: "", wantContent: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			content, cursor := SplitJournalCursor(tc.out)
			require.Equal(tc.wantContent, content)
			require.Equal(tc.wantCursor, cursor)
		})
	}
}

func TestClassifyJournalFailure(t *testing.T) {
	testCases := []struct {
		name    string
		stderr  string
		wantErr error
	}{
		{
			name:    "When the journal lacks the requested boot it should be named as such",
			stderr:  "Failed to look up boot -1",
			wantErr: errors.ErrLogBootUnavailable,
		},
		{
			name:    "When the boot id is unknown it should be named as such",
			stderr:  "Data from the specified boot is not available",
			wantErr: errors.ErrLogBootUnavailable,
		},
		{
			name:    "When the cursor cannot be sought it should be named as such",
			stderr:  "Failed to seek to cursor: Invalid argument",
			wantErr: errors.ErrLogCursorLost,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := ClassifyJournalFailure(tc.stderr, 1)
			require.ErrorIs(err, tc.wantErr)
		})
	}

	t.Run("When the diagnostic matches no marker it should fall back to the generic classification", func(t *testing.T) {
		err := ClassifyJournalFailure("something else entirely", 7)
		require.NotErrorIs(t, err, errors.ErrLogBootUnavailable)
		require.NotErrorIs(t, err, errors.ErrLogCursorLost)
		require.Contains(t, err.Error(), "7")
	})
}

func TestJournalctlOutputArgv(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/journalctl",
		"--no-pager", "--quiet", "-o", "short",
		"-u", "flightctl-agent.service",
		"-u", "fctl-*.service",
		"-p", "4",
		"-b", "0",
		"--since", "2026-11-17 09:00:00.000000 UTC",
		"--until", "2026-11-17 10:00:00.000000 UTC",
	).Return("content\n", "", 0)

	out, err := NewJournalctl(mockExec, v1beta1.RootUsername).Output(t.Context(),
		WithLogUnit("flightctl-agent.service"),
		WithLogUnit("fctl-*.service"),
		WithLogPriority(JournalPriorityWarning),
		WithLogBoot(JournalBootCurrent),
		WithLogSinceTimestamp(time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)),
		WithLogUntilTimestamp(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)),
	)
	require.NoError(err)
	require.Equal("content\n", out, "when output is returned it should be verbatim")
}

func TestJournalctlOutputKeepsBlankLines(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().ExecuteWithContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return("one\n\nthree\n", "", 0).AnyTimes()

	out, err := NewJournalctl(mockExec, v1beta1.RootUsername).Output(t.Context())
	require.NoError(err)
	require.Equal("one\n\nthree\n", out, "when an entry contains a blank line it should survive as content")
}

func TestJournalctlOptionFailuresStopTheInvocation(t *testing.T) {
	testCases := []struct {
		name   string
		option LogOptions
	}{
		{name: "When the priority is unknown it should refuse rather than drop the filter", option: WithLogPriority("err")},
		{name: "When the boot selector is unknown it should refuse rather than drop the filter", option: WithLogBoot("next")},
		{name: "When the entry budget is not positive it should refuse", option: WithLogMaxEntries(0)},
		{name: "When the resume cursor is empty it should refuse", option: WithLogAfterCursor("")},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			// No executer call is expected: dropping a filter widens the result.
			_, err := NewJournalctl(executer.NewMockExecuter(ctrl), v1beta1.RootUsername).Output(t.Context(), tc.option)
			require.ErrorIs(err, errors.ErrLogInvalidParameters)
		})
	}
}

func TestJournalctlFollowCmdArgv(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewCommonExecuter()
	cmd, err := NewJournalctl(mockExec, v1beta1.RootUsername).FollowCmd(t.Context(),
		WithLogUnit("a.service"),
		WithLogAfterCursor("s=abc;i=1"),
		WithLogAllEntries(),
		WithLogFollow(),
	)
	require.NoError(err)
	require.Equal([]string{
		"/usr/bin/journalctl", "--no-pager", "--quiet", "-o", "short",
		"-u", "a.service", "--after-cursor=s=abc;i=1", "-n", "all", "-f",
	}, cmd.Args, "when a cursor is supplied it should travel as one argv element")
}

func TestJournalctlBoundedOutput(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().ExecuteWithBoundedOutputFromDir(gomock.Any(), "", "/usr/bin/journalctl", gomock.Any(), 2*(10+1)).
		Return(strings.Repeat("x", 11), "", 0)

	_, err := NewJournalctl(mockExec, v1beta1.RootUsername).Output(t.Context(), WithLogMaxOutputBytes(10))
	require.ErrorIs(err, errors.ErrLogBufferExceeded,
		"when the bounded read overruns it should be detectable rather than silently truncated")
}

func TestJournalctlUnmatchedUnitFilter(t *testing.T) {
	testCases := []struct {
		name    string
		stdout  string
		stderr  string
		exit    int
		wantErr bool
	}{
		{
			name:   "When a wildcard unit matches no units it should return an empty result",
			stderr: "Failed to add filter for units: No data available",
			exit:   1,
		},
		{
			name:    "When the unit diagnostic is accompanied by output it should still fail",
			stdout:  "partial",
			stderr:  "Failed to add filter for units: No data available",
			exit:    1,
			wantErr: true,
		},
		{
			name:    "When the unit diagnostic carries another exit code it should still fail",
			stderr:  "Failed to add filter for units: No data available",
			exit:    2,
			wantErr: true,
		},
		{
			name:    "When the failure is unrelated to a unit filter it should still fail",
			stderr:  "Failed to look up something else",
			exit:    1,
			wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockExec := executer.NewMockExecuter(ctrl)
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tc.stdout, tc.stderr, tc.exit)

			out, err := NewJournalctl(mockExec, v1beta1.RootUsername).Output(t.Context(), WithLogUnit("flightctl-*.service"))
			if tc.wantErr {
				require.Error(err)
				return
			}
			require.NoError(err)
			require.Empty(out)
		})
	}
}

func TestJournalctlClassifiesANonZeroExit(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().ExecuteWithContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return("", "Failed to look up boot -1", 1).AnyTimes()

	_, err := NewJournalctl(mockExec, v1beta1.RootUsername).Output(t.Context())
	require.ErrorIs(err, errors.ErrLogBootUnavailable)
}

func TestJournalctlLogsStillRendersMessageTextOnly(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/journalctl",
		"--no-pager", "--quiet", "-o", "cat", "-u", "a.service").Return(" one \n\n two \n", "", 0)

	lines, err := NewJournalctl(mockExec, v1beta1.RootUsername).Logs(t.Context(), WithLogUnit("a.service"))
	require.NoError(err)
	require.Equal([]string{"one", "two"}, lines)
}

func TestValidateJournalUnit(t *testing.T) {
	require := require.New(t)

	require.NoError(ValidateJournalUnit("flightctl-agent.service"))
	require.ErrorIs(ValidateJournalUnit("a.service; touch /tmp/x"), errors.ErrLogInvalidParameters)
	require.Equal(devicelogs.MaxUnitLength, JournalMaxUnitLength)
}
