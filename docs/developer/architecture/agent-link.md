# Agent link

The agent link is a persistent WebSocket connection between a device agent and
`flightctl-api`, carrying a typed binary envelope protocol defined in protocol
buffers. The agent opens it on startup and keeps it open, so work dispatched
over it needs no per-request connection setup.

This document describes the transport, the envelope and the one request arm
the link carries: `log`, which the agent implements as responder to a
service-originated request. Every other well-formed request, in either
direction, is answered with one `MethodNotSupported`. What that arm actually
reads from the device is described in
[Device log retrieval](device-log-retrieval.md).

**No REST endpoint reaches this yet.** The service can originate a request on a
link it holds, but nothing chooses a link for an HTTP caller and nothing
forwards a result across replicas, so the only caller today is a test.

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

Every message is a WebSocket BINARY frame carrying exactly one encoded
`flightctl.agentlink.v1.Envelope`.

| Member | Type | Meaning |
|---|---|---|
| `version` | `uint32` | Exactly `1` on this subprotocol |
| `request_id` | `string` | Non-empty, bounded; correlates every message of one logical request |
| `body` | `oneof` | Exactly one of `request`, `response` or `cancel` |

| Body | Direction | Contents |
|---|---|---|
| `request` | requester → responder | `trace` (optional) plus a `kind` oneof naming the operation |
| `response` | responder → requester | a `kind` oneof: either `result` (terminal) or one content arm such as `log` |
| `cancel` | requester → responder | `reason`, `message` |

The envelope carries **no originator member**. Both peers share a single
request-identifier namespace per connection, and a message's direction is
established by which side holds the identifier: a response matches only a
request this endpoint originated, and a cancel matches only one it is serving.
A message that names a live identifier in the other direction is dropped and
counted, never re-resolved against the other side. The requester allocates a
fresh UUID per logical request, so the two directions do not collide in
practice; a collision that did occur fails the link rather than letting one
identifier name two requests.

There is no method-name string: a request selects its operation by which oneof
arm it sets. An unimplemented operation is therefore a field this build does
not have, rather than a string it failed to recognise.

`result.code` is an enumeration, not free text. `RESULT_CODE_UNSPECIFIED` is
never a valid outcome: proto3 cannot distinguish an absent scalar from one set
to zero, so accepting it would turn a result whose code never arrived into a
definite outcome.

### The JSON preview does not interoperate

An earlier revision of this subprotocol carried one JSON object per TEXT
frame. It negotiates the same `flightctl.agentlink.v1` token, so a peer still
speaking it completes the handshake and then cannot be understood. The
mismatch surfaces as a link-scoped protocol error on the first message rather
than as a partially understood session: a TEXT frame is refused outright, and
there is no JSON fallback on this link. Both ends must be built from the same
revision.

### Decoding is strict

The generated decoder is not sufficient on its own, so
`internal/agentlink/protocol` scans the encoded bytes before decoding them.
Two things protobuf resolves silently must not be resolved silently here.

A `oneof` encoded with more than one arm keeps the last arm on the wire and
discards the others, so a sender that set both a journal source and a file
source would have one erased and the receiver would act on a request the
sender never made. Every such conflict is rejected instead.

An unrecognised field number is retained as an opaque unknown field, so a
request naming an operation this build does not implement would otherwise
decode as a request naming no operation at all. Unknown numbers are therefore
classified rather than ignored: exactly one unrecognised arm on a `request` or
a `response`, with no recognised arm beside it, is a **future arm**; anything
else is malformed.

Also enforced: unknown members anywhere other than those two arm positions are
rejected rather than ignored, the group encoding is refused, every string
member has a finite length bound, and proto3 string fields must be valid
UTF-8, so an identifier that is not text never reaches attribution.

### Fault scope

Attributable faults fail one request; unattributable faults fail the link.
Nothing in between silently continues.

* **Link-scoped** — the message cannot be attributed at all: bytes that are
  not a valid envelope, a TEXT frame, a `version` other than `1`, a missing,
  empty or over-long `request_id`, no body arm, more than one body arm, an
  unknown member on the envelope itself, or a request naming a currently live
  identifier. The receiver closes with the applicable code (`1002`, `1008`,
  `1009`) and every request on the link fails explicitly.
