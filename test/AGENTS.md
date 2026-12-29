# Tests – Guidelines for AI assistants

This directory contains unit, integration, and e2e tests for Flight Control. Use this file to add or modify tests in the right layer and to run them correctly.

## Test layers

| Layer | Location | How to run | Notes |
|-------|----------|------------|--------|
| **Unit** | `internal/...`, `api/...`, `pkg/...` (Go `*_test.go`) | `make unit-test` | No external services. Uses `./internal/... ./api/... ./pkg/...`. |
| **Integration** | `test/integration/...` | `make integration-test` | Starts Postgres, Redis, and Alertmanager via **testcontainers** (`go run ./test/integration/preflight` or the same logic from `test/integration/integrationstack` on first DB/harness use). `make run-integration-test` passes **`-tags=integration`** so `CreateTestDB` auto-starts the stack when needed; suites that use the agent harness call `integrationstack.EnsureRunning` in their suite setup. Discovery uses **`podman port`** (see `test/util/testdb/integration_ports.go`). Use `TEST_DIR`, `TESTS`, `INTEGRATION_TEST_COUNT`, `INTEGRATION_GINKGO_FOCUS` to narrow or stress (see below). |
| **E2E** | `test/e2e/...` | `make e2e-test` or `make in-cluster-e2e-test` | Full cluster (kind), agent images, qcow2; Ginkgo. Use `GO_E2E_DIRS` and `GINKGO_FOCUS` to filter. |

Defined in **test/test.mk** (included from root Makefile). Coverage reports go to `reports/` (e.g. `unit-coverage.out`, `integration-coverage.out`).

## Running tests

- **Unit:** `make unit-test` (optionally `VERBOSE=true`, or pass `TEST`).
- **Integration:** `make integration-test`. Requires Podman (same socket model as e2e testcontainers; see `test/harness/containers`). Optional: `TEST_DIR=./test/integration/...`, `TESTS=<regex>` (passed to `go test -run`, usually the top-level `Test...` name), `FLIGHTCTL_TEST_DB_STRATEGY=local|template`, `INTEGRATION_TEST_COUNT=N` (default `1`; runs the integration test invocation **N** times with `go test -count=1` each time—required because **Ginkgo forbids `go test -count>1`**—stops on first failure), `INTEGRATION_GINKGO_FOCUS=<substring>` (Ginkgo `-ginkgo.focus` for suites that use Ginkgo under that `Test*`), `RACE=0` (no race detector: less CPU and memory for local iteration; CI keeps it on). **`make run-integration-test`** passes **`-tags=integration`**: the first `CreateTestDB` in each test process runs **`integrationstack.EnsureRunning`** (same as `go run ./test/integration/preflight start`) so containers exist before connecting. The **agent suite** calls **`EnsureRunning`** in its suite setup, so it starts the stack even without the build tag. Raw **`go test ./test/integration/...`** without that tag skips auto-start in `CreateTestDB` (use **`go test -tags=integration ...`** or start **`make start-integration-services`** yourself). When **`flightctl-integration-postgres`** is running, `ApplyIntegrationConnectionOverrides` / Redis helpers use **`podman port`** (or `docker port` if `DOCKER_HOST` points at Docker); if Postgres is up but Alertmanager is missing when required, the run **fails fast** (a missing Redis is replaced, see below). If that Postgres container is **not** running, DB/KV stay at `NewDefault()` so unit-style callers of `testutil` still work.
- **Integration in CI:** one `integration-tests` job runs the whole suite on a single runner. The job restores the Go cache, starts the shared stack once, and saves the cache again on `main`.
- **Several checkouts on one host:** set `FLIGHTCTL_INTEGRATION_STACK_NAME` (default `flightctl-integration`) to a different value in each. Otherwise they share containers, and the first run to finish removes them for all.
- **Integration Postgres is disposable:** it runs without `fsync` and keeps its data in memory, so nothing survives a container restart.
- **Per-spec databases:** after `EnsureRunning`, suites call `DeferCleanup(testdb.ReuseDatabases())`. Each process then keeps its database: `DeleteTestDB` empties it and restores the seeded rows for the next spec, over connections that stay open. A database whose schema changed, that grew large, or that still has other sessions is dropped and replaced by a new clone. Specs that need a database to themselves (dump, restore, migrations) pass a prefix to `CreateTestDB`, or leave out `ReuseDatabases`. `CreateTestDB` opens the database with `store.InitDB`, the same function the services use, plus options: no metrics server, and the kept connections. Put new connection settings in `store.InitDB` so that specs get them too. Database creation and deletion take a shared stack lock so they cannot race a migration or stack replacement.
- **Redis per process:** `testdb.CreateTestRedis()` leases one of the servers in the stack's Redis container and restarts it, so it starts empty. Without a running stack, or when all servers are taken, it starts an ephemeral container.
- **Compiled suites:** `make integration-test` compiles all suites with one Go command into `bin/integration-tests` and links each into its package directory (`*.test`, ignored by Git). Unchanged suites are not linked again. Every directory with tests under `test/integration` must be a Ginkgo suite with a unique name.
- **E2E:**  
  - **Full flow (deploy + e2e):** `make e2e-test` – deploys cluster, builds e2e agent images, prepares qcow2, runs e2e.  
  - **Cluster already up:** `make in-cluster-e2e-test` – skips deploy, runs e2e.  
  - **Filter:** `GO_E2E_DIRS=test/e2e/agent`, `GINKGO_FOCUS="description"`, `GINKGO_PROCS=N`.  
  - **Flake retries:** `GINKGO_FLAKE_ATTEMPTS=N` – retry each failed spec up to N total attempts (default `0`, no retries; CI sets `2` for one automatic retry).
  - Some e2e suites (e.g. quadlets) need a quadlet-capable VM; see `test/e2e/quadlets/README.md` and `test/e2e/tpm/README.md`. Rollout tests use multiple VMs and have higher RAM requirements; see `test/e2e/rollout/README.md`.

