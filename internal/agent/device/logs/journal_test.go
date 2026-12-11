package logs

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// testBase anchors every fake entry at a fixed instant in the past, so that a
// request with no explicit upper bound -- which resolves to "now" -- still
// admits all of them.
var testBase = time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)

// fakeEntry is one journal entry. text is its rendered block, lines joined by
// "\n" without a trailing terminator; the fake adds the terminator, as
// journalctl does.
type fakeEntry struct {
	text  string
	match bool
	at    time.Time
}

// fakeJournal stands in for journalctl, modelling the semantics the scan
// relies on, each of which was checked against systemd 252 (RHEL 9, CentOS
// Stream 9) and 257 (CentOS Stream 10) on a synthetic journal file:
//
//   - the matches are applied first, and -n then yields the newest min(budget,
//     total) of what matched, so fewer rendered lines than the budget means
//     fewer entries than the budget existed;
//   - both time bounds are inclusive;
//   - an entry renders to at least one line, and a blank line inside an
//     entry's block is one of its lines.
//
// It also records a query that combined an entry budget with a time bound.
// Real journalctl does not answer that query the way its name suggests -- with
// --until it drops entries from the -n window, and with --since systemd 252
// returns the oldest N of the window rather than the newest -- so the scan must
// never emit one.
type fakeJournal struct {
	entries []fakeEntry
	// onCall, when set, runs before each render and may mutate entries.
	onCall func(f *fakeJournal, call int)

	budgets           []int64
	args              [][]string
	timeBoundedBudget bool
}

func (f *fakeJournal) render(args []string) string {
	f.args = append(f.args, args)
	budget := entryBudgetArg(args)
	since, hasSince := timeArg(args, "--since")
	until, hasUntil := timeArg(args, "--until")
	f.budgets = append(f.budgets, budget)
	if budget > 0 && (hasSince || hasUntil) {
		f.timeBoundedBudget = true
	}
	if f.onCall != nil {
		f.onCall(f, len(f.budgets))
	}

	entries := matching(f.entries)
	if hasSince {
		entries = atOrAfter(entries, since)
	}
	if hasUntil {
		entries = atOrBefore(entries, until)
	}
	entries = lastN(entries, budget)

	var b strings.Builder
	for _, entry := range entries {
		b.WriteString(entry.text)
		b.WriteString("\n")
	}
	return b.String()
}

// timeArg returns the instant passed with flag, parsed back out of the exact
// rendering the client emits.
func timeArg(args []string, flag string) (time.Time, bool) {
	for i, arg := range args {
		if arg != flag || i+1 >= len(args) {
			continue
		}
		parsed, err := time.ParseInLocation("2006-01-02 15:04:05.000000 UTC", args[i+1], time.UTC)
		if err != nil {
			return time.Time{}, false
		}
		return parsed, true
	}
	return time.Time{}, false
}

func atOrAfter(entries []fakeEntry, bound time.Time) []fakeEntry {
	kept := make([]fakeEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.at.Before(bound) {
			kept = append(kept, entry)
		}
	}
	return kept
}

func atOrBefore(entries []fakeEntry, bound time.Time) []fakeEntry {
	kept := make([]fakeEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.at.After(bound) {
			kept = append(kept, entry)
		}
	}
	return kept
}

func lastN(entries []fakeEntry, budget int64) []fakeEntry {
	if budget <= 0 || int64(len(entries)) <= budget {
		return entries
	}
	return entries[int64(len(entries))-budget:]
}

func matching(entries []fakeEntry) []fakeEntry {
	kept := make([]fakeEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.match {
			kept = append(kept, entry)
		}
	}
	return kept
}

func entryBudgetArg(args []string) int64 {
	for i, arg := range args {
		if arg == "-n" && i+1 < len(args) {
			n, err := strconv.ParseInt(args[i+1], 10, 64)
			if err != nil {
				return 0
			}
			return n
		}
	}
	return 0
}

func newJournalUnderTest(t *testing.T, fake *fakeJournal, opts ...JournalOption) *Journal {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	t.Cleanup(func() {
		require.False(t, fake.timeBoundedBudget,
			"an entry budget must never be combined with a time bound: journalctl does not answer that query as the window the scan asked for")
	})

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(_ context.Context, _, _ string, args []string, _ int, _ ...string) (string, string, int) {
			return fake.render(args), "", 0
		})

	return NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")), opts...)
}

// singleLineEntries builds count matching entries that each render to exactly
// one line.
func singleLineEntries(count int) []fakeEntry {
	entries := make([]fakeEntry, 0, count)
	for i := 1; i <= count; i++ {
		entries = append(entries, fakeEntry{text: fmt.Sprintf("line-%02d", i), match: true, at: entryTime(i)})
	}
	return entries
}

