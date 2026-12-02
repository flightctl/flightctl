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
	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/pkg/executer"
)

const (
	journalctlCommand = "/usr/bin/journalctl"

	// JournalFormatCat renders the message field alone, with no timestamp,
	// hostname or unit prefix. It is what the agent's own internal log
	// collection has always asked for.
	JournalFormatCat = "cat"
	// JournalFormatShort is journalctl's default rendering and the one the
	// device log API returns, byte-identical to what operators read today.
	JournalFormatShort = "short"

	// JournalMaxUnitLength is the longest unit name or pattern accepted.
	JournalMaxUnitLength = devicelogs.MaxUnitLength

	// JournalCursorPrefix introduces the control line journalctl writes for
	// --show-cursor. The line is written to stdout after every entry of a
	// finite read, so a reader that returns journal text verbatim has to
	// separate it from content rather than pass it on as a log line.
	JournalCursorPrefix = "-- cursor: "

	// journalTimestampLayout is the systemd.time(7) absolute form, to the
	// microsecond. The zone is appended separately: "UTC" is not a layout
	// element, and spelling it out keeps the intent obvious.
	journalTimestampLayout = "2006-01-02 15:04:05.000000"
)

// MaxJournalSinceSeconds is the longest relative window that can be turned into
// an instant. A time.Duration is an int64 count of nanoseconds, so a window
// beyond this many seconds has no representable start; ResolveJournalSince
// reports such a window as unbounded rather than overflowing into a bound in
// the future, which would silently return nothing.
const MaxJournalSinceSeconds = math.MaxInt64 / int64(time.Second)

// JournalPriority is a syslog severity named as the device log API names it.
// Filtering on a priority selects that level and every more severe one.
type JournalPriority string

// The spellings come from the wire schema both ends share rather than being
// written out again here, so the set this type can name and the set a REST
// caller may send are one set.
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

// journalPriorityLevels maps each named priority onto its syslog numeric
// severity. The numeric form is what reaches journalctl: it accepts both the
// number and its own short names ("emerg", "crit", "err"), but those short
// names are not the names this API uses, so translating to the number avoids
// maintaining a second naming scheme that only coincidentally lines up.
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

// Level returns the syslog numeric severity for p, and whether p is a priority
// this API defines.
func (p JournalPriority) Level() (int, bool) {
	level, ok := journalPriorityLevels[p]
	return level, ok
}

// JournalBoot selects which boot the journal is read from.
type JournalBoot string

const (
	JournalBootCurrent JournalBoot = devicelogs.BootCurrent
	// JournalBootPrevious reads the boot before the current one. It returns
	// data only on a device whose journal persists across reboots; supported
	// device images keep journald volatile, so the ordinary outcome is
	// errors.ErrLogBootUnavailable.
	JournalBootPrevious JournalBoot = devicelogs.BootPrevious
)

// Offset returns the journalctl -b argument for b, and whether b is a selector
// this API defines.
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

// journalBootUnavailableMarkers are the lowercased stderr fragments systemd
// emits across supported versions when the requested boot holds no data. They
// are matched before the generic stderr classification, which would otherwise
// fold "No such boot ID in journal" into the generic not-found error.
var journalBootUnavailableMarkers = []string{
	"no such boot id",
	"data from the specified boot",
	"specified boot id or offset does not exist",
	"failed to look up boot",
}

// journalCursorLostMarkers are the lowercased stderr fragments systemd writes
// when it cannot take the position it was asked to resume from.
//
// Only an unusable cursor reaches stderr. A cursor that is merely no longer in
// the journal is seeked to approximately and reported as success, which is why
// this is a diagnostic and not the whole defence.
var journalCursorLostMarkers = []string{
	"failed to seek to cursor",
}

// ValidateJournalUnit reports whether unit is a unit name or pattern this API
// accepts, as a device-side error.
//
// The rule itself belongs to the wire schema both ends share, because the REST
// service applies it before dispatch so a caller learns which parameter is at
// fault, and a second copy of the charset here would change which patterns
// match if the two ever drifted.
func ValidateJournalUnit(unit string) error {
	if err := devicelogs.ValidateUnit(unit); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrLogInvalidParameters, err)
	}
	return nil
}

