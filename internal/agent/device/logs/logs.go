// Package logs retrieves device log snapshots on behalf of the device log API.
//
// Every count the API quotes -- tailLines, lineOffset, the size of a returned
// page -- is denominated in **rendered logical content lines**: the output as
// the source renders it, after all filters, in journalctl's short format for
// the journal and as stored for a file. One journal entry with embedded
// newlines is several lines, so no journalctl flag implements the window
// directly; the window is computed here, over the rendered output.
//
// The package owns no transport. It returns a snapshot and a typed error, and
// the caller decides how to frame them.
package logs

import (
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

const (
	// DefaultScanBudget is the wall time the agent may spend assembling one
	// finite initial selection. It is a ceiling on the whole scan, including
	// every widening round, and it ends at scan completion rather than at
	// first output. A deployment may shorten it; nothing may lengthen it.
	DefaultScanBudget = 60 * time.Second

	// DefaultMaxEntryBudget caps the candidate entry budget handed to
	// journalctl -n across widening rounds. Reaching it fails the request
	// loudly rather than returning a short page.
	DefaultMaxEntryBudget int64 = 1 << 22

	// DefaultMaxBufferBytes caps the rendered candidate set held in memory for
	// one query. It sits above the API's own response ceiling so a legitimate
	// maximum-size response is never rejected by the agent's working buffer.
	DefaultMaxBufferBytes = 128 << 20

	// DefaultMaxLines caps the logical content lines one rendered candidate set
	// is split into. Bounding bytes alone does not bound the split: a working
	// buffer of nothing but terminators costs one byte per line but sixteen per
	// slice header, so DefaultMaxBufferBytes on its own admits a 2 GiB
	// allocation. This sits above DefaultMaxEntryBudget -- an entry renders to
	// at least one line, so a scan that fills the entry budget must still be
	// able to split what it collected -- and far below that degenerate maximum.
	DefaultMaxLines = 1 << 23
)

// Snapshot is one finite, fully assembled selection of log lines.
type Snapshot struct {
	// Lines are the selected rendered logical content lines, oldest first.
	// Each element excludes its terminator; a caller reconstituting the source
	// text joins them with "\n". An unterminated final line in the source is
	// one line here, indistinguishable from a terminated one.
	Lines []string

	// Exhausted reports that the scan reached the start of the filtered result
	// rather than stopping at a budget. A page shorter than the caller asked
	// for is legitimate only when this is true; otherwise the scan failed and
	// no Snapshot is returned at all.
	Exhausted bool

	// Truncated reports that the line cap, and not the end of the filtered
	// result, is why Lines stops where it does.
	//
	// It is a property of a *successful* snapshot: the caller asked for more
	// than the deployment returns in one response and got the cap's worth.
	// Reaching the end of the data is not truncation, and neither is a cap
	// that happens to equal what was asked for, so a response carrying every
	// line that matched never sets this however close to the cap it lands.
	Truncated bool
}

// CapHeadLines holds a head-anchored window to the line cap, reporting whether
// the cap is what shortened it.
//
// The cap is applied at the window's own anchor so a page keeps the shape the
// caller asked for. This is the head-anchored half: the window begins where
// the caller said and the cap takes its tail away. The end-anchored half --
// a window with tailLines -- is not capped here at all; narrowing tailLines
// before the scan gives the same lines without first collecting the ones the
// cap would discard.
//
// A cap of zero or less is no cap.
func CapHeadLines(lines []string, maxLines int64) ([]string, bool) {
	if maxLines <= 0 || int64(len(lines)) <= maxLines {
		return lines, false
	}
	return lines[:maxLines], true
}

// SplitRenderedLines splits rendered source output into logical content lines,
// refusing to allocate more than maxLines of them. A maxLines of zero or less
// is unbounded.
//
// A trailing newline terminates the final line and does not begin another, so
// "a\nb\n" and "a\nb" are both two lines. Nothing is trimmed: leading and
// trailing whitespace and blank lines inside an entry are content.
//
// The count is taken before the split rather than after it: strings.Split
// allocates every line up front, so a check on its result would be a check made
// after the allocation it exists to prevent.
func SplitRenderedLines(out string, maxLines int) ([]string, error) {
	if out == "" {
		return nil, nil
	}
	count := strings.Count(out, "\n") + 1
	if strings.HasSuffix(out, "\n") {
		count--
	}
	if maxLines > 0 && count > maxLines {
		return nil, fmt.Errorf("%w: rendered output holds %d logical lines, the maximum is %d",
			errors.ErrLogBufferExceeded, count, maxLines)
	}
	lines := strings.Split(out, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

// TailWindow returns the tailLines lines ending at len(lines)-lineOffset: drop
// the trailing lineOffset lines, then take the last tailLines of what remains.
//
// Boundaries are line boundaries, not entry boundaries. A page may begin or end
// inside one journal entry's rendered block, and that block is neither
// re-rendered nor padded.
func TailWindow(lines []string, tailLines, lineOffset int64) []string {
	end := int64(len(lines)) - lineOffset
	if end <= 0 {
		return nil
	}
	start := end - tailLines
	if start < 0 {
		start = 0
	}
	return lines[start:end]
}

// HeadWindow returns lines[lineOffset:], the head-relative form used when no
// tailLines is given: there is no window size to anchor at the end, so the
// first lineOffset lines are skipped and the remainder returned. An offset at
// or beyond the end is an empty result, not an error.
func HeadWindow(lines []string, lineOffset int64) []string {
	if lineOffset >= int64(len(lines)) {
		return nil
	}
	return lines[lineOffset:]
}
