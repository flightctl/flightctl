package logs

import (
	"context"
	"os/exec"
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

// followExecuter answers the backlog scan from a script and runs the live read
// as a real child process driven by a shell fixture, so the pipe, the pump and
// the reap are the production ones.
type followExecuter struct {
	recordingExecuter
	liveScript string
	liveArgs   [][]string
}

func (e *followExecuter) CommandContext(ctx context.Context, _ string, args ...string) *exec.Cmd {
	e.liveArgs = append(e.liveArgs, args)
	return executer.NewCommonExecuter().CommandContext(ctx, "/bin/sh", "-c", e.liveScript)
}

func newFollowJournal(t *testing.T, liveScript string, replies ...reply) (*Journal, *followExecuter) {
	t.Helper()
	exec := &followExecuter{recordingExecuter: recordingExecuter{replies: replies}, liveScript: liveScript}
	return NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername)), exec
}

func runJournalFollow(t *testing.T, j *Journal, req JournalRequest, sink *streamCollector) (context.CancelFunc, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- j.Follow(ctx, req, sink.sink) }()
	return cancel, func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("journal follow did not stop")
			return nil
		}
	}
}

func TestJournalFollowRefusesWithoutFollow(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t, "true")

	err := journal.Follow(t.Context(), JournalRequest{}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestJournalFollowRefusesWithoutASink(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t, "true")

	err := journal.Follow(t.Context(), JournalRequest{Follow: true}, nil)
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestJournalFollowEmitsBacklogThenLive(t *testing.T) {
	require := require.New(t)
	journal, exec := newFollowJournal(t,
		"printf 'live one\\n'; sleep 30",
		reply{stdout: "old one\nold two\n-- cursor: s=abc;i=1\n"},
	)

	sink := &streamCollector{}
	_, stop := runJournalFollow(t, journal, JournalRequest{Follow: true}, sink)

	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "live one") })

	require.Contains(sink.content(), "old one\nold two\n")
	require.True(backlogComplete(sink.snapshot()))
	require.NotContains(sink.content(), "-- cursor:", "when a cursor is reported it should never be content")

	require.Len(exec.liveArgs, 1)
	live := strings.Join(exec.liveArgs[0], " ")
	require.Contains(live, "--after-cursor=s=abc;i=1")
	require.Contains(live, "-n all")
	require.Contains(live, "-f")

	require.ErrorIs(stop(), context.Canceled)
}

func TestJournalFollowRefusesABacklogWithNoCursor(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t, "sleep 30", reply{stdout: "old one\n"})

	err := journal.Follow(t.Context(), JournalRequest{Follow: true}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogCursorLost)
}

func TestJournalFollowStartsLiveWhenTheBacklogIsEmpty(t *testing.T) {
	require := require.New(t)
	journal, exec := newFollowJournal(t, "printf 'live\\n'; sleep 30", reply{stdout: ""})

	sink := &streamCollector{}
	_, stop := runJournalFollow(t, journal, JournalRequest{Follow: true}, sink)
	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "live") })

	require.True(backlogComplete(sink.snapshot()),
		"when the backlog is empty the transition should still be announced")
	require.Len(exec.liveArgs, 1)
	require.NotContains(strings.Join(exec.liveArgs[0], " "), "--after-cursor",
		"when nothing matched there is no cursor to resume after")
	require.ErrorIs(stop(), context.Canceled)
}

func TestJournalFollowStopsAtTheLineCap(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t,
		"printf 'live one\\nlive two\\nlive three\\n'; sleep 30",
		reply{stdout: "old one\n-- cursor: s=abc\n"},
	)

	sink := &streamCollector{}
	done := make(chan error, 1)
	go func() { done <- journal.Follow(t.Context(), JournalRequest{Follow: true, MaxLines: 3}, sink.sink) }()

	select {
	case err := <-done:
		require.NoError(err, "when the cap is reached the session should end successfully")
	case <-time.After(10 * time.Second):
		t.Fatal("journal follow did not end at the cap")
	}

	require.Equal("old one\nlive one\nlive two\n", sink.content())
	chunks := sink.snapshot()
	require.True(chunks[len(chunks)-1].Truncated)
}

