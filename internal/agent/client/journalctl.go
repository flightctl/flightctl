package client

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/executer"
)

const (
	journalctlCommand = "/usr/bin/journalctl"

	// JournalFormatCat renders the message text alone.
	JournalFormatCat = "cat"
	// JournalFormatShort renders the syslog-style line the log API quotes.
	JournalFormatShort = "short"

	// JournalMaxUnitLength bounds one unit name or pattern.
	JournalMaxUnitLength = devicelogs.MaxUnitLength

	// JournalCursorPrefix introduces the control line --show-cursor appends.
	JournalCursorPrefix = "-- cursor: "

	journalTimestampLayout = "2006-01-02 15:04:05.000000"
)

// MaxJournalSinceSeconds is the largest relative lower bound that can be
// subtracted from an instant without overflowing a duration.
const MaxJournalSinceSeconds = math.MaxInt64 / int64(time.Second)

// JournalPriority is a syslog severity name accepted by the log API.
type JournalPriority string

const (
	JournalPriorityEmergency JournalPriority = devicelogs.PriorityEmergency
	JournalPriorityAlert     JournalPriority = devicelogs.PriorityAlert
	JournalPriorityCritical  JournalPriority = devicelogs.PriorityCritical
	JournalPriorityError     JournalPriority = devicelogs.PriorityError
	JournalPriorityWarning   JournalPriority = devicelogs.PriorityWarning
	JournalPriorityNotice    JournalPriority = devicelogs.PriorityNotice
	JournalPriorityInfo      JournalPriority = devicelogs.PriorityInfo
	JournalPriorityDebug     JournalPriority = devicelogs.PriorityDebug
)

// journalPriorityLevels maps each accepted name to the numeric syslog level
// journalctl is given. The number is passed rather than systemd's own short
// names so there is only one naming scheme to maintain.
var journalPriorityLevels = map[JournalPriority]int{
	JournalPriorityEmergency: 0,
	JournalPriorityAlert:     1,
	JournalPriorityCritical:  2,
	JournalPriorityError:     3,
	JournalPriorityWarning:   4,
	JournalPriorityNotice:    5,
	JournalPriorityInfo:      6,
	JournalPriorityDebug:     7,
}

// Level returns the numeric syslog level p denotes.
func (p JournalPriority) Level() (int, bool) {
	level, ok := journalPriorityLevels[p]
	return level, ok
}

// JournalBoot selects which boot the journal is read from.
type JournalBoot string

const (
	JournalBootCurrent  JournalBoot = devicelogs.BootCurrent
	JournalBootPrevious JournalBoot = devicelogs.BootPrevious
)

// Offset returns the journalctl boot offset b denotes.
func (b JournalBoot) Offset() (string, bool) {
	switch b {
	case JournalBootCurrent:
		return "0", true
	case JournalBootPrevious:
		return "-1", true
	default:
		return "", false
	}
}

var journalBootUnavailableMarkers = []string{
	"no such boot id",
	"data from the specified boot",
	"specified boot id or offset does not exist",
	"failed to look up boot",
}

var journalCursorLostMarkers = []string{"failed to seek to cursor"}

func NewJournalctl(exec executer.Executer, user v1beta1.Username) *Journalctl {
	return &Journalctl{
		exec: exec,
		user: user,
	}
}

type Journalctl struct {
	exec executer.Executer
	user v1beta1.Username
}

// ValidateJournalUnit reports why unit is not an acceptable unit name or
// pattern.
func ValidateJournalUnit(unit string) error {
	if err := devicelogs.ValidateUnit(unit); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrLogInvalidParameters, err)
	}
	return nil
}

// JournalTickCeil rounds t up to the next microsecond tick, which is what an
// inclusive lower bound needs so no entry inside the bound is excluded.
func JournalTickCeil(t time.Time) time.Time {
	rounded := t.Truncate(time.Microsecond)
	if rounded.Before(t) {
		return rounded.Add(time.Microsecond)
	}
	return rounded
}

// JournalTickFloor rounds t down to the microsecond tick, which is what an
// inclusive upper bound needs so no entry outside the bound is included.
func JournalTickFloor(t time.Time) time.Time {
	return t.Truncate(time.Microsecond)
}

// ResolveJournalSince turns a relative lower bound into an instant. A value
// that cannot be represented reports false, meaning unbounded below: clamping
// would place the bound in the future and return nothing.
func ResolveJournalSince(ref time.Time, seconds int64) (time.Time, bool) {
	if seconds < 1 || seconds > MaxJournalSinceSeconds {
		return time.Time{}, false
	}
	return ref.Add(-time.Duration(seconds) * time.Second), true
}

