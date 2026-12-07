package logs

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
)

// The follow tests drive real files and the real poll loop, with the timings
// shortened so a test does not wait on a production interval. They are made
// deterministic by driving the file only after the session has been observed
// to reach the state the next step depends on -- the backlog marker, or a
// line having arrived -- rather than by sleeping and hoping.
const (
	testPollInterval = 2 * time.Millisecond
	testDrainQuantum = time.Millisecond
	testGrace        = 150 * time.Millisecond
	awaitTimeout     = 15 * time.Second
)

func followOptions(extra ...FileOption) []FileOption {
	return append([]FileOption{
		WithPollInterval(testPollInterval),
		WithDrainQuantum(testDrainQuantum),
		WithReplaceGrace(testGrace),
	}, extra...)
}

// session is one running follow and everything a test needs to steer it.
type session struct {
	t      *testing.T
	chunks chan Chunk
	done   chan error
	cancel context.CancelFunc

	mu      sync.Mutex
	seen    []Chunk
	content strings.Builder
}

func startFollow(t *testing.T, root string, req FileRequest, opts ...FileOption) *session {
	t.Helper()
	req.Follow = true
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{t: t, chunks: make(chan Chunk, 1024), done: make(chan error, 1), cancel: cancel}

	f := NewFile(nil, append([]FileOption{withRoots(root)}, followOptions(opts...)...)...)
	go func() {
		defer close(s.chunks)
		s.done <- f.Retrieve(ctx, req, func(c Chunk) error {
			s.chunks <- c
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-s.done:
		case <-time.After(awaitTimeout):
			t.Error("the follow did not stop after its context was cancelled")
		}
	})
	return s
}

// next returns the next chunk, failing the test rather than hanging if the
// session produces nothing.
func (s *session) next() Chunk {
	s.t.Helper()
	select {
	case chunk, ok := <-s.chunks:
		if !ok {
			s.t.Fatalf("the session ended; content so far %q, result %v", s.content.String(), s.result())
		}
		s.mu.Lock()
		s.seen = append(s.seen, chunk)
		s.content.WriteString(chunk.Content)
		s.mu.Unlock()
		return chunk
	case <-time.After(awaitTimeout):
		s.t.Fatalf("timed out waiting for a chunk; content so far %q", s.content.String())
		return Chunk{}
	}
}

// awaitContent reads until the content emitted so far is exactly want.
func (s *session) awaitContent(want string) {
	s.t.Helper()
	for s.contentSoFar() != want {
		if len(s.contentSoFar()) > len(want) {
			s.t.Fatalf("content overran the expectation:\n got %q\nwant %q", s.contentSoFar(), want)
		}
		s.next()
	}
}

// awaitMarker reads until the backlog-to-live transition, returning the
// content that preceded it.
func (s *session) awaitMarker() string {
	s.t.Helper()
	for {
		if chunk := s.next(); chunk.BacklogComplete {
			require.Empty(s.t, chunk.Content, "the transition marker carries no content")
			return s.contentSoFar()
		}
	}
}

func (s *session) contentSoFar() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.content.String()
}

func (s *session) chunksSoFar() []Chunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Chunk(nil), s.seen...)
}

// result waits for the session to finish and returns why it did.
func (s *session) result() error {
	s.t.Helper()
	select {
	case err := <-s.done:
		s.done <- err
		return err
	case <-time.After(awaitTimeout):
		s.t.Fatal("the session did not end")
		return nil
	}
}

