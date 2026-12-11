package logs

import (
	"bufio"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

const (
	// liveReadBufferBytes is one read from a followed journal. A line longer
	// than this is accumulated across reads rather than refused.
	liveReadBufferBytes = 64 << 10

	// liveStderrBytes bounds what is kept of a followed journalctl's stderr.
	// It exists to classify a failure, so only the first diagnostic matters
	// and an output that keeps coming must not grow without limit.
	liveStderrBytes = 4 << 10
)

// Follow streams the journal, beginning with the finite backlog the filters
// select and continuing with entries written after it.
//
// The backlog and the live stream are two journalctl invocations joined by a
// cursor. The cursor is produced by the same invocation that produced the
// backlog, so it names the entry that selection actually ended at, and the
// live read is asked to resume after it. A cursor is an entry identity rather
// than a time or an offset into the text, which is what lets the join name one
// particular entry among several that share a timestamp or render to the same
// bytes.
//
// Continuity across the join is best effort, and two limits are stated here
// rather than implied away:
//
//   - If the named entry has left the journal by the time the live read seeks
//     to it, the read resumes from nearby and reports success. Nothing in the
//     output distinguishes that from an exact resume, so entries can be lost
//     at the join without either end observing it.
//   - The live read carries no lower time bound, because journalctl refuses
//     one alongside a cursor. The cursor does not stand in for it: journal
//     order is by sequence number, not by clock, so after a backward clock
//     adjustment entries older than the requested bound can be emitted.
//
// A session has no end of its own: no duration ceiling, no idle deadline, and
// no budget beyond the finite backlog. It ends when the caller cancels it, when
// the line cap is reached, or when something fails.
func (j *Journal) Follow(ctx context.Context, req JournalRequest, sink Sink) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if !req.Follow {
		return fmt.Errorf("%w: a live stream was asked for without follow", errors.ErrLogInvalidParameters)
	}

	w := newChunkWriter(sink, j.chunkBytes, j.maxContentBytes)
	// The cap counts logical lines over the whole session -- the backlog and
	// everything that follows it -- because a cap that reset at the transition
	// would not be a cap on what the caller receives.
	budget := &lineBudget{writer: w, maxLines: req.MaxLines}

	// One reference instant for the whole session, resolved before anything
	// runs. A bound left relative is re-evaluated by journalctl on every
	// invocation, which would move the edge between the backlog and the live
	// read and leave a hole between them.
	now := time.Now()
	bounds, ok := req.resolveBounds(now)
	if !ok {
		// resolveBounds returned false because the resolved since tick is
		// after the until tick (clamped to now). Distinguish a future lower
		// bound from a genuinely impossible interval so a follow session
		// with a future SinceTime starts the live read.
		if liveBounds, startLive := req.futureLiveBounds(now); startLive {
			live, err := j.startLive(ctx, req, liveBounds, "")
			if err != nil {
				return err
			}
			defer live.close()
			if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
				return err
			}
			return j.followLive(ctx, live, budget)
		}
		// Genuinely impossible: future since after future until, past
		// sub-tick window, or any other interval that can never hold a
		// tick. The backlog is empty and the wait is one nothing ends.
		if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}

	backlog, cursor, err := j.scan(ctx, req, bounds, true)
	if err != nil {
		return err
	}
	if len(backlog.Lines) > 0 && cursor == "" {
		// Entries were selected but the journal named none of them, so there
		// is no position to resume after at all. That much is observable --
		// unlike a position that is accepted and only then turns out to be
		// gone -- so it is refused here rather than guessed at.
		return fmt.Errorf("%w: the backlog selected %d rendered lines and the journal reported no cursor to resume after",
			errors.ErrLogCursorLost, len(backlog.Lines))
	}

	// The live read is started before any of the backlog is handed on. The
	// handoff holds only while the entry the cursor names is still in the
	// journal, so the interval between learning the position and taking it is
	// kept to a process start rather than stretched across emission, which the
	// consumer paces.
	live, err := j.startLive(ctx, req, bounds, cursor)
	if err != nil {
		return err
	}
	defer live.close()

	for _, line := range backlog.Lines {
		if err := budget.line(line); err != nil {
			return err
		}
	}
	if backlog.Truncated {
		budget.stop()
	}
	if budget.reached() {
		// The cap bit inside the backlog. That is a success and the end of the
		// session: there is no live phase to transition to.
		return w.flush(true)
	}

	// The marker says two things and no more: the backlog is finished, and the
	// live child has been started. It is not a statement that the child has
	// taken up a position, because journalctl emits nothing until an entry
	// matches and so offers no signal to wait for. It is sent even when the
	// backlog was empty, and the session then stays open; completing there
	// instead would close a session the caller asked to keep open.
	if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
		return err
	}

	return j.followLive(ctx, live, budget)
}