## E2E layout and harness

Before writing or reviewing E2E tests, read [e2e/AGENTS.md](e2e/AGENTS.md) and [e2e/GUIDELINES.md](e2e/GUIDELINES.md).

- **test/e2e/** – Ginkgo test packages (e.g. `agent/`, `applications/`, `resourcesync/`, `quadlets/`, `rbac/`). Each has `*_suite_test.go` and `*_test.go`.
- **test/harness/e2e/** – Shared helpers (harness_*.go) for e2e: devices, fleets, applications, agent, console, OC, git, VM, etc.
- **test/harness/containers/** – Shared testcontainers runtime (Podman socket, Ryuk) for integration preflight and e2e aux.
- **test/integration/preflight** – CLI wrapper around **`test/integration/integrationstack`** (`start|stop`). Host ports are **ephemeral** (runtime-assigned); tests read them with **`podman port`** / **`docker port`** on the fixed container names. **Make:** `make start-integration-services` / `make stop-integration-services`. `make integration-test` starts services, runs tests, then **always** runs `stop-integration-services` on `EXIT` (success or failure).
- **test/util/** – Common test utilities (e.g. Redis, constants, create helpers).
- **test/scripts/** – Environment setup, kind, certs (`create_e2e_certs.sh`), agent images, git-server, VM creation, redeploy. E2E certs/SSH under `bin/e2e-certs/`, `bin/.ssh/`.
- **test/integration/** – Integration test packages (store, service, tasks, imagebuilder_worker, etc.); no kind; DB/KV/Alertmanager endpoints are resolved from **`podman port`** when integration containers exist (`test/util/testdb/integration_ports.go`, `test/util/integration_net.go` for Redis helpers).

## Package-mode CI

The CI matrix includes a `cs9-regular` flavor that builds a package-mode QCOW2 image
(RPM-based, non-bootc). This flavor is built by `build-agent-images-unified` with
`build_type: regular` and `upload_bundle: false` (QCOW2 only, no OCI bundle).

**Local build:**

```bash
BUILD_TYPE=regular AGENT_OS_ID=cs9-regular make e2e-agent-images
```

**Disk construction:** Uses a bootable CentOS GenericCloud qcow as the base, then
installs packages via `guestmount` + `dnf --installroot` (CentOS container; flightctl
RPMs with `tsflags=noscripts`). `virt-customize` then loads `flightctl_agent`, configures
users/linger, and relabels — the build fails if the SELinux module is not loaded. Guest
`dnf` inside `virt-customize` is avoided. The OCI container image is not exported as the
disk (no kernel/bootloader).

**E2E suite activation** is deferred to EDM-4768 / PR #3323 (`./test/e2e/package_mode`).
The current bootc e2e rows exclude `./test/e2e/package_mode` via `excluded_go_e2e_dirs`.

**Reserved env vars for mixed-fleet runs** (staging inputs already in `run-e2e-tests.yaml`):

| Variable | Purpose |
|----------|---------|
| `E2E_PACKAGE_MODE_QCOW` | Path to the package-mode QCOW2 disk image |
| `E2E_IMAGE_MODE_QCOW` | Path to the image-mode (bootc) QCOW2 for mixed-fleet tests |

## Conventions

- **Unit/integration:** Prefer table-driven tests; use `testify/require`; for agent code use gomock with `defer ctrl.Finish()`. See [internal/agent/AGENTS.md](../internal/agent/AGENTS.md) for agent-specific testing standards.
- **E2E:** Use the existing harness; add new helpers in `test/harness/e2e/` when reusable. Document suite-specific requirements in a `README.md` in the suite dir (e.g. quadlets, TPM).
- **Kubectl / K8s client:** Do not use `exec` kubectl or the raw Kubernetes client outside `test/e2e/infra/k8s/`. Any such need must be implemented in infra (k8s, and quadlet with equivalent behaviour when relevant for both deployment types) and exposed via infra interfaces; see package infra.
- **Env vars:** Integration tests expect DB/KV passwords via env (set in test.mk). Endpoint discovery is automatic when integration containers are running (see `test/util/testdb/integration_ports.go`). E2E may need `FLIGHTCTL_NS`, `KUBEADMIN_PASS`, etc.; export before `make` or set in CI. For OCP with shared network (test VM and cluster on same network), optional `E2E_AUX_HOST` is the VM IP on the cluster network when the VM has multiple NICs (see test/README.md).

## Prerequisites

- **Unit:** Go, gotestsum (`go install gotest.tools/gotestsum@latest`).
- **Integration:** Podman (for testcontainers). Optional manual DB/KV for local debugging: `make deploy-db`, `deploy-kv`, etc. (standard ports); `make integration-test` does **not** use those targets.
- **E2E:** kind, Podman, build tools, optional libvirt for agent VMs. `make e2e-test` / `make in-cluster-e2e-test` drive the rest (e2e-certs, agent images, qcow2 injection, etc.).
