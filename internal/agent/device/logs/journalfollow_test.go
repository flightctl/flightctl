package logs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func ptrTime(t time.Time) *time.Time { return &t }

// cursorLine renders the control line journalctl writes for --show-cursor.
func cursorLine(cursor string) string { return client.JournalCursorPrefix + cursor + "\n" }

// followFixture drives Journal.Follow against a scripted backlog invocation and
// a live invocation whose output the test writes itself.
type followFixture struct {
	t    *testing.T
	exec *executer.MockExecuter

	mu          sync.Mutex
	backlogArgs [][]string
	liveArgs    [][]string
	chunks      []Chunk

	liveWriter *os.File
	started    chan struct{}

	done chan error
}

func newFollowFixture(t *testing.T, backlog func(ctx context.Context, args []string) (string, string, int)) *followFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	reader, writer, err := os.Pipe()
	require.NoError(t, err)

	f := &followFixture{
		t:          t,
		exec:       executer.NewMockExecuter(ctrl),
		liveWriter: writer,
		started:    make(chan struct{}),
		done:       make(chan error, 1),
	}
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})

	f.exec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string, _ string, args []string, _ int, _ ...string) (string, string, int) {
			f.mu.Lock()
			f.backlogArgs = append(f.backlogArgs, append([]string(nil), args...))
			f.mu.Unlock()
			return backlog(ctx, args)
		}).AnyTimes()

	var once sync.Once
	f.exec.EXPECT().
		CommandContext(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			f.mu.Lock()
			f.liveArgs = append(f.liveArgs, append([]string(nil), args...))
			f.mu.Unlock()
			// The live journalctl is stood in for by a relay whose input the
			// test owns, so a quiet source really is quiet and an append
			// really does arrive while the session is open.
			cmd := exec.CommandContext(ctx, "cat")
			cmd.Stdin = reader
			once.Do(func() { close(f.started) })
			return cmd
		}).AnyTimes()

	return f
}

func (f *followFixture) journal(opts ...JournalOption) *Journal {
	f.t.Helper()
	base := []JournalOption{
		WithJournalChunkBytes(minChunkBytes),
		WithJournalMaxContentBytes(DefaultMaxContentBytes),
	}
	return NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(f.exec, ""), append(base, opts...)...)
}

// start runs Follow on its own goroutine, collecting every chunk it emits.
func (f *followFixture) start(ctx context.Context, j *Journal, req JournalRequest) {
	f.t.Helper()
	go func() {
		f.done <- j.Follow(ctx, req, func(c Chunk) error {
			f.mu.Lock()
			f.chunks = append(f.chunks, c)
			f.mu.Unlock()
			return nil
		})
	}()
}

func (f *followFixture) snapshotChunks() []Chunk {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Chunk(nil), f.chunks...)
}

// content concatenates every content chunk, which is what a reader
// reconstitutes regardless of where the chunk boundaries fell.
func (f *followFixture) content() string {
	var b strings.Builder
	for _, c := range f.snapshotChunks() {
		b.WriteString(c.Content)
	}
	return b.String()
}

func (f *followFixture) markerIndex() int {
	for i, c := range f.snapshotChunks() {
		if c.BacklogComplete {
			return i
		}
	}
	return -1
}

// contentBefore returns the text emitted before the backlog marker.
func (f *followFixture) contentBefore(idx int) string {
	var b strings.Builder
	for i, c := range f.snapshotChunks() {
		if i >= idx {
			break
		}
		b.WriteString(c.Content)
	}
	return b.String()
}

func (f *followFixture) feed(lines ...string) {
	f.t.Helper()
	for _, line := range lines {
		_, err := f.liveWriter.WriteString(line + "\n")
		require.NoError(f.t, err)
	}
}

func (f *followFixture) closeLive() { _ = f.liveWriter.Close() }

func (f *followFixture) waitForContent(want string) {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return strings.Contains(f.content(), want) },
		10*time.Second, 5*time.Millisecond, "never received %q; got %q", want, f.content())
}

func (f *followFixture) waitForMarker() {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return f.markerIndex() >= 0 },
		10*time.Second, 5*time.Millisecond, "backlog marker was never emitted")
}

func (f *followFixture) waitForLiveStart() {
	f.t.Helper()
	select {
	case <-f.started:
	case <-time.After(10 * time.Second):
		f.t.Fatal("the live invocation never started")
	}
}