// entryTime places entry i one second after the one before it.
func entryTime(i int) time.Time {
	return testBase.Add(time.Duration(i) * time.Second)
}

// repeatedEntries builds count matching entries whose rendered blocks are all
// byte-identical, which is what defeats any comparison of rendered text: the
// same message logged twice renders the same way, so the text cannot say which
// entry it came from.
func repeatedEntries(count, linesPer int) []fakeEntry {
	block := make([]string, 0, linesPer)
	for l := 1; l <= linesPer; l++ {
		block = append(block, fmt.Sprintf("duplicate/line-%d", l))
	}
	text := strings.Join(block, "\n")

	entries := make([]fakeEntry, 0, count)
	for i := 1; i <= count; i++ {
		entries = append(entries, fakeEntry{text: text, match: true, at: entryTime(i)})
	}
	return entries
}

// multiLineEntries builds count matching entries that each render to linesPer
// lines, so the entry count and the rendered line count deliberately disagree.
func multiLineEntries(count, linesPer int) []fakeEntry {
	entries := make([]fakeEntry, 0, count)
	for i := 1; i <= count; i++ {
		block := make([]string, 0, linesPer)
		for l := 1; l <= linesPer; l++ {
			block = append(block, fmt.Sprintf("entry-%02d/line-%d", i, l))
		}
		entries = append(entries, fakeEntry{text: strings.Join(block, "\n"), match: true, at: entryTime(i)})
	}
	return entries
}

// sparseEntries builds total entries of which every nth matches, so that the
// entries the filters keep are a small, scattered subset of the journal.
func sparseEntries(total, nth, linesPer int) []fakeEntry {
	entries := make([]fakeEntry, 0, total)
	for i := 1; i <= total; i++ {
		if i%nth != 0 {
			entries = append(entries, fakeEntry{text: fmt.Sprintf("noise-%03d", i), at: entryTime(i)})
			continue
		}
		block := make([]string, 0, linesPer)
		for l := 1; l <= linesPer; l++ {
			block = append(block, fmt.Sprintf("match-%03d/line-%d", i, l))
		}
		entries = append(entries, fakeEntry{text: strings.Join(block, "\n"), match: true, at: entryTime(i)})
	}
	return entries
}