* **Request-scoped** — the message could be attributed: conflicting arms
  inside a body, an unknown member inside a body, an unrecognised result code,
  or a bounded member over its limit. Exactly one request fails and the link
  continues. A malformed `request` is answered with one result so its
  requester is not left waiting; a malformed `response` or `cancel` is dropped
  and counted and never answered, which makes an error loop between two peers
  structurally impossible.

An unimplemented request arm is request-scoped: exactly one
`MethodNotSupported` result, no work started, siblings untouched. An
unrecognised **response** arm fails only the request it names, and nothing is
sent back.

A `response` is terminal only when it carries `result`. A content arm is never
terminal, including a log chunk whose `backlog_complete` is set: that reports
a position in the stream, not an outcome.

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
`MethodNotSupported` is a verdict about the **method**, and a future REST layer
is expected to read it as "this agent cannot serve logs at all". A capability
the agent lacks *within* a method it does implement — following a live stream,
or the file source, neither of which this build has — is therefore
`RetrievalFailed`, not `MethodNotSupported`.

## Lifecycle

**One link, many logical requests.** The connection is not consumed by a
request. The link outlives any request; a request's end is never inferred from
the connection closing; and the connection closing fails every request still
running on it. A clean Close with code `1000` is never a request's success.

**Concurrency.** gorilla/websocket supports exactly one concurrent reader and
one concurrent writer, so each side runs one reader, one writer, one
supervisor and one worker per active request. The reader never waits on
application work — it hands off through bounded, non-blocking offers.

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
TTL, refreshed every 20s. The registration value is JSON in the key-value
store; that representation is internal to the service and unrelated to the
agent-facing wire format. `linkId` stays internal and never appears in any
message on the link.

The newest link wins. Refresh and deletion compare the stored value, so only
the current holder may keep or remove its own registration and a closing link
can never delete its replacement's. Crucially, **the registration gates new
starts but not running work**: a superseded link is not closed, and the
requests already running on it continue to their own terminal results.

Registration absence proves little — an agent too old to dial and a supporting
agent that is merely offline both present the same way — and registration
presence proves only that the agent completed the handshake and speaks the
envelope, never that it implements any particular operation.

## Where the code lives

| Path | Responsibility |
|---|---|
| `internal/agentlink/wirepb/` | `agent_link.proto` and its generated bindings |
| `internal/agentlink/protocol/` | Wire contract: strict decoder, structural guard, encoders, limits. Pure, no I/O |
| `internal/agentlink/devicelogs/` | The `log` arm's semantics: validation and mapping over the generated types. Pure, shared by both ends |
| `internal/agentlink/link/` | The live link: reader, writer, supervisor, attribution, shutdown. Shared by both ends |
| `internal/agentlink/registry.go` | Dispatch registration in the key-value store |
| `internal/api_server/agentserver/link.go` | The service-side route and upgrade |
| `internal/agent/device/link/` | The agent-side manager: dialing, reconnect, backoff, and the arm allowlist the agent serves |

Both ends run the same link machinery, so the contract is enforced once rather
than twice.

### Regenerating the bindings

`agent_link.proto` and `agent_link.pb.go` live together in
`internal/agentlink/wirepb/`. The bindings are produced by the `go:generate`
directives in that package, so `make generate` regenerates them and the CI
generated-file check covers them. The schema declares messages only, so no
gRPC service stubs are generated.

Generation needs `protoc` on `PATH` at the version CI installs
(`.github/actions/setup-dependencies`); the `protoc-gen-go` plugin is pinned
in `tools/go.mod` and installed by the directives themselves. Do not edit
`agent_link.pb.go` by hand.

Field numbers are part of the wire contract. An incompatible change to the
envelope costs a new subprotocol token rather than a renumbered or reused
field.

## Resource budgets

Every budget is a finite, positive constant compiled into the binary. None is
a configuration key and none is negotiated on the wire. They live in
`internal/agentlink/protocol/limits.go`.

One relationship is contract rather than sizing, and must hold in both
directions: **each endpoint's read limit must exceed the largest message its
peer may compose.** Both ends are built from the same constants, so a single
comparison covers it (1 MiB read limit against a 256 KiB composing bound).
