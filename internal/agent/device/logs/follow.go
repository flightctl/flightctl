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

// follow streams a file and keeps streaming it across rotation.
//
// A follow has no end of its own. It is not bounded by a duration, by an idle
// period, or by the scan budget, which covers only the finite backlog: a
// healthy session on a quiet file sends nothing for as long as the file stays
// quiet, and silence is not completion. It ends when the caller cancels it,
// when the line cap or the byte ceiling is reached, or when something the
// admission checks refuse takes the path's place.
//
// What it guarantees is weaker than exactly-once and is stated rather than
// implied. Within one generation, between the offset it starts at and the
// point its drain reaches, delivery is ordered and each byte is delivered
// once. Across a rotation delivery is ordered and at-most-once: a writer
// holding the old descriptor can append to it after the drain reached EOF, and
// a writer that truncates and regrows between two polls leaves a gap that no
// size comparison can see. Neither is repaired here; both are named.
func (f *File) follow(ctx context.Context, req FileRequest, sink Sink) error {
	src, head, err := f.admit(req.Path, true)
	if err != nil {
		return err
	}
	defer src.close()

	w := newChunkWriter(sink, f.chunkBytes, f.maxContentBytes)
	rd := newReader(f, src)
	// The cap counts logical lines over the whole session -- the backlog, the
	// generation that follows it, and every replacement after that -- because
	// a cap that reset at a rotation would not be a cap on what the caller
	// receives.
	budget := &lineBudget{writer: w, maxLines: req.MaxLines}

	if err := f.followBacklog(ctx, req, rd, budget, head); err != nil {
		return err
	}
	if budget.reached() {
		// The cap bit inside the backlog. That is a success and the end of the
		// session: there is no live phase to transition to.
		return w.flush(true)
	}
	// The transition is announced even when the backlog was empty, and the
	// session then stays open waiting for the first line. Completing here
	// instead would close a session the caller asked to keep open.
	if err := w.marker(Chunk{BacklogComplete: true}); err != nil {
		return err
	}

	return f.followLive(ctx, rd, budget)
}

