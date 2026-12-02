# Device log retrieval

The device log API returns a snapshot of a device's logs. This document
describes both halves: the REST endpoint a user or the console calls, and the
agent-side sources that answer it — how a request's filters become a
`journalctl` invocation, how a file under `/var/log` is contained, opened and
decoded, and how a page of lines is selected from what comes back.

The two are joined by the [agent link](agent-link.md), over which the service
originates `device.logs.get` and the agent responds.

## The REST endpoint

`GET /api/v1/devices/{name}/logs`, gated on the `devices/logs` subresource with
the `get` verb. That permission is independent of `devices/console`: reading a
device's journal no longer requires the ability to run commands on it.

### Parameters

| Parameter | Rules |
|---|---|
| `source` | Required; `journal` or `file`. It decides which of the others are permitted |
| `units` | Repeated. Journal source only. Unit names or `*`/`?` patterns, held to the charset below |
| `priority` | Journal source only. That severity and every more severe one |
| `boot` | Journal source only. `current` or `previous` |
| `path` | Required for, and permitted only with, the file source. Absolute, within `/var/log` |
| `follow` | Live stream rather than a finite snapshot |
| `tailLines` | At least 1. Rendered logical content lines, counted from the end of the result |
| `lineOffset` | At least 0. End-relative with `tailLines`, head-relative without it. Rejected with `follow` |
| `sinceSeconds` | At least 1. Journal source only. Mutually exclusive with `sinceTime` |
| `sinceTime` | RFC 3339 instant. Journal source only. Inclusive lower bound |
| `untilTime` | RFC 3339 instant. Journal source only. Inclusive upper bound |

Everything is checked before anything is dispatched, and every refusal names
the parameter at fault. The structural rules — a journal filter with
`source=file`, both time-bound forms at once, an offset into a live stream —
are rejections rather than silent precedence, because each would otherwise
answer a question the caller did not ask.

The two time bounds are inclusive and the wire resolution is the microsecond,
so a bound given more precisely is moved to a representable tick: the lower
bound up, the upper bound down. Rounding both the same way would admit entries
outside the interval that was asked for.

Two layers validate, and they differ in what they report. The shared OpenAPI
request validator runs first and rejects anything that contradicts the spec's
types and bounds, as it does for every endpoint, with the service's standard
`Bad Request` status. Everything beyond that — the cross-parameter rules, the
unit charset, the priority and boot spellings, and the time formats — is
decided by the service and carries reason `InvalidParameters`. A `path` the
caller supplied is the exception: every way it can fail the service's checks
is `SourceNotPermitted`, because each one says the caller named somewhere this
API will not read from. Omitting `path` with `source=file`, or writing it
empty, stays `InvalidParameters` — that request is incomplete rather than
forbidden.

The length bound on `path` is the service's rather than a schema facet, and
deliberately so. As a facet the validator would refuse an over-long path ahead
of the service with the generic status, so the same parameter would answer with
two different reasons depending on which constraint it broke. The bound itself
is unchanged at 4096 bytes, it stays in the parameter's documented contract,
and the agent enforces it again on the device.

### Response framing

`200 OK`, `Content-Type: application/jsonl`: one JSON object per line. Log
content is JSON-escaped, so an entry with embedded newlines is still one
record. Each content record is
`{"content":"…","backlogComplete":false,"truncated":false,"rotated":false}`,
with the flags written out even when false so every line has one shape. A
record whose content does not end in a newline continues the same logical
line; record boundaries are invisible to a reader.

A valid source with no matching content is a **success**: one record whose
content is the empty string, and no error reason. Truncation is likewise a
success, marked `truncated` on the final content record.

### Error timing

The response header is withheld until the agent's first message arrives.

- **Before it**, nothing is committed, so a failure is an HTTP error status
  with the standard flightctl `Status` body.
- **After it**, the status is 200 and cannot be rewritten, so a failure is the
  stream's final record: `{"status":{…}}`, carrying the HTTP code the failure
  *would* have been given. A caller must not read the delivered prefix as a
  success — the terminal record is a failure, and `truncated` is never set on
  it.

