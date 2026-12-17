package devicelogs

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

// Service retrieves logs from a device.
type Service interface {
	// GetDeviceLogs returns a stream of log records, or a failure status. A
	// non-OK status and a non-nil stream are never returned together: once a
	// stream exists the response header is committed to 200 and every later
	// failure is in band.
	GetDeviceLogs(ctx context.Context, orgId uuid.UUID, name string, req Request) (RecordStream, domain.Status)
}

// RecordStream yields the records of one response.
type RecordStream interface {
	// Next returns the next record, or false when the response is over.
	Next(ctx context.Context) (Record, bool)
	// Close releases the retrieval. It is safe to call more than once.
	Close()
}

// Request is a device log request exactly as it arrived, before validation.
// Every optional parameter is a pointer so an absent one is distinguishable
// from one supplied empty.
type Request struct {
	Source       string
	Units        []string
	Priority     *string
	Boot         *string
	Path         *string
	Follow       bool
	TailLines    *int64
	LineOffset   *int64
	SinceSeconds *int64
	SinceTime    *string
	UntilTime    *string
}

// Record is one line of the response body: either log content or a terminal
// status, never both.
type Record struct {
	Content         string
	BacklogComplete bool
	Truncated       bool
	Rotated         bool
	Status          *domain.Status
}

// Terminal reports whether this record ends the response. A terminal record
// is always a failure; a successful response carries none.
func (r Record) Terminal() bool { return r.Status != nil }
