package logs

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

// recordingExecuter answers journalctl invocations from a script and keeps the
// argv of each one, so a test can assert both the result and the query shape.
type recordingExecuter struct {
	executer.Executer
	calls   [][]string
	replies []reply
}

type reply struct {
	stdout   string
	stderr   string
	exitCode int
}

func (r *recordingExecuter) ExecuteWithContext(_ context.Context, _ string, args ...string) (string, string, int) {
	return r.answer(args)
}

func (r *recordingExecuter) ExecuteWithBoundedOutputFromDir(_ context.Context, _ string, _ string, args []string, _ int, _ ...string) (string, string, int) {
	return r.answer(args)
}

func (r *recordingExecuter) answer(args []string) (string, string, int) {
	r.calls = append(r.calls, args)
	if len(r.replies) == 0 {
		return "", "no reply scripted", 1
	}
	next := r.replies[0]
	if len(r.replies) > 1 {
		r.replies = r.replies[1:]
	}
	return next.stdout, next.stderr, next.exitCode
}

func newTestJournal(t *testing.T, replies ...reply) (*Journal, *recordingExecuter) {
	t.Helper()
	exec := &recordingExecuter{replies: replies}
	return NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername)), exec
}

func renderLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestJournalRequestValidate(t *testing.T) {
	past := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	testCases := []struct {
		name    string
		req     JournalRequest
		wantErr bool
	}{
		{name: "When no filter is set it should be accepted"},
		{name: "When the filters are well formed they should be accepted", req: JournalRequest{
			Units: []string{"a.service"}, Priority: client.JournalPriorityWarning,
			Boot: client.JournalBootCurrent, SinceTime: &past, TailLines: 10,
		}},
		{name: "When a unit is malformed it should be refused", req: JournalRequest{Units: []string{"a[b].service"}}, wantErr: true},
		{name: "When the priority is unknown it should be refused", req: JournalRequest{Priority: "err"}, wantErr: true},
		{name: "When the boot selector is unknown it should be refused", req: JournalRequest{Boot: "next"}, wantErr: true},
		{name: "When both lower bounds are given it should be refused", req: JournalRequest{SinceSeconds: 10, SinceTime: &past}, wantErr: true},
		{name: "When a relative bound is negative it should be refused", req: JournalRequest{SinceSeconds: -1}, wantErr: true},
		{name: "When the tail is negative it should be refused", req: JournalRequest{TailLines: -1}, wantErr: true},
		{name: "When the offset is negative it should be refused", req: JournalRequest{LineOffset: -1}, wantErr: true},
		{name: "When the cap is negative it should be refused", req: JournalRequest{MaxLines: -1}, wantErr: true},
		{name: "When an offset is combined with follow it should be refused", req: JournalRequest{Follow: true, LineOffset: 1}, wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := tc.req.Validate()
			if tc.wantErr {
				require.ErrorIs(err, errors.ErrLogInvalidParameters)
				return
			}
			require.NoError(err)
		})
	}
}

func TestJournalSnapshotRefusesBeforeTouchingTheJournal(t *testing.T) {
	require := require.New(t)
	journal, exec := newTestJournal(t, reply{stdout: "unused\n"})

	_, err := journal.Snapshot(t.Context(), JournalRequest{Priority: "err"})
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
	require.Empty(exec.calls, "when a request is refused it should start no source work")
}

