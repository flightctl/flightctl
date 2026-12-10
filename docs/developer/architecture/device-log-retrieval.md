# Device log retrieval

The device log API returns a snapshot of a device's logs. This document
describes the agent-side journal source: how a request's filters become a
`journalctl` invocation, and how a page of lines is selected from what comes
back.

**Nothing here is wired to the [agent link](agent-link.md) yet.** The retrieval
logic is callable in isolation; the link still answers every request arm
with `MethodNotSupported`, and no REST endpoint reaches this code.

## Invocation

`journalctl` is run through the existing `executer.Executer` with an **argv
array** — never a shell string, never `bash -c`, never `sudo`. Every filter
value is therefore data: a unit pattern of `a; touch /tmp/x` is one argument,
matches no unit, and executes nothing.

Every invocation passes `--no-pager` and `--quiet`. `--quiet` matters for
correctness, not noise: journalctl writes `-- No entries --` to **stdout**, so
without it an empty result arrives as a line of log content.

The output format is journalctl's default `short`, byte-identical to what
operators read today.

## Filter mapping

| Request field | journalctl arguments |
|---|---|
| `units` | `-u <unit>`, repeated once per entry |
| `priority` | `-p <level>`, the syslog number — that level and every more severe one |
| `boot: current` / `previous` | `-b 0` / `-b -1` |
| `sinceSeconds` | `--since "YYYY-MM-DD HH:MM:SS.ffffff UTC"`, resolved once against the scan start |
| `sinceTime` | `--since "YYYY-MM-DD HH:MM:SS.ffffff UTC"` |
| `untilTime` | `--until "YYYY-MM-DD HH:MM:SS.ffffff UTC"` |

Named priorities are translated to their syslog numbers rather than passed
through. journalctl accepts names, but its own are the syslog short forms
(`emerg`, `crit`, `err`), which are not the names this API uses; the number is
the one spelling both agree on.

### Unit patterns

A unit must be 1–256 bytes from the charset `[0-9a-zA-Z:@._\-!*?]`. `*` and `?`
are the wildcards `journalctl -u` honours and the only ones supported. `[` and
`]` are deliberately **outside** the charset, so a character-class pattern is
rejected rather than passed through to be matched literally and silently return
nothing. Every shell metacharacter is outside the charset too — defence in
depth on top of the argv invocation, not the thing that makes it safe.

### Time bounds

Both bounds are **inclusive**, and both are normalized to the microsecond
resolution journal timestamps actually have: the lower bound is rounded **up**
to the next representable tick, the upper bound **down** to the tick at or
before it. Rounding outwards instead would admit entries outside the requested
interval; falling back to whole seconds would do so by up to a second. When the
two bounds fall inside one microsecond and cross over after rounding, the
interval contains no representable tick and the result is an empty success —
the device is not asked at all.

`sinceSeconds` and `sinceTime` are mutually exclusive. Both present is a
rejection, not a precedence rule: silently preferring one answers a question
the caller did not ask.

#### One reference instant

Every bound is resolved once, against the instant the scan starts, before any
`journalctl` runs:

- `sinceSeconds` becomes an absolute timestamp. Left relative, `journalctl`
  re-evaluates `N seconds ago` against the wall clock on each invocation, so a
  scan that runs more than one of them reads each from a later lower edge and
  the window slides out from under the page being assembled.
- A window longer than roughly 292 years has no representable start. That is
  treated as unbounded below, which is what such a window asks for anyway; the
  alternative, an overflowing subtraction, lands in the future and returns
  nothing.
- An absent or future upper bound is clamped to the scan start. An upper bound
  the caller placed earlier than the scan start is kept as it is.

### Previous boot

`boot: previous` returns data only where journald persists across reboots.
Supported device images keep it volatile, so the ordinary outcome is
`errors.ErrLogBootUnavailable`, classified from journalctl's stderr before the
generic stderr classification — which would otherwise fold "No such boot ID in
journal" into a generic not-found error.

## The rendered-line window

Every count the API quotes — `tailLines`, `lineOffset`, the size of a page — is
denominated in **rendered logical content lines**: the output as the source
renders it, after all filters, in `short` format. Under `short` an entry with
embedded newlines renders as several lines, so `journalctl -n N`, which counts
**entries**, cannot implement the window. `-n` is a *candidate-query* knob only.

With `tailLines` the window is end-relative: drop the trailing `lineOffset`
lines, then take the last `tailLines` of what remains. Without `tailLines` it is
head-relative — the first `lineOffset` lines are skipped and the remainder
returned — and no entry budget is used at all, because the whole filtered result
is needed.