The byte ceiling is why the rule exists: a response that crosses it has by
definition already sent data, so the bytes delivered cannot be unsent and no
status-rewriting mechanism is invented.

### Status reasons

| Condition | HTTP | `reason` |
|---|---|---|
| Caller lacks `devices/logs` | 403 | `Forbidden` |
| Parameter validation failure | 400 | `InvalidParameters` |
| `path` supplied but not permitted — not absolute, over the length bound, carrying a NUL or a `..` segment, ending in `/`, or outside `/var/log` | 400 | `SourceNotPermitted` |
| Device does not exist | 404 | *(the standard not-found status)* |
| No link for the device | 503 | `DeviceUnreachable` |
| The owning replica is at request capacity | 429 | `DeviceBusy` |
| The agent did not respond in time | 504 | `DeviceTimeout` |
| Source does not exist | 404 | `SourceNotFound` |
| Source is not a regular file | 422 | `SourceNotRegularFile` |
| Source is not text-encoded | 422 | `SourceNotTextEncoded` |
| Source cannot be read | 422 | `SourceNotReadable` |
| Previous boot not in the journal | 422 | `BootUnavailable` |
| Response exceeds the byte ceiling | 413 | `ResponseTooLarge` |
| Retrieval failed on the device | 502 | `RetrievalFailed` |
| A connected agent cannot serve logs | 501 | `CapabilityUnsupported` |

The agent's `result.status.reason` maps onto these as a **string identity for
every shared name**. The one exception is `MethodNotSupported`, which means "I
do not implement this method" and which a caller reads as a verdict about the
device, so it becomes `CapabilityUnsupported`.

`Cancelled` is not in the table. By the time the agent confirms a cancel the
caller's outcome is already fixed — usually because the caller itself left —
so it never names an outcome anyone is told about. A protocol violation is
never upgraded into a success either: an absent or unrecognised reason is
`RetrievalFailed`.

### What this build does not do

- **`DeviceBusy` comes from the owning replica's inbound request stream being
  full**, which is the only admission bound that exists; there is no
  per-device concurrency limit.

## Capability

Log retrieval needs **agent 1.5 or later**. The service decides this before
it dispatches anything, from `status.systemInfo.agentVersion` on the device
read it already performs to tell a missing device from an unreachable one, so
the check costs no second read.

| What the device reports | Outcome |
|---|---|
| 1.5 or later | The request proceeds |
| Readable and below 1.5 | `501 CapabilityUnsupported`, before the device is contacted |
| Absent, `unknown`, or unparseable | **Not a verdict.** The request proceeds and reports what is actually known — `503 DeviceUnreachable` if no link exists |

The asymmetry is the design, not an oversight. A version that is present,
readable and too old is a fact about the device, and refusing early saves a
round trip to an agent that would refuse anyway. Everything else is an
*absence of information*, and an absence of information is not evidence of
incapability — a device nobody has heard from must never be reported as too
old.

The comparison is on the **major and minor** numbers alone. Every spelling of
a release line — `v1.5.0`, `v1.5.3`, `v1.5.0-rc1`, `v1.5.0-15-gabcdef123`,
`v1.5.0-dirty` — is the 1.5 line and is admitted. Comparing full semantic
versions would order `1.5.0-rc1` *below* `1.5.0` and refuse the very builds
that introduce the feature.

Registration presence is deliberately not consulted. A live link proves the
agent speaks the link protocol and says nothing about which methods it
implements, and registration absence cannot separate a too-old agent from one
that is merely offline.

After dispatch there is a second route to the same reason: a connected agent
that answers `device.logs.get` with `MethodNotSupported` also maps to `501
CapabilityUnsupported`. Both routes mean the same thing to a caller — this
device cannot serve logs, upgrade its agent.

## Result limits

Two limits bound a response, and they differ in every way that matters to a
caller.