func (f *followFixture) wait() error {
	f.t.Helper()
	select {
	case err := <-f.done:
		return err
	case <-time.After(15 * time.Second):
		f.t.Fatal("Follow did not return")
		return nil
	}
}

func (f *followFixture) liveArgv() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(f.t, f.liveArgs, 1, "expected exactly one live invocation")
	return f.liveArgs[0]
}

func (f *followFixture) backlogArgv() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(f.t, f.backlogArgs)
	return f.backlogArgs[len(f.backlogArgs)-1]
}

func (f *followFixture) liveStarted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.liveArgs) > 0
}

func staticBacklog(out string) func(context.Context, []string) (string, string, int) {
	return func(context.Context, []string) (string, string, int) { return out, "", 0 }
}

func TestJournalFollowHandsOffFromTheBacklogCursor(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog("alpha\nbravo\n"+cursorLine("s=abc;i=7")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{Follow: true})

	f.waitForMarker()
	idx := f.markerIndex()
	require.Equal("alpha\nbravo\n", f.contentBefore(idx),
		"the backlog is everything before the marker")
	require.Equal(Chunk{BacklogComplete: true}, f.snapshotChunks()[idx],
		"the transition is announced by one empty record")

	f.feed("charlie")
	f.waitForContent("charlie\n")

	require.Equal("alpha\nbravo\ncharlie\n", f.content())
	require.NotContains(f.content(), client.JournalCursorPrefix,
		"the cursor control line is never content")

	argv := f.liveArgv()
	require.Contains(argv, "--after-cursor=s=abc;i=7")
	require.Contains(argv, "-f")
	require.Contains(argv, "all", "the live read lifts the entry budget")
	require.NotContains(argv, "--since", "a lower time bound may not accompany a cursor")

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}

func TestJournalFollowOnAnEmptyBacklogWaitsForTheFirstMatch(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog(""))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{Follow: true, Units: []string{"nothing.service"}})

	f.waitForMarker()
	require.Equal(0, f.markerIndex(),
		"the marker reports the backlog finished and the live child started, nothing about its position")
	require.Empty(f.contentBefore(0))

	argv := f.liveArgv()
	require.NotContains(strings.Join(argv, " "), "--after-cursor",
		"an empty result names no entry, so there is no cursor to resume from")
	require.Contains(argv, "all", "the live read starts at the head of the filtered set")
	require.Contains(argv, "-f")

	// The session stays open on a quiet source and delivers the first match
	// when it arrives.
	require.Never(func() bool { return len(f.snapshotChunks()) > 1 },
		200*time.Millisecond, 20*time.Millisecond, "a quiet session must emit nothing")

	f.feed("first match")
	f.waitForContent("first match\n")
	require.Equal("first match\n", f.content())

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}

func TestJournalFollowFailsWhenTheHandoffCursorIsLost(t *testing.T) {
	require := require.New(t)
	// Rendered entries with no cursor control line behind them: the handoff
	// the live read needs does not exist.
	f := newFollowFixture(t, staticBacklog("alpha\nbravo\n"))

	f.start(context.Background(), f.journal(), JournalRequest{Follow: true})

	err := f.wait()
	require.ErrorIs(err, errors.ErrLogCursorLost)
	require.Contains(err.Error(), "cursor")
	require.False(f.liveStarted(),
		"a lost handoff must not be followed by an approximate seek")
	require.Empty(f.snapshotChunks(), "nothing is emitted for a failed handoff")
}