func TestJournalSnapshotWindow(t *testing.T) {
	testCases := []struct {
		name              string
		entries           []fakeEntry
		request           JournalRequest
		expectedLines     []string
		expectedExhausted bool
	}{
		{
			name:          "When tailLines is given it should return the most recent rendered lines",
			entries:       singleLineEntries(5),
			request:       JournalRequest{TailLines: 2},
			expectedLines: []string{"line-04", "line-05"},
		},
		{
			name:          "When lineOffset accompanies tailLines it should return the page before",
			entries:       singleLineEntries(5),
			request:       JournalRequest{TailLines: 2, LineOffset: 2},
			expectedLines: []string{"line-02", "line-03"},
		},
		{
			name:              "When the filtered result is shorter than the window it should return a short page marked exhausted",
			entries:           singleLineEntries(3),
			request:           JournalRequest{TailLines: 10},
			expectedLines:     []string{"line-01", "line-02", "line-03"},
			expectedExhausted: true,
		},
		{
			name:              "When the journal is empty it should return no lines rather than fail",
			entries:           nil,
			request:           JournalRequest{TailLines: 5},
			expectedLines:     nil,
			expectedExhausted: true,
		},
		{
			name:              "When the offset is past the whole result it should return an empty page",
			entries:           singleLineEntries(3),
			request:           JournalRequest{TailLines: 2, LineOffset: 10},
			expectedLines:     nil,
			expectedExhausted: true,
		},
		// The edges a reader paging backwards walks onto in turn: the last
		// page that still holds something, the first that holds nothing, and
		// the one in between whose window reaches past the head.
		{
			name:              "When the offset stops one line short of the result it should return the first line",
			entries:           singleLineEntries(3),
			request:           JournalRequest{TailLines: 2, LineOffset: 2},
			expectedLines:     []string{"line-01"},
			expectedExhausted: true,
		},
		{
			name:              "When the offset equals the whole result it should return an empty page",
			entries:           singleLineEntries(3),
			request:           JournalRequest{TailLines: 2, LineOffset: 3},
			expectedLines:     nil,
			expectedExhausted: true,
		},
		{
			name:              "When a tail window reaches past the head it should return only the lines that are there",
			entries:           singleLineEntries(4),
			request:           JournalRequest{TailLines: 3, LineOffset: 2},
			expectedLines:     []string{"line-01", "line-02"},
			expectedExhausted: true,
		},
		{
			name:              "When a head offset equals the whole result it should return an empty page",
			entries:           singleLineEntries(3),
			request:           JournalRequest{LineOffset: 3},
			expectedLines:     nil,
			expectedExhausted: true,
		},
		{
			name:    "When entries render to several lines each it should count rendered lines and not entries",
			entries: multiLineEntries(4, 3),
			request: JournalRequest{TailLines: 4},
			expectedLines: []string{
				"entry-03/line-3",
				"entry-04/line-1", "entry-04/line-2", "entry-04/line-3",
			},
		},
		{
			name:    "When the window boundary falls inside an entry's rendered block it should cut at the line boundary",
			entries: multiLineEntries(4, 3),
			request: JournalRequest{TailLines: 2, LineOffset: 3},
			expectedLines: []string{
				"entry-03/line-2", "entry-03/line-3",
			},
		},
		{
			name:    "When a blank line sits inside an entry's block it should be counted as a line",
			entries: []fakeEntry{{text: "head\n\ntail", match: true}},
			request: JournalRequest{TailLines: 2},
			expectedLines: []string{
				"", "tail",
			},
		},
		{
			name:          "When tailLines is absent it should return the whole filtered result from the head offset",
			entries:       singleLineEntries(4),
			request:       JournalRequest{LineOffset: 2},
			expectedLines: []string{"line-03", "line-04"},
			// No entry budget is involved, so the scan is complete by
			// construction.
			expectedExhausted: true,
		},
		{
			name:              "When neither tailLines nor lineOffset is given it should return the whole filtered result",
			entries:           singleLineEntries(3),
			request:           JournalRequest{},
			expectedLines:     []string{"line-01", "line-02", "line-03"},
			expectedExhausted: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			fake := &fakeJournal{entries: tc.entries}
			j := newJournalUnderTest(t, fake)

			snapshot, err := j.Snapshot(context.Background(), tc.request)
			require.NoError(err)
			require.Equal(tc.expectedLines, snapshot.Lines)
			require.Equal(tc.expectedExhausted, snapshot.Exhausted)
			if tc.request.TailLines > 0 {
				require.LessOrEqual(int64(len(snapshot.Lines)), tc.request.TailLines,
					"a successful page must never exceed tailLines")
			}
		})
	}
}

func TestJournalSnapshotLineCap(t *testing.T) {
	testCases := []struct {
		name              string
		entries           []fakeEntry
		request           JournalRequest
		expectedLines     []string
		expectedTruncated bool
		expectedExhausted bool
	}{
		{
			name:              "When tailLines exceeds the cap it should return the cap's worth ending where the caller asked",
			entries:           singleLineEntries(10),
			request:           JournalRequest{TailLines: 8, MaxLines: 3},
			expectedLines:     []string{"line-08", "line-09", "line-10"},
			expectedTruncated: true,
		},
		{
			name:              "When the cap and an offset combine it should keep the offset's end and lose the oldest lines",
			entries:           singleLineEntries(10),
			request:           JournalRequest{TailLines: 8, LineOffset: 2, MaxLines: 3},
			expectedLines:     []string{"line-06", "line-07", "line-08"},
			expectedTruncated: true,
		},
		{
			name:          "When tailLines equals the cap it should not report truncation for getting exactly what was asked for",
			entries:       singleLineEntries(10),
			request:       JournalRequest{TailLines: 3, MaxLines: 3},
			expectedLines: []string{"line-08", "line-09", "line-10"},
		},
		{
			name:          "When tailLines is below the cap it should be unaffected by it",
			entries:       singleLineEntries(10),
			request:       JournalRequest{TailLines: 2, MaxLines: 5},
			expectedLines: []string{"line-09", "line-10"},
		},
		{
			// The distinction the probe line exists for: the cap was in force
			// and the page is shorter than the request, yet nothing was cut.
			name:              "When the result is shorter than the cap it should report exhaustion and not truncation",
			entries:           singleLineEntries(2),
			request:           JournalRequest{TailLines: 8, MaxLines: 5},
			expectedLines:     []string{"line-01", "line-02"},
			expectedExhausted: true,
		},
		{
			name:              "When the result is exactly the cap it should not report truncation",
			entries:           singleLineEntries(3),
			request:           JournalRequest{TailLines: 8, MaxLines: 3},
			expectedLines:     []string{"line-01", "line-02", "line-03"},
			expectedExhausted: true,
		},
		{
			name:              "When one line sits beyond the cap it should report truncation",
			entries:           singleLineEntries(4),
			request:           JournalRequest{TailLines: 8, MaxLines: 3},
			expectedLines:     []string{"line-02", "line-03", "line-04"},
			expectedTruncated: true,
		},
		{
			name:              "When there is no tailLines the cap should take the head of the result",
			entries:           singleLineEntries(10),
			request:           JournalRequest{MaxLines: 3},
			expectedLines:     []string{"line-01", "line-02", "line-03"},
			expectedTruncated: true,
			// The whole filtered result was collected to find its head, so
			// the scan is complete whatever the cap then removed.
			expectedExhausted: true,
		},
		{
			name:              "When a head-relative offset precedes the cap it should skip first and cap second",
			entries:           singleLineEntries(10),
			request:           JournalRequest{LineOffset: 6, MaxLines: 2},
			expectedLines:     []string{"line-07", "line-08"},
			expectedTruncated: true,
			expectedExhausted: true,
		},
		{
			name:              "When a head-relative offset leaves less than the cap it should not report truncation",
			entries:           singleLineEntries(10),
			request:           JournalRequest{LineOffset: 9, MaxLines: 5},
			expectedLines:     []string{"line-10"},
			expectedExhausted: true,
		},
		{
			name:              "When entries render to several lines each the cap should count rendered lines and not entries",
			entries:           multiLineEntries(6, 3),
			request:           JournalRequest{TailLines: 10, MaxLines: 4},
			expectedLines:     []string{"entry-05/line-3", "entry-06/line-1", "entry-06/line-2", "entry-06/line-3"},
			expectedTruncated: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			j := newJournalUnderTest(t, &fakeJournal{entries: tc.entries})

			snapshot, err := j.Snapshot(context.Background(), tc.request)
			require.NoError(err)
			require.Equal(tc.expectedLines, snapshot.Lines)
			require.Equal(tc.expectedTruncated, snapshot.Truncated)
			require.Equal(tc.expectedExhausted, snapshot.Exhausted)
			require.LessOrEqual(int64(len(snapshot.Lines)), tc.request.MaxLines,
				"a page must never exceed the line cap")
		})
	}
}

