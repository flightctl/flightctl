package devicelogs

import (
	"fmt"
	"math"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
)

// PermittedFileRoot is the only directory tree a file log request may name.
// It is stated here as well as on the device because a caller is told why its
// request was refused without a device being involved at all.
const PermittedFileRoot = "/var/log"

func invalid(format string, args ...any) domain.Status {
	return domain.NewFailureStatus(http.StatusBadRequest, devicelogs.ReasonInvalidParameters, fmt.Sprintf(format, args...))
}

func notPermitted(format string, args ...any) domain.Status {
	return domain.NewFailureStatus(http.StatusBadRequest, devicelogs.ReasonSourceNotPermitted, fmt.Sprintf(format, args...))
}

// validate turns a request into parameters, or says why it will not be served.
// A refused request reaches no device.
func validate(req Request) (*devicelogs.Params, domain.Status) {
	switch req.Source {
	case "":
		return nil, invalid("%q is required and must be %q or %q", "source", devicelogs.SourceJournal, devicelogs.SourceFile)
	case devicelogs.SourceJournal, devicelogs.SourceFile:
	default:
		return nil, invalid("%q is %q, which is neither %q nor %q",
			"source", devicelogs.Trim(req.Source), devicelogs.SourceJournal, devicelogs.SourceFile)
	}

	params := &devicelogs.Params{Source: req.Source, Follow: req.Follow}

	if req.LineOffset != nil {
		if *req.LineOffset < 0 {
			return nil, invalid("%q is %d, which is negative", "lineOffset", *req.LineOffset)
		}
		if req.Follow {
			return nil, invalid("%q may not be combined with %q: a live stream has no end to count back from and no fixed head to skip forward from",
				"lineOffset", "follow")
		}
		offset := *req.LineOffset
		params.LineOffset = &offset
	}

	if req.TailLines != nil {
		if *req.TailLines < 1 {
			return nil, invalid("%q is %d, and must be at least 1", "tailLines", *req.TailLines)
		}
		params.TailLines = *req.TailLines
		if params.LineOffset != nil && *params.LineOffset > math.MaxInt64-params.TailLines {
			return nil, invalid("%q and %q sum to more than the largest representable line count", "tailLines", "lineOffset")
		}
	}

	if req.Source == devicelogs.SourceFile {
		return validateFile(req, params)
	}
	return validateJournal(req, params)
}

func validateJournal(req Request, params *devicelogs.Params) (*devicelogs.Params, domain.Status) {
	// A supplied-but-empty path is still a path, and naming one with this
	// source is a mistake worth reporting rather than ignoring.
	if req.Path != nil {
		return nil, invalid("%q is not accepted with %s=%q", "path", "source", devicelogs.SourceJournal)
	}
	if len(req.Units) > devicelogs.MaxUnits {
		return nil, invalid("%d %q values were supplied, and the maximum is %d", len(req.Units), "units", devicelogs.MaxUnits)
	}
	for _, unit := range req.Units {
		if err := devicelogs.ValidateUnit(unit); err != nil {
			return nil, invalid("%q is invalid: %v", "units", err)
		}
	}

	journal := &devicelogs.JournalParams{Units: req.Units}

	if req.Priority != nil {
		if !devicelogs.ValidPriority(*req.Priority) {
			return nil, invalid("%q is %q, and must be one of %s",
				"priority", devicelogs.Trim(*req.Priority), strings.Join(devicelogs.Priorities(), ", "))
		}
		journal.Priority = *req.Priority
	}
	if req.Boot != nil {
		if !devicelogs.ValidBoot(*req.Boot) {
			return nil, invalid("%q is %q, and must be one of %s",
				"boot", devicelogs.Trim(*req.Boot), strings.Join(devicelogs.Boots(), ", "))
		}
		journal.Boot = *req.Boot
	}
	if req.SinceSeconds != nil {
		if *req.SinceSeconds < 1 {
			return nil, invalid("%q is %d, and must be at least 1", "sinceSeconds", *req.SinceSeconds)
		}
		if req.SinceTime != nil {
			// A rejection rather than a precedence rule: a caller who stated
			// two lower bounds does not know which one it will get.
			return nil, invalid("%q and %q are mutually exclusive", "sinceSeconds", "sinceTime")
		}
		journal.SinceSeconds = *req.SinceSeconds
	}

	since, status := parseBound(req.SinceTime, "sinceTime", roundUp)
	if status.Code != http.StatusOK {
		return nil, status
	}
	journal.SinceTime = since

	until, status := parseBound(req.UntilTime, "untilTime", roundDown)
	if status.Code != http.StatusOK {
		return nil, status
	}
	journal.UntilTime = until

	params.Journal = journal
	return params, domain.StatusOK()
}

