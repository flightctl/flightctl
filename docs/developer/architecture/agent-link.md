# Agent link

The agent link is a persistent WebSocket connection between a device agent and
`flightctl-api`, carrying a small JSON envelope protocol. The agent opens it on
startup and keeps it open, so work dispatched over it needs no per-request
connection setup.

This document describes the transport, the envelope and the one method the
link carries: `device.logs.get`, which the agent implements as responder to a
service-originated request. Every other well-formed request, in either
direction, is answered with one `MethodNotSupported`. What that method
actually reads from the device is described in
[Device log retrieval](device-log-retrieval.md).

The caller is `GET /api/v1/devices/{name}/logs`. The dispatch layer below
chooses the link, forwarding to the replica that holds it when this one does
not, and the REST layer turns the records that come back into the response
body.

## Endpoint and handshake

| Property | Value |
|---|---|
| Endpoint | the existing agent-facing listener, `service.agentEndpointAddress` (default `:7443`) |
| Path | `GET /ws/v1/agent/link`, outside the `/api/v1` OpenAPI-validated subtree |
| Scheme | `wss` only; there is no `ws` form and no plaintext listener |
| HTTP version | HTTP/1.1, because the upgrade hijacks the connection |
| Subprotocol | `flightctl.agentlink.v1`, verified by **both** sides |
| Device identity | from the verified client certificate only |

The route is mounted on the agent HTTP router, so it inherits that router's
authentication chain and every refusal happens **before** the `101`:

| Condition | Response |
|---|---|
| Missing, expired or untrusted client certificate | TLS handshake fails; no HTTP status exists |
| Agent authentication or organization check fails | `401` / `403` |
| An `Origin` header is present at all | `403` |
| `flightctl.agentlink.v1` is not offered | `400` |
| The request is not HTTP/1.1 | `426` naming HTTP/1.1 |

After the `101` there is no HTTP status, ever. Failures are either per-request
`result` messages or a Close frame.

Because the agent-facing listener negotiates both `h2` (for gRPC) and
`http/1.1` on the same port, the agent's dialer builds its own `tls.Config`
with `NextProtos` of exactly `["http/1.1"]`. Reusing the gRPC transport
credentials' config advertises `h2` and breaks the dial. The dialer also
leaves `Proxy` explicitly nil, so this one dial is direct and is not
redirected by the agent process's environment.

## The envelope

Every message is a WebSocket TEXT frame carrying exactly one JSON object with
four routing members plus a kind-specific body.

| Member | Type | Meaning |
|---|---|---|
| `v` | integer | Exactly `1` on this subprotocol |
| `kind` | string | `request`, `data`, `result` or `cancel` |
| `origin` | string | `service` or `agent`: which side's identifier namespace `id` belongs to |
| `id` | string | The request identifier within that namespace |

| `kind` | Direction | Body |
|---|---|---|
| `request` | originator → responder | `method` (string), `params` (object), `trace` (object, optional) |
| `data` | responder → originator | `payload` (object) |
| `result` | responder → originator | `status.reason` (string), `status.message` (optional). Terminal |
| `cancel` | originator → responder | `reason`, `message` (both optional) |

`origin` is a routing key and nothing else. It is never an authentication
claim and never a device or organization assertion — those come only from the
client certificate.

### Decoding is strict

`encoding/json` cannot enforce this contract, which is why
`internal/agentlink/protocol` carries its own reader. Three rules are outside
what the standard decoder offers at any setting: duplicate member names are
rejected rather than resolved last-wins, `null` is never read as an absent
member, and unpaired surrogate escapes are rejected rather than replaced with
U+FFFD. Silently rewriting a decoded string would corrupt content and, in an
`id` or `method`, would rewrite a routing key.

Also enforced: unknown members are rejected rather than ignored, types are
exact with no coercion, integers decode through a lossless decimal path rather
than a binary64 intermediate, every member has a finite length bound, the
decoder has a finite nesting depth, and a leading byte-order mark is rejected.

### Fault scope

Attributable faults fail one request; unattributable faults fail the link.
Nothing in between silently continues.

