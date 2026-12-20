package logs

import (
	"bufio"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

const (
	// liveReadBufferBytes is one read of the live stream; a longer line
	// accumulates across reads.
	liveReadBufferBytes = 64 << 10
	// liveStderrBytes bounds how much of a follow's diagnostic is kept for
	// classification.
	liveStderrBytes = 4 << 10
)

// boundedBuffer keeps at most limit bytes and reports every write complete, so
// the draining copy never blocks the child.
type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - len(b.buf); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		b.buf = append(b.buf, p[:room]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

type liveRead struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr *boundedBuffer
	stop   context.CancelFunc
	reaped bool
}

func (l *liveRead) reap() {
	if l.reaped || l.cmd == nil {
		return
	}
	l.reaped = true
	_ = l.cmd.Wait()
}

func (l *liveRead) close() {
	if l == nil {
		return
	}
	if l.stop != nil {
		l.stop()
	}
	l.reap()
}

func (l *liveRead) exitCode() int {
	if l.cmd == nil || l.cmd.ProcessState == nil {
		return -1
	}
	return l.cmd.ProcessState.ExitCode()
}

// followOptions renders the argv of the live read.
func (r *JournalRequest) followOptions(bounds journalBounds, cursor string) []client.LogOptions {
	opts := r.matchOptions()
	switch {
	case cursor != "":
		// journalctl refuses a lower time bound together with a cursor, and
		// the cursor is the more precise resume position of the two.
		opts = append(opts, client.WithLogAfterCursor(cursor))
	case bounds.since != nil:
		opts = append(opts, client.WithLogSinceTimestamp(*bounds.since))
	}
	if r.UntilTime != nil {
		// The request's own upper bound, not the scan's clamp: the clamp is
		// the reference instant and would silence a live stream at once.
		opts = append(opts, client.WithLogUntilTimestamp(*r.UntilTime))
	}
	return append(opts, client.WithLogAllEntries(), client.WithLogFollow())
}

// Follow streams journal content as it is produced. The session has no
// duration ceiling and no idle deadline beyond the finite backlog: it ends on
// caller cancellation, on the line cap, or on failure.
//
// Two gaps are inherent and are not repaired. If the resume cursor's entry has
// left the journal by the time the live read seeks, journalctl resumes from
// nearby and reports success, and nothing distinguishes that from an exact
// resume. The live read carries no lower time bound when a cursor is used, and
// journal order is by sequence number, so after a backward clock adjustment
// entries older than the requested bound can be emitted.
func (j *Journal) Follow(ctx context.Context, req JournalRequest, sink Sink) error {
	if sink == nil {
		return fmt.Errorf("%w: no sink was given", errors.ErrLogInvalidParameters)
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if !req.Follow {
		return fmt.Errorf("%w: a live stream was asked for without follow", errors.ErrLogInvalidParameters)
	}

	w := newChunkWriter(sink, j.chunkBytes, j.maxContentBytes)
	budget := &lineBudget{writer: w, maxLines: req.MaxLines}

	// One reference instant for the whole session, resolved before anything
	// runs.
	now := time.Now()
	bounds, ok := req.resolveBounds(now)
	if !ok {
		liveBounds, live := req.futureLiveBounds(now)
		if !live {
			// The backlog is empty and the wait is one nothing ends.
			if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		read, err := j.startLive(ctx, req, liveBounds, "")
		if err != nil {
			return err
		}
		defer read.close()
		if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
			return err
		}
		return j.followLive(ctx, read, budget)
	}

	backlog, cursor, err := j.scan(ctx, req, bounds, true)
	if err != nil {
		return err
	}
	if len(backlog.Lines) > 0 && cursor == "" {
		return fmt.Errorf("%w: the backlog selected %d rendered lines and the journal reported no cursor to resume after",
			errors.ErrLogCursorLost, len(backlog.Lines))
	}

	// Started before any backlog line is handed on, so the handoff window is a
	// process start rather than the whole consumer-paced emission.
	read, err := j.startLive(ctx, req, bounds, cursor)
	if err != nil {
		return err
	}
	defer read.close()

	for _, line := range backlog.Lines {
		if err := budget.line(line); err != nil {
			return err
		}
	}
	if backlog.Truncated {
		budget.stop()
	}
	if budget.reached() {
		return w.flush(true)
	}

	// The marker says exactly two things: the backlog is finished and the live
	// child has been started. It is not a statement that the child has taken
	// up a position, because journalctl emits nothing until an entry matches.
	if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
		return err
	}
	return j.followLive(ctx, read, budget)
}

func (j *Journal) startLive(ctx context.Context, req JournalRequest, bounds journalBounds, cursor string) (*liveRead, error) {
	// Separate from the caller's cancellation, so a session ending for its own
	// reasons still stops and reaps the child.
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

func (j *Journal) followLive(ctx context.Context, read *liveRead, budget *lineBudget) error {
	readErr := j.pumpLive(ctx, read.stdout, budget)
	if budget.reached() {
		// The cap ends the session as a success, whatever the source did
		// afterwards.
		return budget.writer.flush(true)
	}
	// Stop and reap before reading stderr: the draining copy runs until exit.
	read.stop()
	read.reap()
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	// A follow has no end of its own. Silence is the healthy waiting state, so
	// end of stream is a failure.
	diagnostic := read.stderr.String()
	if strings.TrimSpace(diagnostic) == "" {
		return fmt.Errorf("journalctl follow: the journal stream ended with exit code %d and no diagnostic", read.exitCode())
	}
	return fmt.Errorf("journalctl follow: %w", client.ClassifyJournalFailure(diagnostic, read.exitCode()))
}

func (j *Journal) pumpLive(ctx context.Context, r io.Reader, budget *lineBudget) error {
	reader := bufio.NewReaderSize(r, liveReadBufferBytes)
	var line strings.Builder
	for {
		slice, err := reader.ReadSlice('\n')
		if len(slice) > 0 {
			if line.Len()+len(slice) > j.maxBufferBytes {
				return fmt.Errorf("%w: one journal line exceeded %d bytes", errors.ErrLogBufferExceeded, j.maxBufferBytes)
			}
			line.Write(slice)
		}
		switch {
		case err == nil:
			if emitErr := budget.line(strings.TrimSuffix(line.String(), "\n")); emitErr != nil {
				return emitErr
			}
			line.Reset()
			if budget.reached() {
				return nil
			}
			if reader.Buffered() == 0 {
				// The source has nothing more right now; a log is quiet most
				// of the time, so holding a partial chunk would delay data
				// already read.
				if flushErr := budget.writer.flush(false); flushErr != nil {
					return flushErr
				}
			}
		case stderrors.Is(err, bufio.ErrBufferFull):
			// One line longer than a read; keep accumulating.
		case stderrors.Is(err, io.EOF):
			if line.Len() > 0 {
				if emitErr := budget.line(line.String()); emitErr != nil {
					return emitErr
				}
			}
			return nil
		default:
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
}