func TestJournalSnapshotLineCapBoundsTheScan(t *testing.T) {
	require := require.New(t)

	// The cap narrows the window before the scan, so a request for far more
	// lines than the deployment returns must not send journalctl looking for
	// them. One probe line beyond the capped window is all the extra work the
	// truncation decision is allowed to cost.
	fake := &fakeJournal{entries: singleLineEntries(5000)}
	j := newJournalUnderTest(t, fake)

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 5000, MaxLines: 10})
	require.NoError(err)
	require.Len(snapshot.Lines, 10)
	require.True(snapshot.Truncated)
	require.Equal([]int64{11}, fake.budgets,
		"the entry budget must cover the capped window and the probe line, and nothing more")
}

func TestJournalSnapshotRejectsANegativeLineCap(t *testing.T) {
	j := newJournalUnderTest(t, &fakeJournal{entries: singleLineEntries(3)})

	_, err := j.Snapshot(context.Background(), JournalRequest{MaxLines: -1})
	require.ErrorIs(t, err, errors.ErrLogInvalidParameters)
}

func TestJournalSnapshotCollectsConservatively(t *testing.T) {
	require := require.New(t)

	// 40 entries of 4 rendered lines each, with the entry budget applied after
	// the filters. An entry renders to at least one line, so a budget of
	// tailLines already covers the window and one round suffices -- no round
	// trip is spent on a widening step that cannot be needed.
	fake := &fakeJournal{entries: multiLineEntries(40, 4)}
	j := newJournalUnderTest(t, fake)

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 20})
	require.NoError(err)
	require.Len(snapshot.Lines, 20)
	require.Equal([]int64{20}, fake.budgets)
	require.Equal("entry-36/line-1", snapshot.Lines[0])
	require.Equal("entry-40/line-4", snapshot.Lines[19])
}

func TestJournalSnapshotWideningConverges(t *testing.T) {
	require := require.New(t)

	// A window larger than the entry cap: the first round deliberately opens
	// below the cap, so with two rendered lines per entry it comes back with
	// more lines than its budget but fewer than the window needs. That is the
	// one shape that has to widen, and it must converge and strictly increase.
	fake := &fakeJournal{entries: multiLineEntries(200, 2)}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(64))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 100})
	require.NoError(err)
	require.Len(snapshot.Lines, 100)
	require.False(snapshot.Exhausted)
	require.Equal("entry-151/line-1", snapshot.Lines[0])
	require.Equal("entry-200/line-2", snapshot.Lines[99])

	require.Equal([]int64{32, 64}, fake.budgets, "open below the cap, then reach it")
	for i := 1; i < len(fake.budgets); i++ {
		require.Greater(fake.budgets[i], fake.budgets[i-1], "each round must widen")
	}
}

