# Firmware updater catalog and policy e2e tests

The suite exercises catalog activation, firmware intent admission, and delivery and retention of policy on an enrolled VM. The catalog needs schema-valid descriptors. Updater image publication and Cosign are outside this suite's prerequisites.

## Prepare a dedicated deployment

1. Install Flight Control from the chart under test in a disposable Helm release with a fresh, dedicated database. Enable the API, worker, and periodic deployments. Use the same chart and values for subsequent catalog upgrades.
2. Prepare guest images and a VM pool for the release's agent endpoint. Configure the harness to authenticate against the release's Device API. See the [e2e preparation guide](../README.md).
3. Set the environment below. Use a kubeconfig and context for the dedicated environment. Give the test runner permission to create ConfigMaps in the runtime namespaces and upgrade the selected Helm release.

Never point this suite at a shared deployment or reuse a database with catalog history. Each spec advances the revision, and the database retains prior release bindings and revocations. Remove the disposable Helm deployment, ConfigMaps, and database after the run.

| Variable | Value |
|---|---|
| `E2E_UPDATER_CATALOG` | Set to `1` to opt in. |
| `E2E_UPDATER_CATALOG_RELEASE` | Name of the existing dedicated Helm release. |
| `E2E_UPDATER_CATALOG_CHART` | Absolute path to the chart directory used to install the release. |
| `KUBECONFIG` | Path to the dedicated deployment's kubeconfig. |
| `E2E_KUBE_CONTEXT` | Explicit kubeconfig context for the deployment. |
| `E2E_NAMESPACE` | Helm release namespace, which hosts the API. |
| `FLIGHTCTL_INTERNAL_NS` | Namespace for the worker and periodic deployments. Use the release namespace if all components share it. |
| `E2E_API_ENDPOINT` | Device API URL of the dedicated deployment. |

The suite skips before harness setup when opt-in is absent. When opted in, it requires all listed settings, a Helm executable, and one Ginkgo process. The Kubernetes provider must resolve the configured namespaces and verify that each runtime belongs to the selected release before changing the catalog.

## Catalog rollout

For each revision, supply the full catalog, preserving unrelated approvals and prior tombstones. The infrastructure helper creates an immutable ConfigMap in each runtime namespace. It updates the Helm release's `global.firmwareUpdaterCatalog` selection and keeps its other values. Before returning, it waits for the rollout and checks readiness of the API, worker, and periodic services. Keep ConfigMaps until the dedicated environment is torn down so a running pod can still mount its selected revision.

## Run

This suite is deferred to 1.6. The 1.5 core and agent v1beta1 APIs expose no
firmware-update surface, and the agent has no private firmware transport or
firmware runtime wiring.
Enabling `FLIGHTCTL_FIRMWARE_ENABLED` does not make the suite runnable in 1.5.
The suite must be migrated to the private agent transport when that transport
lands in 1.6. The `firmware_e2e` build tag keeps it out of default test runs.
The suite does not compile with that tag today because it still references the
removed public firmware types, so do not use the tag as a test entry point
until the migration lands.

The suite uses the `firmware-updater` label and stays outside the `sanity`
selection.
