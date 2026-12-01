package devicelogs

import (
	"fmt"
	"math"
	"net/http"
	"path"
	"strings"
	"time"

	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
)

// PermittedFileRoot is the only directory a file source may read from. A path
// that does not resolve inside it after lexical cleaning is refused here, and
// the agent refuses it again -- including for a replacement file that leaves
// the root after rotation, which this service never sees.
const PermittedFileRoot = "/var/log"

// validate checks one caller's request and, if it is legal, builds the link
// parameters that express it.
//
// Every refusal names the parameter at fault, because "invalid parameters" on
// a request with twelve of them tells a caller nothing they can act on. Each
// is decided before anything is dispatched, so a rejected request reaches no
// device and starts no source work.
//
// The structural rules are rejections rather than silent precedence. Supplying
// a journal filter with source=file, or both time-bound forms at once, or an
// offset into a live stream, each describes a retrieval that has no single
// obvious reading; answering one of the two possible readings would answer a
// question the caller did not ask.
func validate(req Request) (*wire.Params, domain.Status) {
	switch req.Source {
	case "":
		return nil, invalid("%q is required and must be %q or %q", "source", wire.SourceJournal, wire.SourceFile)
	case wire.SourceJournal, wire.SourceFile:
	default:
		return nil, invalid("%q is %q, which is neither %q nor %q", "source", trim(req.Source), wire.SourceJournal, wire.SourceFile)
	}

	params := &wire.Params{Source: req.Source, Follow: req.Follow}

	if req.LineOffset != nil {
		if *req.LineOffset < 0 {
			return nil, invalid("%q is %d, which is negative", "lineOffset", *req.LineOffset)
		}
		if req.Follow {
			return nil, invalid("%q may not be combined with %q: a live stream has no end to count back from and no fixed head to skip forward from", "lineOffset", "follow")
		}
		offset := *req.LineOffset
		params.LineOffset = &offset
	}
	if req.TailLines != nil {
		if *req.TailLines < 1 {
			return nil, invalid("%q is %d, and must be at least 1", "tailLines", *req.TailLines)
		}
		params.TailLines = *req.TailLines
		// The two are added together to size the candidate scan, so a pair
		// that overflows is refused here rather than wrapping into a small
		// window that would look like a legitimate answer.
		if params.LineOffset != nil && *params.LineOffset > math.MaxInt64-params.TailLines {
			return nil, invalid("%q and %q sum to more than the largest representable line count", "tailLines", "lineOffset")
		}
	}

	if req.Source == wire.SourceFile {
		return validateFile(req, params)
	}
	return validateJournal(req, params)
}

// validateJournal rejects the file-only parameter and checks the journal
// filters.
func validateJournal(req Request, params *wire.Params) (*wire.Params, domain.Status) {
	// Presence and not emptiness. "?path=" names the parameter as surely as
	// "?path=/var/log/messages" does, and answering it with a journal read
	// would honour neither reading of the request.
	if req.Path != nil {
		return nil, invalid("%q is not accepted with %s=%q", "path", "source", wire.SourceJournal)
	}

	journal := &wire.JournalParams{}

	if len(req.Units) > wire.MaxUnits {
		return nil, invalid("%d %q values were supplied, and the maximum is %d", len(req.Units), "units", wire.MaxUnits)
	}
	for _, unit := range req.Units {
		if err := wire.ValidateUnit(unit); err != nil {
			return nil, invalid("%q is invalid: %v", "units", err)
		}
	}
	journal.Units = req.Units

	if req.Priority != nil {
		if !wire.ValidPriority(*req.Priority) {
			return nil, invalid("%q is %q, and must be one of %s", "priority", trim(*req.Priority), strings.Join(wire.Priorities(), ", "))
		}
		journal.Priority = *req.Priority
	}
	if req.Boot != nil {
		if !wire.ValidBoot(*req.Boot) {
			return nil, invalid("%q is %q, and must be one of %s", "boot", trim(*req.Boot), strings.Join(wire.Boots(), ", "))
		}
		journal.Boot = *req.Boot
	}

	if req.SinceSeconds != nil {
		if *req.SinceSeconds < 1 {
			return nil, invalid("%q is %d, and must be at least 1", "sinceSeconds", *req.SinceSeconds)
		}
		if req.SinceTime != nil {
			return nil, invalid("%q and %q are mutually exclusive", "sinceSeconds", "sinceTime")
		}
		journal.SinceSeconds = *req.SinceSeconds
	}

	var status domain.Status
	// The two bounds round in opposite directions because both are inclusive
	// and the journal's resolution is the microsecond: rounding the lower
	// bound up and the upper bound down keeps the interval inside the one the
	// caller asked for, where rounding both the same way would admit entries
	// outside it.
	if journal.SinceTime, status = parseBound(req.SinceTime, "sinceTime", roundUp); status.Code != http.StatusOK {
		return nil, status
	}
	if journal.UntilTime, status = parseBound(req.UntilTime, "untilTime", roundDown); status.Code != http.StatusOK {
		return nil, status
	}

	params.Journal = journal
	return params, domain.StatusOK()
}