// awaitEnd drains whatever is still coming and returns why the session ended.
func (s *session) awaitEnd() error {
	s.t.Helper()
	deadline := time.After(awaitTimeout)
	for {
		select {
		case chunk, ok := <-s.chunks:
			if !ok {
				return s.result()
			}
			s.mu.Lock()
			s.seen = append(s.seen, chunk)
			s.content.WriteString(chunk.Content)
			s.mu.Unlock()
		case <-deadline:
			s.t.Fatalf("the session did not end; content so far %q", s.contentSoFar())
			return nil
		}
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = fh.WriteString(text)
	require.NoError(t, err)
	require.NoError(t, fh.Close())
}

func TestFollowBacklogThenLive(t *testing.T) {
	t.Run("When the file has content it should be emitted before the transition marker", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "app.log", []byte("one\ntwo\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("one\ntwo\n", s.awaitMarker())

		appendTo(t, p, "three\n")
		s.awaitContent("one\ntwo\nthree\n")
	})

	t.Run("When the file is empty it should emit the marker at once and then wait", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "empty.log", nil)

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("", s.awaitMarker())

		// The session is open and healthy with nothing sent. Sending a result
		// here would close a session the caller asked to keep open.
		appendTo(t, p, "first\n")
		s.awaitContent("first\n")
	})

	t.Run("When tailLines is given the backlog should be its last lines only", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "tail.log", []byte("a\nb\nc\nd\ne\n"))

		s := startFollow(t, root, FileRequest{Path: p, TailLines: 2})
		require.Equal("d\ne\n", s.awaitMarker())

		appendTo(t, p, "f\n")
		s.awaitContent("d\ne\nf\n")
	})

	t.Run("When the backlog ends mid-line the line should be completed by live content", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "partial.log", []byte("done\nhalf"))

		s := startFollow(t, root, FileRequest{Path: p})
		// The unterminated remainder is not a line yet, so it is not in the
		// backlog and is not flushed at the transition.
		require.Equal("done\n", s.awaitMarker())

		appendTo(t, p, "-finished\n")
		s.awaitContent("done\nhalf-finished\n")
	})
}

// TestFollowBacklogEndIsNotAGenerationEnd pins that the backlog's end is only
// where the file happened to be when the session opened.
//
// A writer caught mid-character leaves an incomplete sequence there, and
// finalising the decoder at that point would report an ordinary read boundary
// as malformed input and end a healthy session.
func TestFollowBacklogEndIsNotAGenerationEnd(t *testing.T) {
	// Longer than the classification sample, so the boundary that matters is
	// the one the backlog read reaches rather than the one classification saw.
	head := strings.Repeat("a", ClassifySampleBytes) + "\n"

	testCases := []struct {
		name string
		rest string
	}{
		{
			name: "When the backlog ends inside a UTF-8 sequence it should wait for the rest",
			rest: "€\n",
		},
		{
			name: "When the backlog ends inside a four-byte rune it should wait for the rest",
			rest: "\U0001F600\n",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			body := head + tc.rest
			// One byte of the multi-byte rune is inside the backlog region and
			// the remainder arrives afterwards.
			split := len(head) + 1
			p := writeFixture(t, root, "midrune.log", []byte(body)[:split])

			s := startFollow(t, root, FileRequest{Path: p})
			require.Equal(head, s.awaitMarker())

			appendTo(t, p, body[split:])
			s.awaitContent(body)
		})
	}
}

// TestFollowBacklogEndInsideAUTF16Unit is the same boundary for an encoding
// whose code units are never one byte: any odd size lands mid-unit.
func TestFollowBacklogEndInsideAUTF16Unit(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()

	full := utf16Bytes(t, strings.Repeat("a", ClassifySampleBytes)+"\nwide\n", false)
	p := writeFixture(t, root, "wide.log", full[:len(full)-3])

	s := startFollow(t, root, FileRequest{Path: p})
	require.Equal(strings.Repeat("a", ClassifySampleBytes)+"\n", s.awaitMarker())

	appendTo(t, p, string(full[len(full)-3:]))
	s.awaitContent(strings.Repeat("a", ClassifySampleBytes) + "\nwide\n")
}

func TestFollowDeliversEveryLineInOrder(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "stream.log", nil)

	// Small enough chunks and a short enough quantum that the drain yields
	// repeatedly inside one batch: the point of the case is that yielding
	// drops nothing and reorders nothing.
	s := startFollow(t, root, FileRequest{Path: p}, WithChunkBytes(minChunkBytes))
	require.Equal("", s.awaitMarker())

	var want strings.Builder
	for batch := range 5 {
		var chunk strings.Builder
		for i := range 40 {
			fmt.Fprintf(&chunk, "batch-%d-line-%02d\n", batch, i)
		}
		appendTo(t, p, chunk.String())
		want.WriteString(chunk.String())
	}
	s.awaitContent(want.String())
}