// JournalTickCeil rounds t up to the next journal microsecond tick, the
// smallest representable instant at or after t. It is the correct rounding for
// an inclusive lower bound: no entry between t and the returned tick can exist,
// so nothing in range is excluded.
func JournalTickCeil(t time.Time) time.Time {
	rem := time.Duration(t.Nanosecond() % int(time.Microsecond))
	if rem == 0 {
		return t
	}
	return t.Add(time.Microsecond - rem)
}

// JournalTickFloor rounds t down to the journal microsecond tick at or before
// t. It is the correct rounding for an inclusive upper bound.
func JournalTickFloor(t time.Time) time.Time {
	return t.Add(-time.Duration(t.Nanosecond() % int(time.Microsecond)))
}

// ResolveJournalSince converts a relative "last seconds seconds" window into
// the absolute instant it denotes at ref, and reports whether that instant
// exists.
//
// The conversion has to happen once, in the caller, rather than being left to
// journalctl: journalctl re-evaluates "N seconds ago" against the wall clock on
// every invocation, so a scan that runs more than one invocation would read
// each of them from a different lower edge.
//
// A window longer than MaxJournalSinceSeconds reaches further back than a
// time.Duration can express. That is reported as unbounded (false) rather than
// clamped, because "everything up to the upper bound" is what such a window
// asks for and the alternative -- wrapping -- would produce a bound in the
// future and an empty result.
func ResolveJournalSince(ref time.Time, seconds int64) (time.Time, bool) {
	if seconds < 1 || seconds > MaxJournalSinceSeconds {
		return time.Time{}, false
	}
	return ref.Add(-time.Duration(seconds) * time.Second), true
}

// FormatJournalTimestamp renders t in the absolute systemd.time(7) form
// journalctl accepts for --since and --until, to the microsecond and in UTC.
// Falling back to whole seconds would silently widen or narrow an inclusive
// bound, so the fractional part is always written.
func FormatJournalTimestamp(t time.Time) string {
	return t.UTC().Format(journalTimestampLayout) + " UTC"
}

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

type logOptions struct {
	args     []string
	format   string
	maxBytes int
	err      error
}

// fail records the first option error. An option that cannot be expressed must
// not quietly drop its filter: dropping one widens the result set, which is the
// one way a log query can be wrong without looking wrong.
func (o *logOptions) fail(err error) {
	if o.err == nil {
		o.err = err
	}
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

// WithLogOutputFormat selects the journalctl rendering. It defaults to
// JournalFormatShort.
func WithLogOutputFormat(format string) LogOptions {
	return func(o *logOptions) {
		o.format = format
	}
}

// WithLogPriority filters to priority and every more severe level.
func WithLogPriority(priority JournalPriority) LogOptions {
	return func(o *logOptions) {
		level, ok := priority.Level()
		if !ok {
			o.fail(fmt.Errorf("%w: unknown priority %q", errors.ErrLogInvalidParameters, priority))
			return
		}
		o.args = append(o.args, "-p", strconv.Itoa(level))
	}
}

// WithLogBoot restricts the read to one boot.
func WithLogBoot(boot JournalBoot) LogOptions {
	return func(o *logOptions) {
		offset, ok := boot.Offset()
		if !ok {
			o.fail(fmt.Errorf("%w: unknown boot selector %q", errors.ErrLogInvalidParameters, boot))
			return
		}
		o.args = append(o.args, "-b", offset)
	}
}

// WithLogSinceTimestamp sets an inclusive lower bound at t, rounded up to the
// next representable journal tick.
func WithLogSinceTimestamp(t time.Time) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--since", FormatJournalTimestamp(JournalTickCeil(t)))
	}
}

// WithLogUntilTimestamp sets an inclusive upper bound at t, rounded down to the
// representable journal tick at or before it.
//
// It must not be combined with WithLogMaxEntries: see that option for why.
func WithLogUntilTimestamp(t time.Time) LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--until", FormatJournalTimestamp(JournalTickFloor(t)))
	}
}