### The line cap

`service.deviceLogs.maxLines` caps how many **rendered logical content lines**
one request returns. **The default is 1000.** It is the only user-visible
limit on a log response that a deployment chooses; the Helm value is
`api.deviceLogs.maxLines`.

Reaching it is a **success**. The final content record is marked
`"truncated": true`, the result is `OK`, and no terminal record appears. The
cap is carried to the agent on every request as the `maxLines` param, so
changing it takes effect on the next request and reaches no device until one
is made.

The cap applies **at the window's own anchor**, so a page keeps the shape the
caller asked for:

| Request | Window | What the cap removes |
|---|---|---|
| `tailLines=N` | end-anchored | the oldest lines of the window |
| `tailLines=N&lineOffset=K` | end-anchored at the offset | the oldest lines of the window |
| `lineOffset=K` alone | head-anchored | the newest lines of the remainder |
| neither | head-anchored | the newest lines of the result |

`truncated` means the cap, and only the cap, is why the page stops where it
does. A page shortened because the filtered result ran out is not truncated,
and neither is one that happens to land exactly on the cap. The agent
distinguishes the two by collecting one line beyond the capped window: if that
line exists the cap bit, and if it does not the result was simply that long.
Collecting it is the whole extra cost — a `tailLines=5000` request under a cap
of 1000 scans for 1001 lines, not 5000.

### The response byte ceiling

A single response may not carry more than a fixed **100 MiB — 104,857,600
bytes — of log text**. Unlike the line cap it is:

- **A failure, not a truncation.** Crossing it ends the request with
  `ResponseTooLarge` — 413 before the header, the in-band terminal record
  after it. `truncated` is never set for it and the result never carries `OK`.
- **Not configurable, and not a request parameter.** There is no `limitBytes`,
  no `maxBytes`, and no way for a caller to set, raise or lower it. Such a
  query parameter is rejected as unknown rather than ignored.
- **Per response.** Separate requests each get the whole ceiling; it is never
  summed across them, across a link or across a device.
- **Counted on decoded log text only** — exactly the bytes in the `content`
  fields once JSON string decoding has been undone. Record envelopes, member
  names, escaping syntax, the flags and the terminal `Status` cost nothing
  against it, so a caller predicts it from the logs they asked for rather than
  from how the transport encodes them. Input the agent scanned and discarded,
  and lines the window or the cap removed, are not counted either.
- **Exact and inclusive at its boundary.** Exactly the ceiling is within it;
  only a response that would exceed it fails. A response is never cut mid-rune
  to land on it, and the record that would cross it is not delivered in part.

Both ends enforce it and both report the same reason, so which one counts
first is invisible to a caller. The agent checks the page it assembled before
sending anything, which is why this failure is normally pre-header; the
service counts what it receives, because that is where the returned
representation is actually produced.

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

## Following the journal

`follow=true` with `source=journal` streams the journal: first the backlog the
filters select, then entries written after it. Like a followed file the
session has no end of its own — no duration ceiling, no idle deadline, and no
budget beyond the finite backlog — and `lineOffset` is refused with `follow`,
because a live stream has no end to count back from.

It is two `journalctl` invocations joined by a cursor:

| Phase | Arguments |
|---|---|
| Backlog | the match filters, the resolved time bounds, an entry budget if the window needs one, and `--show-cursor` |
| Live | the match filters, the requested upper bound if there is one, `--after-cursor=<cursor>`, `-n all` and `-f` |

The backlog is the ordinary scan, under the ordinary scan budget, windowed by
`tailLines` exactly as a snapshot is.

### The handoff

`--show-cursor` writes one `-- cursor: <cursor>` line to stdout after the
entries. It is stripped before the output is split into lines, so it is never
content, never a logical line and never counted against a budget.

The cursor comes from **the same invocation that produced the backlog**, so it
names the entry that selection actually ended at rather than whatever the
newest entry happens to be by the time anything else looks. `--after-cursor`
excludes that entry while the journal still holds it.