func TestFollowRenameAndRecreate(t *testing.T) {
	t.Run("When the file is replaced every old line should arrive before any new one", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "rotate.log", []byte("old-1\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("old-1\n", s.awaitMarker())

		// Written and then rotated without waiting: the drain-before-check
		// rule is what has to carry this line, not the test's timing.
		appendTo(t, p, "old-2\n")
		require.NoError(os.Rename(p, p+".1"))
		writeFixture(t, root, "rotate.log", []byte("new-1\n"))

		s.awaitContent("old-1\nold-2\nnew-1\n")

		var rotated []int
		for i, chunk := range s.chunksSoFar() {
			if chunk.Rotated {
				rotated = append(rotated, i)
			}
		}
		require.Len(rotated, 1, "the boundary is marked once")
		marked := s.chunksSoFar()[rotated[0]]
		require.NotEmpty(marked.Content, "the marker rides content, it is not a record of its own")
		require.Contains(marked.Content, "new-1")
		require.False(marked.Truncated)
	})

	t.Run("When the replacement is empty the marker should wait for its first content", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "late.log", []byte("old\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("old\n", s.awaitMarker())

		require.NoError(os.Rename(p, p+".1"))
		writeFixture(t, root, "late.log", nil)

		// Nothing to announce yet. When content finally arrives it carries
		// the flag, rather than an empty message having consumed it.
		appendTo(t, p, "fresh\n")
		s.awaitContent("old\nfresh\n")

		var rotated int
		for _, chunk := range s.chunksSoFar() {
			if chunk.Rotated {
				rotated++
				require.Contains(chunk.Content, "fresh")
			}
		}
		require.Equal(1, rotated)
	})

	t.Run("When the old generation ends mid-line it should be flushed once at the boundary", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "splice.log", []byte("kept\nunterminated"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("kept\n", s.awaitMarker())

		require.NoError(os.Rename(p, p+".1"))
		writeFixture(t, root, "splice.log", []byte("after\n"))

		// The old remainder becomes a line of its own. It is neither dropped,
		// nor emitted twice, nor spliced onto the first line of the
		// replacement.
		s.awaitContent("kept\nunterminated\nafter\n")
		require.NotContains(s.contentSoFar(), "unterminatedafter")
	})

	t.Run("When the replacement uses another encoding it should be decoded as its own generation", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "encoding.log", []byte("plain\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("plain\n", s.awaitMarker())

		require.NoError(os.Rename(p, p+".1"))
		writeFixture(t, root, "encoding.log", utf16Bytes(t, "wide\n", false))

		// The replacement's byte-order mark is its own and is not content.
		s.awaitContent("plain\nwide\n")
	})
}

func TestFollowCopytruncate(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "copytruncate.log", []byte("before-1\nbefore-2\n"))

	s := startFollow(t, root, FileRequest{Path: p})
	require.Equal("before-1\nbefore-2\n", s.awaitMarker())

	// The writer copies the file away and truncates the original in place, so
	// the descriptor is unchanged and only the size betrays what happened.
	require.NoError(os.Truncate(p, 0))
	appendTo(t, p, "after\n")

	s.awaitContent("before-1\nbefore-2\nafter\n")

	var rotated int
	for _, chunk := range s.chunksSoFar() {
		if chunk.Rotated {
			rotated++
			require.Contains(chunk.Content, "after")
		}
	}
	require.Equal(1, rotated, "a truncation in place is a generation boundary and is marked like one")
}

// gatedSession is a follow whose sink hands over one chunk at a time and
// waits for the test to take it.
//
// startFollow buffers, which is what most cases want: the session runs ahead
// and the test checks what arrived. A case about what happens *while* the
// backlog is still being delivered cannot use that, because by the time the
// test acts the backlog may already be over. Here the session is provably
// parked inside the sink holding the next chunk, so anything the test does to
// the file happens during the phase the chunk belongs to.
type gatedSession struct {
	t      *testing.T
	chunks chan Chunk
	done   chan error

	content strings.Builder
}

