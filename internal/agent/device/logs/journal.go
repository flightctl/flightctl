package logs

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/log"
)

// JournalRequest is a validated journal query. A zero-valued filter is absent
// and therefore widens the result.
type JournalRequest struct {
	Units        []string
	Priority     client.JournalPriority
	Boot         client.JournalBoot
	SinceSeconds int64
	SinceTime    *time.Time
	UntilTime    *time.Time
	Follow       bool
	TailLines    int64
	LineOffset   int64
	// MaxLines is the service line cap. It is not a filter, and reaching it is
	// not an error.
	MaxLines int64
}

// Validate reports why the request may not be served. A failing request starts
// no source work at all.
func (r *JournalRequest) Validate() error {
	for _, unit := range r.Units {
		if err := client.ValidateJournalUnit(unit); err != nil {
			return err
		}
	}
	if r.Priority != "" {
		if _, ok := r.Priority.Level(); !ok {
			return fmt.Errorf("%w: unknown priority %q", errors.ErrLogInvalidParameters, devicelogs.Trim(string(r.Priority)))
		}
	}
	if r.Boot != "" {
		if _, ok := r.Boot.Offset(); !ok {
			return fmt.Errorf("%w: unknown boot selector %q", errors.ErrLogInvalidParameters, devicelogs.Trim(string(r.Boot)))
		}
	}
	if r.SinceSeconds < 0 {
		return fmt.Errorf("%w: sinceSeconds must be at least 1, got %d", errors.ErrLogInvalidParameters, r.SinceSeconds)
	}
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
	if r.Follow && r.LineOffset != 0 {
		return fmt.Errorf("%w: lineOffset may not be combined with follow", errors.ErrLogInvalidParameters)
	}
	return nil
}

// journalBounds are the absolute time bounds one scan reads between.
type journalBounds struct {
	since      *time.Time
	until      time.Time
	upperFixed bool
}

// resolveBounds pins the query to one reference instant. A relative bound left
// to journalctl is re-evaluated on every invocation, which slides the window
// under a page that takes several rounds to assemble.
func (r *JournalRequest) resolveBounds(ref time.Time) (journalBounds, bool) {
	bounds := journalBounds{until: client.JournalTickFloor(ref)}
	if r.UntilTime != nil {
		if floored := client.JournalTickFloor(*r.UntilTime); floored.Before(bounds.until) {
			bounds.until = floored
			bounds.upperFixed = true
		}
	}
	switch {
	case r.SinceTime != nil:
		since := client.JournalTickCeil(*r.SinceTime)
		bounds.since = &since
	case r.SinceSeconds > 0:
		if since, ok := client.ResolveJournalSince(ref, r.SinceSeconds); ok {
			bounds.since = &since
		}
	}
	if bounds.since != nil && bounds.since.After(bounds.until) {
		return journalBounds{}, false
	}
	return bounds, true
}

// futureLiveBounds answers whether a window resolveBounds rejected is a lower
// bound that has simply not arrived yet, which a live read can still wait for.
func (r *JournalRequest) futureLiveBounds(ref time.Time) (journalBounds, bool) {
	if r.SinceTime == nil {
		return journalBounds{}, false
	}
	since := client.JournalTickCeil(*r.SinceTime)
	if !since.After(client.JournalTickFloor(ref)) {
		return journalBounds{}, false
	}
	if r.UntilTime == nil {
		return journalBounds{since: &since}, true
	}
	until := client.JournalTickFloor(*r.UntilTime)
	if since.After(until) {
		return journalBounds{}, false
	}
	return journalBounds{since: &since, until: until, upperFixed: true}, true
}

// matchOptions renders the filters that do not depend on time, so they are
// safe to apply to any shape of query.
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

// Journal reads the systemd journal.
type Journal struct {
	log             *log.PrefixLogger
	journalctl      *client.Journalctl
	scanBudget      time.Duration
	maxEntryBudget  int64
	maxBufferBytes  int
	maxLines        int64
	chunkBytes      int
	maxContentBytes int64
}

type JournalOption func(*Journal)

// WithScanBudget shortens the scan budget. A longer value is ignored, because
// the ceiling is fixed.
func WithScanBudget(d time.Duration) JournalOption {
	return func(j *Journal) {
		if d > 0 && d < DefaultScanBudget {
			j.scanBudget = d
		}
	}
}

func WithMaxEntryBudget(budget int64) JournalOption {
	return func(j *Journal) {
		if budget > 0 {
			j.maxEntryBudget = budget
		}
	}
}

// WithMaxBufferBytes caps the raw journalctl output of one query. The cap
// applies to what journalctl returns, before the requested lines are selected
// from it, so a query can be refused even when the window it would be reduced
// to would fit. Narrow the query with time bounds or filters rather than
// relying on the line window to shrink the capture.
func WithMaxBufferBytes(bytes int) JournalOption {
	return func(j *Journal) {
		if bytes > 0 {
			j.maxBufferBytes = bytes
		}
	}
}

func WithMaxLines(lines int64) JournalOption {
	return func(j *Journal) {
		if lines > 0 {
			j.maxLines = lines
		}
	}
}

func WithJournalChunkBytes(bytes int) JournalOption {
	return func(j *Journal) {
		if bytes >= minChunkBytes {
			j.chunkBytes = bytes
		}
	}
}

func WithJournalMaxContentBytes(bytes int64) JournalOption {
	return func(j *Journal) {
		if bytes > 0 {
			j.maxContentBytes = bytes
		}
	}
}