func TestJournalFollowDoesNotDeduplicateRepeatedLines(t *testing.T) {
	require := require.New(t)
	// Lines that render to the same bytes and carry the same timestamp. The
	// source here is a relay, so this fixes what the agent does with such
	// lines -- it passes every one on -- and says nothing about how the
	// journal tells the entries behind them apart.
	f := newFollowFixture(t, staticBacklog("Nov 14 22:13:25 h u: dup\nNov 14 22:13:25 h u: dup\n"+cursorLine("s=abc;i=4")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{Follow: true})
	f.waitForMarker()
	require.Equal("Nov 14 22:13:25 h u: dup\nNov 14 22:13:25 h u: dup\n", f.contentBefore(f.markerIndex()),
		"a repeated line is content twice, never deduplicated")

	f.feed("Nov 14 22:13:25 h u: dup")
	f.waitForContent(strings.Repeat("Nov 14 22:13:25 h u: dup\n", 3))

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}

func TestJournalFollowNarrowsOnlyTheBacklogByTailLines(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog("one\ntwo\nthree\n"+cursorLine("s=abc;i=9")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{Follow: true, TailLines: 2})
	f.waitForMarker()
	require.Equal("two\nthree\n", f.contentBefore(f.markerIndex()),
		"tailLines selects within the backlog")

	f.feed("four", "five", "six")
	f.waitForContent("four\nfive\nsix\n")
	require.Equal("two\nthree\nfour\nfive\nsix\n", f.content(),
		"tailLines does not bound the live stream")

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}

func TestJournalFollowEndsAtTheLineCapAsASuccess(t *testing.T) {
	t.Run("When the cap is reached in the live phase it should end the session successfully", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		f.start(ctx, f.journal(), JournalRequest{Follow: true, MaxLines: 3})
		f.waitForMarker()
		f.feed("two", "three", "four", "five")

		require.NoError(f.wait(), "reaching the cap is a success, not a failure")
		chunks := f.snapshotChunks()
		require.True(chunks[len(chunks)-1].Truncated,
			"the cap is reported on the final content record")
		require.Equal("one\ntwo\nthree\n", f.content(), "no line beyond the cap is emitted")
	})

	t.Run("When the cap is reached inside the backlog it should not announce a live phase", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog("one\ntwo\nthree\n"+cursorLine("s=abc;i=3")))

		f.start(context.Background(), f.journal(), JournalRequest{Follow: true, MaxLines: 2})

		require.NoError(f.wait())
		require.Equal(-1, f.markerIndex(),
			"a session the cap already ended has no live phase to announce")
		require.Equal("one\ntwo\n", f.content())
		chunks := f.snapshotChunks()
		require.True(chunks[len(chunks)-1].Truncated)
	})
}

func TestJournalFollowStopsAndReapsOnCancellation(t *testing.T) {
	t.Run("When a quiet session is cancelled it should stop its source and return", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())

		f.start(ctx, f.journal(), JournalRequest{Follow: true})
		f.waitForMarker()
		f.waitForLiveStart()

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When an active session is cancelled it should stop after the content it had", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
		ctx, cancel := context.WithCancel(context.Background())

		f.start(ctx, f.journal(), JournalRequest{Follow: true})
		f.waitForMarker()
		f.feed("two")
		f.waitForContent("two\n")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When the initial scan is cancelled it should never start a live read", func(t *testing.T) {
		require := require.New(t)
		ctx, cancel := context.WithCancel(context.Background())
		f := newFollowFixture(t, func(scanCtx context.Context, _ []string) (string, string, int) {
			cancel()
			<-scanCtx.Done()
			return "", "context canceled", 1
		})

		f.start(ctx, f.journal(), JournalRequest{Follow: true})

		require.Error(f.wait())
		require.False(f.liveStarted())
		require.Empty(f.snapshotChunks())
	})
}

func TestJournalFollowReportsASourceThatEndsOnItsOwn(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{Follow: true})
	f.waitForMarker()
	// The live source closes while the caller is still waiting on it. Silence
	// is a healthy waiting condition, but an ended source is not.
	f.closeLive()

	err := f.wait()
	require.Error(err)
	require.NotErrorIs(err, context.Canceled)
}