func TestJournalFollowCapInsideTheBacklogSkipsTheLivePhase(t *testing.T) {
	require := require.New(t)
	journal, exec := newFollowJournal(t, "sleep 30", reply{stdout: "one\ntwo\n-- cursor: s=abc\n"})

	sink := &streamCollector{}
	done := make(chan error, 1)
	go func() { done <- journal.Follow(t.Context(), JournalRequest{Follow: true, MaxLines: 1}, sink.sink) }()

	select {
	case err := <-done:
		require.NoError(err)
	case <-time.After(10 * time.Second):
		t.Fatal("journal follow did not end at the cap")
	}

	require.Equal("one\n", sink.content())
	require.False(backlogComplete(sink.snapshot()),
		"when the cap bit inside the backlog there should be no transition marker")
	require.Len(exec.liveArgs, 1, "the live child is started before the backlog is handed on, then stopped")
}

func TestJournalFollowReportsAStreamThatEnds(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t,
		"printf 'Failed to seek to cursor\\n' >&2; exit 1",
		reply{stdout: "old\n-- cursor: s=abc\n"},
	)

	err := journal.Follow(t.Context(), JournalRequest{Follow: true}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogCursorLost,
		"when the live read ends it should be classified, because a follow has no end of its own")
}

func TestJournalFollowReportsASilentStreamEnd(t *testing.T) {
	require := require.New(t)
	journal, _ := newFollowJournal(t, "exit 3", reply{stdout: ""})

	err := journal.Follow(t.Context(), JournalRequest{Follow: true}, func(Chunk) error { return nil })
	require.Error(err)
	require.Contains(err.Error(), "no diagnostic")
}

func TestJournalFollowWaitsWhenTheWindowHasNotArrived(t *testing.T) {
	require := require.New(t)
	future := time.Now().Add(time.Hour)
	journal, exec := newFollowJournal(t, "sleep 30")

	sink := &streamCollector{}
	_, stop := runJournalFollow(t, journal, JournalRequest{Follow: true, SinceTime: &future}, sink)
	sink.waitFor(t, backlogComplete)

	require.Empty(exec.calls, "when the lower bound is ahead there is no backlog to scan")
	require.Len(exec.liveArgs, 1)
	require.Contains(strings.Join(exec.liveArgs[0], " "), "--since")
	require.ErrorIs(stop(), context.Canceled)
}

func TestJournalFollowWaitsForeverOnAnImpossibleWindow(t *testing.T) {
	require := require.New(t)
	since := time.Now().Add(2 * time.Hour)
	until := time.Now().Add(time.Hour)
	journal, exec := newFollowJournal(t, "sleep 30")

	sink := &streamCollector{}
	_, stop := runJournalFollow(t, journal, JournalRequest{Follow: true, SinceTime: &since, UntilTime: &until}, sink)
	sink.waitFor(t, backlogComplete)

	require.Empty(exec.liveArgs, "when the window can never open nothing should be started")
	require.ErrorIs(stop(), context.Canceled)
}

func TestJournalFollowCarriesTheRequestUpperBound(t *testing.T) {
	require := require.New(t)
	until := time.Now().Add(time.Hour)
	journal, exec := newFollowJournal(t, "sleep 30", reply{stdout: "old\n-- cursor: s=abc\n"})

	sink := &streamCollector{}
	_, stop := runJournalFollow(t, journal, JournalRequest{Follow: true, UntilTime: &until}, sink)
	sink.waitFor(t, backlogComplete)

	require.Contains(strings.Join(exec.liveArgs[0], " "), "--until",
		"when the request bounds the window above the live read should honour it")
	require.ErrorIs(stop(), context.Canceled)
}

func TestJournalFollowRefusesAnOversizedLine(t *testing.T) {
	require := require.New(t)
	exec := &followExecuter{
		recordingExecuter: recordingExecuter{replies: []reply{{stdout: ""}}},
		liveScript:        "head -c 200 /dev/zero | tr '\\0' 'x'; printf '\\n'; sleep 30",
	}
	journal := NewJournal(log.NewPrefixLogger("test"), client.NewJournalctl(exec, v1beta1.RootUsername),
		WithMaxBufferBytes(64))

	err := journal.Follow(t.Context(), JournalRequest{Follow: true}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogBufferExceeded)
}

func TestBoundedBuffer(t *testing.T) {
	require := require.New(t)
	b := &boundedBuffer{limit: 4}

	n, err := b.Write([]byte("abcdefgh"))
	require.NoError(err)
	require.Equal(8, n, "when the buffer is full the writer should still be told the write completed")
	require.Equal("abcd", b.String())
}