* **Link-scoped** — the message cannot be attributed at all: invalid JSON or
  not an object, invalid UTF-8, a BINARY frame, a missing or non-string
  routing member, a duplicate name or bad escape *in a routing member*, a `v`
  other than `1`, or a request naming a currently live identifier. The
  receiver closes with the applicable code (`1002`, `1007`, `1008`, `1009`)
  and every request on the link fails explicitly.
* **Request-scoped** — the message could be attributed: an unknown member, a
  wrong type, an unrecognised status reason. Exactly one request fails and the
  link continues. A malformed `request` is answered with one result so its
  originator is not left waiting; a malformed `data`, `result` or `cancel` is
  dropped and counted and never answered, which makes an error loop between
  two peers structurally impossible.

An unimplemented method is request-scoped in both directions: exactly one
`MethodNotSupported` result, no work started.

## Methods

A method is resolved against a closed, compiled-in allowlist **after** the
envelope and **before** its parameters. That order is what makes
`MethodNotSupported` reachable: under the strict unknown-member rule the
`params` of an unimplemented method is a shape the endpoint cannot validate,
so deciding `params` first would report every future method as a failure.

**The allowlist is keyed by method *and* responder role, never by method
alone.** The sender-role check supplies the second half: a `request` may only
arrive from the endpoint its `origin` names, so a request reaching an agent
handler is service-originated by construction.

| Method | Responder | Originator |
|---|---|---|
| `device.logs.get` | agent | service |

`device.logs.get` asked of the *service* — a `request` naming it with
`"origin":"agent"` — would be asking the control plane to read logs from its
own host. No endpoint implements that pairing, so it is answered with one
`MethodNotSupported`: no source is opened, no RBAC decision is taken and it
maps onto no REST path. A responder matching the method string alone would
turn this envelope into a way to read control-plane host logs over a device
link.

The method schema lives in `internal/agentlink/devicelogs` and versions
separately from the envelope. Adding a method, or extending one, is not an
envelope change and involves no subprotocol bump; the envelope only has to
carry a method name, a `params` object and a `payload` object, and knows
nothing about what is in them.

### Status reasons

The reason set is closed and compiled in, and both ends are built from the
same constant. It is deliberately the set the implemented methods can
actually produce rather than every reason the design anticipates: a reason no
responder sends is one no originator has to decide what to do with.

| Reason | Meaning |
|---|---|
| `OK` | Success. Sent after any final data message for the same request |
| `Cancelled` | Confirms that a cancelled request stopped its work |
| `MethodNotSupported` | This responder does not implement this method in the role asked of it |
| `RetrievalFailed` | Generic request-scoped failure: a malformed request, parameters the responder will not act on, or a device-side fault with no more specific reason |
| `SourceNotFound` | The named source does not exist |
| `BootUnavailable` | The requested boot is not present in the journal |
| `DeviceTimeout` | The agent's own budget for assembling the response expired |
| `ResponseTooLarge` | The response would exceed a fixed byte ceiling. A stated failure, never a silent truncation |

Two of these are capability-shaped and must not be confused.
`MethodNotSupported` is a verdict about the **method**, and the REST layer
reads it as "this agent cannot serve logs at all", reporting
`501 CapabilityUnsupported`. Something the agent cannot do *within* a method
it does implement — a source it will not read from, or a live stream whose
position it could not take — is therefore `RetrievalFailed`, not
`MethodNotSupported`.

## Lifecycle

**One link, many logical requests.** The connection is not consumed by a
request. The link outlives any request; a request's end is never inferred from
the connection closing; and the connection closing fails every request still
running on it. A clean Close with code `1000` is never a request's success.

**Concurrency.** gorilla/websocket supports exactly one concurrent reader and
one concurrent writer, so each side runs one reader, one writer, one
supervisor and one worker per active request. The reader never waits on
application work — it hands off through bounded, non-blocking offers.

### Queues and backpressure

Every retrieval on a device shares one connection, so an unread socket is
unread for every request at once. Three bounded queues keep one request's
slowness from reaching its siblings, and their failure scopes differ.

