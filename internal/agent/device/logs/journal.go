package logs

import (
	"context"
	stderrors "errors"
	"fmt"
	"math"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/log"
)

// JournalRequest describes one journal snapshot. Zero values mean "filter
// absent": an unset filter widens the result, so every field is explicit.
type JournalRequest struct {
	// Units are unit names or patterns using the '*' and '?' wildcards. They
	// are OR-ed by journalctl.
	Units []string
	// Priority selects that severity and every more severe one.
	Priority client.JournalPriority
	// Boot selects the current or the previous boot.
	Boot client.JournalBoot
	// SinceSeconds bounds the read to the last N seconds. Mutually exclusive
	// with SinceTime.
	SinceSeconds int64
	// SinceTime is an inclusive lower bound.
	SinceTime *time.Time
	// UntilTime is an inclusive upper bound.
	UntilTime *time.Time
	// Follow requests a live stream rather than a finite snapshot.
	Follow bool
	// TailLines is the maximum number of rendered lines to return, counted
	// from the end of the filtered result. Zero means unset.
	TailLines int64
	// LineOffset is an offset in rendered lines: from the end of the result
	// when TailLines is set, from the head when it is not.
	LineOffset int64
	// MaxLines is the service's line cap: the most rendered lines this
	// snapshot may carry. Zero means unset, which is no cap.
	//
	// It is not a filter and it is not an error when it bites. A snapshot the
	// cap shortened is a successful one that reports Truncated, which is the
	// whole difference between it and the scan budgets below: those fail the
	// request rather than return less than was asked for.
	MaxLines int64
}

// Validate reports whether the request is one the agent will act on. Every
// failure wraps errors.ErrLogInvalidParameters, and a failing request starts no
// source work.
func (r *JournalRequest) Validate() error {
	for _, unit := range r.Units {
		if err := client.ValidateJournalUnit(unit); err != nil {
			return err
		}
	}
	if r.Priority != "" {
		if _, ok := r.Priority.Level(); !ok {
			return fmt.Errorf("%w: unknown priority %q", errors.ErrLogInvalidParameters, r.Priority)
		}
	}
	if r.Boot != "" {
		if _, ok := r.Boot.Offset(); !ok {
			return fmt.Errorf("%w: unknown boot selector %q", errors.ErrLogInvalidParameters, r.Boot)
		}
	}
	if r.SinceSeconds < 0 {
		return fmt.Errorf("%w: sinceSeconds must be at least 1, got %d", errors.ErrLogInvalidParameters, r.SinceSeconds)
	}
	// Rejected rather than resolved by precedence: silently preferring one
	// would answer a question the caller did not ask.
	if r.SinceSeconds > 0 && r.SinceTime != nil {
		return fmt.Errorf("%w: sinceSeconds and sinceTime are mutually exclusive", errors.ErrLogInvalidParameters)
	}
	if r.TailLines < 0 {
		return fmt.Errorf("%w: tailLines must be at least 1, got %d", errors.ErrLogInvalidParameters, r.TailLines)
	}
	if r.LineOffset < 0 {
		return fmt.Errorf("%w: lineOffset must not be negative, got %d", errors.ErrLogInvalidParameters, r.LineOffset)
	}
	if r.MaxLines < 0 {
		return fmt.Errorf("%w: maxLines must be at least 1, got %d", errors.ErrLogInvalidParameters, r.MaxLines)
	}
	// A live stream has no end to count back from and no fixed head to skip
	// forward from, so an offset into one names no window. The wire decoder
	// refuses it on presence rather than value, which this cannot see; the
	// check here is the source's own and refuses what did reach it.
	if r.Follow && r.LineOffset != 0 {
		return fmt.Errorf("%w: lineOffset may not be combined with follow", errors.ErrLogInvalidParameters)
	}
	return nil
}

// journalBounds are a request's time bounds resolved once, against a single
// reference instant, for the whole scan.
type journalBounds struct {
	// since is the inclusive lower bound, already on a journal tick. Nil is
	// unbounded below.
	since *time.Time
	// until is the inclusive upper bound, already on a journal tick. It is
	// never later than the scan's reference instant.
	until time.Time
	// upperFixed records that the caller asked for an upper bound earlier than
	// the scan started, so the request denotes a closed interval in the past
	// rather than everything up to now.
	upperFixed bool
}