func startGatedFollow(t *testing.T, root string, req FileRequest, opts ...FileOption) *gatedSession {
	t.Helper()
	req.Follow = true
	ctx, cancel := context.WithCancel(context.Background())
	s := &gatedSession{t: t, chunks: make(chan Chunk), done: make(chan error, 1)}

	f := NewFile(nil, append([]FileOption{withRoots(root)}, followOptions(opts...)...)...)
	go func() {
		defer close(s.chunks)
		s.done <- f.Retrieve(ctx, req, func(c Chunk) error {
			// The sink blocks until the test takes the chunk, and gives up
			// only when the session is cancelled, so a test that stops
			// reading ends the session rather than wedging it.
			select {
			case s.chunks <- c:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		// Drain whatever the sink is still holding so the session can see
		// the cancellation and return.
		for {
			select {
			case _, ok := <-s.chunks:
				if !ok {
					return
				}
			case <-s.done:
				return
			case <-time.After(awaitTimeout):
				t.Error("the gated follow did not stop after its context was cancelled")
				return
			}
		}
	})
	return s
}

// next takes the chunk the session is holding, leaving it parked on the one
// after it.
func (s *gatedSession) next() Chunk {
	s.t.Helper()
	select {
	case chunk, ok := <-s.chunks:
		if !ok {
			s.t.Fatalf("the session ended; content so far %q", s.content.String())
		}
		s.content.WriteString(chunk.Content)
		return chunk
	case <-time.After(awaitTimeout):
		s.t.Fatalf("timed out waiting for a chunk; content so far %q", s.content.String())
		return Chunk{}
	}
}

// TestFollowRotationDuringTheBacklog covers a rotation that lands while the
// backlog is still being delivered.
//
// Every other rotation case rotates after the transition marker, when the
// session is in its live loop. A writer does not wait for that. The backlog
// is read through a descriptor the session already holds, so replacing the
// name underneath it must neither lose nor reorder what is left of the
// backlog, and the replacement must still arrive after the marker rather than
// being spliced into the backlog ahead of it.
func TestFollowRotationDuringTheBacklog(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "early.log", []byte("old-1\nold-2\nold-3\n"))

	// The smallest chunk the writer will use, so a backlog of three lines is
	// several chunks and taking one leaves the session parked on another.
	s := startGatedFollow(t, root, FileRequest{Path: p}, WithChunkBytes(minChunkBytes))

	first := s.next()
	require.NotEmpty(first.Content, "the first chunk is backlog content")
	require.False(first.BacklogComplete, "the backlog is not over, so the session is parked inside it")

	// The session is holding the next backlog chunk, so this rotation lands
	// inside the backlog phase rather than after it.
	require.NoError(os.Rename(p, p+".1"))
	writeFixture(t, root, "early.log", []byte("new-1\n"))

	var ordered strings.Builder
	ordered.WriteString(first.Content)

	marker, index := -1, 1
	var rotated []int
	for !strings.Contains(ordered.String(), "new-1") {
		chunk := s.next()
		ordered.WriteString(chunk.Content)
		if chunk.BacklogComplete {
			require.Equal(-1, marker, "the transition is announced once")
			marker = index
		}
		if chunk.Rotated {
			rotated = append(rotated, index)
		}
		index++
	}

	require.Equal("old-1\nold-2\nold-3\nnew-1\n", ordered.String(),
		"the backlog arrives whole and in order, and the replacement after it")
	require.GreaterOrEqual(marker, 0, "the backlog still ends with a transition marker")
	require.Len(rotated, 1, "the boundary is marked once")
	require.Greater(rotated[0], marker, "the replacement is live content, not backlog")
}

// TestFollowSeveralRotations covers a session that outlives more than one
// rotation, which a long-lived follow on a busy log does routinely.
//
// Each generation is drained before the next rotation, so the ordering this
// asserts is the session's and not the test's timing. The state a rotation
// leaves behind -- the held descriptor, the decoder, the pending boundary --
// is per generation, so a leak would show as a missing marker, a duplicated
// line, or content arriving out of order on the third pass rather than the
// first.
func TestFollowSeveralRotations(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "repeated.log", []byte("gen-0\n"))

	s := startFollow(t, root, FileRequest{Path: p})
	require.Equal("gen-0\n", s.awaitMarker())

	want := "gen-0\n"
	for generation := 1; generation <= 3; generation++ {
		require.NoError(os.Rename(p, fmt.Sprintf("%s.%d", p, generation)))
		line := fmt.Sprintf("gen-%d\n", generation)
		writeFixture(t, root, "repeated.log", []byte(line))

		want += line
		s.awaitContent(want)
	}

	var rotated []Chunk
	for _, chunk := range s.chunksSoFar() {
		if chunk.Rotated {
			rotated = append(rotated, chunk)
		}
	}
	require.Len(rotated, 3, "each generation announces its own boundary exactly once")
	for i, chunk := range rotated {
		require.Contains(chunk.Content, fmt.Sprintf("gen-%d", i+1),
			"a boundary rides the first content of the generation it opens")
	}
}