func TestJournalSnapshotQueryShape(t *testing.T) {
	past := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	future := time.Now().Add(time.Hour)

	testCases := []struct {
		name          string
		req           JournalRequest
		wantEntryFlag bool
		wantSince     bool
		wantUntil     bool
	}{
		{name: "When only a tail is asked for it should use an entry budget", req: JournalRequest{TailLines: 2}, wantEntryFlag: true},
		{
			name:          "When the upper bound is in the future it should still use an entry budget",
			req:           JournalRequest{TailLines: 2, UntilTime: &future},
			wantEntryFlag: true,
		},
		{
			name:      "When the upper bound is in the past it should read completely",
			req:       JournalRequest{TailLines: 2, UntilTime: &past},
			wantUntil: true,
		},
		{
			name:      "When a lower bound is given it should read completely",
			req:       JournalRequest{TailLines: 2, SinceTime: &past},
			wantSince: true,
			wantUntil: true,
		},
		{
			name:      "When a relative lower bound is given it should read completely",
			req:       JournalRequest{TailLines: 2, SinceSeconds: 3600},
			wantSince: true,
			wantUntil: true,
		},
		{
			name:          "When the relative bound cannot be represented it should read unbounded below",
			req:           JournalRequest{TailLines: 2, SinceSeconds: 1<<62 - 1},
			wantEntryFlag: true,
		},
		{
			name:      "When the window is head-anchored it should read completely",
			req:       JournalRequest{LineOffset: 1},
			wantUntil: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			journal, exec := newTestJournal(t, reply{stdout: renderLines(2)})

			_, err := journal.Snapshot(t.Context(), tc.req)
			require.NoError(err)
			require.Len(exec.calls, 1, "when the first round satisfies the window there should be one invocation")

			argv := strings.Join(exec.calls[0], " ")
			require.Equal(tc.wantEntryFlag, strings.Contains(argv, " -n "), "entry budget in %q", argv)
			require.Equal(tc.wantSince, strings.Contains(argv, "--since"), "lower bound in %q", argv)
			require.Equal(tc.wantUntil, strings.Contains(argv, "--until"), "upper bound in %q", argv)
		})
	}
}

func TestJournalSnapshotWindows(t *testing.T) {
	past := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	testCases := []struct {
		name          string
		req           JournalRequest
		rendered      string
		wantLines     []string
		wantExhausted bool
		wantTruncated bool
	}{
		{
			name:          "When the whole result is asked for it should be returned in order",
			req:           JournalRequest{SinceTime: &past},
			rendered:      renderLines(3),
			wantLines:     []string{"line 1", "line 2", "line 3"},
			wantExhausted: true,
		},
		{
			name:          "When a head offset is given it should skip from the start",
			req:           JournalRequest{SinceTime: &past, LineOffset: 1},
			rendered:      renderLines(3),
			wantLines:     []string{"line 2", "line 3"},
			wantExhausted: true,
		},
		{
			name:          "When the cap binds a head window it should keep the oldest lines",
			req:           JournalRequest{SinceTime: &past, MaxLines: 2},
			rendered:      renderLines(3),
			wantLines:     []string{"line 1", "line 2"},
			wantExhausted: true,
			wantTruncated: true,
		},
		{
			name:          "When the cap binds a time-bounded tail it should keep the newest lines",
			req:           JournalRequest{SinceTime: &past, TailLines: 3, MaxLines: 2},
			rendered:      renderLines(4),
			wantLines:     []string{"line 3", "line 4"},
			wantExhausted: true,
			wantTruncated: true,
		},
		{
			name:          "When the offset passes the result it should be an empty success",
			req:           JournalRequest{SinceTime: &past, LineOffset: 99},
			rendered:      renderLines(2),
			wantExhausted: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			journal, _ := newTestJournal(t, reply{stdout: tc.rendered})

			snapshot, err := journal.Snapshot(t.Context(), tc.req)
			require.NoError(err)
			require.Equal(tc.wantLines, snapshot.Lines)
			require.Equal(tc.wantExhausted, snapshot.Exhausted)
			require.Equal(tc.wantTruncated, snapshot.Truncated)
		})
	}
}

func TestJournalSnapshotWidensUntilTheWindowIsFilled(t *testing.T) {
	require := require.New(t)
	// The window needs more entries than the ceiling allows in one round, so
	// the scan opens below the ceiling and widens towards it.
	exec := &recordingExecuter{replies: []reply{
		{stdout: renderLines(4)},
		{stdout: renderLines(12)},
	}}
	journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername),
		WithMaxEntryBudget(8))

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 10})
	require.NoError(err)
	require.Len(exec.calls, 2, "when the first round is short it should widen")
	require.Contains(strings.Join(exec.calls[0], " "), "-n 4")
	require.Contains(strings.Join(exec.calls[1], " "), "-n 8")
	require.Equal([]string{
		"line 3", "line 4", "line 5", "line 6", "line 7",
		"line 8", "line 9", "line 10", "line 11", "line 12",
	}, snapshot.Lines)
	require.False(snapshot.Exhausted, "when the window was filled exhaustion was not proven")
}