func TestJournalSnapshotWideningWithMultiLineEntries(t *testing.T) {
	require := require.New(t)

	// 100 entries of which every tenth matches, each rendering to three lines,
	// so the entry budget and the rendered line count disagree. The window
	// still has to come out line-exact.
	fake := &fakeJournal{entries: sparseEntries(100, 10, 3)}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(1024))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 7, LineOffset: 2})
	require.NoError(err)
	require.Len(snapshot.Lines, 7)

	// Ten matching entries render to 30 lines. Dropping the trailing 2 and
	// taking the last 7 ends part-way through entry 100's block, and that
	// block is neither re-rendered nor padded out.
	require.Equal([]string{
		"match-080/line-1", "match-080/line-2", "match-080/line-3",
		"match-090/line-1", "match-090/line-2", "match-090/line-3",
		"match-100/line-1",
	}, snapshot.Lines)
	require.Equal([]int64{9}, fake.budgets,
		"an entry renders to at least one line, so a budget of tailLines+lineOffset already covers the window")
}

func TestJournalSnapshotFailsRatherThanReturningAShortPage(t *testing.T) {
	require := require.New(t)

	// The journal holds far more than the window needs, but the entry budget
	// is capped below what would fill it. Returning the lines collected so far
	// would be a short page presented as success, so this must fail.
	fake := &fakeJournal{entries: multiLineEntries(500, 1)}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(8))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 100})
	require.ErrorIs(err, errors.ErrLogScanIncomplete)
	require.Nil(snapshot)
}

func TestJournalSnapshotExhaustedResultLargerThanTheEntryCap(t *testing.T) {
	require := require.New(t)

	// The window asked for is larger than the entry cap, and the journal holds
	// far less than either. The scan must still recognise an exhausted result
	// rather than fail: opening at the cap would leave the short round
	// undecidable, so the first round deliberately stays below it.
	fake := &fakeJournal{entries: singleLineEntries(3)}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(8))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 100})
	require.NoError(err)
	require.True(snapshot.Exhausted)
	require.Equal([]string{"line-01", "line-02", "line-03"}, snapshot.Lines)
	require.Equal([]int64{4}, fake.budgets,
		"three entries against a budget of four already prove the result exhausted")
}

func TestJournalSnapshotExhaustionWhileTheJournalGrows(t *testing.T) {
	require := require.New(t)

	// The filtered result is exhausted at 3 entries, but a new entry lands
	// before the round runs. Fewer rendered lines than the entry budget is
	// proof regardless: journalctl had no more entries to give, whether or
	// not the journal is still being written to.
	fake := &fakeJournal{
		entries: singleLineEntries(3),
		onCall: func(f *fakeJournal, call int) {
			f.entries = append(f.entries, fakeEntry{
				text:  fmt.Sprintf("appended-%d", call),
				match: true,
				at:    entryTime(100 + call),
			})
		},
	}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(64))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 50})
	require.NoError(err)
	require.True(snapshot.Exhausted)
	require.Equal("line-01", snapshot.Lines[0])
	require.Equal([]string{"line-01", "line-02", "line-03", "appended-1"}, snapshot.Lines)
	require.Len(fake.budgets, 1, "one invocation settles it; the page is drawn from that one invocation")
}

// TestJournalSnapshotAppendsCannotFakeExhaustion is the regression for the
// defect that a comparison of rendered text is not proof of having reached the
// oldest matching entry.
//
// Every entry here renders to the same two lines, the caller asked for an
// upper bound in the future, and more entries arrive while the scan runs --
// so the oldest rendered line is unchanged from round to round while the
// budget is still what is limiting the result. Reading that as end-of-data
// returns a short page as a success. The scan must reach its entry cap and say
// so instead.
func TestJournalSnapshotAppendsCannotFakeExhaustion(t *testing.T) {
	require := require.New(t)

	future := time.Now().Add(time.Hour)
	fake := &fakeJournal{
		entries: repeatedEntries(500, 2),
		onCall: func(f *fakeJournal, call int) {
			f.entries = append(f.entries, repeatedEntries(3, 2)...)
		},
	}
	j := newJournalUnderTest(t, fake, WithMaxEntryBudget(8))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{
		TailLines: 100,
		UntilTime: &future,
	})
	require.ErrorIs(err, errors.ErrLogScanIncomplete)
	require.Nil(snapshot, "a page that cannot be proven complete is never returned as one")

	// The future bound was clamped to the scan start rather than passed
	// through, so it never reached journalctl to widen the result past now.
	require.NotEmpty(fake.args)
	for _, args := range fake.args {
		require.NotContains(args, "--until", "a future upper bound must not reach journalctl")
	}
}