| Queue | Capacity | Full means |
|---|---|---|
| Per-request **inbound** queue, on the originating side | 32, last slot reserved for the terminal result | That request's consumer is not keeping up. It is cancelled on the link and fails with `RetrievalFailed`; **the connection stays open** |
| Per-request **output** queue, on the responding side | 32, last slot reserved for the terminal result | The link cannot yet carry this request's output. Its worker **waits**, which is how it is made to stop reading its source rather than accumulate |
| Per-link **control** queue | 64 unreserved, plus one reserved slot per request | Unreachable by construction. A cancel or a cleanup always fits in its request's reserved slot; failing anyway is an **unrecoverable link-scoped fault** that closes the connection |

All three are compiled implementation constants, not service settings, and
**none of them shortens a successful result**. Log data is never silently
dropped and a request is never quietly shortened into a success. A quiet or
empty queue is not a stalled one.

**Sending is fair.** The single writer takes one message per turn from each
request with output pending, so one high-volume retrieval cannot starve a
low-volume sibling indefinitely. Fairness is an ordering discipline only: it
bounds how many of another request's messages may be interposed before yours
and bounds nothing in wall-clock terms. When the transport stalls the rotation
keeps its turn order and every request waits together. There is no credit
scheme, no per-request window and no negotiated share.

Within one request, order is absolute: a terminal result never overtakes
content that request already queued. Control actions are the deliberate
exception — a cancel is queued ahead of the rotation, because queueing it
behind the backlog it exists to stop is the one place it could not work.

Two failures escape the per-request scope and are labelled as escalations:
control-queue exhaustion, and an unrecoverable write fault. The library is
explicit that a timed-out write corrupts the connection and all later writes
fail, so one writer and one socket means that failure fails **every** request
on the link.

**Liveness** is native Ping/Pong driven by elapsed time on the connection,
never by application data, so an indefinitely quiet session stays alive. The
Pong-wait is armed from the *successful return* of the Ping's `WriteControl`,
never from a merely queued Ping: a failed control write is a socket fault, not
a missing Pong. No global read deadline is ever armed, because a timed-out
read corrupts the connection and would destroy every sibling request.

**Reconnect is recovery, never resumption.** On any connection end the agent
dials again with exponential backoff and full jitter, the first retry drawn
uniformly from 0–30s. The replacement link carries nothing over and starts
with no requests.

**Shutdown is ordered**, and the Close frame is sent last — closing first is
impossible, because the link is the only way to deliver a terminal result to
the requests still running on it:

1. Stop dialing, so a link that breaks from here is not replaced.
2. Refuse new starts locally, explicitly, per request.
3. Finish or fail each running request while the connection is still writable.
4. Send the Close frame (`1001`).

## Link registration

While a connection is open, the replica holding it registers the device under
`v1/agentlink/dispatch/{orgId}/{deviceName}` with a unique `linkId` and a 60s
TTL, refreshed every 20s. `linkId` stays internal and never appears in any
JSON message.

The newest link wins. Refresh and deletion compare the stored value, so only
the current holder may keep or remove its own registration and a closing link
can never delete its replacement's. Crucially, **the registration gates new
starts but not running work**: a superseded link is not closed, and the
requests already running on it continue to their own terminal results.

Registration absence proves little — an agent too old to dial and a supporting
agent that is merely offline both present the same way — and registration
presence proves only that the agent completed the handshake and speaks the
envelope, never that it implements any particular method.

## Cross-replica dispatch

An agent's connection lands on whichever replica the load balancer picked, and
that is rarely the replica serving the caller who wants its logs. Dispatch is
how a request reaches the process that terminates the connection.

### Two paths, one contract

The resolved registration decides the path and nothing else — the caller sees
the same ordered records and the same terminal record either way:

- **Local.** The registration names this replica *and* this process still
  holds that exact `linkId`, so the request goes straight onto the link. No
  key-value hop and no key-value state at all: the serving replica is the
  owner, no stream can deliver the request twice, and the caller's own context
  is the liveness signal.
- **Forwarded.** The request is published to the owner's inbound stream, and
  its records come back through that request's response key.

