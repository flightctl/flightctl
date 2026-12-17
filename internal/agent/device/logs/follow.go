package logs

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

// lineBudget applies the service line cap across a whole session: the backlog,
// the generation after it, and every replacement. A cap that reset at any of
// those boundaries would not be a cap on what the caller receives.
type lineBudget struct {
	writer   *chunkWriter
	maxLines int64
	emitted  int64
	capped   bool
}

func (b *lineBudget) line(l string) error {
	if b.capped {
		return nil
	}
	if b.maxLines > 0 && b.emitted >= b.maxLines {
		// The tripping line is not written.
		b.capped = true
		return nil
	}
	if err := b.writer.write(l + "\n"); err != nil {
		return err
	}
	b.emitted++
	return nil
}

func (b *lineBudget) reached() bool { return b.capped }

// stop records the cap without this budget writing the proving line, for a
// backlog window that was already narrowed.
func (b *lineBudget) stop() { b.capped = true }

func (f *File) follow(ctx context.Context, req FileRequest, sink Sink) error {
	src, head, err := f.admit(req.Path, true)
	if err != nil {
		return err
	}
	defer src.close()

	w := newChunkWriter(sink, f.chunkBytes, f.maxContentBytes)
	rd := newReader(f, src)
	budget := &lineBudget{writer: w, maxLines: req.MaxLines}

	if err := f.followBacklog(ctx, req, rd, budget, head); err != nil {
		return err
	}
	if budget.reached() {
		// The cap bit inside the backlog: a success with no live phase and no
		// transition marker.
		return w.flush(true)
	}
	if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
		return err
	}
	return f.followLive(ctx, rd, budget)
}

func (f *File) followBacklog(ctx context.Context, req FileRequest, rd *reader, budget *lineBudget, head string) error {
	scanCtx, cancel := context.WithTimeout(ctx, f.scanBudget)
	defer cancel()

	// lineOffset cannot reach here: Validate refuses it with follow.
	win, err := newWindow(FileRequest{TailLines: req.TailLines, MaxLines: req.MaxLines}, f.maxBufferBytes, f.maxLines)
	if err != nil {
		return err
	}
	if err := rd.push(head, win.add); err != nil {
		return err
	}
	end := rd.src.info.Size()
	if rd.src.off > end {
		// Classification may already have read past the admission size if the
		// file grew. Those bytes are backlog too, and rereading them would
		// deliver them twice.
		end = rd.src.off
	}
	if _, err := rd.pump(ctx, scanCtx, end, readUntilEnd, func() bool { return win.done }, win.add); err != nil {
		return err
	}
	// The decoder is deliberately not finalised and the trailing partial line
	// deliberately not flushed: this generation has not ended, and the live
	// phase completes both.
	if err := scanAlive(ctx, scanCtx, f.scanBudget); err != nil {
		return err
	}

	lines, truncated := win.window()
	for _, line := range lines {
		if err := budget.line(line); err != nil {
			return err
		}
	}
	if truncated {
		budget.stop()
	}
	return nil
}