A cursor is an **entry identity**, not a timestamp and not an offset into the
text. Both of the alternatives are wrong here and not marginally so: two
entries can carry the same timestamp, and two can render to the same bytes, so
neither identifies an entry. The journal is also ordered by sequence number
rather than by clock, so an entry written later can carry an earlier
timestamp.

`--since` is never emitted alongside a cursor, because `journalctl` refuses
the combination outright. **The cursor does not stand in for it.** Journal
order is by sequence number, not by clock, so after a backward clock
adjustment an entry recorded after the cursor can carry a timestamp earlier
than the requested bound, and a cursor-bearing live read will emit it. A
caller that sets `sinceSeconds` or `sinceTime` with `follow` gets the bound
applied to the backlog and to a live read that carries no cursor, and gets
this exception on the cursor-bearing path. The combination stays legal: the
alternatives are refusing a request the API accepts today, or re-rendering the
output to filter it here, and neither is worth that.

The upper bound comes from the request rather than from the scan's own
resolution, which pins an absent upper bound to the instant the scan started —
right for a snapshot, and silence for a live stream.

`-n all` is passed explicitly. Left to itself `journalctl` supplies an entry
budget of ten for a follow, and that budget bounds the first pass through its
output loop, so a stream resuming over more than ten pending entries would
deliver ten and then wait for the next write before delivering the rest. Where
a cursor selects the starting position the budget does not move it.

### What the handoff does not guarantee

Continuity across the join is **best effort**. Two limits are stated here
rather than implied away, because neither is visible in the output.

**A resume position that is gone is not detected.** `journalctl` seeks to a
cursor and skips forward without testing that it landed on the entry the
cursor named, and it reports no diagnostic and a successful exit either way.
So if the entry is rotated or vacuumed away between the backlog invocation
exiting and the live invocation seeking, the read resumes from somewhere
nearby and **entries can be lost at the join with neither end observing it**.
The window is narrowed by starting the live read before any of the backlog is
handed on, so what the position has to survive is a process start rather than
emission the consumer paces. It is not closed. Closing it needs
`sd_journal_test_cursor`, and so a `libsystemd` dependency the agent does not
take, or a machine-readable output format in place of `short`.

**A lower time bound does not survive the join**, for the reason above: the
cursor-bearing invocation cannot carry `--since`.

What *is* reported is the one case that is observable. Entries selected with
**no cursor behind them**, and a cursor the journal refuses outright, fail the
request with `RetrievalFailed` naming the resume position. That is a refusal
rather than a guess at where to restart, because a silent restart from the
head would repeat everything.

### An empty backlog

An empty filtered result names no entry, so `--show-cursor` prints nothing and
there is no cursor to resume after. The live read therefore takes a separate
head-anchored scan of the filtered set rather than resuming after an entry,
which picks up matching entries the journal still retains from before the
backlog ran as well as entries written after it. It does **not** follow from
now, and because the backlog delivered nothing there is nothing for it to
repeat.

The transition is announced at once either way, and the session then waits for
the first match. A journal that is empty, or filters that match nothing, is a
healthy waiting session and not a completed one.

The `backlogComplete` record carries exactly two statements: the backlog is
finished, and the live child has been started. It is **not** a confirmation
that the child has taken up a reading position. `journalctl` emits nothing
until an entry matches, so there is no acquisition signal to wait for, and an
entry written and then removed from the journal inside that interval is not
recovered.

### Ending

A followed journal ends when the caller cancels it, when the line cap is
reached, or when something fails. The line cap and the byte ceiling are
cumulative over the session, as they are for a followed file: reaching the cap
ends it as a success with `truncated` on the final content record, and
reaching the ceiling fails it.

The source ending by itself is a **failure**, not a completed result. Silence
is the healthy waiting state, and a stream that reached end of output is not
silent. The process is stopped and reaped on every path out, including one the
caller did not ask for.

## The file source

