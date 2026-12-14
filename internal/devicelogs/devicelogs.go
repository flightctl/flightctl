// Package devicelogs holds the request and record vocabulary that the control
// plane and the device agent share when logs are retrieved from a device.
//
// Every count the vocabulary quotes - tailLines, lineOffset, the line cap - is
// denominated in rendered logical content lines after all filters have been
// applied, not in journal entries or source bytes.
package devicelogs

import (
	"fmt"
	"strings"
	"time"
)

// Log sources a request may name.
const (
	SourceJournal = "journal"
	SourceFile    = "file"
)

const (
	// MaxUnits bounds how many unit patterns one request may carry.
	MaxUnits = 128
	// ResponseByteCeiling bounds the decoded log text one response may carry.
	ResponseByteCeiling int64 = 100 << 20
	// DefaultMaxLines is the shipped default for the service line cap.
	DefaultMaxLines int64 = 1000
)

// TimestampLayout is the only timestamp spelling the wire accepts: an RFC 3339
// UTC instant at microsecond resolution.
const TimestampLayout = "2006-01-02T15:04:05.000000Z"

// Params is a validated log query. It is produced by the service from a REST
// request and consumed by the agent after transport decoding.
type Params struct {
	Source  string
	Journal *JournalParams
	File    *FileParams
	Follow  bool
	// TailLines counts rendered lines back from the end of the result. Zero
	// means the parameter was absent.
	TailLines int64
	// LineOffset is a pointer because zero is a meaningful present value.
	LineOffset *int64
	// MaxLines is the service line cap. Zero means absent; only the service
	// sets it, never a caller.
	MaxLines int64
}

// JournalParams holds the journal-only filters.
type JournalParams struct {
	Units    []string
	Priority string
	Boot     string
	// SinceSeconds selects entries from the last N seconds. Zero means absent.
	SinceSeconds int64
	// SinceTime is an inclusive lower bound on entry timestamps.
	SinceTime *time.Time
	// UntilTime is an inclusive upper bound on entry timestamps.
	UntilTime *time.Time
}

// FileParams holds the file-only filters.
type FileParams struct {
	Path string
}

// Payload is one message of log content travelling from the device.
type Payload struct {
	// Content is log text. A payload whose content does not end with a newline
	// continues the same logical line, so payload boundaries never change which
	// lines a reader reconstitutes.
	Content string
	// BacklogComplete marks the transition from the backlog to live output.
	BacklogComplete bool
	// Truncated reports that the line cap was reached, making this the final
	// content payload. It is a successful outcome.
	Truncated bool
	// Rotated reports the first content read from a replacement file.
	Rotated bool
}

// FormatTimestamp renders t in the only spelling the wire accepts, discarding
// any resolution finer than a microsecond.
func FormatTimestamp(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(TimestampLayout)
}

// ParseTimestamp reads a wire timestamp. A non-Z offset or a resolution other
// than microseconds is refused rather than converted, so the two ends cannot
// disagree about which instant an inclusive bound names.
func ParseTimestamp(member, raw string) (time.Time, error) {
	t, err := time.Parse(TimestampLayout, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf(
			"member %q is not an RFC 3339 UTC instant with microsecond precision and a Z offset: %q",
			member, Trim(raw))
	}
	return t.UTC(), nil
}

// Trim bounds text that came from somewhere else before it is placed in a
// message a caller will read.
func Trim(s string) string {
	const max = 64
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "..."
}