func validateFile(req Request, params *devicelogs.Params) (*devicelogs.Params, domain.Status) {
	for _, rejected := range []struct {
		name     string
		supplied bool
	}{
		{name: "units", supplied: len(req.Units) > 0},
		{name: "priority", supplied: req.Priority != nil},
		{name: "boot", supplied: req.Boot != nil},
		{name: "sinceSeconds", supplied: req.SinceSeconds != nil},
		{name: "sinceTime", supplied: req.SinceTime != nil},
		{name: "untilTime", supplied: req.UntilTime != nil},
	} {
		if rejected.supplied {
			return nil, invalid("%q is not accepted with %s=%q", rejected.name, "source", devicelogs.SourceFile)
		}
	}

	// An omitted or empty path is an incomplete request rather than a refused
	// source, so it carries the incompleteness reason.
	if req.Path == nil || *req.Path == "" {
		return nil, invalid("%q is required with %s=%q", "path", "source", devicelogs.SourceFile)
	}
	if status := validatePath(*req.Path); status.Code != http.StatusOK {
		return nil, status
	}

	params.File = &devicelogs.FileParams{Path: *req.Path}
	return params, domain.StatusOK()
}

// validatePath refuses every path the device would refuse, with one reason, so
// a caller is told the same thing whichever end decided.
func validatePath(p string) domain.Status {
	if len(p) > devicelogs.MaxPathLength {
		return notPermitted("%q is %d bytes, and the maximum is %d", "path", len(p), devicelogs.MaxPathLength)
	}
	if strings.ContainsRune(p, 0) {
		return notPermitted("%q contains a NUL byte", "path")
	}
	if strings.HasSuffix(p, "/") {
		return notPermitted("%q ends with %q, which names a directory rather than a file", "path", "/")
	}
	if !strings.HasPrefix(p, "/") {
		return notPermitted("%q is %q, which is not absolute", "path", devicelogs.Trim(p))
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == ".." {
			return notPermitted("%q contains a %q segment", "path", "..")
		}
	}
	cleaned := path.Clean(p)
	if cleaned != PermittedFileRoot && !strings.HasPrefix(cleaned, PermittedFileRoot+"/") {
		return notPermitted("%q resolves to %q, which is outside %q", "path", devicelogs.Trim(cleaned), PermittedFileRoot)
	}
	return domain.StatusOK()
}

type rounding int

const (
	roundUp rounding = iota
	roundDown
)

// parseBound normalizes a time bound to the microsecond resolution the wire
// carries. Both bounds are inclusive, so the lower one rounds up and the
// upper one rounds down, keeping the interval inside what was asked for.
func parseBound(raw *string, name string, round rounding) (*time.Time, domain.Status) {
	if raw == nil {
		return nil, domain.StatusOK()
	}
	parsed, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, invalid("%q is %q, which is not an RFC 3339 instant", name, devicelogs.Trim(*raw))
	}
	utc := parsed.UTC()
	if rem := utc.Nanosecond() % 1000; rem != 0 && round == roundUp {
		utc = utc.Add(time.Duration(1000 - rem))
	}
	utc = utc.Truncate(time.Microsecond)
	return &utc, domain.StatusOK()
}
