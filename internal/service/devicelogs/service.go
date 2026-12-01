// Package devicelogs serves GET /api/v1/devices/{name}/logs: it validates the
// caller's parameters, starts one device.logs.get request on the device's agent
// link, and presents the records that come back as the response the REST layer
// frames.
//
// The division of labour with the transport is deliberate. Everything that
// decides *what the caller is told* lives here -- which parameters are legal,
// which failures are pre-header and which are in-band, and what HTTP status and
// reason each outcome carries -- because all of it is testable without an HTTP
// connection. The transport owns only the framing: reading query parameters off
// the URL and writing records out as newline-delimited JSON.
package devicelogs

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

// Service retrieves a snapshot of one device's logs.
type Service interface {
	// GetDeviceLogs starts a retrieval and returns it once its outcome is no
	// longer in doubt.
	//
	// It blocks until the agent's first message arrives, which is what makes
	// the error-timing rule of the API expressible: a failure that arrives
	// before any content has been produced is returned here as a failed status
	// and nothing is written to the caller, while a retrieval that has produced
	// content returns a stream and reports any later failure as that stream's
	// terminal record. A non-OK status and a non-nil stream are never returned
	// together.
	GetDeviceLogs(ctx context.Context, orgId uuid.UUID, name string, req Request) (RecordStream, domain.Status)
}

// RecordStream is an opened log response: the records it will produce, and the
// way to release what the replica holds for it.
//
// Its first record has already been read by the time it exists, which is what
// fixes the HTTP status: a stream is only ever returned once the response is
// known to begin, so every status this endpoint sends ahead of the body is
// final.
type RecordStream interface {
	// Next returns the next record and reports whether there was one.
	//
	// A false return ends the response, and the records already yielded say
	// why: the retrieval succeeded, in which case every record was content;
	// it failed, in which case the last record was terminal; or the caller
	// went away, in which case nothing more will be written to it anyway.
	Next(ctx context.Context) (Record, bool)

	// Close releases what this replica holds for the request and cancels it
	// on the link, so a caller that stops reading stops the device's work too.
	Close()
}

// Request is one caller's parameters, in the form the service validates.
//
// The time bounds are held as the strings the caller wrote rather than as
// parsed instants, so a malformed bound is rejected by this package -- which
// can name the parameter at fault -- rather than by the transport's parameter
// binding, which cannot say more than that the request did not bind.
//
// Every optional scalar is a pointer because absence and a zero value differ
// for all of them: lineOffset=0 is a legitimate value that the follow rule
// turns on, tailLines=0 and sinceSeconds=0 are rejections rather than
// absences, and a parameter written with an empty value -- "?priority=" --
// was still written. The last is why the string parameters are pointers too:
// collapsing an explicit empty value into absence would silently accept a
// journal filter on a file request, which is precisely the combination the
// rules below exist to refuse.
type Request struct {
	// Source is "journal" or "file" and decides which of the other parameters
	// are permitted. It is required.
	Source string
	// Units are unit names or '*'/'?' patterns. Journal source only.
	Units []string
	// Priority is the lowest severity to return, that level and every more
	// severe one. Journal source only.
	Priority *string
	// Boot selects the current or the previous boot. Journal source only.
	Boot *string
	// Path is an absolute file path within /var/log. File source only, and
	// required there.
	Path *string
	// Follow requests a live stream rather than a finite snapshot.
	Follow bool
	// TailLines bounds the returned window to that many rendered logical
	// content lines, counted from the end of the filtered result.
	TailLines *int64
	// LineOffset offsets the window in rendered logical content lines: from
	// the end of the result when TailLines is set, from the head when it is
	// not.
	LineOffset *int64
	// SinceSeconds bounds the read to the last N seconds. Journal source only,
	// and mutually exclusive with SinceTime.
	SinceSeconds *int64
	// SinceTime is an inclusive lower bound as an RFC 3339 instant. Journal
	// source only, and mutually exclusive with SinceSeconds.
	SinceTime *string
	// UntilTime is an inclusive upper bound as an RFC 3339 instant. Journal
	// source only.
	UntilTime *string
}

// Record is one record of a log response, which the transport renders as one
// line of the newline-delimited JSON body.
//
// A record is either content or a terminal status, never both. A successful
// retrieval is content records alone and ends with no terminal record at all;
// a terminal record is always a failure, and its status carries the HTTP code
// the failure would have been given had it been detected before the header was
// sent.
type Record struct {
	// Content is log text. A record whose content does not end with a newline
	// continues the same logical line, so record boundaries never change which
	// lines a reader reconstitutes.
	Content string
	// BacklogComplete marks the backlog-to-live transition of a follow.
	BacklogComplete bool
	// Truncated reports that the line cap was reached, making this the final
	// content record. It is a success, and is never set on a terminal record.
	Truncated bool
	// Rotated reports the first content from a replacement file after
	// rotation. It is informational and the retrieval continues.
	Rotated bool
	// Status is set on the terminal record and on no other.
	Status *domain.Status
}

// Terminal reports whether this record ends the response.
func (r Record) Terminal() bool { return r.Status != nil }