func (f *File) followLive(ctx context.Context, rd *reader, budget *lineBudget) error {
	gen := &generation{f: f, rd: rd}
	ticker := time.NewTicker(f.pollInterval)
	defer ticker.Stop()

	for {
		// Drain first: no rotation check runs until the held descriptor
		// returns EOF, because only a descriptor that has nothing left may be
		// rewound or replaced.
		for {
			reachedEOF, err := rd.pump(ctx, ctx, -1, time.Now().Add(f.drainQuantum), budget.reached, budget.line)
			if budget.reached() {
				// Checked before err: once the cap is hit, an error raised by
				// the splitter accumulating past it is not a session failure.
				return budget.writer.flush(true)
			}
			if err != nil {
				return err
			}
			if reachedEOF {
				// Source EOF is a flush point: a log is quiet most of the
				// time, so holding a partly filled chunk would delay data
				// already read.
				if err := budget.writer.flush(false); err != nil {
					return err
				}
				break
			}
			// The drain quantum is a scheduling courtesy only: it ends no
			// session, defers no data already read and switches no generation.
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		if err := gen.check(budget); err != nil {
			return err
		}
		if budget.reached() {
			return budget.writer.flush(true)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// generation tracks the identity of the file being followed.
//
// Within one generation, between the starting offset and the point the drain
// reaches, delivery is ordered and exactly once. Across a rotation delivery is
// ordered and at-most-once: a writer holding the old descriptor can append
// after the drain reached EOF, and a truncate-and-regrow between two polls
// leaves a gap no size comparison can see. Neither is repaired.
type generation struct {
	f            *File
	rd           *reader
	missingSince time.Time
}

func (g *generation) check(budget *lineBudget) error {
	rewound, err := g.checkTruncation(budget)
	if err != nil {
		return err
	}
	if rewound {
		// Same identity, and looking for a replacement would read the same
		// bytes twice.
		return nil
	}
	return g.checkReplacement(budget)
}

func (g *generation) checkTruncation(budget *lineBudget) (bool, error) {
	info, err := g.rd.src.fh.Stat()
	if err != nil {
		return false, fmt.Errorf("%w: %s could not be stat'd", errors.ErrLogSourceNotReadable, trimPath(g.rd.src.path))
	}
	if info.Size() >= g.rd.src.off {
		return false, nil
	}
	if err := g.boundary(budget); err != nil {
		return false, err
	}
	head, err := g.f.reclassify(g.rd.src)
	if err != nil {
		return false, err
	}
	g.f.log.Debugf("File log source %s was truncated in place; resuming from the start", trimPath(g.rd.src.path))
	return true, g.rd.push(head, budget.line)
}

func (g *generation) checkReplacement(budget *lineBudget) error {
	candidate, err := g.rd.src.root.Stat(g.rd.src.rel)
	switch {
	case err == nil:
		g.missingSince = time.Time{}
	case stderrors.Is(err, fs.ErrNotExist):
		// The rename-to-recreate window; the held descriptor still reads.
		return g.tolerateMissing(err)
	default:
		// An escaping symlink swapped into the path is not a waiting
		// condition, and nothing is opened for it.
		return fmt.Errorf("%w: %s could not be resolved: %w", openReason(err), trimPath(g.rd.src.path), err)
	}
	if os.SameFile(candidate, g.rd.src.info) {
		return nil
	}

	previous := g.rd.src.info
	previousOff := g.rd.src.off
	previousDec := g.rd.src.dec

	head, err := g.f.openGeneration(g.rd.src, true)
	if err != nil {
		if stderrors.Is(err, errors.ErrNotFound) {
			// The open failed before the held descriptor was given up.
			return g.tolerateMissing(err)
		}
		// Any other refusal ends the session with its own reason:
		// continuation can never widen what may be read.
		return err
	}
	if os.SameFile(g.rd.src.info, previous) {
		// The name was swapped back to the file already being read.
		if _, err := g.rd.src.fh.Seek(previousOff, io.SeekStart); err != nil {
			return fmt.Errorf("%w: %s could not be repositioned", errors.ErrLogSourceNotReadable, trimPath(g.rd.src.path))
		}
		g.rd.src.off = previousOff
		g.rd.src.dec = previousDec
		return nil
	}

	if err := g.boundary(budget); err != nil {
		return err
	}
	g.f.log.Debugf("File log source %s was replaced; following the new file", trimPath(g.rd.src.path))
	return g.rd.push(head, budget.line)
}

func (g *generation) tolerateMissing(cause error) error {
	if g.missingSince.IsZero() {
		g.missingSince = time.Now()
	}
	if time.Since(g.missingSince) > g.f.replaceGrace {
		return fmt.Errorf("%w: %s did not reappear within %s: %w",
			errors.ErrNotFound, trimPath(g.rd.src.path), g.f.replaceGrace, cause)
	}
	return nil
}

// boundary closes out the departing generation before anything of the next one
// is handed on.
func (g *generation) boundary(budget *lineBudget) error {
	// The old generation's unterminated line becomes one complete logical
	// line, counted once.
	if err := g.rd.split.flush(budget.line); err != nil {
		return err
	}
	// Buffered old-generation content is emitted before the rotation is
	// marked, so it is not tagged as belonging to the replacement.
	if err := budget.writer.flush(false); err != nil {
		return err
	}
	budget.writer.pendRotated()
	// The decoder is not reset; it is replaced outright by the new
	// generation's own classification, so any sequence the old one carried
	// goes with it.
	return nil
}