`source=file` reads one file named by an absolute `path`. Everything about it
is a containment problem first and a decoding problem second.

### Containment

The agent holds a table of permitted roots compiled into it. It contains
`/var/log` and nothing else, and no request, configuration file or caller can
add to it; permitting another tree is a source change and a matching change to
the API's validation list.

A request path is refused before any syscall when it is not absolute, is longer
than `PATH_MAX`, holds a NUL byte, ends with a separator, or contains a `..`
segment — the last even where cleaning would resolve it back inside the root,
because the cleaned form is not what the caller wrote. What survives is cleaned
and matched against the table **at a path component boundary**, so `/var/logger`
is not admitted by the `/var/log` root.

Those checks are a pre-filter. The boundary that actually holds is `os.Root`,
opened on the selected root, through which the remainder is resolved. There is
no fallback to an unchecked open. A symlink staying inside the tree is
followed; one pointing out of it, and any absolute symlink, fails as
`SourceNotPermitted`. The API server performs the same shape and root checks
before dispatch, so an illegal path reaches no device at all.

### Admission

`os.Root` contains name resolution but does not stop a FIFO, a device node or a
`/proc` file reached inside the tree, so the open sequence is load-bearing
rather than input validation:

1. Open with `O_RDONLY|O_NONBLOCK`, so a FIFO returns immediately instead of
   waiting for a writer that may never arrive.
2. `fstat` **the descriptor**, not the path, and require a regular file. The
   path could name something else by now; this descriptor is what will be read.
   This closes the window between deciding and reading.
3. Clear `O_NONBLOCK` with `fcntl` before reading the regular file that
   survived.

Open failures are told apart rather than collapsed: absent is `SourceNotFound`,
a kernel-level failure is `SourceNotReadable`, and anything else — including
`os.Root`'s own refusal to leave the tree — is `SourceNotPermitted`.

### Text classification

The first 8 KiB decide whether the source is text at all. An empty file is
text and returns one record whose `content` is empty. A byte-order mark
selects UTF-8, UTF-16LE/BE or UTF-32LE/BE and is stripped from the output;
with no mark, a NUL byte is the binary signal and the file is rejected as
`SourceNotTextEncoded`. The decoded sample must then be valid in its encoding
and must keep non-exempt control characters below one in ten — tab, newline,
carriage return, form feed, vertical tab and escape are exempt, because logs
legitimately carry them.

`net/http.DetectContentType` is deliberately not used: it matches a fixed
signature table and reports unrecognised text, including JSON and YAML, as
`application/octet-stream`.

Decoding is **strict throughout**, and classification is an admission check
rather than a guarantee: every subsequent read is validated the same way, and
content that stops being valid partway through ends the retrieval. Nothing
substitutes U+FFFD for input it could not read, so a replacement character in
the output is one the source encoded. A sequence split across a read boundary
is carried to the next read rather than rejected.

### Selecting and emitting the page

A finite read scans forward to the size the descriptor had at admission, so a
file being appended to yields a point-in-time page. The scan is forward and
complete rather than a seek near the end: UTF-16 and UTF-32 have no
self-synchronising boundary to seek to, and starting partway through one would
trade either the validation or the exactness of the page for the saving. Only
the lines the window can still need are retained, and retention is bounded by
the same working-buffer and line ceilings the journal source uses, which fail
loudly rather than return a short page.

Lines are then selected by the same rendered-line window as the journal, with
`tailLines`, `lineOffset` and the line cap meaning exactly what they mean
there. A source that ends without a terminator still has a last line, counted
once. Content is emitted in chunks that never split a UTF-8 code point and
prefer a line boundary, under the same response byte ceiling. A chunk is
flushed on a line boundary, on reaching chunk capacity, at the backlog
transition, at source EOF, and when the retrieval ends — not on a newline
alone, so a quiet source never leaves read bytes held back.

### Following a file

`follow=true` with `source=file` streams the file and keeps streaming it
across rotation. The session has no end of its own: no duration ceiling, no
idle deadline, and no scan budget beyond the finite backlog. Silence is a
healthy waiting condition, not completion.

