// Package logs retrieves log content from a device's journal and from files
// under a compiled-in permitted root.
//
// Every count the log API quotes - tailLines, lineOffset, the line cap - is
// denominated in rendered logical content lines: the text after all filters
// have been applied, in journalctl's short format for the journal and as
// stored for a file. One journal entry whose message spans several lines is
// several lines here. No journalctl flag implements that window, so the window
// is computed over rendered output rather than delegated.
//
// The package owns no transport. It returns a snapshot or a sequence of chunks
// and a typed error, and leaves the caller to decide how those travel.
package logs

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
)

const (
	// DefaultScanBudget bounds a whole scan, including every widening round,
	// and ends at scan completion rather than at first output. A deployment
	// may shorten it, never lengthen it.
	DefaultScanBudget = 60 * time.Second
	// DefaultMaxEntryBudget caps the candidate entry budget handed to
	// journalctl across widening rounds. Reaching it fails loudly rather than
	// returning a page that is short for a reason the caller cannot see.
	DefaultMaxEntryBudget int64 = 1 << 22
	// DefaultMaxBufferBytes caps the rendered candidate set held in memory for
	// one query. It sits above the response ceiling so a legitimate
	// maximum-size response is never rejected by the working buffer.
	DefaultMaxBufferBytes = 128 << 20
	// DefaultMaxLines caps how many logical lines one rendered candidate set is
	// split into. Bounding bytes alone does not bound the split: a buffer of
	// nothing but terminators costs one byte per line but sixteen per slice
	// header, so the byte bound alone would admit an allocation an order of
	// magnitude larger. It sits above DefaultMaxEntryBudget because an entry
	// renders to at least one line.
	DefaultMaxLines int64 = 1 << 23
	// DefaultChunkBytes is how much content one emitted chunk carries. It is
	// not a result limit: a selection larger than one chunk is sent as several
	// chunks and is the same selection.
	DefaultChunkBytes = 32 << 10
	// DefaultMaxContentBytes bounds the decoded log text one response carries.
	DefaultMaxContentBytes int64 = 100 << 20
	// minChunkBytes is the smallest chunk that can still hold one rune.
	minChunkBytes = utf8.UTFMax
)

// Chunk is one message of log content on its way to the caller. A chunk whose
// Content does not end in a newline continues the same logical line, so chunk
// boundaries never change which lines a reader reconstitutes. The flags are
// metadata and never content: none is a logical line and none counts against
// the line cap.
type Chunk struct {
	Content         string
	BacklogComplete bool
	Truncated       bool
	Rotated         bool
}

// Sink receives chunks. An error stops the retrieval and is returned to the
// caller unchanged, so a transport fault is never reported as a source fault.
type Sink func(Chunk) error

// Snapshot is a finite selection of rendered logical content lines.
type Snapshot struct {
	// Lines holds the selected lines oldest first, with their terminators
	// excluded; rejoin them with "\n". An unterminated final source line is one
	// line here, indistinguishable from a terminated one.
	Lines []string
	// Exhausted reports that the scan reached the start of the filtered result
	// rather than stopping at a budget. A page shorter than the one requested
	// is legitimate only when this is set.
	Exhausted bool
	// Truncated reports that the line cap, rather than the end of the data, is
	// why Lines stops. It is a property of a successful snapshot. A response
	// carrying every matching line never sets it, however close to the cap it
	// lands.
	Truncated bool
}

// CapHeadLines keeps at most maxLines from the head of lines and reports
// whether anything was dropped. The end-anchored half of the window is capped
// by narrowing tailLines before the scan, because there the lines the cap
// would discard are the oldest.
func CapHeadLines(lines []string, maxLines int64) ([]string, bool) {
	if maxLines <= 0 || int64(len(lines)) <= maxLines {
		return lines, false
	}
	return lines[:maxLines], true
}

// SplitRenderedLines splits rendered output into logical content lines.
// Nothing is trimmed: leading and trailing whitespace and blank lines are
// content.
func SplitRenderedLines(out string, maxLines int64) ([]string, error) {
	if out == "" {
		return nil, nil
	}
	// Counting before splitting matters: strings.Split allocates the whole
	// result up front, so a buffer that is all terminators would be split
	// before the cap could refuse it.
	count := int64(strings.Count(out, "\n")) + 1
	if strings.HasSuffix(out, "\n") {
		count--
	}
	if maxLines > 0 && count > maxLines {
		return nil, fmt.Errorf("%w: rendered output holds %d logical lines, the maximum is %d",
			errors.ErrLogBufferExceeded, count, maxLines)
	}
	lines := strings.Split(out, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

// TailWindow returns the tailLines lines ending lineOffset lines before the end
// of lines. Boundaries are line boundaries and not entry boundaries, so a page
// may begin or end inside one entry's rendered block; that block is neither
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

// HeadWindow skips lineOffset lines from the head of lines. An offset at or
// beyond the end is an empty result, not an error.
func HeadWindow(lines []string, lineOffset int64) []string {
	if lineOffset >= int64(len(lines)) {
		return nil
	}
	return lines[lineOffset:]
}

func addInt64(a, b int64) (int64, bool) {
	sum := a + b
	if (a > 0 && b > 0 && sum < 0) || (a < 0 && b < 0 && sum >= 0) {
		return 0, false
	}
	return sum, true
}

func mulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	product := a * b
	if product/b != a {
		return 1<<63 - 1
	}
	return product
}

func ceilDivInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	sum, ok := addInt64(a, b-1)
	if !ok {
		return 1<<63 - 1
	}
	return sum / b
}