// TestOpenGenerationKeepsTheHeldDescriptorWhenTheNameIsGone pins the
// invariant the replacement grace rests on.
//
// A name can resolve for the rotation trigger and be gone by the time it is
// opened. That is the same rename-to-recreate window, and tolerating it is
// only safe because the failed open gives up nothing: the descriptor the
// session is reading is still open and still at its offset.
func TestOpenGenerationKeepsTheHeldDescriptorWhenTheNameIsGone(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "vanish.log", []byte("still readable\n"))

	f := NewFile(nil, withRoots(root))
	src, head, err := f.admit(p, true)
	require.NoError(err)
	t.Cleanup(src.close)
	require.Equal("still readable\n", head)

	require.NoError(os.Remove(p))

	held, offset := src.fh, src.off
	_, err = f.openGeneration(src, true)
	require.ErrorIs(err, errors.ErrNotFound,
		"only the open step can report a vanished name, which is what makes it tolerable")
	require.Same(held, src.fh, "a failed open must not give up the descriptor being read")
	require.Equal(offset, src.off, "nor the offset reached on it")

	// The unlinked file is still readable through the descriptor, which is
	// what lets the session keep delivering while the grace lasts.
	if _, err := src.fh.Seek(0, io.SeekStart); err != nil {
		require.NoError(err)
	}
	remaining, err := io.ReadAll(src.fh)
	require.NoError(err)
	require.Equal("still readable\n", string(remaining))
}

func TestFollowGracePeriod(t *testing.T) {
	t.Run("When the path reappears within the grace the session should continue", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "grace.log", []byte("before\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("before\n", s.awaitMarker())

		require.NoError(os.Remove(p))
		// Well inside the grace, and long enough that several polls have
		// found nothing there.
		time.Sleep(testGrace / 3)
		writeFixture(t, root, "grace.log", []byte("after\n"))

		s.awaitContent("before\nafter\n")
	})

	t.Run("When the path stays absent past the grace the session should end as not found", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "gone.log", []byte("last\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("last\n", s.awaitMarker())

		require.NoError(os.Remove(p))
		require.ErrorIs(s.awaitEnd(), errors.ErrNotFound)
	})

	t.Run("When the path is restored the grace should start again", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "reset.log", []byte("one\n"))

		s := startFollow(t, root, FileRequest{Path: p})
		require.Equal("one\n", s.awaitMarker())

		// Two absences, each shorter than the grace but together longer than
		// it. A grace that accumulated across them would end the session.
		want := "one\n"
		for _, text := range []string{"two\n", "three\n"} {
			require.NoError(os.Remove(p))
			time.Sleep(2 * testGrace / 3)
			writeFixture(t, root, "reset.log", []byte(text))
			want += text
			s.awaitContent(want)
		}
	})
}

