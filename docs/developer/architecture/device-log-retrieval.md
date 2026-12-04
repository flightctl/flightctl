# Device log retrieval

The device log API returns a snapshot of a device's logs. This document
describes the agent-side journal source: how a request's filters become a
`journalctl` invocation, and how a page of lines is selected from what comes
back.

It is reached over the [agent link](agent-link.md), as the `device.logs.get`
method the agent implements in the responder role. **No REST endpoint reaches
it yet**: nothing selects a link for an HTTP caller and nothing forwards a
result across replicas.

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

## Over the agent link

The method is `device.logs.get`: one `request` from the service, zero or more
`data` messages from the agent, exactly one terminal `result`.

### Parameters

`params` names a `source` of `"journal"` or `"file"` and carries exactly one
matching source object. `tailLines` and `lineOffset` sit beside it and apply to
either source, because both are denominated in rendered lines and neither is a
journal concept. `params.journal` carries the filters in the table above; an
instant has one accepted spelling, an RFC 3339 UTC instant with a literal `Z`
offset and microsecond precision.

Three structural rules are rejections rather than silent precedence, because
each would otherwise answer a question the caller did not ask: the source
object must match `source`, `sinceSeconds` and `sinceTime` are mutually
exclusive, and `lineOffset` may not accompany `follow`. Unknown members are
rejected rather than ignored, which is what keeps a byte-denominated limit
from returning under a new name and being quietly discarded.

**This build serves the journal source and finite snapshots only.** `follow`
and `source: "file"` decode — they are part of the schema — and are then
refused with `RetrievalFailed`. Not `MethodNotSupported`: that reason is a
verdict about the whole method, and the agent does implement it.

### Concurrency

Requests sharing one link run concurrently, each with its own worker and its
own source invocation. The device admits at most **four** journal snapshots at
a time: the budgets above bound one snapshot, and this bounds the agent, which
runs unattended on hardware where a burst of otherwise valid requests would
start one `journalctl` process per request.

Admission is **not** a queue. A request arriving while four are in flight is
refused at once with `RetrievalFailed` rather than waiting for a slot, because
a waiting request still holds a worker and its originator may already have
given up on it. The refusal happens before any source is opened, so it sends
no `data`, and it fails only that request — the link and the four in flight
are untouched. A slot is held for as long as its page is resident, including
while that page is being sent, and is released when the request ends, whether
it succeeded, failed or was cancelled.

The limit is compiled into the agent and shared by every link the agent opens,
so reconnecting does not reset it. Like the chunk capacity below, it is not
negotiated and not a configuration key.

### Content messages

The page is assembled in full before the first byte is sent, so a failure to
*compute* the page is always a pre-content failure: it arrives as a `result`
with no `data` in front of it, and there is no partial page followed by a
snapshot error.

Delivery carries no such guarantee. Once the first chunk is on the link a
later `data` call can still fail, and the terminal `result` the agent then
tries to send can fail with it; a link that breaks mid-page fails the request
on the originator's own side instead, with `RetrievalFailed` and "link ended
before a result was received". A receiver can therefore see a partial page
followed by a failure, or by nothing further from the agent at all. **Content
is incomplete until a terminal `OK` arrives** — `OK` is the only statement
that the whole page was delivered, and no count of `data` messages stands in
for it.

Each line is written with its terminator, so a message ends on a newline
boundary and no reader buffers waiting for one. Chunk capacity is a compiled-in
constant inside the agent — 32 KiB of decoded text — and is **not** a result
limit: a larger snapshot is more messages and the same snapshot. It is sized
against the *escaped* form, because a JSON string expands under escaping by up
to six bytes per input byte for a control character written as `\u00XX`; six
times 32 KiB leaves the envelope comfortable room inside the 256 KiB composing
bound.

A single logical line longer than one chunk is the exception: it is split
across messages on a UTF-8 rune boundary, never mid-code-point, and the message
carrying its first part does not end with a newline, which is how a
continuation is marked. Message boundaries are invisible either way — the lines
a caller reconstitutes are the lines the source rendered.

An empty selection sends no `data` message at all. The `OK` alone says the
filtered result was empty, which a zero-length content message would say no
more clearly and a reader would have to tell apart from a flag-only one.

### Failure reasons

| Device-side error | `status.reason` |
|---|---|
| `ErrLogInvalidParameters`, and anything unmapped | `RetrievalFailed` |
| `ErrLogBootUnavailable` | `BootUnavailable` |
| `ErrLogBufferExceeded` | `ResponseTooLarge` |
| `ErrLogScanIncomplete` | `DeviceTimeout` |
| `ErrNotFound` | `SourceNotFound` |
| The request's context was cancelled | `Cancelled` |

Cancellation is checked before the error, and from the context rather than
from the error: it means the originator already fixed this request's outcome,
so whatever the source reported on its way out is a consequence and not the
cause.

Both ways the scan can run out of room — the wall-clock budget and the entry
budget — report `DeviceTimeout`. They are one reason because the remedy is the
same, a narrower filter or a smaller page; the `status.message` is what
separates them for an operator.

## Where the code lives

| Path | Role |
|---|---|
| `internal/agent/client/journalctl.go` | argv construction, unit-charset validation, timestamp normalization, stderr classification |
| `internal/agent/device/logs/journal.go` | request validation, the collect-and-widen scan |
| `internal/agent/device/logs/logs.go` | rendered-line splitting and the window, shared with the file source |
| `internal/agentlink/devicelogs/` | the `device.logs.get` params and payload schema, shared by both ends |
| `internal/agent/device/link/devicelogs.go` | the method handler: parameter mapping, chunking, reason mapping |
