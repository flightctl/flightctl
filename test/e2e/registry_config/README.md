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

The Repository change recovery specs verify credential rotation, creation,
deletion, reselection, failed-render retention, shared-credential retention and
delivery toggling through real device pulls. They reuse the authenticated
endpoint, start private TLS listeners on runtime-assigned ports for endpoint
isolation and trust-rotation cases, and force fresh guest pulls by removing
cached images. The rotation fan-out spec enrolls up to two extra agent VMs from
the pool, so the test host needs capacity for three concurrent guests; the
remaining recovery specs use at most two. Run them with the same fresh registry
requirement so proxy access records are available as pull evidence.

The creation-recovery and trust-rotation specs additionally require the
deployment's service images to include the EDM-6675 delivered-spec-hash fix
("Include config resources in the delivered spec hash") so a device with a
permanently failed update accepts the Repository-only recovery render. Rebuild
and redeploy the service images from the intended combined tree before running
them: the qcow2 os-id sidecar and the agent-injection sentinel do not detect a
stale binary, so an older image can otherwise reach the run silently.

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

## OS updates

Use the bootc QCOW2 and `base`/`v2` image bundle from the same agent build so
registry configuration support is available both before and after reboot. The
worker must support rendering credentials stored with encryption at rest.

The hosted delta specs use the deployed delta worker and an unused organization
`deltaStorageTarget` slot. Run on a dedicated deployment with no pre-existing
writable target or deployment-default delta destination. The workers read the
reserved `flightctl-tests/os-registry-delta` fixture namespace through the
auxiliary registry backing store. The bootc guest uses the private full-image
endpoint on port 5002 and a separate, dynamically mapped TLS endpoint for the
delta. The delta worker must also reach that dynamic endpoint to publish the
artifact. Allow connectivity from the bootc guest and deployment to the
published ports; use the shared-network `E2E_AUX_HOST` address on OpenShift if
needed.

```sh
make run-e2e-test GO_E2E_DIRS=./test/e2e/registry_config \
  GINKGO_FOCUS='OS updates with registry configuration' GINKGO_PROCS=1
```

Use `E2E_ENVIRONMENT=ocp` with the same command on a prepared OpenShift deployment.

## Helm chart pulls on MicroShift

Include the `v12` MicroShift image in the bootc bundle from the same
registry-capable agent build as the QCOW2. Keep Repository encryption at rest
enabled. The runner needs Helm and `tar` to package and publish charts. The
agent VM and deployment must be able to reach the temporary HTTPS listener on
`E2E_AUX_HOST` and trust its E2E deployment CA.

The specs use synthetic credentials and marker-only OCI charts. The subchart
is published separately, so installing its marker requires a registry download.
The agent is stopped while the worker renders each revision. Metadata requests
are allowed, but the exact parent and subchart layers must remain unfetched
until the agent starts. The withdrawal case keeps the installed chart revision
until the new configuration syncs and removes the managed Helm auth file. It
then requests a fresh revision and expects HTTP 401 while the path-scoped
Repositories stay enabled. Deleting a Repository withdraws its credential
from the device at sync; immediate cutoff requires revoking it at the registry.
The authored case compares the installed auth file by digest and tests a fresh
chart with stale credentials while the valid Repository remains enabled.

```sh
make run-e2e-test GO_E2E_DIRS=./test/e2e/registry_config \
  GINKGO_LABEL_FILTER='registry-config && helm && microshift' GINKGO_PROCS=1
```

Use `E2E_ENVIRONMENT=ocp` on a prepared OpenShift deployment.