// resolveBounds resolves every time bound against ref, the instant the scan
// started, and reports whether the resulting interval holds any representable
// journal tick.
//
// Resolving once is the point. A bound left relative -- "N seconds ago" -- is
// re-evaluated by journalctl on every invocation, so a scan that runs more than
// one of them reads each from a different lower edge and the window slides out
// from under the page being assembled.
//
// An absent or future upper bound is clamped to ref; an upper bound the caller
// placed earlier than ref is kept. Rounding the lower bound up and the upper
// bound down can cross them over when both fall inside one microsecond; that is
// an empty result, not an error, and not a reason to widen either bound back
// out to whole seconds.
func (r *JournalRequest) resolveBounds(ref time.Time) (journalBounds, bool) {
	bounds := journalBounds{until: client.JournalTickFloor(ref)}
	if r.UntilTime != nil {
		if requested := client.JournalTickFloor(*r.UntilTime); requested.Before(bounds.until) {
			bounds.until = requested
			bounds.upperFixed = true
		}
	}

	switch {
	case r.SinceTime != nil:
		since := client.JournalTickCeil(*r.SinceTime)
		bounds.since = &since
	case r.SinceSeconds > 0:
		// A window too long to express as an instant is unbounded below, which
		// is what such a window asks for anyway.
		if resolved, ok := client.ResolveJournalSince(ref, r.SinceSeconds); ok {
			since := client.JournalTickCeil(resolved)
			bounds.since = &since
		}
	}

	if bounds.since != nil && bounds.since.After(bounds.until) {
		return journalBounds{}, false
	}
	return bounds, true
}

// futureLiveBounds reports whether the request's lower bound is a future
// instant that could match entries written later, and returns bounds for a
// cursor-free live read when it does. It is called only after resolveBounds
// returned false, so the since tick is known to be after now-floor.
//
// A future since is live-eligible when no upper bound contradicts it:
//   - no UntilTime at all (open-ended follow)
//   - UntilTime whose floor tick is at or after the since tick
//
// A future since later than a future until, or any interval that resolved
// to crossed ticks, remains genuinely impossible.
func (r *JournalRequest) futureLiveBounds(ref time.Time) (journalBounds, bool) {
	if r.SinceTime == nil {
		return journalBounds{}, false
	}
	since := client.JournalTickCeil(*r.SinceTime)
	if !since.After(client.JournalTickFloor(ref)) {
		// The since tick is not in the future; resolveBounds failed for
		// another reason (sub-tick crossing). Not live-eligible.
		return journalBounds{}, false
	}
	var bounds journalBounds
	bounds.since = &since
	if r.UntilTime != nil {
		until := client.JournalTickFloor(*r.UntilTime)
		if since.After(until) {
			// Future since is after the requested until: genuinely impossible.
			return journalBounds{}, false
		}
		bounds.until = until
		bounds.upperFixed = true
	}
	return bounds, true
}

// filterOptions renders the request's filters as journalctl options. The entry
// budget is deliberately absent: it is chosen per query by the scan loop.
//
// emitTimeBounds selects whether the resolved time bounds are passed to
// journalctl. They may be passed only on a query that carries no entry budget,
// because -n does not mean "the newest N matching entries" once a time bound
// is present:
//
//   - With --until, journalctl anchors -n at the tail of the matched stream and
//     applies the bound only as a forward stop condition, so the two together
//     return the entries of the last -n that survive the bound -- fewer than
//     asked for, and on systemd 252 often none at all.
//   - With --since, systemd 252 returns the *oldest* N of the bounded window
//     rather than the newest N. systemd 257 returns the newest N.
//
// Either way the result is shorter than, or a different window from, what was
// asked for, and a truncated read becomes indistinguishable from an exhausted
// one. The unit, priority and boot filters are plain matches and do not have
// this problem: -n stays anchored at the tail of the matched stream.
func (r *JournalRequest) filterOptions(bounds journalBounds, maxBufferBytes int, emitTimeBounds bool) []client.LogOptions {
	opts := append(r.matchOptions(), client.WithLogMaxOutputBytes(maxBufferBytes))
	if emitTimeBounds {
		if bounds.since != nil {
			opts = append(opts, client.WithLogSinceTimestamp(*bounds.since))
		}
		opts = append(opts, client.WithLogUntilTimestamp(bounds.until))
	}
	return opts
}