// WithLogMaxEntries bounds the candidate set journalctl returns to the last
// entries entries.
//
// This is a candidate-query knob and never a page size: -n counts journal
// entries, and under the short format one entry with embedded newlines renders
// as several lines. Callers that need a line-denominated window compute it over
// the rendered output.
//
// It must not be combined with WithLogUntilTimestamp. journalctl anchors -n at
// the tail of the matched stream and then applies --until only as a stop
// condition while iterating forward, so the two together yield the last
// "entries" entries *of which* those at or before the bound survive -- fewer
// than asked for, and on systemd 252 (RHEL 9, CentOS Stream 9) often none at
// all. Combining them turns a truncated read into something indistinguishable
// from an exhausted one.
func WithLogMaxEntries(entries int64) LogOptions {
	return func(o *logOptions) {
		if entries < 1 {
			o.fail(fmt.Errorf("%w: entry budget must be at least 1, got %d", errors.ErrLogInvalidParameters, entries))
			return
		}
		o.args = append(o.args, "-n", strconv.FormatInt(entries, 10))
	}
}

// WithLogMaxOutputBytes bounds the stdout the agent buffers for one invocation.
// An overrun fails the call with errors.ErrLogBufferExceeded rather than
// returning the bytes that fit, which would be a silently truncated page.
func WithLogMaxOutputBytes(maxBytes int) LogOptions {
	return func(o *logOptions) {
		o.maxBytes = maxBytes
	}
}

// WithLogShowCursor asks journalctl to print the cursor of the last entry it
// emitted, as a control line after the content.
//
// The cursor is an entry identity rather than a position in the rendered text,
// which is what makes it usable to resume from: two entries can render
// identically and can share a timestamp, so neither the text nor the clock
// identifies an entry, and only this does.
//
// Nothing is printed when the filtered result is empty, because there is no
// entry to name. A caller that needs to tell "no cursor" from "no entries"
// learns it from the content, not from the absence of this line.
func WithLogShowCursor() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "--show-cursor")
	}
}

// WithLogAfterCursor resumes after the named entry, which journalctl excludes
// while it is still present.
//
// Two things this does not do, both of which matter to a caller joining two
// reads with it.
//
// It cannot be combined with a lower time bound: journalctl refuses --since
// alongside a cursor outright, so an invocation carrying a cursor carries no
// bound. The cursor does not stand in for one. Journal order is by sequence
// number rather than by clock, so after a backward clock adjustment an entry
// recorded later can carry an earlier timestamp and is emitted even though it
// falls before the bound.
//
// It reports nothing about whether the named entry was still there. An entry
// that has been rotated or vacuumed away is seeked to approximately and the
// read continues from nearby, with no diagnostic and a successful exit, so
// entries can be lost at the join without either end observing it.
func WithLogAfterCursor(cursor string) LogOptions {
	return func(o *logOptions) {
		if cursor == "" {
			o.fail(fmt.Errorf("%w: a resume cursor must not be empty", errors.ErrLogInvalidParameters))
			return
		}
		// Written as one --after-cursor=VALUE element. A cursor contains '='
		// and ';', and keeping it joined to its flag leaves no doubt that it is
		// a value rather than the next flag.
		o.args = append(o.args, "--after-cursor="+cursor)
	}
}

// WithLogFollow streams entries as they are written instead of returning a
// finite result. The invocation does not exit on its own; the caller ends it by
// cancelling the context it was built with.
func WithLogFollow() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-f")
	}
}

// WithLogAllEntries lifts the entry budget entirely.
//
// Following needs this explicitly. Without any -n, journalctl supplies its own
// budget of ten entries for a follow, and that budget still bounds the first
// pass through the output loop: a stream resuming over a backlog of more than
// ten pending entries would deliver ten and then wait for the next write before
// delivering the rest. Where a cursor selects the starting position the budget
// does not move it, so lifting the budget changes delivery and nothing else.
func WithLogAllEntries() LogOptions {
	return func(o *logOptions) {
		o.args = append(o.args, "-n", "all")
	}
}

// SplitJournalCursor separates a trailing --show-cursor control line from the
// rendered content before it.
//
// Only a final line carrying the marker and a value is taken. A log line that
// happens to look like one is content wherever it is not last, and the marker
// with nothing after it names no entry and is left alone: reporting an empty
// cursor would be indistinguishable from having read one.
func SplitJournalCursor(out string) (string, string) {
	trimmed := strings.TrimSuffix(out, "\n")
	start := strings.LastIndex(trimmed, "\n") + 1
	cursor, ok := strings.CutPrefix(trimmed[start:], JournalCursorPrefix)
	if !ok || cursor == "" {
		return out, ""
	}
	return out[:start], cursor
}