// followOptions renders the live invocation's filters.
func (r *JournalRequest) followOptions(bounds journalBounds, cursor string) []client.LogOptions {
	opts := r.matchOptions()

	switch {
	case cursor != "":
		// The entry the cursor names was already sent, so the read is asked to
		// resume after it. No lower time bound accompanies it: journalctl
		// refuses the combination, and the cursor does not stand in for one,
		// so this path can emit entries older than a requested bound after a
		// backward clock adjustment.
		opts = append(opts, client.WithLogAfterCursor(cursor))
	case bounds.since != nil:
		// Nothing matched, so there is no entry to resume after. The read
		// keeps the lower bound and starts at the head of the filtered set,
		// which takes in matching entries the journal still retains from
		// before the backlog ran as well as entries written after it.
		opts = append(opts, client.WithLogSinceTimestamp(*bounds.since))
	}

	// The upper bound is the one the request carried, not the scan's own
	// clamp: an absent upper bound is resolved to the instant the scan
	// started, which is right for a snapshot and would silence a live stream.
	if r.UntilTime != nil {
		opts = append(opts, client.WithLogUntilTimestamp(*r.UntilTime))
	}

	return append(opts, client.WithLogAllEntries(), client.WithLogFollow())
}

// liveRead is a running journalctl follow together with what is needed to read
// it, stop it and reap it.
type liveRead struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr *boundedBuffer
	stop   context.CancelFunc
	reaped bool
}

// reap waits for the process and reports how it ended. It is safe to call
// after close and returns the first outcome either of them observed.
func (l *liveRead) reap() error {
	if l.reaped {
		return nil
	}
	l.reaped = true
	return l.cmd.Wait()
}

// close stops the process and reaps it, on every path out of a session
// including one that ended for its own reasons rather than the caller's.
func (l *liveRead) close() {
	l.stop()
	_ = l.reap()
}

// exitCode reports the process's exit status, or -1 while it has none.
func (l *liveRead) exitCode() int {
	if l.cmd.ProcessState == nil {
		return -1
	}
	return l.cmd.ProcessState.ExitCode()
}

func (j *Journal) startLive(ctx context.Context, req JournalRequest, bounds journalBounds, cursor string) (*liveRead, error) {
	// Stopping the live read is kept separate from the caller's own
	// cancellation, so a session ending for its own reasons -- the line cap
	// above all -- still stops and reaps the process it started.
	liveCtx, stop := context.WithCancel(ctx)

	cmd, err := j.journalctl.FollowCmd(liveCtx, req.followOptions(bounds, cursor)...)
	if err != nil {
		stop()
		return nil, err
	}

	stderr := &boundedBuffer{limit: liveStderrBytes}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, fmt.Errorf("journalctl follow: %w", err)
	}
	if err := cmd.Start(); err != nil {
		stop()
		return nil, fmt.Errorf("journalctl follow: %w", err)
	}
	return &liveRead{cmd: cmd, stdout: stdout, stderr: stderr, stop: stop}, nil
}

// followLive delivers the live stream until the session ends.
func (j *Journal) followLive(ctx context.Context, live *liveRead, budget *lineBudget) error {
	readErr := j.pumpLive(ctx, live.stdout, budget)
	if budget.reached() {
		// Reaching the cap ends the session as a success, whatever the source
		// did afterwards.
		return budget.writer.flush(true)
	}

	// Stop and reap before looking at stderr: the copy that fills it runs
	// until the process exits.
	live.stop()
	_ = live.reap()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if readErr != nil {
		return readErr
	}

	// The source reached end of output without anyone cancelling it. A follow
	// has no end of its own, so this is a failure rather than a completed
	// result: silence is the healthy waiting state, and end of output is not
	// silence.
	diagnostic := strings.TrimSpace(live.stderr.String())
	if diagnostic == "" {
		return fmt.Errorf("journalctl follow: the journal stream ended with exit code %d and no diagnostic",
			live.exitCode())
	}
	return fmt.Errorf("journalctl follow: %w", client.ClassifyJournalFailure(diagnostic, live.exitCode()))
}

// pumpLive reads rendered lines from the live stream and hands them on.
//
// Every complete line is written as soon as it is read, and whatever has
// accumulated is flushed the moment the source has nothing more to offer. A
// log source is quiet most of the time, so holding a partly filled chunk back
// for a boundary that may not come for hours would delay data already read.
func (j *Journal) pumpLive(ctx context.Context, r io.Reader, budget *lineBudget) error {
	reader := bufio.NewReaderSize(r, liveReadBufferBytes)
	var line strings.Builder

	for {
		slice, err := reader.ReadSlice('\n')
		if len(slice) > 0 {
			if int64(line.Len()+len(slice)) > int64(j.maxBufferBytes) {
				return fmt.Errorf("%w: one journal line exceeded %d bytes",
					errors.ErrLogBufferExceeded, j.maxBufferBytes)
			}
			line.Write(slice)
		}

		switch {
		case err == nil:
			if err := budget.line(strings.TrimSuffix(line.String(), "\n")); err != nil {
				return err
			}
			line.Reset()
			if budget.reached() {
				return nil
			}
			if reader.Buffered() == 0 {
				if err := budget.writer.flush(false); err != nil {
					return err
				}
			}
		case stderrors.Is(err, bufio.ErrBufferFull):
			// One line longer than a read. Keep accumulating it.
		case stderrors.Is(err, io.EOF):
			if line.Len() > 0 {
				// The source ended part way through a line. What it left is a
				// whole logical line and is counted once.
				return budget.line(line.String())
			}
			return nil
		default:
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// boundedBuffer keeps at most limit bytes of what is written to it and
// discards the rest, reporting every write as complete so the writer is never
// blocked by the bound.
//
// It is written by the goroutine os/exec uses to drain a process's stderr, so
// it may only be read once that process has been reaped.
type boundedBuffer struct {
	limit int
	buf   []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return string(b.buf) }