// FormatJournalTimestamp renders t the way journalctl reads a bound. The
// fractional part is always written, because whole seconds would silently
// widen or narrow an inclusive bound.
func FormatJournalTimestamp(t time.Time) string {
	return t.UTC().Format(journalTimestampLayout) + " UTC"
}

// SplitJournalCursor separates the trailing --show-cursor control line from the
// log content. Only the final line is considered: a log line that looks like a
// cursor is content wherever it is not last, and a marker with nothing after it
// names no entry.
func SplitJournalCursor(out string) (string, string) {
	trimmed := strings.TrimSuffix(out, "\n")
	start := strings.LastIndex(trimmed, "\n") + 1
	cursor, ok := strings.CutPrefix(trimmed[start:], JournalCursorPrefix)
	if !ok || cursor == "" {
		return out, ""
	}
	return out[:start], cursor
}

// ClassifyJournalFailure turns a journalctl diagnostic into the sentinel that
// names the outcome, so a caller never has to match on the text itself.
func ClassifyJournalFailure(stderr string, exitCode int) error {
	lowered := strings.ToLower(stderr)
	for _, marker := range journalBootUnavailableMarkers {
		if strings.Contains(lowered, marker) {
			return fmt.Errorf("%w: code: %d: %s", errors.ErrLogBootUnavailable, exitCode, stderr)
		}
	}
	for _, marker := range journalCursorLostMarkers {
		if strings.Contains(lowered, marker) {
			return fmt.Errorf("%w: code: %d: %s", errors.ErrLogCursorLost, exitCode, stderr)
		}
	}
	return errors.FromStderr(stderr, exitCode)
}

type logOptions struct {
	args     []string
	format   string
	maxBytes int
	err      error
}

// fail records why an option could not be expressed. Dropping a filter widens
// the result set, which is the one way a log query can be wrong without
// looking wrong, so the first failure stops the whole invocation.
func (o *logOptions) fail(err error) {
	if o.err == nil {
		o.err = err
	}
}

func (o *logOptions) argv() []string {
	return append([]string{"--no-pager", "--quiet", "-o", o.format}, o.args...)
}

type LogOptions func(*logOptions)

func WithLogUnit(unit string) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-u", unit)
	}
}

func WithLogTag(tag string) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-t", tag)
	}
}

func WithLogSince(t time.Time) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--since", t.Format("2006-01-02 15:04:05"))
	}
}

// WithLogOutputFormat selects the journalctl output format.
func WithLogOutputFormat(format string) LogOptions {
	return func(o *logOptions) {
		o.format = format
	}
}

// WithLogPriority keeps entries of the named severity and every more severe
// one.
func WithLogPriority(priority JournalPriority) LogOptions {
	return func(o *logOptions) {
		level, ok := priority.Level()
		if !ok {
			o.fail(fmt.Errorf("%w: unknown priority %q", errors.ErrLogInvalidParameters, devicelogs.Trim(string(priority))))
			return
		}
		o.args = append(o.args, "-p", strconv.Itoa(level))
	}
}

// WithLogBoot selects which boot is read.
func WithLogBoot(boot JournalBoot) LogOptions {
	return func(o *logOptions) {
		offset, ok := boot.Offset()
		if !ok {
			o.fail(fmt.Errorf("%w: unknown boot selector %q", errors.ErrLogInvalidParameters, devicelogs.Trim(string(boot))))
			return
		}
		o.args = append(o.args, "-b", offset)
	}
}

// WithLogSinceTimestamp sets an inclusive lower bound on entry timestamps.
func WithLogSinceTimestamp(t time.Time) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--since", FormatJournalTimestamp(JournalTickCeil(t)))
	}
}

// WithLogUntilTimestamp sets an inclusive upper bound on entry timestamps. It
// must not be combined with WithLogMaxEntries: journalctl anchors an entry
// budget at the tail of the matched stream and applies the bound only as a
// forward stop condition, which makes a truncated read indistinguishable from
// an exhausted one.
func WithLogUntilTimestamp(t time.Time) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--until", FormatJournalTimestamp(JournalTickFloor(t)))
	}
}

// WithLogMaxEntries bounds how many entries are considered, counted back from
// the end of the matched stream.
func WithLogMaxEntries(entries int64) LogOptions {
	return func(o *logOptions) {
		if entries < 1 {
			o.fail(fmt.Errorf("%w: entry budget must be at least 1, got %d", errors.ErrLogInvalidParameters, entries))
			return
		}
		o.args = append(o.args, "-n", strconv.FormatInt(entries, 10))
	}
}

// WithLogMaxOutputBytes bounds how much stdout is captured.
func WithLogMaxOutputBytes(maxBytes int) LogOptions {
	return func(o *logOptions) {
		o.maxBytes = maxBytes
	}
}