func TestJournalFollowFreezesTheLowerBoundAndCarriesTheUpperOne(t *testing.T) {
	// A lower bound reaches the backlog resolved to an instant, and is then
	// dropped from a cursor-bearing live read because journalctl refuses the
	// two together. Nothing replaces it there: an entry recorded after the
	// cursor but stamped before the bound is emitted, which is the cost of
	// resuming by cursor and is recorded here so a later change cannot quietly
	// claim otherwise.
	for _, tc := range []struct {
		name string
		req  JournalRequest
		// asWritten is the request's own spelling of the lower bound, where
		// it has one that must not survive into the invocation. An absolute
		// bound arrives as an instant already, so it has nothing to exclude.
		asWritten string
	}{
		{
			name:      "a relative lower bound",
			req:       JournalRequest{Follow: true, SinceSeconds: 600},
			asWritten: "600",
		},
		{
			name: "an absolute lower bound",
			req:  JournalRequest{Follow: true, SinceTime: ptrTime(time.Now().Add(-10 * time.Minute).UTC())},
		},
		{
			name: "a timestamp whose fractional seconds contain 600",
			req:  JournalRequest{Follow: true, SinceTime: ptrTime(time.Date(2024, 1, 1, 12, 0, 0, 600_000_000, time.UTC))},
		},
	} {
		t.Run("When "+tc.name+" is given it should reach the backlog resolved and be dropped from a cursor-bearing live read", func(t *testing.T) {
			require := require.New(t)
			f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			f.start(ctx, f.journal(), tc.req)
			f.waitForMarker()

			// Read out of the argv elements rather than matched inside the
			// joined command line. A rendered instant is a run of digits, so
			// searching the whole line for a relative window's own digits
			// answers for whichever microsecond the clock happened to
			// produce, and fails on the ones that happen to contain them.
			backlog := f.backlogArgv()
			since, resolved := timeArg(backlog, "--since")
			require.True(resolved, "the backlog carries the resolved bound as an instant: %v", backlog)
			require.False(since.IsZero())
			if tc.asWritten != "" {
				require.NotContains(backlog, tc.asWritten,
					"a relative window reaches journalctl resolved, never as it was written")
			}

			live := f.liveArgv()
			require.Contains(live, "--after-cursor=s=abc;i=1")
			require.NotContains(live, "--since",
				"journalctl refuses a lower bound alongside a cursor, so this read carries none")

			cancel()
			require.ErrorIs(f.wait(), context.Canceled)
		})
	}

	t.Run("When no cursor is available the live read should keep the lower bound", func(t *testing.T) {
		require := require.New(t)
		// An empty backlog names no entry, so there is no cursor to conflict
		// with and the bound is filtered by journalctl as it is for a snapshot.
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		f.start(ctx, f.journal(), JournalRequest{Follow: true, SinceSeconds: 600})
		f.waitForMarker()

		live := strings.Join(f.liveArgv(), " ")
		require.NotContains(live, "--after-cursor")
		require.Contains(live, "--since", "the bound still applies where no cursor displaces it")
		require.Contains(live, "all", "the read starts at the head of the filtered set, not at now")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When no upper bound is requested the live read should carry none", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		f.start(ctx, f.journal(), JournalRequest{Follow: true})
		f.waitForMarker()

		require.NotContains(strings.Join(f.liveArgv(), " "), "--until",
			"clamping an absent upper bound to the scan start would silence the stream")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When an upper bound is requested the live read should carry it", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		until := time.Now().Add(time.Hour).UTC()
		f.start(ctx, f.journal(), JournalRequest{Follow: true, UntilTime: &until})
		f.waitForMarker()

		require.Contains(strings.Join(f.liveArgv(), " "), "--until")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When the bounds leave no representable tick it should announce and wait", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())

		since := time.Now().Add(time.Hour)
		until := time.Now().Add(-time.Hour)
		f.start(ctx, f.journal(), JournalRequest{Follow: true, SinceTime: &since, UntilTime: &until})

		f.waitForMarker()
		require.False(f.liveStarted(), "an interval that can never match opens no source")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When the lower bound is in the future it should start the live read", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())

		since := time.Now().Add(time.Hour)
		f.start(ctx, f.journal(), JournalRequest{Follow: true, SinceTime: &since})

		f.waitForMarker()
		f.waitForLiveStart()
		require.True(f.liveStarted(), "a future lower bound without an upper bound starts a live source")

		require.Contains(strings.Join(f.liveArgv(), " "), "--since",
			"the live invocation must carry the future since bound")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})

	t.Run("When the future lower bound exceeds a future upper bound it should wait", func(t *testing.T) {
		require := require.New(t)
		f := newFollowFixture(t, staticBacklog(""))
		ctx, cancel := context.WithCancel(context.Background())

		since := time.Now().Add(2 * time.Hour)
		until := time.Now().Add(time.Hour)
		f.start(ctx, f.journal(), JournalRequest{Follow: true, SinceTime: &since, UntilTime: &until})

		f.waitForMarker()
		require.False(f.liveStarted(), "a future since after a future until is genuinely impossible")

		cancel()
		require.ErrorIs(f.wait(), context.Canceled)
	})
}