// followBacklog emits the part of the file that already existed when the
// session opened.
//
// It is a finite selection, so the scan budget applies to it and tailLines
// selects within it exactly as it does for a snapshot. lineOffset does not
// reach here: a live stream has no end to count back from, and the request is
// refused before this point.
func (f *File) followBacklog(ctx context.Context, req FileRequest, rd *reader, budget *lineBudget, head string) error {
	scanCtx, cancel := context.WithTimeout(ctx, f.scanBudget)
	defer cancel()

	win, err := newWindow(FileRequest{TailLines: req.TailLines, MaxLines: req.MaxLines},
		f.maxBufferBytes, f.maxLines)
	if err != nil {
		return err
	}
	if err := rd.push(head, win.add); err != nil {
		return err
	}

	// The backlog ends where the file ended when it was admitted. The sample
	// the classification read may already have gone past that if the file grew
	// in between; those bytes are backlog too, and rereading them would
	// deliver them twice.
	end := rd.src.info.Size()
	if rd.src.off > end {
		end = rd.src.off
	}
	if _, err := rd.pump(ctx, scanCtx, end, readUntilEnd, func() bool { return win.done }, win.add); err != nil {
		return err
	}

	// The decoder is deliberately not finalised and the trailing partial line
	// deliberately not flushed: this generation has not ended, and the live
	// phase completes both from the bytes that follow.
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

// followLive polls the source, draining and then checking for a rotation, for
// as long as the session lasts.
func (f *File) followLive(ctx context.Context, rd *reader, budget *lineBudget) error {
	gen := &generation{f: f, rd: rd}

	ticker := time.NewTicker(f.pollInterval)
	defer ticker.Stop()

	for {
		// 1. Drain first. No rotation check runs until the held descriptor
		//    returns EOF, which is the invariant that guarantees every byte
		//    visible on it is emitted before any byte of a replacement.
		for {
			reachedEOF, err := rd.pump(ctx, ctx, -1, time.Now().Add(f.drainQuantum), budget.reached, budget.line)
			if budget.reached() {
				// The cap was hit during or after this pump. Any error from
				// the splitter accumulating data past the cap (e.g. an
				// oversized unterminated line in the same decoded chunk) is
				// not a session failure.
				return budget.writer.flush(true)
			}
			if err != nil {
				return err
			}
			if reachedEOF {
				// Source EOF is a flush point. There is no more content to
				// fill the chunk with, so holding it back would delay data
				// already read for as long as the file stays quiet -- which
				// on a log file is most of the time.
				if err := budget.writer.flush(false); err != nil {
					return err
				}
				break
			}
			// The work quantum expired with bytes still to read. Yielding is
			// a scheduling courtesy and nothing else: it ends no session, ends
			// no result, defers no data already read, and above all switches
			// no generation. Only a descriptor that has returned EOF may be
			// rewound or replaced.
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		// 2 and 3. Truncation in place, then replacement. Both may only run
		//    now, and both re-run every admission check against the descriptor
		//    they end up holding.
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

// lineBudget applies the line cap to a stream of logical lines and writes the
// ones that fit.
//
// The cap is not a filter and reaching it is not an error. It is the one way a
// successful follow ends on its own.
type lineBudget struct {
	writer   *chunkWriter
	maxLines int64
	emitted  int64
	capped   bool
}

// line writes one logical content line, or records that the cap stopped it.
func (b *lineBudget) line(line string) error {
	if b.capped {
		return nil
	}
	if b.maxLines > 0 && b.emitted >= b.maxLines {
		b.capped = true
		return nil
	}
	if err := b.writer.write(line + "\n"); err != nil {
		return err
	}
	b.emitted++
	return nil
}

func (b *lineBudget) reached() bool { return b.capped }

// stop records that the cap stopped the stream even though this budget did
// not write the line that proved it, which is how a backlog window that was
// already narrowed reports the same outcome.
//
// Reaching the cap is a success. The flag on the final content message is the
// whole of what distinguishes a capped result from an uncapped one.
func (b *lineBudget) stop() { b.capped = true }

// generation performs the rotation checks and carries the state that spans
// them.
type generation struct {
	f  *File
	rd *reader
	// missingSince is when the path first failed to resolve. It is cleared the
	// moment the path comes back, so a rotator that is slow twice gets the
	// whole grace each time rather than the remainder of the first.
	missingSince time.Time
}

// check runs the truncation and replacement steps, in that order, against a
// descriptor that has returned EOF.
func (g *generation) check(budget *lineBudget) error {
	rewound, err := g.checkTruncation(budget)
	if err != nil {
		return err
	}
	if rewound {
		// The descriptor was rewound to the start of new content. Looking for
		// a replacement in the same pass would compare an identity that has
		// not changed and read the same bytes twice.
		return nil
	}
	return g.checkReplacement(budget)
}

// checkTruncation handles a writer that truncated the file in place, the
// copytruncate style, and reports whether it rewound the descriptor.
//
// The test is the only one available and it sees only the state at poll time.
// If the writer truncates and then writes past the previous offset before the
// next poll, the size is again at or above the held offset, the comparison
// does not fire, and the session resumes at an offset pointing into unrelated
// new content. That is a silent splice. A shorter poll interval narrows the
// window; nothing in this algorithm closes it, and it is recorded rather than
// claimed to be solved.
func (g *generation) checkTruncation(budget *lineBudget) (bool, error) {
	info, err := g.rd.src.fh.Stat()
	if err != nil {
		return false, fmt.Errorf("%w: %s could not be stat'd: %w",
			errors.ErrLogSourceNotReadable, trimPath(g.rd.src.path), err)
	}
	if info.Size() >= g.rd.src.off {
		return false, nil
	}

	if err := g.boundary(budget); err != nil {
		return false, err
	}
	// The content after the truncation is a new generation even though the
	// descriptor is the same one, so it faces the text checks again and the
	// decoder starts from its byte-order mark rather than the old one's state.
	head, err := g.f.reclassify(g.rd.src)
	if err != nil {
		return false, err
	}
	if g.f.log != nil {
		g.f.log.Debugf("File log source %s was truncated in place; resuming from the start",
			trimPath(g.rd.src.path))
	}
	return true, g.rd.push(head, budget.line)
}

// checkReplacement handles a writer that renamed or recreated the file.
//
// The Stat is only a trigger. The agent opens the name through the same root
// and re-derives identity from the descriptor it actually opened, because the
// name may have been replaced again in between; every admission check runs
// against that descriptor and never against the path or the earlier Stat. A
// candidate the checks refuse ends the session with its own reason rather than
// being skipped, so continuation can never widen what may be read.
func (g *generation) checkReplacement(budget *lineBudget) error {
	candidate, err := g.rd.src.root.Stat(g.rd.src.rel)
	switch {
	case err == nil:
		g.missingSince = time.Time{}
	case stderrors.Is(err, fs.ErrNotExist):
		// The rename-to-recreate window. The held descriptor still reads, so
		// the session stays open and keeps delivering whatever is there.
		return g.tolerateMissing(err)
	default:
		// Anything else is the root refusing to resolve the name -- an
		// escaping symlink swapped into the path, most of all. It is not a
		// waiting condition and nothing is opened for it.
		return fmt.Errorf("%w: %s could not be resolved: %w",
			openReason(err), trimPath(g.rd.src.path), err)
	}

	if os.SameFile(candidate, g.rd.src.info) {
		return nil
	}

	// The identity that decides this is the one on the descriptor finally
	// held, not the one the trigger saw. Everything needed to undo the open is
	// kept until that is known: the offset reached, and the decoder with
	// whatever incomplete sequence it carries.
	previous, previousOff, previousDec := g.rd.src.info, g.rd.src.off, g.rd.src.dec

	head, err := g.f.openGeneration(g.rd.src, true)
	if err != nil {
		if stderrors.Is(err, errors.ErrNotFound) {
			// The name resolved for the trigger and was gone by the time it
			// was opened: the same rename-to-recreate window, caught one step
			// later. Only the open can fail this way, and it fails before the
			// held descriptor is given up, so the session keeps reading that
			// descriptor for as long as the grace allows.
			return g.tolerateMissing(err)
		}
		return err
	}
	if os.SameFile(g.rd.src.info, previous) {
		// The name was swapped back between the trigger and the open, so the
		// descriptor now held is the same file after all. Nothing rotated: the
		// reader is restored to exactly where it was, no boundary is declared,
		// and no rotation is announced for content that never changed
		// generation.
		if _, seekErr := g.rd.src.fh.Seek(previousOff, io.SeekStart); seekErr != nil {
			return fmt.Errorf("%w: %s could not be repositioned: %w",
				errors.ErrLogSourceNotReadable, trimPath(g.rd.src.path), seekErr)
		}
		g.rd.src.off = previousOff
		g.rd.src.dec = previousDec
		return nil
	}

	// A genuinely new generation. The old one is closed out before anything of
	// the new one is handed on, so the two cannot be spliced into one line.
	if err := g.boundary(budget); err != nil {
		return err
	}
	if g.f.log != nil {
		g.f.log.Debugf("File log source %s was replaced; following the new file", trimPath(g.rd.src.path))
	}
	return g.rd.push(head, budget.line)
}

// tolerateMissing keeps the session open while the path does not resolve, up
// to the grace, and ends it with the reason that applies once the grace is
// spent.
func (g *generation) tolerateMissing(cause error) error {
	now := time.Now()
	if g.missingSince.IsZero() {
		g.missingSince = now
	}
	if waited := now.Sub(g.missingSince); waited > g.f.replaceGrace {
		return fmt.Errorf("%w: %s did not reappear within %s: %w",
			errors.ErrNotFound, trimPath(g.rd.src.path), g.f.replaceGrace, cause)
	}
	return nil
}

// boundary closes the generation that is ending.
//
// The unterminated line the old generation left is flushed as a complete
// logical line, counted once, before anything of the next generation is
// handed on. Only whole lines are ever written, so nothing of it has reached
// the wire already: it can be neither duplicated nor spliced onto what
// follows. The decoder is not reset here because it is replaced outright --
// the new generation is classified from its own start, so its byte-order mark
// is that generation's and any sequence the old decoder still carried goes
// with it. The rotation is marked pending so that the first message carrying
// content from the replacement says so, and a replacement that is still empty
// announces nothing until it has content to announce it against.
func (g *generation) boundary(budget *lineBudget) error {
	if err := g.rd.split.flush(budget.line); err != nil {
		return err
	}
	// Emit any buffered old-generation content before marking the
	// rotation, so it is not incorrectly tagged as belonging to the
	// replacement.
	if err := budget.writer.flush(false); err != nil {
		return err
	}
	budget.writer.pendRotated()
	return nil
}
