package logs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
)

// streamCollector records chunks from a live session and lets a test wait for
// content to arrive without sleeping for a fixed period.
type streamCollector struct {
	mu     sync.Mutex
	chunks []Chunk
}

func (c *streamCollector) sink(chunk Chunk) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chunks = append(c.chunks, chunk)
	return nil
}

func (c *streamCollector) snapshot() []Chunk {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Chunk{}, c.chunks...)
}

func (c *streamCollector) content() string {
	var b strings.Builder
	for _, chunk := range c.snapshot() {
		b.WriteString(chunk.Content)
	}
	return b.String()
}

func (c *streamCollector) waitFor(t *testing.T, predicate func([]Chunk) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if predicate(c.snapshot()) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting; chunks so far: %#v", c.snapshot())
}

func backlogComplete(chunks []Chunk) bool {
	for _, chunk := range chunks {
		if chunk.BacklogComplete {
			return true
		}
	}
	return false
}

func contentOf(chunks []Chunk) string {
	var b strings.Builder
	for _, chunk := range chunks {
		b.WriteString(chunk.Content)
	}
	return b.String()
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	_, err = fh.WriteString(text)
	require.NoError(t, err)
	require.NoError(t, fh.Close())
}

// runFollow starts a follow in the background and returns a stop function that
// waits for it to finish.
func runFollow(t *testing.T, f *File, req FileRequest, sink *streamCollector) (context.CancelFunc, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.follow(ctx, req, sink.sink) }()
	return cancel, func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("follow did not stop")
			return nil
		}
	}
}

func TestFollowEmitsBacklogThenLiveContent(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "old one\nold two\n")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)

	sink.waitFor(t, backlogComplete)
	require.Equal("old one\nold two\n", sink.content(), "when the backlog ends its content should already be delivered")

	appendTo(t, path, "new one\n")
	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "new one") })

	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowEmitsTheMarkerWhenTheBacklogIsEmpty(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)

	sink.waitFor(t, backlogComplete)
	require.Equal("", sink.content())
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowHonoursTheBacklogTail(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "one\ntwo\nthree\n")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true, TailLines: 2}, sink)

	sink.waitFor(t, backlogComplete)
	require.Equal("two\nthree\n", sink.content())
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowStopsAtTheLineCap(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "one\ntwo\n")

	sink := &streamCollector{}
	done := make(chan error, 1)
	go func() { done <- f.follow(t.Context(), FileRequest{Path: path, Follow: true, MaxLines: 1}, sink.sink) }()

	select {
	case err := <-done:
		require.NoError(err, "when the cap is reached the session should end successfully")
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not end at the cap")
	}

	chunks := sink.snapshot()
	require.Equal("one\n", contentOf(chunks))
	require.False(backlogComplete(chunks), "when the cap bit inside the backlog there should be no transition marker")
	require.True(chunks[len(chunks)-1].Truncated)
}

func TestFollowReportsRotationOnTheFirstReplacementContent(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "before\n")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)
	sink.waitFor(t, backlogComplete)

	require.NoError(os.Rename(path, filepath.Join(root, "messages.1")))
	writeFile(t, path, "after\n")

	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "after") })

	var rotated bool
	for _, chunk := range sink.snapshot() {
		if chunk.Rotated {
			rotated = true
			require.Contains(chunk.Content, "after", "when a rotation is marked it should ride with replacement content")
		}
	}
	require.True(rotated)
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowFlushesTheOldGenerationBeforeTheRotation(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "complete\nunterminated")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)
	sink.waitFor(t, backlogComplete)

	require.NoError(os.Rename(path, filepath.Join(root, "messages.1")))
	writeFile(t, path, "fresh\n")
	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "fresh") })

	require.Equal("complete\nunterminated\nfresh\n", sink.content(),
		"when a generation ends its held line should become one complete line before the replacement")
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowResumesFromTheStartAndMarksAnInPlaceTruncation(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "first line\n")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)
	sink.waitFor(t, backlogComplete)

	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o644)
	require.NoError(err)
	_, err = fh.WriteString("x\n")
	require.NoError(err)
	require.NoError(fh.Close())

	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "x\n") })

	var rotated bool
	for _, chunk := range sink.snapshot() {
		if chunk.Rotated {
			rotated = true
			require.Contains(chunk.Content, "x\n")
		}
	}
	require.True(rotated, "when content restarts from the beginning the reader should be told the stream is not a continuation")
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowEndsWhenTheFileDoesNotReappear(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond), WithReplaceGrace(20*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "gone soon\n")

	sink := &streamCollector{}
	done := make(chan error, 1)
	go func() { done <- f.follow(t.Context(), FileRequest{Path: path, Follow: true}, sink.sink) }()
	sink.waitFor(t, backlogComplete)

	require.NoError(os.Remove(path))

	select {
	case err := <-done:
		require.ErrorIs(err, errors.ErrNotFound)
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not end after the grace period")
	}
}

func TestFollowToleratesABriefRenameWindow(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond), WithReplaceGrace(5*time.Second))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "before\n")

	sink := &streamCollector{}
	_, stop := runFollow(t, f, FileRequest{Path: path, Follow: true}, sink)
	sink.waitFor(t, backlogComplete)

	require.NoError(os.Rename(path, filepath.Join(root, "messages.1")))
	time.Sleep(20 * time.Millisecond)
	writeFile(t, path, "after\n")

	sink.waitFor(t, func(chunks []Chunk) bool { return strings.Contains(contentOf(chunks), "after") })
	require.ErrorIs(stop(), context.Canceled)
}

func TestFollowRefusesAReplacementItMayNotRead(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t, WithPollInterval(5*time.Millisecond))
	path := filepath.Join(root, "messages")
	writeFile(t, path, "before\n")

	sink := &streamCollector{}
	done := make(chan error, 1)
	go func() { done <- f.follow(t.Context(), FileRequest{Path: path, Follow: true}, sink.sink) }()
	sink.waitFor(t, backlogComplete)

	require.NoError(os.Remove(path))
	require.NoError(os.Symlink("/etc/hostname", path))

	select {
	case err := <-done:
		require.ErrorIs(err, errors.ErrLogSourceNotPermitted,
			"when a replacement escapes the root the session should end with its own reason")
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not refuse the replacement")
	}
}

func TestFollowRefusesAnOffset(t *testing.T) {
	require := require.New(t)
	f, root := newTestFile(t)
	path := filepath.Join(root, "messages")
	writeFile(t, path, "a\n")

	err := f.Retrieve(t.Context(), FileRequest{Path: path, Follow: true, LineOffset: 1}, func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}

func TestLineBudget(t *testing.T) {
	require := require.New(t)
	sink := &collector{}
	w := newChunkWriter(sink.sink, 1024, 0)
	budget := &lineBudget{writer: w, maxLines: 2}

	require.NoError(budget.line("one"))
	require.NoError(budget.line("two"))
	require.False(budget.reached())
	require.NoError(budget.line("three"))
	require.True(budget.reached(), "when the cap is reached the tripping line should not be written")
	require.NoError(budget.line("four"))
	require.NoError(w.flush(true))

	require.Equal("one\ntwo\n", sink.content())

	stopped := &lineBudget{writer: newChunkWriter(func(Chunk) error { return nil }, 1024, 0)}
	require.False(stopped.reached())
	stopped.stop()
	require.True(stopped.reached())
}