// validateFile rejects every journal-only parameter and checks the path.
func validateFile(req Request, params *wire.Params) (*wire.Params, domain.Status) {
	for _, rejected := range []struct {
		name    string
		present bool
	}{
		{"units", len(req.Units) > 0},
		{"priority", req.Priority != nil},
		{"boot", req.Boot != nil},
		{"sinceSeconds", req.SinceSeconds != nil},
		{"sinceTime", req.SinceTime != nil},
		{"untilTime", req.UntilTime != nil},
	} {
		if rejected.present {
			return nil, invalid("%q is not accepted with %s=%q", rejected.name, "source", wire.SourceFile)
		}
	}

	// An omitted path and an empty one are the same incomplete request: a
	// caller who wrote "?path=" named no path any more than one who left the
	// parameter out. Both are InvalidParameters rather than a containment
	// refusal, because there is nothing here the caller was told they may not
	// read -- the refusals below are for a path they actually supplied.
	if req.Path == nil || *req.Path == "" {
		return nil, invalid("%q is required with %s=%q", "path", "source", wire.SourceFile)
	}
	if status := validatePath(*req.Path); status.Code != http.StatusOK {
		return nil, status
	}

	params.File = &wire.FileParams{Path: *req.Path}
	return params, domain.StatusOK()
}

// validatePath holds a file path to the shape and the root the API permits.
//
// Every refusal here is SourceNotPermitted, and that is the whole of the
// distinction this endpoint draws about a path: a path the caller did not
// supply is an incomplete request and is InvalidParameters, while a path they
// did supply and may not read is a containment verdict. Length, a NUL, a
// trailing separator, a '..' segment and the root itself are all the same
// answer -- the caller named somewhere this API will not read from -- and
// splitting them between two reasons would make a caller parse messages to
// learn which of their path constraints they had broken.
//
// It is also the reason the agent gives for the same path. The two ends refuse
// the same set and name the refusal the same way, so a path rejected before
// dispatch and one rejected on the device are indistinguishable to a caller,
// which is what lets the agent's re-check of a post-rotation replacement reuse
// the name without inventing a second one.
func validatePath(p string) domain.Status {
	if len(p) > wire.MaxPathLength {
		return notPermitted("%q is %d bytes, and the maximum is %d", "path", len(p), wire.MaxPathLength)
	}
	if strings.ContainsRune(p, 0) {
		return notPermitted("%q contains a NUL byte", "path")
	}
	if strings.HasSuffix(p, "/") {
		return notPermitted("%q ends with %q, which names a directory rather than a file", "path", "/")
	}
	if !strings.HasPrefix(p, "/") {
		return notPermitted("%q is %q, which is not absolute", "path", trim(p))
	}
	// Rejected outright rather than left to lexical cleaning. A '..' that
	// happens to resolve back inside the root is still a caller reaching for
	// one, and the cleaned form is not what they wrote.
	for _, segment := range strings.Split(p, "/") {
		if segment == ".." {
			return notPermitted("%q contains a %q segment", "path", "..")
		}
	}
	cleaned := path.Clean(p)
	if cleaned != PermittedFileRoot && !strings.HasPrefix(cleaned, PermittedFileRoot+"/") {
		return notPermitted("%q resolves to %q, which is outside %q", "path", trim(cleaned), PermittedFileRoot)
	}
	return domain.StatusOK()
}

type rounding int

const (
	roundUp rounding = iota
	roundDown
)

// parseBound reads one optional time bound.
//
// The wire carries microsecond resolution, so a bound given more precisely has
// to land on a representable tick. Which way it is moved is decided by the
// caller rather than truncated uniformly, because both bounds are inclusive:
// truncating a lower bound would widen the interval past what was asked for.
func parseBound(raw *string, name string, round rounding) (*time.Time, domain.Status) {
	if raw == nil {
		return nil, domain.StatusOK()
	}
	parsed, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, invalid("%q is %q, which is not an RFC 3339 instant", name, trim(*raw))
	}
	utc := parsed.UTC()
	if rem := utc.Nanosecond() % int(time.Microsecond); rem != 0 && round == roundUp {
		utc = utc.Add(time.Duration(int(time.Microsecond) - rem))
	}
	utc = utc.Truncate(time.Microsecond)
	return &utc, domain.StatusOK()
}

func invalid(format string, args ...any) domain.Status {
	return domain.NewFailureStatus(http.StatusBadRequest, ReasonInvalidParameters, fmt.Sprintf(format, args...))
}

func notPermitted(format string, args ...any) domain.Status {
	return domain.NewFailureStatus(http.StatusBadRequest, ReasonSourceNotPermitted, fmt.Sprintf(format, args...))
}