func TestFollowReplacementThatFailsAdmission(t *testing.T) {
	testCases := []struct {
		name    string
		replace func(t *testing.T, root, path string)
		err     error
	}{
		{
			name: "When the replacement is a directory the session should end as not a regular file",
			replace: func(t *testing.T, _, path string) {
				require.NoError(t, os.Mkdir(path, 0o755))
			},
			err: errors.ErrLogSourceNotRegularFile,
		},
		{
			name: "When the replacement is binary the session should end as not text-encoded",
			replace: func(t *testing.T, _, path string) {
				require.NoError(t, os.WriteFile(path, []byte("\x00\x01\x02binary\n"), 0o600))
			},
			err: errors.ErrLogSourceNotTextEncoded,
		},
		{
			name: "When the replacement is a symlink out of the root the session should end as not permitted",
			replace: func(t *testing.T, root, path string) {
				outside := filepath.Join(filepath.Dir(root), "outside.log")
				require.NoError(t, os.WriteFile(outside, []byte("secret\n"), 0o600))
				require.NoError(t, os.Symlink("../outside.log", path))
			},
			err: errors.ErrLogSourceNotPermitted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			p := writeFixture(t, root, "admit.log", []byte("legitimate\n"))

			s := startFollow(t, root, FileRequest{Path: p})
			require.Equal("legitimate\n", s.awaitMarker())

			require.NoError(os.Rename(p, p+".1"))
			tc.replace(t, root, p)

			require.ErrorIs(s.awaitEnd(), tc.err)
			require.NotContains(s.contentSoFar(), "secret",
				"a replacement the checks refuse is never read")
		})
	}
}

func TestFollowCaps(t *testing.T) {
	t.Run("When the cap bites inside the backlog the session should end truncated and successful", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "cap.log", []byte("a\nb\nc\nd\n"))

		s := startFollow(t, root, FileRequest{Path: p, MaxLines: 2})
		require.NoError(s.awaitEnd())
		require.Equal("a\nb\n", s.contentSoFar())

		chunks := s.chunksSoFar()
		require.True(chunks[len(chunks)-1].Truncated)
		for _, chunk := range chunks {
			require.False(chunk.BacklogComplete, "a session the cap ended never reaches the live phase")
		}
	})

	t.Run("When the cap bites after the backlog it should count across both phases", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "cap-live.log", []byte("a\n"))

		s := startFollow(t, root, FileRequest{Path: p, MaxLines: 3})
		require.Equal("a\n", s.awaitMarker())

		appendTo(t, p, "b\nc\nd\ne\n")
		require.NoError(s.awaitEnd())
		require.Equal("a\nb\nc\n", s.contentSoFar())

		chunks := s.chunksSoFar()
		require.True(chunks[len(chunks)-1].Truncated)
	})

	t.Run("When the cap survives a rotation it should still count across generations", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "cap-rotate.log", []byte("a\n"))

		s := startFollow(t, root, FileRequest{Path: p, MaxLines: 3})
		require.Equal("a\n", s.awaitMarker())

		require.NoError(os.Rename(p, p+".1"))
		writeFixture(t, root, "cap-rotate.log", []byte("b\nc\nd\n"))

		require.NoError(s.awaitEnd())
		require.Equal("a\nb\nc\n", s.contentSoFar())
	})

	t.Run("When the byte ceiling is reached the session should fail rather than shorten", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		p := writeFixture(t, root, "ceiling.log", []byte("0123456789\n"))

		s := startFollow(t, root, FileRequest{Path: p}, WithMaxContentBytes(20))
		require.Equal("0123456789\n", s.awaitMarker())

		appendTo(t, p, "0123456789\n0123456789\n")
		require.ErrorIs(s.awaitEnd(), errors.ErrLogBufferExceeded)
	})
}

func TestFollowStopsWhenTheCallerLeaves(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "cancel.log", []byte("here\n"))

	s := startFollow(t, root, FileRequest{Path: p})
	require.Equal("here\n", s.awaitMarker())

	s.cancel()
	require.ErrorIs(s.awaitEnd(), context.Canceled)
}

func TestFollowSinkErrorEndsTheSession(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "sink.log", []byte("content\n"))

	sentinel := fmt.Errorf("the link went away")
	f := NewFile(nil, append([]FileOption{withRoots(root)}, followOptions()...)...)
	err := f.Retrieve(context.Background(), FileRequest{Path: p, Follow: true},
		func(Chunk) error { return sentinel })
	require.ErrorIs(err, sentinel)
}

func TestFollowRejectsLineOffset(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	p := writeFixture(t, root, "offset.log", []byte("a\n"))

	f := NewFile(nil, withRoots(root))
	err := f.Retrieve(context.Background(), FileRequest{Path: p, Follow: true, LineOffset: 1},
		func(Chunk) error { return nil })
	require.ErrorIs(err, errors.ErrLogInvalidParameters)
}