// TestJournalSnapshotRepeatedTextIsNotEntryIdentity covers the other half: the
// same byte-identical rendering, but this time the result really is exhausted.
// The decision is made from the entry budget alone, in one invocation.
func TestJournalSnapshotRepeatedTextIsNotEntryIdentity(t *testing.T) {
	require := require.New(t)

	fake := &fakeJournal{entries: repeatedEntries(3, 1)}
	j := newJournalUnderTest(t, fake)

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 10})
	require.NoError(err)
	require.True(snapshot.Exhausted)
	require.Equal([]string{"duplicate/line-1", "duplicate/line-1", "duplicate/line-1"}, snapshot.Lines)
	require.Equal([]int64{10}, fake.budgets, "the count settles it without a second round")
}

// TestJournalSnapshotEntryCapBoundary pins the exact line between an exhausted
// result and one the cap cut off.
func TestJournalSnapshotEntryCapBoundary(t *testing.T) {
	testCases := []struct {
		name            string
		entries         int
		expectedLines   int
		expectedBudgets []int64
		expectedError   bool
	}{
		{
			name:            "When the result is one entry short of the cap it should be exhausted",
			entries:         7,
			expectedLines:   7,
			expectedBudgets: []int64{4, 8},
		},
		{
			name:            "When the result exactly fills the cap it should fail rather than look exhausted",
			entries:         8,
			expectedBudgets: []int64{4, 8},
			expectedError:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			fake := &fakeJournal{entries: singleLineEntries(tc.entries)}
			j := newJournalUnderTest(t, fake, WithMaxEntryBudget(8))

			snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 100})
			require.Equal(tc.expectedBudgets, fake.budgets)
			if tc.expectedError {
				require.ErrorIs(err, errors.ErrLogScanIncomplete)
				require.Nil(snapshot)
				return
			}
			require.NoError(err)
			require.True(snapshot.Exhausted)
			require.Len(snapshot.Lines, tc.expectedLines)
		})
	}
}

// TestJournalSnapshotLineCeiling covers the second working-buffer ceiling: the
// one on how many logical lines a rendered candidate set is split into.
func TestJournalSnapshotLineCeiling(t *testing.T) {
	require := require.New(t)

	fake := &fakeJournal{entries: singleLineEntries(64)}
	j := newJournalUnderTest(t, fake, WithMaxLines(32))

	_, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 64})
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
}

func TestJournalSnapshotScanBudget(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(ctx context.Context, _, _ string, _ []string, _ int, _ ...string) (string, string, int) {
			<-ctx.Done()
			return "", ctx.Err().Error(), 124
		})

	j := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")),
		WithScanBudget(50*time.Millisecond))

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 10})
	require.ErrorIs(err, errors.ErrLogScanIncomplete)
	require.Nil(snapshot)
}

func TestJournalSnapshotCallerCancellationIsNotAScanTimeout(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx, cancel := context.WithCancel(context.Background())

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(execCtx context.Context, _, _ string, _ []string, _ int, _ ...string) (string, string, int) {
			cancel()
			<-execCtx.Done()
			return "", "context canceled", 124
		})

	j := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")))

	_, err := j.Snapshot(ctx, JournalRequest{TailLines: 10})
	require.Error(err)
	require.NotErrorIs(err, errors.ErrLogScanIncomplete)
}

func TestJournalSnapshotFilterArguments(t *testing.T) {
	require := require.New(t)

	since := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

	fake := &fakeJournal{entries: singleLineEntries(2)}
	j := newJournalUnderTest(t, fake)

	_, err := j.Snapshot(context.Background(), JournalRequest{
		Units:     []string{"flightctl-agent.service", "fctl-*.service"},
		Priority:  client.JournalPriorityWarning,
		Boot:      client.JournalBootCurrent,
		SinceTime: &since,
		UntilTime: &until,
		TailLines: 1,
	})
	require.NoError(err)
	require.Len(fake.args, 1)
	// A time-bounded request is read complete: the bounds go to journalctl and
	// the entry budget does not, because -n does not select the newest N once
	// a time bound is present.
	require.Equal([]string{
		"--no-pager", "--quiet", "-o", "short",
		"-u", "flightctl-agent.service",
		"-u", "fctl-*.service",
		"-p", "4",
		"-b", "0",
		"--since", "2026-11-17 09:00:00.000000 UTC",
		"--until", "2026-11-17 10:00:00.000000 UTC",
	}, fake.args[0])
}

