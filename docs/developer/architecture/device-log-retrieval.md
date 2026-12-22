# Device log retrieval

An operator asks the Flight Control API for a device's logs and receives the
device's own log text. This document describes how the request reaches the
device, how the device's identity is established, and which guarantees the
response makes.

## The shape of the path

```text
operator ──GET /api/v1/devices/{name}/logs──▶ flightctl-api
                                               │
                                     1. authorize (devices/logs)
                                     2. validate the query
                                     3. register a pending session
                                     4. publish the session ID
                                     5. wake the device
                                               │
                                        rendered device spec
                                               │
                                               ▼
                                          flightctl-agent
                                               │
                              6. open DeviceLogsService.Serve and attach
                                               ▼
                                 flightctl-api (agent endpoint)
                                     7. bind the session to the
                                        authenticated device and org
                                     8. send the query
                                               │
                                     9. log content and one result
                                               ▼
                                   newline-delimited JSON response
```

The device always dials the service. Nothing in the control plane opens a
connection to a device, so a device behind a network it does not control is
reachable on exactly the same terms as any other.

## Establishing a session

The pattern is the remote console's, reused rather than reimplemented:

1. **Authorize first.** The REST boundary checks `devices/logs`. That
   permission is independent of `devices/console`: a role may read logs without
   being able to open a shell.
2. **Validate before anything else happens.** A malformed query is refused with
   HTTP 400 and reaches no device. No device is even read for it.
3. **Register before publishing.** A pending session is created in the process
   that serves the agent endpoint *before* its identifier is written anywhere a
   device can read it. An agent can therefore never present an identifier the
   service is not already waiting on.
4. **Publish an identifier, not a query.** The device's `device-controller/logs`
   annotation gains one entry: an opaque single-use session ID and the instant
   it stops being accepted. The annotation surfaces in the rendered device spec
   as `spec.logSessions[]`. The query itself never travels this way, because an
   annotation is readable by anything that can read the device.
5. **Wake the device.** A `device-logs` notification unblocks the agent's
   rendered-spec long poll. The response is marked so a newer agent routes it to
   its log-session watcher instead of its spec watcher: waking the poll is not a
   new rendered version and must not start a reconciliation. A failed wake-up
   costs latency only — the agent finds the session on its next poll.

## Binding the session to a device

The agent opens `flightctl.v1.DeviceLogsService/Serve` on the existing agent
gRPC endpoint and sends one `DeviceLogsAttach` naming the session. The attach
message carries nothing else.

The service derives the device fingerprint and the organization from the
**verified client certificate of the connection**, never from the message, and
refuses a session belonging to any other device or organization. A refused
claim leaves the session pending, so a wrong claimant cannot consume a session
it does not own. An identifier is accepted once and only until it expires;
after that, an unknown identifier, a claimed one and an expired one are
indistinguishable to the claimant.

Only after that binding does the query leave the service.

## Rendezvous and replicas

The pending session registry is in-process, exactly as the console's pending
stream map is. The REST request and the agent's callback must land on the same
API replica. This is the console's existing behaviour and is unchanged by log
retrieval: no broker and no cross-replica forwarding is introduced.

## What the device does

The agent serves the query from one of two sources:

- **journal** — `journalctl` is invoked with an argv array, never a shell
  string. Filters are unit patterns, a syslog severity, a boot selector and
  time bounds. A snapshot assembles a finite page; a follow streams the backlog
  and then live output.
- **file** — a regular file under `/var/log`, opened through a root handle.
  Containment is enforced twice: lexically, before anything is opened, and then
  on the descriptor actually opened, because a root handle contains name
  resolution but does not stop a FIFO, a device node or a procfs entry reached
  inside the tree. The same admission runs for a replacement file after a
  rotation, so continuing across one can never widen what may be read.

Both sources count **rendered logical content lines**, not journal entries and
not source bytes. One journal entry whose message spans several lines is
several lines.

Concurrent retrievals are bounded per device. Admission is non-queueing:
waiting would turn a burst into a backlog of requests the caller may already
have abandoned, each holding a worker and a log source open.

## The response contract

The response body is newline-delimited JSON — one `DeviceLogRecord` per line,
with log content JSON-escaped so an embedded newline never breaks the framing.

The **header is withheld until the device's first message**. Until then a
failure is an ordinary HTTP status with a `Status` body. Once any content has
been sent the status is committed to 200, and a later failure arrives as a
final record carrying the status it would otherwise have had.

| Situation | Response |
|---|---|
| Malformed query | 400, reason `InvalidParameters` or `SourceNotPermitted` |
| Caller lacks `devices/logs` | 403 |
| Device not found | 404, reason `ResourceNotFound` |
| Log source not found | 404, reason `SourceNotFound` |
| Device known unable to answer (decommissioned, awaiting reconnection, paused) | 503, reason `DeviceUnreachable` |
| Device already at its session limit | 429, reason `DeviceBusy` |
| Device does not report `deviceLogsSupported=true` | 501, reason `CapabilityUnsupported` |
| Agent answers that it cannot serve logs | 501, reason `CapabilityUnsupported` |
| No callback within the bounded wait | 504, reason `DeviceTimeout` |
| Valid source, nothing in it | 200, one record with empty content |
| Line cap reached | 200, final content record with `truncated` |
| Response byte ceiling reached | 413, reason `ResponseTooLarge` |

Reasons are part of the contract. The status code alone cannot tell an absent
device from an absent log source, nor four distinct source verdicts from each
other.

Two rules are easy to confuse:

- `truncated` marks the **line cap**, which is a successful outcome.
- the **byte ceiling** is always a failure and never sets `truncated`.

Support is an explicit capability report, not a version comparison. A device
whose agent has reported status and sets `systemInfo.deviceLogsSupported:
false`, or omits the field, is refused before a session is created. Only
`true` permits the request. A device whose agent has never reported has no
capability verdict yet: the request proceeds and whatever actually happens is
reported.

Three states are recorded facts rather than guesses, so the service refuses
before triggering anything: a decommissioned device, one awaiting reconnection
after a restore, and one paused by conflicts. They are reported as the same
`503 DeviceUnreachable` an unanswered request gets, with a message naming the
state, because the caller's situation is the same — the device will not serve
these logs — and the device log API has no status of its own for them.

There is no independent presence signal. The service does not know whether a
device is connected; it knows only whether an agent called back within the
bounded wait. A device that is simply offline is therefore indistinguishable
from one that is slow, and both end as `504 DeviceTimeout`. Only the recorded
states above and the agent's capability report produce a verdict before the
wait.

## Cleaning up

A response ends by withdrawing the session: the registry entry is removed and
the identifier is deleted from the device's annotation. The cleanup runs on a
budget of its own so a caller who has already disconnected cannot leave an
identifier published. Removing one session re-reads the stored list, so a
concurrent session belonging to another request survives both the cleanup and a
resource-version conflict retry.

A session nobody claims expires on its own, so an abandoned request cannot hold
a device's allowance indefinitely.

## Limits

| Limit | Where | Configurable |
|---|---|---|
| Rendered lines per response | service, sent to the device per request | `service.deviceLogs.maxLines` |
| Concurrent sessions per device | service | `service.deviceLogs.maxSessionsPerDevice` |
| Decoded log text per response | both ends | no |
| Wait for the device's first message | service | no |
| Scan budget, working buffer, entry budget | device | no |
| Concurrent log sources on one device | device | no |