// WithLogShowCursor appends a control line naming the last entry read. Nothing
// is appended when the result is empty.
func WithLogShowCursor() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--show-cursor")
	}
}

// WithLogAfterCursor resumes immediately after the entry the cursor names. The
// value is joined to the flag in one argv element because a cursor contains
// both '=' and ';'.
func WithLogAfterCursor(cursor string) LogOptions {
	return func(o *logOptions) {
		if cursor == "" {
			o.fail(fmt.Errorf("%w: a resume cursor must not be empty", errors.ErrLogInvalidParameters))
			return
		}
		o.args = append(o.args, "--after-cursor="+cursor)
	}
}

// WithLogFollow keeps the invocation running and emits entries as they appear.
func WithLogFollow() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-f")
	}
}

// WithLogAllEntries lifts the entry budget. Without it journalctl supplies a
// follow budget of ten entries, which still bounds the first pass through the
// output loop, so a stream resuming over a larger backlog would deliver ten
// entries and then wait for the next write.
func WithLogAllEntries() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-n", "all")
	}
}

func resolveLogOptions(options []LogOptions) (*logOptions, error) {
	opts := &logOptions{format: JournalFormatShort}
	for _, option := range options {
		option(opts)
	}
	if opts.err != nil {
		return nil, opts.err
	}
	return opts, nil
}

// FollowCmd builds a journalctl invocation without starting it. The output
// bound does not apply: a followed stream has no total size to bound.
func (j *Journalctl) FollowCmd(ctx context.Context, options ...LogOptions) (*exec.Cmd, error) {
	opts, err := resolveLogOptions(options)
	if err != nil {
		return nil, err
	}
	return j.exec.CommandContext(ctx, journalctlCommand, opts.argv()...), nil
}

// Logs returns the message text of the matching entries, one per element, with
// blank lines dropped.
func (j *Journalctl) Logs(ctx context.Context, options ...LogOptions) ([]string, error) {
	// TODO: it appears user systemd instances on RHEL distros generally write to the system journal
	// instead of user specific ones and in fact do not even support reading from user-based journals
	// for general users.
	stdout, err := j.run(ctx, append([]LogOptions{WithLogOutputFormat(JournalFormatCat)}, options...)...)
	if err != nil {
		return nil, err
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	var result []string
	for _, line := range lines {
		if line != "" {
			result = append(result, strings.TrimSpace(line))
		}
	}

	return result, nil
}

// Output returns stdout verbatim. Nothing is trimmed and nothing is dropped:
// a blank line inside a multi-line entry is content.
func (j *Journalctl) Output(ctx context.Context, options ...LogOptions) (string, error) {
	return j.run(ctx, options...)
}

// isUnmatchedUnitFilter reports whether journalctl failed only because a unit
// pattern matched no units. A literal unit that does not exist yields an empty
// result with exit 0, but a wildcard that matches nothing exits 1 with this
// diagnostic and no output. Both mean "no entries", so the wildcard is treated
// the same way. A translated diagnostic will not match and keeps the error path.
func isUnmatchedUnitFilter(stdout, stderr string, exitCode int) bool {
	if exitCode != 1 || stdout != "" {
		return false
	}
	return strings.Contains(stderr, "Failed to add filter for units: No data available")
}

func (j *Journalctl) run(ctx context.Context, options ...LogOptions) (string, error) {
	opts, err := resolveLogOptions(options)
	if err != nil {
		return "", err
	}
	args := opts.argv()

	var stdout, stderr string
	var exitCode int
	if opts.maxBytes > 0 {
		// The bounded executer splits its allowance evenly between stdout and
		// stderr, so asking for twice the bound plus one leaves stdout one byte
		// past the limit, which is what makes an overrun detectable instead of
		// silently truncating.
		stdout, stderr, exitCode = j.exec.ExecuteWithBoundedOutputFromDir(ctx, "", journalctlCommand, args, 2*(opts.maxBytes+1))
	} else {
		stdout, stderr, exitCode = j.exec.ExecuteWithContext(ctx, journalctlCommand, args...)
	}
	if exitCode != 0 {
		if isUnmatchedUnitFilter(stdout, stderr, exitCode) {
			return "", nil
		}
		return "", fmt.Errorf("journalctl logs: %w", ClassifyJournalFailure(stderr, exitCode))
	}
	if opts.maxBytes > 0 && len(stdout) > opts.maxBytes {
		return "", fmt.Errorf("journalctl logs: %w: output exceeds %d bytes", errors.ErrLogBufferExceeded, opts.maxBytes)
	}
	return stdout, nil
}