func TestJournalFollowRejectsAnOffsetIntoALiveStream(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog(""))

	f.start(context.Background(), f.journal(), JournalRequest{Follow: true, LineOffset: 0 + 1})
	require.ErrorIs(f.wait(), errors.ErrLogInvalidParameters)
	require.False(f.liveStarted())
}

func TestJournalFollowFailsWhenTheResponseCeilingIsReached(t *testing.T) {
	require := require.New(t)
	line := strings.Repeat("x", 64)
	f := newFollowFixture(t, staticBacklog(line+"\n"+cursorLine("s=abc;i=1")))

	j := f.journal(WithJournalMaxContentBytes(16))
	f.start(context.Background(), j, JournalRequest{Follow: true})

	require.ErrorIs(f.wait(), errors.ErrLogBufferExceeded)
}

func TestJournalFollowBacklogUsesTheScanBudget(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, func(scanCtx context.Context, _ []string) (string, string, int) {
		// Never answer. The budget below is what ends this, exactly as the
		// bounded executer ends a journalctl that outlasts its context.
		<-scanCtx.Done()
		return "", "context canceled", 1
	})

	j := f.journal(WithScanBudget(50 * time.Millisecond))
	start := time.Now()
	f.start(context.Background(), j, JournalRequest{Follow: true})

	err := f.wait()
	require.ErrorIs(err, errors.ErrLogScanIncomplete,
		"the initial scan is bounded and fails loudly rather than returning a short backlog")
	require.Less(time.Since(start), 2*time.Second)
	require.False(f.liveStarted())
}

func TestJournalFollowDoesNotCarryTheScanBudgetIntoTheLivePhase(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	j := f.journal(WithScanBudget(100 * time.Millisecond))
	f.start(ctx, j, JournalRequest{Follow: true})
	f.waitForMarker()

	// Well past the scan budget, the session is still open and still delivering.
	time.Sleep(400 * time.Millisecond)
	f.feed("late")
	f.waitForContent("late\n")

	select {
	case err := <-f.done:
		require.Fail(fmt.Sprintf("the session ended on its own: %v", err))
	default:
	}

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}

// argValues returns the value that follows each occurrence of flag, so a
// repeated filter is read as the list it is rather than matched inside the
// joined command line.
func argValues(argv []string, flag string) []string {
	var values []string
	for i, arg := range argv {
		if arg == flag && i+1 < len(argv) {
			values = append(values, argv[i+1])
		}
	}
	return values
}

// TestJournalFollowCarriesTheMatchFiltersIntoBothPhases checks that what the
// caller asked to match reaches the live read and not only the backlog.
//
// The two phases are separate invocations built by separate code: the backlog
// adds bounds and a cursor request, the live read adds the cursor, -n all and
// -f. Only the backlog's filters were ever asserted, and only on the snapshot
// path. A live read that dropped a unit, a priority or a boot selector would
// have gone on delivering -- just delivering more than the caller asked for,
// which is the failure mode worth catching, because nothing downstream
// filters again.
func TestJournalFollowCarriesTheMatchFiltersIntoBothPhases(t *testing.T) {
	require := require.New(t)
	f := newFollowFixture(t, staticBacklog("one\n"+cursorLine("s=abc;i=1")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f.start(ctx, f.journal(), JournalRequest{
		Follow:   true,
		Units:    []string{"flightctl-agent.service", "fctl-*.service"},
		Priority: client.JournalPriorityWarning,
		Boot:     client.JournalBootCurrent,
	})
	f.waitForMarker()
	f.waitForLiveStart()

	for phase, argv := range map[string][]string{
		"backlog": f.backlogArgv(),
		"live":    f.liveArgv(),
	} {
		require.Equal([]string{"flightctl-agent.service", "fctl-*.service"}, argValues(argv, "-u"),
			"the %s read matches the units the caller asked for, in order and one argument each", phase)
		require.Equal([]string{"4"}, argValues(argv, "-p"),
			"the %s read carries the requested severity", phase)
		require.Equal([]string{"0"}, argValues(argv, "-b"),
			"the %s read carries the requested boot", phase)
	}

	// The live read is a follow resuming from the backlog's cursor, which is
	// what makes it the second invocation rather than a repeat of the first.
	live := f.liveArgv()
	require.Contains(live, "-f")
	require.Contains(live, "--after-cursor=s=abc;i=1")

	cancel()
	require.ErrorIs(f.wait(), context.Canceled)
}