A registration naming this replica for a `linkId` this process does not hold
is stale and resolves to nothing. Starting the request on whatever connection
happens to be current instead would run it on a link it was never authorized
against.

### One identifier

A single service-wide-unique `requestId`, allocated once by the serving
replica, is the envelope `id` on the link, the response-key component, the
state-key component, and the unit of cancellation. It is never reused, so a
late record naming an old one is unambiguously stale.

### Starting at most once

The `linkId` fence alone is not enough: a stream may deliver the same entry
twice and a `linkId` check is not idempotent. The fence is an explicit claim
phase on the caller's own request state, and it is one-way:

```text
PENDING  ──claim──▶  CLAIMED  ──outcome fixed──▶  CLOSED
```

The owner attempts `PENDING → CLAIMED` **before** writing to the link, and the
predicate spans two records evaluated in one step: the caller's state must
still be `PENDING`, and the device's dispatch registration must still name
this owner holding exactly this `linkId`. Only the winner sends. A second
delivery finds `CLAIMED` or `CLOSED` and writes nothing at all — no request
message and no record.

Absence is refusal. A claim finding the state missing, expired or `CLOSED` is
refused and never reads that as permission to create the state fresh.

`CLAIMED` proves an owner took responsibility for the identifier. It does not
prove the agent received the request, and it does not prove any retrieval is
running — only the agent's own messages for that `requestId` are that. The
send is an ordinary network write with no transactional relationship to the
claim, so a window exists where the phase is `CLAIMED` and the send has not
completed. A request in it **fails**; it is never re-attempted elsewhere.

### When a caller may try again

Re-resolution is permitted in exactly two cases, both turning on what is
*proven*:

- Nothing was ever submitted — no registration has appeared yet, and the
  request is still inside its acceptance budget.
- The owner reported a pre-accept refusal: it no longer holds the named
  `linkId`, so it wrote nothing to any link.

Everything else fails, because **absence of evidence is not evidence of
non-acceptance**. An acceptance record that never appeared or has expired, an
owner that died, a forward that timed out — none is re-resolved, because a
second request would risk two retrievals for one caller against a source that
cannot be replayed.

### Watching the other side

The two directions are not symmetric, and each party watches a signal the
*other* one writes:

| Watcher | Question | Signal | Written by |
|---|---|---|---|
| Owner | is the caller still there? | the request state key | the serving replica |
| Serving | is the owner still running my request? | the response key's TTL | the owner |

The serving replica must not infer the owner's health from the state key,
because it writes that key itself. The owner refreshes the response key on a
timer **independently of records**, so a perfectly quiet follow keeps its key
alive exactly as a busy one does — and a lapse means the owner is gone rather
than merely silent. Owner loss fails the request; it never re-resolves it.

Three things are explicitly **not** owner death: a registration moving to
another replica mid-request, a reconnect, and the owner's own link being
superseded while it is still open and still serving. In each the owner is
alive and its heartbeat continues.

### Retention

The response key is retained after the outcome is fixed, with its records and
terminal record intact. The reader may be several records behind when the
owner finishes, and deleting the key then would turn a complete retrieval into
a truncated one. It is released on the first of: the reader consuming through
the terminal record, the request's state being removed, or its TTL expiring.

A finite TTL does not guarantee nothing is lost, and this does not claim it
does. A reader slower than the TTL can have the key expire underneath it; that
is an explicit failure, never a short response presented as success. What the
TTL buys is the other bound — a completed key cannot become immortal.

### What runs where

All of this lives in the `flightctl-api` process, which terminates both the
agent-facing and the caller-facing listeners, so a link held here is reachable
in-process by a caller served here. One replica identity — the hostname —
is shared by every part: the registry writes it into each registration, the
owner consumes the stream named by it, and the dispatcher compares a resolved
registration against it to decide whether to take the local path. A mismatch
would not fail loudly; it would quietly forward every local request to a
stream nothing reads.

The owner runs for the life of the process, whether or not this replica is
also serving callers, because a request another replica forwarded here has a
caller waiting on a response key only this replica can write. Shutdown stops
it and waits, bounded, before closing the key-value store: its requests
publish a terminal record on the way down, and a reader denied that waits out
the response key's TTL instead of being told the owner went away.