Boundaries are line boundaries, not entry boundaries. A page may begin or end
inside one entry's rendered block, and that block is not re-rendered or padded.

### Two query shapes

`-n` does **not** mean "the newest N matching entries" once a time bound is
present. Both of the following were checked against a synthetic journal file on
systemd 252 (RHEL 9, CentOS Stream 9) and systemd 257 (CentOS Stream 10):

| Combination | What journalctl returns |
|---|---|
| `-n N` with unit, priority or boot matches only | the newest `min(N, total)` matching entries, on both versions |
| `-n N` with `--until U` | the entries of the newest `N` that also fall at or before `U`. On systemd 252, `-u a.service --until T -n 2` returns **nothing** where `--until T` alone returns six entries |
| `-n N` with `--since S` | systemd 252 returns the **oldest** `N` of the bounded window; systemd 257 returns the newest `N` |

So a time bound and an entry budget are never emitted together, and the request
picks one of two shapes:

- **Tail-anchored** — a `tailLines` window with no time bound of its own. It
  carries an entry budget and only match filters. It cannot look past the
  present, because the tail *is* the present, and it draws its whole page from
  a single invocation.
- **Complete bounded read** — everything else: the head-relative form, and any
  request carrying a time bound. It carries the resolved bounds and no `-n`.
  What comes back is the complete filtered result, so the start of it is
  reached by construction. Volume is held by the working buffer and the line
  ceiling, which fail loudly rather than returning a short page.

The tail-anchored scan is:

1. **Collect conservatively.** Query with an entry budget of
   `tailLines + lineOffset`. An entry renders to at least one line, so this can
   never overshoot the window, and it is exactly right whenever no entry is
   multi-line.
2. **Widen if short.** If the candidate set holds fewer rendered lines than the
   window needs and the result is not yet proven exhausted, re-query with a
   larger budget. The next budget projects the observed lines-per-entry
   forward, with doubling as a floor so a round that learned nothing still
   makes progress. This is reached only when the window is larger than the
   entry cap, because otherwise the first round already decides.
3. **Window over rendered lines**, as above.

### Knowing when to stop

The filtered result is exhausted exactly when **a round renders fewer lines
than its own entry budget**. `-n` returns the newest `min(budget, total)`
matching entries and every entry renders to at least one line, so the entries
returned are at most the rendered lines; fewer rendered lines than the budget
therefore means fewer entries than the budget existed to return. That is one
invocation's own evidence, at entry level, and it holds whether or not the
journal is still being written to.

No rendered text is compared. Two entries can render identically — the same
message logged twice within one second is byte-identical under `short` — so
rendered text is never entry identity, and an unchanged oldest line is not
evidence of having reached the oldest entry.

The snapshot is not atomic: nothing in the journal API offers one. Entries
appended while a tail scan runs may appear in the page, and entries rotated or
vacuumed away during it are simply gone. Exhaustion therefore means the scan
reached the start of what the journal still held at that invocation.

### Failing loudly

A page shorter than requested is legitimate **only** when the filtered result is
exhausted — that is end-of-data, not truncation. If the scan budget or the entry
budget is reached before the window can be filled, the request fails with
`errors.ErrLogScanIncomplete`. It never returns a short or shifted page as a
success, and there is no byte-based truncation on this path.

## Budgets

| Budget | Default | What it bounds |
|---|---|---|
| Scan budget | 60 s | Wall time to assemble one snapshot, across every widening round. A deployment may shorten it; nothing may lengthen it |
| Entry budget cap | 2²² entries | How far `-n` may be widened before the scan fails |
| Working buffer | 128 MiB | stdout buffered for one invocation. An overrun fails the call rather than returning the bytes that fit |
| Line ceiling | 2²³ lines | Logical lines one rendered candidate set is split into. The count is taken before the split, because bounding bytes alone does not bound the allocation: a buffer of nothing but terminators costs one byte per line but sixteen per slice header |

The scan budget ends at scan **completion**, not at first output. It is not a
follow lifetime and not an inactivity timer.

## Where the code lives

| Path | Role |
|---|---|
| `internal/agent/client/journalctl.go` | argv construction, unit-charset validation, timestamp normalization, stderr classification |
| `internal/agent/device/logs/journal.go` | request validation, the collect-and-widen scan |
| `internal/agent/device/logs/logs.go` | rendered-line splitting and the window, shared with the file source |
