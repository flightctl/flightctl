# Device logs e2e suite

Exercises the dedicated device log retrieval API end to end: a real enrolled
agent, real journal and file content on the device, and the live service in
between.

## What it covers

| Spec | Behaviour |
|------|-----------|
| `should return only the journal of the unit it was asked for` | A uniquely named transient systemd unit emits a known baseline; the response carries that unit's lines in order and none of a second unit's. |
| `should return a file snapshot exactly as written and window it from the end` | A file planted under `/var/log` is returned byte for byte, and `tailLines` counts from the end. |
| `should follow a file, mark the backlog boundary once, and stay open for content appended after it` | A followed stream delivers the backlog, announces the boundary exactly once, carries content appended while open, and is still open and carrying no in-band failure before the caller cancels it. |
| `should separate a known device with no active link from a device that does not exist` | An unknown device is `404` naming the device; an enrolled device whose agent has been stopped is `503` with reason `DeviceUnreachable`, and the two reasons differ. |
| `should let a logs-only role read a journal payload while refusing it a console` | A role granting `devices/logs` reads a journal baseline and is refused `devices/console`. |
| `should let a console-only role open a console while refusing it logs` | A role granting `devices/console` runs a console command and is refused `devices/logs`. |

## Requirements

- **A device VM.** Every spec enrols a device and reads real content from it;
  the suite takes a VM from the pool and starts the agent in `BeforeEach`.
- **`systemd-run` on the device**, for the journal fixture.
- **An RBAC provider**, for the two specs under `when roles separate log access
  from console access` only. That context skips on its own when
  `setup.GetDefaultProviders().RBAC` is unavailable, so a deployment without
  RBAC still runs the retrieval coverage. The context is `Serial`: each spec
  signs the shared session in as its own principal, so running them
  concurrently would let one spec's identity serve the other's assertions.
- **A restricted principal.** Where a real user can log in -- OpenShift and
  Quadlet -- each spec grants the shared unprivileged account a cluster role,
  as the other RBAC suites do. A Kind deployment has no user/password login,
  so there each spec instead provisions its own namespaced ServiceAccount and
  signs in with a short-lived TokenRequest token. Its Role and RoleBinding go
  in the namespace the service reads role bindings from, which is also the
  namespace it asks about when it checks access, so one Role and one
  RoleBinding make the account both known and permitted and nothing
  cluster-wide is created. Object names carry the per-spec test ID; the role
  is never the administrator role.
- **The shared unprivileged account**, on the environments that use it.

## Teardown order

All teardown is registered with `DeferCleanup`, none with `AfterEach`.
Ginkgo runs every explicit `AfterEach` before any `DeferCleanup`, so a suite
`AfterEach` would delete resources while a spec that dropped to an
unprivileged principal was still unprivileged -- and the harness deletes
through the CLI as whoever is logged in. Registering suite teardown first, in
the outer `BeforeEach`, makes it the last cleanup to run, so the order is:

1. administrator session restored,
2. role binding removed,
3. role removed,
4. service account removed, where one was created,
5. enrolled device and other test resources cleaned up.

Each object's cleanup is registered the moment that object exists, so a
failure part-way through setup still removes what was made.

The suite context is restored even when teardown fails.

## Running

```bash
make run-e2e-test GO_E2E_DIRS=test/e2e/device_logs
```

Filter further with `GINKGO_FOCUS`, or by label:

```bash
make run-e2e-test GO_E2E_DIRS=test/e2e/device_logs GINKGO_LABEL_FILTER='device-logs-follow'
```

Labels: `device-logs` on every spec, plus `sanity`, `agent` and `client` so the
suite is picked up by the default PR selection, and one spec-specific label per
scenario (`device-logs-journal`, `device-logs-file`, `device-logs-follow`,
`device-logs-unavailable`, `device-logs-rbac`).

## Not covered here

**This suite does not assert whether log retrieval starts a process on the
device.** None of the specs above observes the device that way, and two
things that look like proof are not: the absence of a remote-session
annotation is a record the service keeps rather than an observation of the
device, and the agent refusing an unknown link method shows only that an
unknown name is rejected, not what the method it does accept goes on to do.

What *is* established lives at the agent layer, and the bounds are worth
stating exactly:

| Where | What it establishes |
|-------|---------------------|
| `internal/agent/device/link/devicelogs_test.go` | A dispatched file read and a file follow make no invocation through the executer the agent is given, with a journal read in the same test as the control: it reaches that executer once, at an absolute command path, with each filter a discrete argument. |
| `internal/agent/device/logs` | The sources a file retrieval is made of neither import the package that starts a process nor name the syscalls that would do it another way. The journal half is the control, and a new source in the package has to be classified into one half or the other. |
| `internal/agent/device/link/devicelogs_test.go` | The agent's link handler registers `device.logs.get` as its only method, which bounds the surface the link exposes. |

Those cover the seam the agent is handed and the source files on the file
path. Neither says anything about what a package those files import may do on
their behalf, and neither observes behaviour at run time. A claim about the
device's own process table still needs an observation of it that is not racy
against unrelated agent activity, which this suite does not attempt.

A followed file is also not rotated on a real device here. Rename and
copytruncate rotation, including a rotation that lands while the backlog is
still being delivered and a session that outlives several of them, are
covered against disposable fixture trees where the file source is tested.

Reading logs through the web console is out of scope for this suite as well.
It is browser behaviour, tracked separately and belonging in a Cypress
harness like the one the auth-provider suite keeps
(`test/e2e/authprovider/cypress`), not in a Go suite that drives the API.