// matchOptions renders the request's plain match filters, which select entries
// without reference to time and so mean the same thing on any query shape.
func (r *JournalRequest) matchOptions() []client.LogOptions {
	opts := []client.LogOptions{client.WithLogOutputFormat(client.JournalFormatShort)}
	for _, unit := range r.Units {
		opts = append(opts, client.WithLogUnit(unit))
	}
	if r.Priority != "" {
		opts = append(opts, client.WithLogPriority(r.Priority))
	}
	if r.Boot != "" {
		opts = append(opts, client.WithLogBoot(r.Boot))
	}
	return opts
}

// Journal retrieves snapshots of the systemd journal.
type Journal struct {
	log        *log.PrefixLogger
	journalctl *client.Journalctl

	scanBudget     time.Duration
	maxEntryBudget int64
	maxBufferBytes int
	maxLines       int

	chunkBytes      int
	maxContentBytes int64
}

// JournalOption customises a Journal. The defaults are the design's budgets.
type JournalOption func(*Journal)

// WithScanBudget shortens the wall-clock budget for assembling one snapshot.
// A budget longer than DefaultScanBudget is ignored: the ceiling is fixed.
func WithScanBudget(budget time.Duration) JournalOption {
	return func(j *Journal) {
		if budget > 0 && budget < DefaultScanBudget {
			j.scanBudget = budget
		}
	}
}

// WithMaxEntryBudget caps the candidate entry budget across widening rounds.
func WithMaxEntryBudget(entries int64) JournalOption {
	return func(j *Journal) {
		if entries > 0 {
			j.maxEntryBudget = entries
		}
	}
}

// WithMaxBufferBytes caps the rendered candidate set buffered for one query.
func WithMaxBufferBytes(maxBytes int) JournalOption {
	return func(j *Journal) {
		if maxBytes > 0 {
			j.maxBufferBytes = maxBytes
		}
	}
}

// WithMaxLines caps the logical content lines one rendered candidate set is
// split into.
func WithMaxLines(maxLines int) JournalOption {
	return func(j *Journal) {
		if maxLines > 0 {
			j.maxLines = maxLines
		}
	}
}

// WithJournalChunkBytes sets how much decoded log text one chunk of a followed
// journal carries. A value below one UTF-8 rune is ignored, because a chunk
// smaller than that could not be split on a rune boundary.
func WithJournalChunkBytes(size int) JournalOption {
	return func(j *Journal) {
		if size >= minChunkBytes {
			j.chunkBytes = size
		}
	}
}

// WithJournalMaxContentBytes sets the decoded log text one followed session may
// emit. It is the agent's half of the response byte ceiling; reaching it fails
// the session rather than shortening it.
func WithJournalMaxContentBytes(maxBytes int64) JournalOption {
	return func(j *Journal) {
		if maxBytes > 0 {
			j.maxContentBytes = maxBytes
		}
	}
}

func NewJournal(log *log.PrefixLogger, journalctl *client.Journalctl, opts ...JournalOption) *Journal {
	j := &Journal{
		log:             log,
		journalctl:      journalctl,
		scanBudget:      DefaultScanBudget,
		maxEntryBudget:  DefaultMaxEntryBudget,
		maxBufferBytes:  DefaultMaxBufferBytes,
		maxLines:        DefaultMaxLines,
		chunkBytes:      DefaultChunkBytes,
		maxContentBytes: DefaultMaxContentBytes,
	}
	for _, opt := range opts {
		opt(j)
	}
	return j
}

// Snapshot assembles the requested window of rendered journal lines.
//
// It either returns exactly the window asked for, a shorter window because the
// filtered result is exhausted, or an error. It never returns a short or
// shifted page as a success: a budget reached before the window is filled is
// errors.ErrLogScanIncomplete, and the caller reports that rather than the
// lines it happened to collect.
func (j *Journal) Snapshot(ctx context.Context, req JournalRequest) (*Snapshot, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	// One reference instant for the whole scan. Every bound is resolved
	// against it once, so no edge moves between invocations.
	bounds, ok := req.resolveBounds(time.Now())
	if !ok {
		return &Snapshot{Exhausted: true}, nil
	}
	snapshot, _, err := j.scan(ctx, req, bounds, false)
	return snapshot, err
}