// FollowCmd builds a streaming journalctl invocation and hands back the command
// without starting it, so the caller owns the process and reads its output
// incrementally.
//
// The argv is built exactly as it is for a finite read. WithLogMaxOutputBytes
// does not apply: there is no buffered stdout to bound here, and a streaming
// caller bounds what it reads itself.
func (j *Journalctl) FollowCmd(ctx context.Context, options ...LogOptions) (*exec.Cmd, error) {
	args, err := journalArgs(options)
	if err != nil {
		return nil, err
	}
	return j.exec.CommandContext(ctx, journalctlCommand, args...), nil
}

// Logs returns the journal as a slice of non-empty, whitespace-trimmed message
// bodies. It is the agent's own internal log collection path and is unchanged.
func (j *Journalctl) Logs(ctx context.Context, options ...LogOptions) ([]string, error) {
	// A caller-supplied format still wins: this only moves the historic default
	// out of the body so Output can default to short.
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

// Output runs journalctl with the given options and returns stdout verbatim.
//
// Unlike Logs it neither trims nor drops anything: the device log API returns
// the journal byte-identically to what the source renders, and a blank line
// inside an entry is content.
func (j *Journalctl) Output(ctx context.Context, options ...LogOptions) (string, error) {
	return j.run(ctx, options...)
}

// resolveLogOptions applies the options and reports the first one that could
// not be expressed.
func resolveLogOptions(options []LogOptions) (logOptions, error) {
	opts := logOptions{format: JournalFormatShort}
	// TODO: it appears user systemd instances on RHEL distros generally write to the system journal
	// instead of user specific ones and in fact do not even support reading from user-based journals
	// for general users.
	/*if !j.user.IsRootUser() {
	  opts.args = append(opts.args, "--user", "-M", j.user.String()+"@")
	}*/
	for _, option := range options {
		option(&opts)
	}
	if opts.err != nil {
		return logOptions{}, opts.err
	}
	return opts, nil
}

// argv renders the resolved options as a journalctl argument list.
//
// journalctl is always invoked with an argv array -- never a shell string,
// never bash -c, never sudo -- so no filter value can be anything but data.
//
// --quiet suppresses journalctl's informational lines, of which
// "-- No entries --" is the one that matters: it is written to stdout, so
// without this flag an empty result arrives as a line of log content.
func (o *logOptions) argv() []string {
	return append([]string{"--no-pager", "--quiet", "-o", o.format}, o.args...)
}

// journalArgs resolves options straight to an argument list, for callers that
// run journalctl themselves rather than through run.
func journalArgs(options []LogOptions) ([]string, error) {
	opts, err := resolveLogOptions(options)
	if err != nil {
		return nil, err
	}
	return opts.argv(), nil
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
		// stderr, so ask for twice the bound plus one byte: that gives stdout
		// one byte beyond the limit, which is what makes an overrun detectable
		// instead of silently truncating.
		stdout, stderr, exitCode = j.exec.ExecuteWithBoundedOutputFromDir(ctx, "", journalctlCommand, args, 2*(opts.maxBytes+1))
	} else {
		stdout, stderr, exitCode = j.exec.ExecuteWithContext(ctx, journalctlCommand, args...)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("journalctl logs: %w", ClassifyJournalFailure(stderr, exitCode))
	}
	if opts.maxBytes > 0 && len(stdout) > opts.maxBytes {
		return "", fmt.Errorf("journalctl logs: %w: output exceeds %d bytes", errors.ErrLogBufferExceeded, opts.maxBytes)
	}

	return stdout, nil
}

// ClassifyJournalFailure maps a failed journalctl invocation onto an error.
//
// Absence of the requested boot and a refused resume position are separated
// out first because each is a distinct outcome the caller reports its own way;
// the generic classification below would fold the first into a plain not-found
// and leave the second indistinguishable from any other failure.
func ClassifyJournalFailure(stderr string, exitCode int) error {
	lowered := strings.ToLower(stderr)
	for _, marker := range journalBootUnavailableMarkers {
		if strings.Contains(lowered, marker) {
			return fmt.Errorf("%w: code: %d: %s", errors.ErrLogBootUnavailable, exitCode, strings.TrimSpace(stderr))
		}
	}
	for _, marker := range journalCursorLostMarkers {
		if strings.Contains(lowered, marker) {
			return fmt.Errorf("%w: code: %d: %s", errors.ErrLogCursorLost, exitCode, strings.TrimSpace(stderr))
		}
	}
	return errors.FromStderr(stderr, exitCode)
}