func TestJournalSnapshotWindowIsFilledInOneRoundWhenTheBudgetAllows(t *testing.T) {
	require := require.New(t)
	// An entry renders to at least one line, so an entry budget equal to the
	// line target is enough whenever that many entries exist.
	journal, exec := newTestJournal(t, reply{stdout: renderLines(10)})

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 5, LineOffset: 3})
	require.NoError(err)
	require.Len(exec.calls, 1)
	require.Equal([]string{"line 3", "line 4", "line 5", "line 6", "line 7"}, snapshot.Lines)
	require.False(snapshot.Exhausted)
}

func TestJournalSnapshotProvesExhaustionFromEntryCounts(t *testing.T) {
	require := require.New(t)
	// The budget is 5 and only 3 lines came back, so fewer entries existed.
	journal, exec := newTestJournal(t, reply{stdout: renderLines(3)})

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 5})
	require.NoError(err)
	require.Len(exec.calls, 1, "when fewer lines than the budget arrive it should not widen")
	require.Equal([]string{"line 1", "line 2", "line 3"}, snapshot.Lines)
	require.True(snapshot.Exhausted)
	require.False(snapshot.Truncated, "when the data ran out it should not be reported as truncation")
}

func TestJournalSnapshotCapNarrowsTheScan(t *testing.T) {
	require := require.New(t)
	// tail 10 narrowed to 2 by the cap, plus one probe line, so the budget is 3.
	journal, exec := newTestJournal(t, reply{stdout: renderLines(3)})

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 10, MaxLines: 2})
	require.NoError(err)
	require.Contains(strings.Join(exec.calls[0], " "), "-n 3")
	require.Equal([]string{"line 2", "line 3"}, snapshot.Lines)
	require.True(snapshot.Truncated, "when the probe line arrives the cap is what shortened the page")
}

func TestJournalSnapshotCapThatExactlyMatchesIsNotTruncation(t *testing.T) {
	require := require.New(t)
	journal, _ := newTestJournal(t, reply{stdout: renderLines(2)})

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 10, MaxLines: 2})
	require.NoError(err)
	require.Equal([]string{"line 1", "line 2"}, snapshot.Lines)
	require.True(snapshot.Exhausted)
	require.False(snapshot.Truncated)
}

func TestJournalSnapshotFailsWhenTheEntryBudgetIsReached(t *testing.T) {
	require := require.New(t)
	exec := &recordingExecuter{replies: []reply{{stdout: renderLines(4)}}}
	journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername),
		WithMaxEntryBudget(4))

	_, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 100})
	require.ErrorIs(err, errors.ErrLogScanIncomplete,
		"when the page cannot be assembled it should fail loudly rather than return a short page")
}

func TestJournalSnapshotEmptyWindowSkipsTheJournal(t *testing.T) {
	require := require.New(t)
	since := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	journal, exec := newTestJournal(t, reply{stdout: "unused\n"})

	snapshot, err := journal.Snapshot(t.Context(), JournalRequest{SinceTime: &since, UntilTime: &until})
	require.NoError(err)
	require.Empty(snapshot.Lines)
	require.True(snapshot.Exhausted)
	require.Empty(exec.calls, "when the window is closed it should ask the journal nothing")
}

func TestJournalSnapshotReportsBootUnavailable(t *testing.T) {
	require := require.New(t)
	journal, _ := newTestJournal(t, reply{stderr: "Failed to look up boot -1", exitCode: 1})

	_, err := journal.Snapshot(t.Context(), JournalRequest{Boot: client.JournalBootPrevious, TailLines: 1})
	require.ErrorIs(err, errors.ErrLogBootUnavailable)
}