// scan assembles the requested window against bounds that are already
// resolved, and reports the cursor of the newest entry the final query saw
// when withCursor is set.
//
// The cursor comes from the same invocation as the lines, so it names the
// entry the selection actually ended at rather than whatever the newest entry
// happens to be by the time anything else looks. That is what makes it usable
// as a resume position: there is no window between deciding the selection and
// learning where it stopped.
func (j *Journal) scan(ctx context.Context, req JournalRequest, bounds journalBounds, withCursor bool) (*Snapshot, string, error) {
	// The scan budget covers the whole assembly -- every widening round, not
	// one invocation -- and ends at completion rather than at first output.
	scanCtx, cancel := context.WithTimeout(ctx, j.scanBudget)
	defer cancel()

	// Two shapes, and the request picks between them.
	//
	// The tail-anchored shape needs -n to mean "the newest N matching
	// entries". It does, but only on a query whose filters are all plain
	// matches; a time bound changes what -n selects (see filterOptions). So it
	// is used only for a tail window with no time bound of its own, which is
	// also the only shape that needs an entry budget at all.
	//
	// Everything else is read complete: without tailLines the window is
	// head-relative and the whole filtered result is needed anyway, and a
	// time-bounded request is a closed interval that the time bounds already
	// bound. Those queries carry the bounds and no -n, so what comes back is
	// the complete filtered result and the start was reached by construction.
	// Their volume is held by the working buffer and the line ceiling, which
	// fail loudly rather than returning a short page.
	if req.TailLines == 0 || bounds.upperFixed || bounds.since != nil {
		lines, cursor, err := j.query(ctx, scanCtx, req.filterOptions(bounds, j.maxBufferBytes, true), 0, withCursor)
		if err != nil {
			return nil, "", err
		}
		var window []string
		var truncated bool
		if req.TailLines == 0 {
			// The cap is applied to the window afterwards, which costs nothing
			// extra here because the whole result was collected anyway.
			window, truncated = CapHeadLines(HeadWindow(lines, req.LineOffset), req.MaxLines)
		} else {
			// End-anchored: the lines the cap discards are the oldest ones.
			window = TailWindow(lines, req.TailLines, req.LineOffset)
			if req.MaxLines > 0 && int64(len(window)) > req.MaxLines {
				window, truncated = window[int64(len(window))-req.MaxLines:], true
			}
		}
		return &Snapshot{Lines: window, Exhausted: true, Truncated: truncated}, cursor, nil
	}

	// Tail-anchored scan: an entry budget and match filters only.
	filters := req.filterOptions(bounds, j.maxBufferBytes, false)

	// The cap narrows the window before the scan rather than after it: the
	// window is end-anchored, so the lines the cap would discard are the
	// oldest ones, and collecting them first only to drop them would scan
	// further back for nothing.
	tail := req.TailLines
	capBinds := req.MaxLines > 0 && tail > req.MaxLines
	if capBinds {
		tail = req.MaxLines
	}

	need, ok := addInt64(tail, req.LineOffset)
	if !ok {
		return nil, "", fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
	}

	// Collect one line beyond the window when the cap binds, purely to learn
	// whether it bit. Reaching it proves a line older than the window exists,
	// which is what separates a page the cap shortened from one that is short
	// because that is all there was. Without the probe the two are the same
	// observation and `truncated` would have to be guessed from whether the
	// count landed exactly on the cap.
	target := need
	if capBinds {
		if target, ok = addInt64(need, 1); !ok {
			return nil, "", fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
		}
	}

	// Collect conservatively: an entry renders to at least one line, so an
	// entry budget of target can never overshoot the window, and it is exactly
	// right whenever no entry renders to more than one line.
	budget := target
	if budget >= j.maxEntryBudget {
		// Start below the cap, leaving one widening round in hand. Opening at
		// the cap would make the first round the last one: a window the cap
		// cannot fill would fail immediately, where a round at half the cap
		// may already fill it from multi-line entries and read half as much
		// of the device's journal to do it.
		budget = max(1, j.maxEntryBudget/2)
	}
	for round := 1; ; round++ {
		lines, cursor, err := j.query(ctx, scanCtx, filters, budget, withCursor)
		if err != nil {
			return nil, "", err
		}

		if int64(len(lines)) >= target {
			// The probe line was reached, so when the cap binds there is
			// provably an older line the uncapped window would have carried.
			return &Snapshot{Lines: TailWindow(lines, tail, req.LineOffset), Truncated: capBinds}, cursor, nil
		}
		if int64(len(lines)) < budget {
			// Proof of exhaustion, at entry level and from this one
			// invocation. journalctl -n returns the last min(budget, total)
			// matching entries, and every entry renders to at least one line,
			// so the entries returned are at most the rendered lines. Fewer
			// rendered lines than the budget therefore means fewer entries
			// than the budget existed to return: end of data, not truncation,
			// and the page is simply shorter.
			//
			// Nothing here compares rendered text. Two entries can render
			// identically -- the same message logged twice in one second is
			// byte-identical under the short format -- so rendered text is
			// never entry identity.
			return &Snapshot{Lines: TailWindow(lines, tail, req.LineOffset), Exhausted: true}, cursor, nil
		}
		if budget >= j.maxEntryBudget {
			return nil, "", fmt.Errorf("%w: entry budget %d reached after %d rounds with %d of %d rendered lines",
				errors.ErrLogScanIncomplete, budget, round, len(lines), target)
		}

		budget = widen(budget, int64(len(lines)), target, j.maxEntryBudget)
		if j.log != nil {
			j.log.Debugf("Journal scan widening to %d entries after round %d yielded %d of %d rendered lines", budget, round, len(lines), target)
		}
	}
}

