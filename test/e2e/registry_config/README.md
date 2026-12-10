# Registry configuration E2E tests

Use a dedicated Flight Control deployment and an agent QCOW2 built with registry
configuration capability reporting. See the [E2E setup guide](../README.md) for
Kubernetes, OpenShift, and Quadlet configuration.

The suite uses the shared E2E registry and its TLS Basic Auth endpoint on port
5002. Start with a fresh auxiliary registry on the dedicated test host so the
proxy has both fixture accounts and emits structured access records. These
records include the HTTP method, path, status, scheme, Basic Auth username, and
peer address, without passwords or authorization headers. A peer address can
represent a NAT gateway; the Quadlet spec separates rendering from guest startup
and checks the acquired artifacts and mounted data on the guest.

The trust and transport spec also starts temporary anonymous listeners on
runtime-assigned host ports. The agent VM and deployment must be able to reach
those ports on `E2E_AUX_HOST`. Each TLS listener has its own test CA. The suite
leaves global guest trust unchanged and checks the delivered CA in the native
registry directory.

The private launcher spec requires nested KVM in the agent VM and access to the
public launcher and guest disk images. It temporarily changes the launcher
selection for the worker and any running delta worker, then restores their
configuration. The Quadlet spec requires `podman artifact` on the test host and
Podman 5.5 or later in the guest for artifact-backed volumes. The rootless
fleet spec requires capacity for a second agent VM; it provisions a temporary
workload account with a different local home on each guest. The authored auth
specs also use a temporary workload account. The Git and HTTP entries start the
standard auxiliary servers on demand; the worker must be able to reach their
published ports. These specs use only synthetic registry credentials and
compare files by digest without logging their contents.

```sh
make prepare-e2e-test
make run-e2e-test GO_E2E_DIRS=./test/e2e/registry_config \
  GINKGO_LABEL_FILTER='registry-config && !legacy-agent' GINKGO_PROCS=1
```

### Agent capability recovery fixture

For full suite coverage, provide a Linux `flightctl-agent` executable built
from pre-capability revision `ec07729a7` for the guest architecture. The recovery
spec checks the binary's version in the guest and starts it under a temporary
systemd drop-in. It restores the stock executable in the same unit, without
re-enrolling the guest. The prepared QCOW2 must still contain the current agent.

Build the fixture without switching the test checkout or replacing its binaries:

```sh
revision=ec07729a7
fixture="$PWD/bin/registry-config-legacy/$revision"
mkdir -p "$fixture/src"
git archive "$revision" | tar -x -C "$fixture/src"
make -C "$fixture/src" build-agent GOBIN="$fixture/" \
  SOURCE_GIT_TAG="$(git describe --tags "$revision")" SOURCE_GIT_COMMIT="$revision"
"$fixture/flightctl-agent" version

FLIGHTCTL_E2E_LEGACY_AGENT_BIN="$fixture/flightctl-agent" make run-e2e-test \
  GO_E2E_DIRS=./test/e2e/registry_config GINKGO_LABEL_FILTER=registry-config GINKGO_PROCS=1
```

The recovery spec fails setup when selected without the fixture. Select
`registry-config && legacy-agent` to run just that spec.
