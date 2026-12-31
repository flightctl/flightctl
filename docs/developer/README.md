# Developer Documentation

## Building

Prerequisites:
* `git`, `make`, and `go` (>= 1.27.5), `openssl`, `openssl-devel`, `buildah`, `pam-devel`, `podman`, `podman-compose`, `container-selinux` (>= 2.241), `go-rpm-macros` (in case one needs to build RPM's), `python3`, and `python3-pyyaml` (or install PyYAML via pip)

Flightctl agent reports the status of running rootless containers. Ensure the podman socket is enabled:

`systemctl --user enable --now podman.socket`

Checkout the repo and from within the repo run:

```
make build
```

To run unit tests, use `make unit-test`.  This requires installing gotestsum:

`go install gotest.tools/gotestsum@latest`

### Native Go FIPS builds

Release builds use Red Hat Go Toolset 1.27.5 and the certified Go Cryptographic
Module v1.0.0. `make` selects `GOFIPS140=v1.0.0` and
`GOEXPERIMENT=strictfipsruntime` when the compiler identifies itself as Red Hat.
The build records Red Hat's resolved snapshot identifier
`v1.0.0-c2097c7c`; runtime version output reports `v1.0.0`.
The Red Hat runtime activates FIPS mode on FIPS-enabled hosts. Set
`GODEBUG=fips140=on` before starting a process to activate it explicitly, or
`GODEBUG=fips140=only` when testing for non-approved cryptography.

Inspect the client's runtime mode and module version with:

```bash
GODEBUG=fips140=on bin/flightctl version -o json
```

The `clientVersion.fipsMode` and `clientVersion.fipsModule` fields report the
runtime state. The legacy `GOLANG_FIPS` and `OPENSSL_FORCE_FIPS_MODE` environment
variables do not activate native Go FIPS mode. Explicit SSH crypto-policy
overrides continue to select SSH algorithms independently of the runtime.

Install the artifact validator with
`go install github.com/flightctl/fips-validator@latest`, then run
`make fips-validate` to validate containers. RPM builds install the pinned
validator revision in `packaging/rpm/flightctl.spec` with `go install`.
Its implementation and native Go FIPS policy are maintained in the
[`flightctl/fips-validator`](https://github.com/flightctl/fips-validator)
repository. It validates the certified module's embedded build settings and
integrity section for Go 1.27 binaries, including stripped and static binaries,
while retaining OpenSSL checks for older Go and other executables. Validation
fails if a stripped Go executable's function table is missing, unreadable, or
malformed.
Bundled Helm and `oci-delta` executables are also built from pinned sources with
the native FIPS module, so the image check covers their cryptography too. New
certified snapshots should be reviewed and added in the validator repository
before updating the pinned module revision.

RPM builder images record a fingerprint of their compiler and Mock build inputs.
`make rpm` rebuilds an outdated builder locally when those inputs change. This
allows toolchain updates to be tested before the scheduled builder publication.
Automatic refresh builds only the base and the selected Mock root's cache.
Use `sudo ./hack/build_rpms.sh --rebuild-image` to refresh all configured roots.

`DISABLE_FIPS=true` selects `GOFIPS140=off` for development and unsupported
delivery targets such as the ARMv7 build. It does not change runtime settings
for previously built binaries.

To run integration tests, use `make integration-test`. This requires Podman (or Docker) - the test
framework uses testcontainers to automatically start ephemeral Postgres, Redis, and Alertmanager
instances. No manual service deployment is required. Some suites also download tool images;
see [Running VM-render integration tests](../../test/integration/tasks/vmrender/README.md)
for the VM conversion image dependency and recovery steps.

Key options for integration tests:
- `INTEGRATION_PROCS=N` - Number of parallel processes (default: 4)
- `TEST_DIR=./test/integration/store` - Run specific test suite
- `INTEGRATION_GINKGO_FOCUS="pattern"` - Run tests matching pattern
- `RACE=0` - Run without the race detector (less CPU and memory; CI keeps it on)

Example: `make integration-test TEST_DIR=./test/integration/agent INTEGRATION_PROCS=1`

To generate API code and mocks, use `make generate`  This requires installing mockgen:

`go install go.uber.org/mock/mockgen@v0.4.0`

### Package-mode

For the agent RPM subpackage split (`flightctl-agent` /
`flightctl-greenboot`) and package-mode e2e (`cs9-regular` OCI image +
testcontainer suite), see
[Package-mode development notes](package-mode.md).

### Container image building

Flight Control supports building containers for multiple Enterprise Linux versions using OS-qualified image naming. The build system uses an `OS` variable to specify the target Enterprise Linux version:

```bash
# Build containers for Enterprise Linux 9 (default)
make build-containers OS=el9

# Build containers for Enterprise Linux 10
make build-containers OS=el10
```

**OS-Qualified Image Names:**

All Flight Control service containers use OS-qualified naming with the format `flightctl-{service}-{OS}:latest`:

- **EL9**: `flightctl-api-el9:latest`, `flightctl-worker-el9:latest`, etc.
- **EL10**: `flightctl-api-el10:latest`, `flightctl-worker-el10:latest`, etc.

This naming scheme prevents conflicts when building and deploying containers across different Enterprise Linux versions.

**Available Make Targets:**

- `make build-containers` - Build the service containers a deployment installs (defaults to `OS=el9`). The optional catalog collector is not among them; build it with `make flightctl-catalog-collector-container`.
- `make clean-containers` - Remove containers for the current OS
- `make bundle-containers` - Bundle containers for distribution

**Registry Image Naming:**

Registry images follow the same pattern: `quay.io/flightctl/flightctl-{service}-{OS}:{version}`

## Running

Note: If you are developing with podman on an arm64 system (i.e. M1/M2 Mac) change the postgresql
image with:
```
export PGSQL_IMAGE=registry.redhat.io/rhel9/postgresql-16
podman login registry.redhat.io
```

The service can be deployed locally in kind with the following command:
```
make deploy
```

`flightctl-worker` requires the enrollment signing CA certificate and key at startup.
The Helm chart and Quadlet mount these files. For a standalone worker, set `ca.internalConfig` to the location of the signing files before startup.

Note: An update to firewalld may need to be made if the agent is unable to connect to the api instance:

```bash
VIRBR0_SUBNET=`ip a | grep 'virbr0:' -A 2 | tail -1 | awk '{print $2}'`
sudo firewall-cmd --zone=libvirt --add-rich-rule="rule family=\"ipv4\" source address=\"$VIRBR0_SUBNET\" accept" --permanent
sudo firewall-cmd --reload
```

### Deployment using Quadlets

The service can also be deployed using systemd Quadlets (Podman containers managed by systemd):
```
make deploy-quadlets
```

Note it stores its generated CA cert, server cert, and client-bootstrap cert in `$HOME/.flightctl/certs`
and the client configuration in `$HOME/.flightctl/client.yaml`.

Use the `flightctl` CLI to login and then apply, get, or delete resources:

```
bin/flightctl login $(cat ~/.flightctl/client.yaml | grep server | awk '{print $2}') --web --certificate-authority ~/.flightctl/certs/ca.crt
bin/flightctl apply -f examples/fleet.yaml
bin/flightctl get fleets
bin/flightctl get fleet fleet1 fleet2  # Get multiple specific resources
```

Use an agent VM to test a device interaction, an image is automatically created from
hack/Containerfile.local and a qcow2 image is derived in output/qcow2/disk.qcow2, currently
this only works on a Linux host.

You can deploy a DB container of different sizes using a DB_VERSION variable for make command:
* e2e (default) - minimal footprint for e2e testing
* small-1k - recommended setting for a demo environment 1000 devices max
* medium-10k - recommended setting for a demo environment 10k devices max

```
# will create the cluster, and the agent config files in bin/agent which will be embedded in the image
# this one will create a default `e2e` DB container
make deploy
# to create a small DB container use
# make deploy DB_VERSION=small
make agent-vm
```

The VM uses user-session libvirt (`qemu:///session`) with QEMU user-networking, so no root is required.
SSH is available on `127.0.0.1:2222` (password: `user`).

The `agent-vm` target accepts the following parameters:

- `VMNAME`: the name of the VM to create (default: `flightctl-device-default`)
- `VMRAM`: the amount of memory in MiB to allocate to the VM (default: `2048`)
- `VMSSHPORT`: the host port forwarded to the VM's SSH (default: `2222`)

It is possible to create multiple VMs with different names and ports:

```bash
make agent-vm VMNAME=flightctl-device-1 VMSSHPORT=2223
make agent-vm VMNAME=flightctl-device-2 VMSSHPORT=2224
make agent-vm VMNAME=flightctl-device-3 VMSSHPORT=2225
```

Attach to the serial console of a running VM (exit with Ctrl+]):

```bash
make agent-vm-console VMNAME=flightctl-device-1
```

Or connect via SSH (password: `user`):

```bash
ssh -p 2223 -o StrictHostKeyChecking=no user@127.0.0.1
```

If you created individual devices you need to clean them one by one:

```bash
make clean-agent-vm VMNAME=flightctl-device-1
make clean-agent-vm VMNAME=flightctl-device-2
make clean-agent-vm VMNAME=flightctl-device-3
```

To quickly create agent instances for testing/development in a containerized environment. This is particularly useful for testing lightweight agent deployments without setting up VMs.

```
make agent-container
make clean-agent-container
```

Use the **[devicesimulator](devicesimulator.md)** to simulate load from devices

```
bin/devicesimulator --count=100
```

## Backup and restore

For backup and restore procedures applicable to development deployments, see [Backup and Restore](../user/installing/backup-restore.md). Development deployments using kind or quadlets can use the same `flightctl-backup` and `flightctl-restore` commands documented for production environments.

## E2E checks in the merge queue

The E2E workflow starts for every pull request. Without a `run-e2e` label, its `e2e` check succeeds without running tests. The merge queue runs E2E by default. Use bare `run-e2e` to run the default `sanity` tests. A suffixed label accepts a `+`-separated list of Ginkgo labels. GitHub rejects commas in label names, so use `+` between selections. Selected labels are joined as alternatives on both existing rows: CS9 runs the selected filter, while CS10 keeps its `sanity && agent && !microshift` filter and adds selected labels except `microshift`. For example, `run-e2e:sanity+vulnerability-gating` uses `sanity || vulnerability-gating` on CS9 and `sanity && agent && !microshift || vulnerability-gating && !microshift` on CS10. The matrix rows and node counts stay the same. `run-e2e:delta` does not record reusable proof because sanity was not selected.

Only successful PR runs whose selected labels include `sanity` record a proof candidate for merge-queue reuse. Delta-only runs are not eligible. A separate `workflow_run` workflow on the default branch validates the source jobs. It confirms the PR did not change workflow or action files and checks that the candidate matches the tested PR merge commit before publishing trusted proof. The merge queue reuses that result only when its checkout has the same Git tree. Its `e2e` check links to the original PR run in the job summary. If validation fails, the tree differs, or proof is unavailable, the queue runs E2E normally. Trusted proof expires after seven days. Matching trees establish identical source files; commit-derived version metadata can still differ.

## Metrics

The observability stack (Prometheus) is managed by **testcontainers** in [test/e2e/infra/](../../test/e2e/infra/) and starts automatically when you run E2E tests.

To use the Prometheus UI, run the E2E test suite (e.g. `make e2e-test` or `make in-cluster-e2e-test`). While tests run, the stack is up and the Prometheus web UI is typically accessible at `http://localhost:9090` (see `test/e2e/infra/auxiliary/` for details).

## Extending the catalog collector

To add custom sources, processors, destinations, or extensions, see [Extending the catalog collector](extending-catalog-collector.md). The guide explains shared component contracts, factory registration, configuration validation, and custom collector builds, with a source implementation example.

## Architecture

- [Shared CEL runtime](architecture/cel-runtime.md)
- [Enrollment hook architecture](architecture/enrollment-hooks.md)