A session begins with the backlog — the file as it was when the session
opened, narrowed by `tailLines` — followed by one record carrying
`backlogComplete`. An empty file sends that marker at once and then waits;
completing there instead would close a session the caller asked to keep open.
`lineOffset` is refused with `follow`, because a live stream has no end to
count back from.

The source is tracked by **file identity**, the device and inode pair from
`fstat` on the held descriptor, and not by path. Every poll runs these steps
in this fixed order, which is what makes the behaviour assertable from
outside:

1. **Drain first.** Read the held descriptor to EOF and emit what it gives.
   No rotation check runs until it returns EOF, which is the invariant that
   guarantees every byte visible on the old descriptor is emitted before any
   byte of a replacement. A drain pass is bounded by a **50 ms work
   quantum**; reaching it yields and the next pass resumes the *same*
   descriptor. Yielding never switches generations, never ends a session, and
   never defers data already read, and EOF and a yield are distinguished
   rather than conflated.
2. **Truncation in place.** `fstat` the held descriptor. A size below the
   current offset means the writer truncated in place, so the offset resets
   to zero on the same descriptor and the content after it is re-admitted as
   a new generation — the text checks run again and the decoder starts from
   that generation's byte-order mark.
3. **Replacement.** `Stat` the name through the same `os.Root`. That is only
   a *trigger*: the agent opens the name through the same root and re-derives
   identity from the descriptor it actually opened, because the name may have
   been replaced again in between. Every admission check runs against that
   descriptor. If the identity turns out to be unchanged after all, the reader
   is restored to exactly where it was and nothing rotated. If the name does
   not resolve, the held descriptor is kept and the session tolerates the
   absence for **30 s**, measured from when the name went missing and reset
   when it comes back.
4. **Mark the boundary.** The first record carrying content from the new
   generation sets `rotated`. It is metadata on a content record: not an
   error, not terminal, not a logical line, and not counted against the cap. A
   replacement that is still empty announces nothing until it has content.

The poll interval is **250 ms**. All three timings are defaults chosen so the
design is implementable; none ends a healthy session, ends a result, or delays
data already read.

At a generation boundary the unterminated line the old generation left is
flushed as a complete logical line, counted once. Only whole lines are ever
written, so nothing of it has reached the wire already: it can be neither
duplicated nor spliced onto the first line of the replacement. The decoder is
replaced outright, so any incomplete sequence and the old byte-order-mark
state go with it. A leading mark on the replacement is that generation's and
is not content.

The line cap and the byte ceiling are **cumulative over the session** — the
backlog, the generation after it, and every replacement — because a cap that
reset at a rotation would not bound what the caller receives. Reaching the
line cap ends the session as a success, with `truncated` on the final content
record; reaching the byte ceiling fails it.

#### What following does not guarantee

Within one generation, between the offset the session starts at and the point
its drain reaches, delivery is ordered and each byte is delivered once. Across
a rotation it is **ordered and at-most-once** — not exactly-once and not
gap-free. The cases, stated rather than papered over:

- **`copytruncate` races.** A writer may append and then truncate between two
  polls; those bytes were readable in principle and this agent never read
  them. Worse, a writer that truncates and then regrows past the previous
  offset before the next poll leaves the size at or above that offset, so the
  comparison in step 2 does not fire and the session resumes at an offset
  pointing into unrelated new content. That is a silent splice. A shorter poll
  interval narrows the window; nothing here closes it.
- **Late writes to the old generation.** A writer holding the pre-rotation
  descriptor open can append after the drain reached EOF and the agent
  switched. Those bytes are not delivered.
- **Refused replacements.** A replacement that resolves outside the permitted
  root, is not a regular file, or is not text ends the session with that
  specific reason. That is a deliberate refusal, not a gap to recover, and it
  is what stops continuation from widening the permitted set.
- **No session, no capture.** A session does not survive agent restart or link
  loss, and nothing resumes it at the prior offset.