func NewJournal(logger *log.PrefixLogger, journalctl *client.Journalctl, opts ...JournalOption) *Journal {
	j := &Journal{
		log:             logger,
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

// Snapshot assembles a finite page of journal content. Follow is ignored.
func (j *Journal) Snapshot(ctx context.Context, req JournalRequest) (*Snapshot, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	bounds, ok := req.resolveBounds(time.Now())
	if !ok {
		// The window closed inside one microsecond tick. That is an empty
		// result, not an error, and not a reason to widen it back out.
		return &Snapshot{Exhausted: true}, nil
	}
	snapshot, _, err := j.scan(ctx, req, bounds, false)
	return snapshot, err
}

// scan assembles the selection, widening the entry budget until the window is
// filled or exhaustion is proven.
func (j *Journal) scan(ctx context.Context, req JournalRequest, bounds journalBounds, withCursor bool) (*Snapshot, string, error) {
	scanCtx, cancel := context.WithTimeout(ctx, j.scanBudget)
	defer cancel()

	// journalctl's entry budget and its time bounds cannot be combined: with
	// an upper bound the budget is anchored at the tail of the matched stream
	// and the bound is only a forward stop condition, and with a lower bound
	// different systemd releases return opposite ends of the window. Either
	// way a truncated read becomes indistinguishable from an exhausted one, so
	// a time-bounded query reads completely instead.
	if req.TailLines == 0 || bounds.upperFixed || bounds.since != nil {
		lines, cursor, err := j.query(ctx, scanCtx, req.filterOptions(bounds, j.maxBufferBytes, true), 0, withCursor)
		if err != nil {
			return nil, "", err
		}
		var window []string
		var truncated bool
		if req.TailLines == 0 {
			window, truncated = CapHeadLines(HeadWindow(lines, req.LineOffset), req.MaxLines)
		} else {
			window = TailWindow(lines, req.TailLines, req.LineOffset)
			if req.MaxLines > 0 && int64(len(window)) > req.MaxLines {
				// The cap discards the oldest lines of an end-anchored window.
				window = window[int64(len(window))-req.MaxLines:]
				truncated = true
			}
		}
		return &Snapshot{Lines: window, Exhausted: true, Truncated: truncated}, cursor, nil
	}

	filters := req.filterOptions(bounds, j.maxBufferBytes, false)
	tail := req.TailLines
	capBinds := req.MaxLines > 0 && tail > req.MaxLines
	if capBinds {
		// Narrow before the scan: the lines the cap would discard are the
		// oldest, so there is no reason to fetch them.
		tail = req.MaxLines
	}
	need, ok := addInt64(tail, req.LineOffset)
	if !ok {
		return nil, "", fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
	}
	target := need
	if capBinds {
		// One extra line is the only way to tell "the cap shortened it" from
		// "that was all there was".
		if target, ok = addInt64(need, 1); !ok {
			return nil, "", fmt.Errorf("%w: tailLines + lineOffset overflows int64", errors.ErrLogInvalidParameters)
		}
	}
	budget := target
	if budget >= j.maxEntryBudget {
		budget = max(1, j.maxEntryBudget/2)
	}

	for round := 1; ; round++ {
		lines, cursor, err := j.query(ctx, scanCtx, filters, budget, withCursor)
		if err != nil {
			return nil, "", err
		}
		if int64(len(lines)) >= target {
			return &Snapshot{Lines: TailWindow(lines, tail, req.LineOffset), Truncated: capBinds}, cursor, nil
		}
		if int64(len(lines)) < budget {
			// Exhaustion proven at entry level from this one invocation:
			// journalctl returns the last min(budget, total) entries and every
			// entry renders to at least one line, so fewer rendered lines than
			// the budget means fewer entries existed. Nothing compares rendered
			// text, because two entries can render identically under the short
			// format and rendered text is therefore never entry identity.
			return &Snapshot{Lines: TailWindow(lines, tail, req.LineOffset), Exhausted: true}, cursor, nil
		}
		if budget >= j.maxEntryBudget {
			return nil, "", fmt.Errorf("%w: entry budget %d reached after %d rounds with %d of %d rendered lines",
				errors.ErrLogScanIncomplete, budget, round, len(lines), target)
		}
		budget = widen(budget, int64(len(lines)), target, j.maxEntryBudget)
		j.log.Debugf("Journal scan widening to %d entries after round %d yielded %d of %d rendered lines",
			budget, round, len(lines), target)
	}
}

func (j *Journal) query(ctx, scanCtx context.Context, filters []client.LogOptions, entryBudget int64, withCursor bool) ([]string, string, error) {
	opts := filters
	if entryBudget > 0 {
		opts = append(append([]client.LogOptions{}, opts...), client.WithLogMaxEntries(entryBudget))
	}
	if withCursor {
		opts = append(append([]client.LogOptions{}, opts...), client.WithLogShowCursor())
	}

	out, err := j.journalctl.Output(scanCtx, opts...)
	if err != nil {
		// A caller who gave up is never reported as a device-side timeout.
		if ctx.Err() == nil && stderrors.Is(scanCtx.Err(), context.DeadlineExceeded) {
			return nil, "", fmt.Errorf("%w: scan budget of %s expired with an entry budget of %d: %w",
				errors.ErrLogScanIncomplete, j.scanBudget, entryBudget, err)
		}
		return nil, "", err
	}

	var cursor string
	if withCursor {
		// Strip the control line before splitting so it is never a logical
		// line, never counted and never returned.
		out, cursor = client.SplitJournalCursor(out)
	}
	lines, err := SplitRenderedLines(out, j.maxLines)
	if err != nil {
		return nil, "", err
	}
	return lines, cursor, nil
}

// widen grows the entry budget towards what the yield so far suggests is
// needed, and always strictly increases so the loop terminates.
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