A link is published to the holder once the endpoint exists and withdrawn
after it closes, both fenced on `linkId`. A request that resolves the
registration in the gap before publication is refused as a pre-accept refusal
and resolves again inside its budget — nothing was written to any link, which
is precisely the case re-resolution exists for.

### Keys

| Key | Holds |
|---|---|
| `v1/agentlink/dispatch/{orgId}/{deviceName}` | which replica holds the link, and that link's `linkId` |
| `v1/agentlink/requests/{replicaId}` | one replica's shared inbound stream of forwarded requests |
| `v1/agentlink/responses/{orgId}/{deviceName}/{requestId}` | one request's ordered records and its terminal record |
| `v1/agentlink/liveness/{requestId}` | one request's claim phase and its caller's liveness |

Every device-scoped key is namespaced by organization, which is what stops a
request in one organization from addressing a link registered in another.

The request stream is shared by every device a replica holds, so no single
request's TTL may expire it. It is bounded by capacity at publication instead:
a publication that would exceed the bound is **rejected**, never trimmed,
because trimming would silently discard an entry belonging to some other
caller. A consumer deletes entries once it has taken them on, which is what
keeps that bound from becoming permanent.

### Key-value operations this needed

Four operations did not exist before and are not generic conveniences — each
exists because a specific window had to be closed:

| Operation | Closes |
|---|---|
| `CompareAndSwapGuarded` | the claim predicate spanning two records; split into two reads, the registration could move between them |
| `StreamAddBounded` | reading a stream's length and appending as one step, so two publishers cannot both see room for the last slot |
| `StreamAppendIfExists` | an append resurrecting a released key into one that, since every append refreshes the TTL, need never expire |
| `StreamAddWithTTL` | a stream created without an expiry |

## Where the code lives

| Path | Responsibility |
|---|---|
| `internal/agentlink/protocol/` | Wire contract: envelope types, strict decoder, encoders, limits. Pure, no I/O |
| `internal/agentlink/devicelogs/` | The `device.logs.get` schema: params, payload, their strict decoders. Pure, shared by both ends |
| `internal/agentlink/link/` | The live link: reader, writer, supervisor, attribution, shutdown. Shared by both ends |
| `internal/agentlink/registry.go` | Dispatch registration in the key-value store |
| `internal/agentlink/holder.go` | This replica's table of the links its own process terminates |
| `internal/agentlink/state.go` | The claim phase and the conditional transitions that move it |
| `internal/agentlink/dispatcher.go` | Serving side: resolve, local-or-forward, read the records back |
| `internal/agentlink/owner.go` | Owner side: consume forwarded requests, claim, send, publish records |
| `internal/api_server/agentserver/link.go` | The service-side route and upgrade |
| `internal/api_server/agentserver/server.go` | Constructs the dispatch layer and runs the owner |
| `internal/agent/device/link/` | The agent-side manager: dialing, reconnect, backoff, and the method allowlist the agent serves |

Both ends run the same link machinery, so the contract is enforced once rather
than twice.

## Resource budgets

Every budget is a finite, positive constant compiled into the binary. None is
a configuration key and none is negotiated on the wire. The link's own budgets
live in `internal/agentlink/protocol/limits.go`; the dispatch layer's budgets
and TTLs live in `internal/agentlink/limits.go`.

The dispatch constants are chosen so the parts compose, and that relationship
matters more than any individual number:

- Each TTL is three times its refresh interval, so a healthy holder survives
  two consecutive missed refreshes while a dead one is detected within the
  TTL.
- The acceptance budget is shorter than every TTL, so a request that is never
  accepted fails on its own budget rather than because a key it was waiting on
  quietly expired.
- No interval is a log-inactivity timeout. A quiet follow is refreshed exactly
  as a busy one is, because the refreshes are driven by time rather than by
  records.

One relationship is contract rather than sizing, and must hold in both
directions: **each endpoint's read limit must exceed the largest message its
peer may compose.** Both ends are built from the same constants, so a single
comparison covers it (1 MiB read limit against a 256 KiB composing bound).