func TestJournalSnapshotHeadRelativeFormPassesNoEntryBudget(t *testing.T) {
	require := require.New(t)

	fake := &fakeJournal{entries: singleLineEntries(5)}
	j := newJournalUnderTest(t, fake)

	_, err := j.Snapshot(context.Background(), JournalRequest{LineOffset: 1})
	require.NoError(err)
	require.Equal([]int64{0}, fake.budgets)
	require.NotContains(fake.args[0], "-n")
	require.Contains(fake.args[0], "--until", "the head-relative read pins its newest edge at the scan start")
}

// TestJournalSnapshotTimeBoundShapes pins which arguments each request shape
// may emit. Every case is a constraint checked against systemd 252 and 257:
// an entry budget means no time bound, and a time bound means no entry budget.
func TestJournalSnapshotTimeBoundShapes(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)

	testCases := []struct {
		name           string
		request        JournalRequest
		expectBudget   bool
		expectSince    bool
		expectUntil    bool
		expectExausted bool
	}{
		{
			name:         "When a tail window carries no time bound it should use an entry budget and no bounds",
			request:      JournalRequest{TailLines: 2},
			expectBudget: true,
		},
		{
			name:         "When a tail window carries a future upper bound it should clamp it away and keep the entry budget",
			request:      JournalRequest{TailLines: 2, UntilTime: &future},
			expectBudget: true,
		},
		{
			name:           "When a tail window carries a past upper bound it should emit the bound and drop the entry budget",
			request:        JournalRequest{TailLines: 2, UntilTime: &past},
			expectUntil:    true,
			expectExausted: true,
		},
		{
			name:           "When a tail window carries a lower bound it should emit the bounds and drop the entry budget",
			request:        JournalRequest{TailLines: 2, SinceTime: &past},
			expectSince:    true,
			expectUntil:    true,
			expectExausted: true,
		},
		{
			name:           "When a tail window carries a relative lower bound it should emit the bounds and drop the entry budget",
			request:        JournalRequest{TailLines: 2, SinceSeconds: 3600},
			expectSince:    true,
			expectUntil:    true,
			expectExausted: true,
		},
		{
			name: "When a relative lower bound is longer than any representable instant it should be unbounded rather than overflow",
			// An overflowing subtraction would land in the future and return
			// nothing at all; an unbounded lower edge is what the window asks
			// for anyway, and leaves the tail shape usable.
			request:      JournalRequest{TailLines: 2, SinceSeconds: math.MaxInt64},
			expectBudget: true,
		},
		{
			name:           "When the window is head-relative it should emit the pinned upper bound and no entry budget",
			request:        JournalRequest{LineOffset: 1},
			expectUntil:    true,
			expectExausted: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			fake := &fakeJournal{entries: singleLineEntries(5)}
			j := newJournalUnderTest(t, fake)

			snapshot, err := j.Snapshot(context.Background(), tc.request)
			require.NoError(err)
			require.Len(fake.args, 1)
			args := fake.args[0]

			if tc.expectBudget {
				require.Contains(args, "-n")
			} else {
				require.NotContains(args, "-n")
			}
			if tc.expectSince {
				require.Contains(args, "--since")
			} else {
				require.NotContains(args, "--since")
			}
			if tc.expectUntil {
				require.Contains(args, "--until")
			} else {
				require.NotContains(args, "--until")
			}
			if tc.expectExausted {
				require.True(snapshot.Exhausted, "a complete bounded read has reached the start by construction")
			}
		})
	}
}

// TestJournalSnapshotRelativeWindowIsResolvedToAnInstant is the regression for
// the sliding lower edge: journalctl re-evaluates "N seconds ago" against the
// wall clock on every invocation, so the bound has to be resolved to an
// instant by the caller, once, before any invocation runs.
func TestJournalSnapshotRelativeWindowIsResolvedToAnInstant(t *testing.T) {
	require := require.New(t)

	const window = 3600
	before := time.Now()
	fake := &fakeJournal{entries: singleLineEntries(5)}
	j := newJournalUnderTest(t, fake)

	_, err := j.Snapshot(context.Background(), JournalRequest{TailLines: 2, SinceSeconds: window})
	require.NoError(err)
	after := time.Now()

	require.Len(fake.args, 1)
	since, ok := timeArg(fake.args[0], "--since")
	require.True(ok, "the lower bound must be an absolute microsecond timestamp, not a relative expression: %v", fake.args[0])

	// Resolved against an instant inside the call, so it sits in the window
	// the call itself spans -- never re-derived later from a moved clock.
	require.False(since.Before(before.Add(-window * time.Second).Add(-time.Second)))
	require.False(since.After(after.Add(-window * time.Second)))

	until, ok := timeArg(fake.args[0], "--until")
	require.True(ok)
	require.Equal(window*time.Second, until.Sub(since).Round(time.Second),
		"both edges come from the same reference instant")
}