## Budgets

| Budget | Default | What it bounds |
|---|---|---|
| Scan budget | 60 s | Wall time to assemble one snapshot, across every widening round. A deployment may shorten it; nothing may lengthen it |
| Entry budget cap | 2²² entries | How far `-n` may be widened before the scan fails |
| Working buffer | 128 MiB | stdout buffered for one invocation. An overrun fails the call rather than returning the bytes that fit |
| Line ceiling | 2²³ lines | Logical lines one rendered candidate set is split into. The count is taken before the split, because bounding bytes alone does not bound the allocation: a buffer of nothing but terminators costs one byte per line but sixteen per slice header |

The scan budget ends at scan **completion**, not at first output. It is not a
follow lifetime and not an inactivity timer.

None of these is the byte ceiling, and the working buffer in particular must
not be read as one: it sits *above* the ceiling so that a legitimate
maximum-size response is never refused by the agent's own scratch space, it
bounds what was scanned rather than what is returned, and it is a compiled
constant rather than a figure a caller can predict. The ceiling is the limit
a caller is told about; these three are sizing.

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

`maxLines` is the one param a caller never writes. The service sets it from
`service.deviceLogs.maxLines` on every request it originates, and the agent
applies it because that is the only place the cap can be enforced without
transferring the lines it removes first. It is line-denominated; a
byte-denominated member remains unknown under any spelling.

**Both sources serve a finite snapshot and both can be followed.** A followed
journal and a followed file differ in how they are read and not in what they
send: the same records, the same flags, the same caps and the same terminal
result.

### Concurrency

Requests sharing one link run concurrently, each with its own worker and its
own source. A follow holds its slot for the life of the session, because that
is how long it holds a source. The device admits at most **four** log sources
at a time: the
budgets above bound one retrieval, and this bounds the agent, which runs
unattended on hardware where a burst of otherwise valid requests would start
one `journalctl` process, or hold one open descriptor and its retained window,
per request.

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
| `api/core/v1beta1/openapi.yaml` | the route, its parameters, and the `DeviceLogRecord` schema |
| `internal/transport/v1beta1/devicelogs.go` | the REST handler: parameter mapping and JSONL framing, and nothing else |
| `internal/service/devicelogs/validate.go` | parameter validation, and the link parameters a legal request becomes |
| `internal/service/devicelogs/reason.go` | the reason table: link result to HTTP status and `Status.reason` |
| `internal/service/devicelogs/handler.go` | device lookup, dispatch, the error-timing rule, and the record stream |
| `internal/agentlink/devicelogs/` | the `device.logs.get` params and payload schema, and the filter vocabulary, shared by both ends |
| `internal/agent/client/journalctl.go` | argv construction, timestamp normalization, stderr classification |
| `internal/agent/device/logs/journal.go` | request validation, the collect-and-widen scan |
| `internal/agent/device/logs/journalfollow.go` | the cursor handoff, the live read, and the backlog-to-live transition |
| `internal/agent/device/logs/logs.go` | rendered-line splitting and the window, shared with the file source |
| `internal/agent/device/logs/file.go` | permitted roots, contained open, the finite scan, and chunked emission |
| `internal/agent/device/logs/follow.go` | the follow poll loop, rotation detection, and generation boundaries |
| `internal/agent/device/logs/text.go` | byte-order mark detection and the strict UTF-8/UTF-16/UTF-32 decoder |
| `internal/agent/device/link/devicelogs.go` | the method handler: parameter mapping, chunking, reason mapping |

The filter vocabulary — the unit charset, the priority spellings and the boot
selectors — lives in `internal/agentlink/devicelogs` rather than in either
end, because the REST service rejects a bad value before dispatch and the
agent rejects one that reaches it anyway. Two copies would not fail loudly if
they drifted: a priority the service accepted and the agent did not would
surface as an opaque device-side failure, and a unit charset differing by one
character would change which patterns match with nothing to catch it.