// query runs one filtered journalctl invocation and splits its output into
// rendered lines. entryBudget of 0 passes no -n at all.
//
// When withCursor is set the invocation also reports the cursor of the last
// entry it emitted. That control line is removed before the output is split,
// so it is never a logical line, never counted against a budget and never
// returned as content.
func (j *Journal) query(ctx, scanCtx context.Context, filters []client.LogOptions, entryBudget int64, withCursor bool) ([]string, string, error) {
	opts := make([]client.LogOptions, 0, len(filters)+2)
	opts = append(opts, filters...)
	if entryBudget > 0 {
		opts = append(opts, client.WithLogMaxEntries(entryBudget))
	}
	if withCursor {
		opts = append(opts, client.WithLogShowCursor())
	}

	out, err := j.journalctl.Output(scanCtx, opts...)
	if err != nil {
		// Distinguish the agent's own budget from the caller giving up: only
		// the former is a device-side timeout the caller reports as such.
		if ctx.Err() == nil && stderrors.Is(scanCtx.Err(), context.DeadlineExceeded) {
			return nil, "", fmt.Errorf("%w: scan budget of %s expired with an entry budget of %d: %w",
				errors.ErrLogScanIncomplete, j.scanBudget, entryBudget, err)
		}
		return nil, "", err
	}

	var cursor string
	if withCursor {
		out, cursor = client.SplitJournalCursor(out)
	}
	lines, err := SplitRenderedLines(out, j.maxLines)
	if err != nil {
		return nil, "", err
	}
	return lines, cursor, nil
}

// widen chooses the next entry budget. The shortfall ratio projects the
// observed lines-per-entry forward, which converges in one further round on a
// result of uniformly multi-line entries; doubling is the floor, so a round
// that learned nothing still makes progress.
func widen(budget, got, need, maxBudget int64) int64 {
	next := mulInt64(budget, 2)
	if got > 0 {
		if scaled := ceilDivInt64(mulInt64(budget, need), got); scaled > next {
			next = scaled
		}
	}
	if next > maxBudget {
		next = maxBudget
	}
	if next <= budget {
		next = budget + 1
	}
	return next
}

// addInt64 adds two non-negative values, reporting whether the sum overflows.
func addInt64(a, b int64) (int64, bool) {
	if a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

// mulInt64 multiplies two non-negative values, saturating at math.MaxInt64.
func mulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func ceilDivInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-(b-1) {
		return math.MaxInt64
	}
	return (a + b - 1) / b
}