func TestJournalSnapshotEmptyTimeInterval(t *testing.T) {
	require := require.New(t)

	// Both bounds fall inside one microsecond: rounding the lower bound up and
	// the upper bound down crosses them over, so no representable tick is in
	// range. That is an empty success, and the device is never asked.
	since := time.Date(2026, 11, 17, 9, 0, 0, 1_500, time.UTC)
	until := time.Date(2026, 11, 17, 9, 0, 0, 1_900, time.UTC)

	fake := &fakeJournal{entries: singleLineEntries(5)}
	j := newJournalUnderTest(t, fake)

	snapshot, err := j.Snapshot(context.Background(), JournalRequest{
		SinceTime: &since,
		UntilTime: &until,
		TailLines: 10,
	})
	require.NoError(err)
	require.Empty(snapshot.Lines)
	require.True(snapshot.Exhausted)
	require.Empty(fake.budgets, "no journalctl invocation should have been made")
}

func TestJournalSnapshotBootUnavailable(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		Return("", "Data from the specified boot (-1) is not available: No such boot ID in journal", 1)

	j := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")))

	_, err := j.Snapshot(context.Background(), JournalRequest{Boot: client.JournalBootPrevious, TailLines: 10})
	require.ErrorIs(err, errors.ErrLogBootUnavailable)
}

func TestJournalRequestValidation(t *testing.T) {
	now := time.Now()

	testCases := []struct {
		name          string
		request       JournalRequest
		expectedError bool
	}{
		{
			name:    "When no filter is set it should be accepted",
			request: JournalRequest{},
		},
		{
			name:    "When a wildcard unit pattern is used it should be accepted",
			request: JournalRequest{Units: []string{"fctl-alpha.service", "fctl-?eta.service", "fctl-*.service"}},
		},
		{
			name:          "When a unit pattern uses a character class it should be rejected",
			request:       JournalRequest{Units: []string{"fctl-[ab]*.service"}},
			expectedError: true,
		},
		{
			name:          "When a unit pattern carries a shell command it should be rejected",
			request:       JournalRequest{Units: []string{"x; touch /tmp/x"}},
			expectedError: true,
		},
		{
			name:          "When the priority is not one this API defines it should be rejected",
			request:       JournalRequest{Priority: "err"},
			expectedError: true,
		},
		{
			name:          "When the boot selector is not one this API defines it should be rejected",
			request:       JournalRequest{Boot: "all"},
			expectedError: true,
		},
		{
			name:          "When sinceSeconds and sinceTime are both set it should be rejected rather than resolved by precedence",
			request:       JournalRequest{SinceSeconds: 60, SinceTime: &now},
			expectedError: true,
		},
		{
			name:    "When only sinceSeconds is set it should be accepted",
			request: JournalRequest{SinceSeconds: 60},
		},
		{
			name:    "When only sinceTime is set it should be accepted",
			request: JournalRequest{SinceTime: &now},
		},
		{
			name:          "When tailLines is negative it should be rejected",
			request:       JournalRequest{TailLines: -1},
			expectedError: true,
		},
		{
			name:          "When lineOffset is negative it should be rejected",
			request:       JournalRequest{LineOffset: -1},
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			err := tc.request.Validate()
			if tc.expectedError {
				require.ErrorIs(err, errors.ErrLogInvalidParameters)
				return
			}
			require.NoError(err)
		})
	}
}

func TestJournalSnapshotRejectsInvalidRequestWithoutTouchingTheDevice(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// No call is expected: a rejected request starts no source work.
	mockExec := executer.NewMockExecuter(ctrl)
	j := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")))

	_, err := j.Snapshot(context.Background(), JournalRequest{Units: []string{"fctl-[ab]*.service"}})
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestJournalSnapshotRejectsWindowOverflow(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockExec := executer.NewMockExecuter(ctrl)
	j := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(mockExec, v1beta1.Username("")))

	// No journalctl invocation is expected: the window cannot be expressed, so
	// no entry budget can be chosen for it.
	_, err := j.Snapshot(context.Background(), JournalRequest{
		TailLines:  math.MaxInt64,
		LineOffset: 1,
	})
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}
