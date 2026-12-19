# Registry credential seeding E2E tests

Installation credential seeding coverage ([QE] EDM-6686). The suite drives the
`registryCredentials.seed` worker configuration through the infra providers and
verifies seed Repository creation, refresh, recreation, new-organization
seeding, need-based delivery, and RBAC parity.

Use a **dedicated** Flight Control deployment: the specs are `Serial`, mutate
the worker service config, restart the worker and API, and run with
`GINKGO_PROCS=1`.

## Helm (Kubernetes and OpenShift)

Deploy the Helm release with installation seeding enabled and a dedicated
source Secret so the chart renders the worker's Secret `get` RBAC (the suite
asserts it):

```sh
kubectl create namespace flightctl-external 2>/dev/null || true  # release namespace, adjust as needed
helm upgrade --install flightctl --namespace flightctl-external \
  --values ./deploy/helm/flightctl/values.dev.yaml \
  --set registryCredentials.seed.enabled=true \
  --set registryCredentials.seed.source.secretRef.namespace=flightctl-external \
  --set registryCredentials.seed.source.secretRef.name=installation-pull-credentials \
  --set registryCredentials.seed.source.secretRef.key=.dockerconfigjson \
  ./deploy/helm/flightctl/
```

The source Secret itself is created and rotated by the specs; only the RBAC
and the worker config come from the chart values. Specs skip when the worker
config has no seed source, so a default deployment cannot run this suite.

Prepare the e2e certificates and the auxiliary registry as usual
(`make prepare-e2e-test`, aux services start from the suite's BeforeSuite):

```sh
make run-e2e-test GO_E2E_DIRS=./test/e2e/registry_seed \
  GINKGO_LABEL_FILTER=registry-seed GINKGO_PROCS=1
```

Use `E2E_ENVIRONMENT=ocp` with the same command on a prepared OpenShift
deployment.

The VM launcher specs (delete/recreate and need-based delivery) require an
agent VM with nested KVM, like the registry configuration launcher specs.

## Environment-gated specs

Two behaviors cannot run on plain Kubernetes deployments and skip with a
stated reason there:

- **New-organization seeding** (`seed_organization_test.go`) requires the
  OpenShift project identity path — with `auth.type=k8s` the identity
  provider only reports the default organization, so organizations are
  never created through the org-created event.
- **Role parity** (`seed_rbac_test.go`) requires operator/viewer user identities
  (OpenShift: `operator`/`viewer`, provisioned automatically at e2e startup via
  a dedicated `flightctl-e2e` htpasswd identity provider — clusters that
  already provide these identities are untouched; Quadlet:
  `multiorg-operator`/`multiorg-viewer`, provisioned automatically by the
  e2e startup script into the PAM issuer with the matching role groups).

Run these on the deployment; the e2e startup script provisions the role
  identities on both OpenShift and Quadlet deployments (see the
  [multiorg suite](../multiorg/) for the shared conventions).

Run the specs one at a time on constrained hosts; the suite is `Serial` and
a full pass starts two agent VMs with nested KVM in the launcher spec.

## Quadlet

Deploy via Quadlets from this source tree so the worker's
`resolve-installation-pull-auth` helper and its read-only Podman secret mount
are rendered. Set the Quadlet environment variables
(`E2E_ENVIRONMENT=quadlet`, `E2E_SSH_HOST`, `E2E_API_ENDPOINT`, and friends;
see the [E2E setup guide](../README.md)) and run the same command. The
Quadlet specs are labeled `quadlet` and skip on Helm deployments; the Helm
specs skip on Quadlet deployments.