func TestJournalSnapshotRefusesAnOverflowingWindow(t *testing.T) {
	require := require.New(t)
	journal, _ := newTestJournal(t, reply{stdout: renderLines(1)})

	_, err := journal.Snapshot(t.Context(), JournalRequest{TailLines: 1<<62 + 1, LineOffset: 1<<62 + 1})
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestResolveBoundsPinsOneReferenceInstant(t *testing.T) {
	require := require.New(t)
	ref := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	future := ref.Add(time.Hour)

	req := JournalRequest{UntilTime: &future}
	bounds, ok := req.resolveBounds(ref)
	require.True(ok)
	require.False(bounds.upperFixed, "when the upper bound is in the future it should be clamped to the reference")
	require.True(bounds.until.Equal(client.JournalTickFloor(ref)))
}

func TestFutureLiveBounds(t *testing.T) {
	ref := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	future := ref.Add(time.Hour)
	later := ref.Add(2 * time.Hour)
	past := ref.Add(-time.Hour)

	testCases := []struct {
		name string
		req  JournalRequest
		want bool
	}{
		{name: "When there is no lower bound it should not be live-eligible", req: JournalRequest{}},
		{name: "When the lower bound has passed it should not be live-eligible", req: JournalRequest{SinceTime: &past}},
		{name: "When the lower bound is ahead it should be live-eligible", req: JournalRequest{SinceTime: &future}, want: true},
		{
			name: "When the whole window is ahead it should be live-eligible",
			req:  JournalRequest{SinceTime: &future, UntilTime: &later},
			want: true,
		},
		{
			name: "When the window is inverted it should not be live-eligible",
			req:  JournalRequest{SinceTime: &later, UntilTime: &future},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := tc.req.futureLiveBounds(ref)
			require.Equal(t, tc.want, ok)
		})
	}
}

func TestJournalSnapshotHonoursCallerCancellation(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	exec := &recordingExecuter{replies: []reply{{stderr: "interrupted", exitCode: 1}}}
	journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername))

	_, err := journal.Snapshot(ctx, JournalRequest{TailLines: 1})
	require.Error(err)
	require.NotErrorIs(err, errors.ErrLogScanIncomplete,
		"when the caller gave up it should not be reported as a device-side timeout")
}

func TestJournalSnapshotRefusesAnOversizedBuffer(t *testing.T) {
	require := require.New(t)
	exec := &recordingExecuter{replies: []reply{{stdout: renderLines(10)}}}
	journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername),
		WithMaxLines(5))

	_, err := journal.Snapshot(t.Context(), JournalRequest{SinceSeconds: 60})
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
}

func TestJournalSnapshotAppliesTheBufferCapBeforeWindowing(t *testing.T) {
	testCases := []struct {
		name      string
		maxBuffer int
		wantErr   bool
	}{
		{
			name:      "When the raw capture exceeds the cap it should fail even though the window would fit",
			maxBuffer: len(renderLines(10)) - 1,
			wantErr:   true,
		},
		{
			name:      "When the raw capture fits the cap it should return the requested window",
			maxBuffer: len(renderLines(10)),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			exec := &recordingExecuter{replies: []reply{{stdout: renderLines(10)}}}
			journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername),
				WithMaxBufferBytes(tc.maxBuffer))

			snapshot, err := journal.Snapshot(t.Context(), JournalRequest{SinceSeconds: 60, TailLines: 2})
			if tc.wantErr {
				require.ErrorIs(err, errors.ErrLogBufferExceeded)
				return
			}
			require.NoError(err)
			require.Len(snapshot.Lines, 2)
		})
	}
}

func TestJournalOptionGuards(t *testing.T) {
	require := require.New(t)
	journal := NewJournal(log.NewPrefixLogger("test"), nil,
		WithScanBudget(2*DefaultScanBudget),
		WithMaxEntryBudget(0),
		WithMaxBufferBytes(-1),
		WithMaxLines(0),
		WithJournalChunkBytes(1),
		WithJournalMaxContentBytes(0),
	)

	require.Equal(DefaultScanBudget, journal.scanBudget, "when a longer budget is asked for the ceiling should hold")
	require.Equal(DefaultMaxEntryBudget, journal.maxEntryBudget)
	require.Equal(DefaultMaxBufferBytes, journal.maxBufferBytes)
	require.Equal(DefaultMaxLines, journal.maxLines)
	require.Equal(DefaultChunkBytes, journal.chunkBytes)
	require.Equal(DefaultMaxContentBytes, journal.maxContentBytes)

	shortened := NewJournal(log.NewPrefixLogger("test"), nil, WithScanBudget(time.Second))
	require.Equal(time.Second, shortened.scanBudget)
}
