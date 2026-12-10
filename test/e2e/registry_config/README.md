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
and verifies that neither fixture layer is fetched before startup. It then checks
the guest's pulls, local artifacts, and mounted data.

The trust and transport spec also starts temporary anonymous listeners on
runtime-assigned host ports. The agent VM and deployment must be able to reach
those ports on `E2E_AUX_HOST`. Each TLS listener has its own test CA. The suite
leaves global guest trust unchanged and checks the delivered CA in the native
registry directory.

The private launcher spec requires nested KVM in the agent VM and access to the
public launcher and guest disk images. It temporarily changes the launcher
selection for the worker and any running delta worker, then restores their
configuration. The Quadlet spec uses `podman artifact` or ORAS on the test host
and requires Podman 5.5 or later in the guest for artifact-backed volumes. The rootless
fleet spec requires capacity for a second agent VM; it provisions a temporary
workload account with a different local home on each guest. The authored auth
specs also use a temporary workload account. The Git and HTTP entries start the
standard auxiliary servers on demand; the worker must be able to reach their
published ports. These specs use only synthetic registry credentials and
compare files by digest without logging their contents.

```sh
make prepare-e2e-test
make run-e2e-test GO_E2E_DIRS=./test/e2e/registry_config \
  GINKGO_LABEL_FILTER=registry-config GINKGO_PROCS=1
```
