# flightctl

![Version: 0.1.3](https://img.shields.io/badge/Version-0.1.3-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: latest](https://img.shields.io/badge/AppVersion-latest-informational?style=flat-square)

A helm chart for FlightControl

**Homepage:** <https://github.com/flightctl/flightctl>

## Prerequisites

### Pod Security Standards

The `flightctl-imagebuilder-worker` component requires elevated privileges to build OS images using osbuild/bootc. It needs:

- Privileged container access
- Host device access (`/dev`, `/sys`, `/lib/modules`)
- Capabilities: `SYS_ADMIN`, `MKNOD`, `SYS_CHROOT`, `SETFCAP`

The `flightctl-delta-worker` component runs `oci-delta` to generate OS and application image deltas. The container must run as root and add `SYS_ADMIN`. A restricted policy assigns a non-root uid, and delta generation then fails while creating the delta.

If your namespace enforces the "restricted" or "baseline" Pod Security Standard, you will see warnings during deployment. To suppress these warnings, configure the namespace labels:

```bash
kubectl label namespace <namespace> \
  pod-security.kubernetes.io/enforce=privileged \
  pod-security.kubernetes.io/warn=privileged \
  pod-security.kubernetes.io/audit=privileged
```

On OpenShift clusters, the chart automatically creates a security context constraint (SCC) for the `flightctl-imagebuilder-worker` and `flightctl-delta-worker` service accounts.

If you install without cluster-admin permissions, see [Namespace-scoped installation](#namespace-scoped-installation) instead. That mode does not create SCCs and requires the privileged workers to stay disabled.

For additional ImageBuilder Worker configuration options (custom RPM repositories, RHEL entitlement certificates), see the [ImageBuilder configuration documentation](../../../docs/user/installing/configuring-imagebuilder.md).

SBOM defaults (see `imageBuilderWorker.sbom` and `imageBuilderWorker.serviceImages.syft` in the parameters table): when `serviceImages.syft.image` is empty, the worker uses `docker.io/anchore/syft:v1.44.0`. Podman and bootc-image-builder use their own defaults when those image fields are empty.

If you don't need image building capabilities, you can disable the imagebuilder-worker:

```yaml
imageBuilderWorker:
  enabled: false
```

### Namespace-scoped installation

By default, the chart creates cluster-scoped resources such as ClusterRoles, ClusterRoleBindings, OpenShift security context constraints (SCCs), and an OAuthClient. Set `global.namespaceScoped=true` to render only namespaced resources and skip cluster-scoped lookups. This limits the chart's resource scope; the installer still needs authorization to create and delegate all rendered RBAC permissions.

A namespace-scoped installation has these requirements:

- You must have project-admin permissions in the existing target project. The chart creates namespaced Roles and RoleBindings.
- An authorized RBAC administrator must grant the installer the permissions declared by the rendered Roles, including `flightctl.io` permissions, or explicit namespaced `escalate` and `bind` privileges. Stock OpenShift project-admin permissions do not include the custom Flight Control permissions, so project-admin access alone cannot install these Roles.
- Set `global.baseDomain` to the domain used by the Flight Control routes. The chart cannot discover the OpenShift base domain without a cluster-scoped lookup.
- For OpenShift authentication, have an administrator authorized to update Namespace labels apply `io.flightctl/instance=<main_flightctl_release_name>` to the main project. Stock project-admin permissions do not authorize this operation.
- Leave `global.internalNamespace` empty for a single-project installation. A separate internal namespace requires project-admin access to both namespaces.
- If your identity provider uses a private CA, set `global.auth.caCert`. The chart cannot read the cluster ingress CA in namespace-scoped mode.
- Choose authentication: `k8s` supports token login, and `openshift` with `global.auth.openshift.clientType=serviceaccount` supports browser login without an OAuthClient. External providers (`oidc`, `aap`, or `oauth2`) require their provider configuration. The default OpenShift `clientType=oauthclient` requires an externally provisioned OAuthClient in namespace-scoped mode.
- Set `global.enableMulticlusterExtensions=false`. MultiCluster Engine integration requires cluster-admin permissions.
- Keep `worker.clusterLevelSecretAccess` and `periodic.clusterLevelSecretAccess` at `false`.
- For Kubernetes authentication, leave `global.auth.k8s.rbacNs` empty or set it to a namespace you can manage. The chart creates namespaced RBAC in that namespace.
- Enforce the restricted Pod Security Standard on the namespace. The chart does not create SCCs in namespace-scoped mode.
- Disable the privileged image builder and delta workers unless a cluster administrator has granted their service accounts the required SCC:

  ```yaml
  imageBuilderWorker:
    enabled: false
  deltaWorker:
    enabled: false
  ```

  Removing the privileged worker requirements is future work (delta de-privileging and the VM sandbox). It is not part of namespace-scoped mode.

The following example installs with AAP authentication and without cluster-scoped resources:

```yaml
global:
  namespaceScoped: true
  baseDomain: flightctl.example.com
  exposeServicesMethod: route
  auth:
    type: aap
    aap:
      apiUrl: https://aap.example.com
      externalApiUrl: https://aap.example.com
      authorizationUrl: https://aap.example.com/o/authorize
      tokenUrl: https://aap.example.com/o/token
      clientId: flightctl
      clientSecret: <client_secret>
  enableMulticlusterExtensions: "false"
imageBuilderWorker:
  enabled: false
deltaWorker:
  enabled: false
```

If you use `global.auth.type=k8s`, no cluster-scoped TokenReview permissions are needed. The API validates the caller's token with `SelfSubjectReview`, which Kubernetes allows for every authenticated user.

If you use `global.auth.type=openshift`, the default `clientType=oauthclient` requires a cluster-scoped OAuthClient. Set `clientType=serviceaccount` to use the `flightctl-api` ServiceAccount as the OAuth client instead; the chart annotates it with the UI and CLI redirect URIs and requests `user:info user:check-access user:list-projects`. The token proxy injects the projected ServiceAccount token as the client secret, so the secret is not exposed to clients. This requires OpenShift support for service-account OAuth clients; verify on your target version. For CLI-only access, `flightctl login -t $(oc whoami -t)` with `global.auth.type=k8s` avoids the OAuthClient entirely.

### Multi-project tenants

A namespace-scoped main chart manages a single project by default. To manage additional projects, install the tenant chart in each project. The installer needs project-admin permissions and authorization to create and delegate the rendered Flight Control permissions, as described above:

```console
helm install flightctl-tenant oci://quay.io/flightctl/charts/flightctl-tenant \
  --namespace <project> \
  --set flightctlNamespace=<main_flightctl_namespace> \
  --set flightctlReleaseName=<main_flightctl_release_name> \
  --values tenant-values.yaml
```

The tenant chart creates the standard Flight Control Roles and RoleBindings in that project and grants the main control plane read access to RoleBindings there. A project administrator can grant the RoleBinding reader access without cluster-admin permissions because they already hold those permissions. Have an administrator authorized to update Namespace labels apply `io.flightctl/instance=<main_flightctl_release_name>` so the OpenShift auth provider includes the project. See the [tenant chart README](../flightctl-tenant/README.md) for values and examples.

Use namespace-scoped mode for new installations. Changing an existing cluster-scoped release to `global.namespaceScoped=true` makes Helm remove the old cluster-scoped resources, which requires cluster-admin permissions.

## Installation

### Install Chart

```bash
# Install with default values
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl

# Install with custom values
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.yaml

# Install for development environment
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.dev.yaml

# Install for ACM (Advanced Cluster Management) integration
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.acm.yaml

# Install in specific namespace
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl --namespace flightctl --create-namespace
```

### Install from the OpenShift Software Catalog

Prerequisites:

- You have access to an OpenShift Kubernetes cluster (4.19+) with cluster admin permissions.

Procedure:

1. In the OpenShift console with the **Administrator** view selected, navigate to **Home > Projects**, click **Create Project**, enter `flightctl` as the project name, and click **Create**.

2. Navigate to **Ecosystem > Software Catalog**. In the search bar below **All Items**, enter `flightcontrol`, select the **Flight Control** tile, and click **Create**.

3. Verify that the selected project is `flightctl`. Optionally select a Flight Control version to install, then click **Create**.

4. Navigate to **Workloads > Pods** and wait for the pods to reach `Running` or `Completed` state.

5. Navigate to **Networking > Routes** and select the `flightctl-ui` route.

6. Select the URL shown under **Location** to access the Flight Control UI with your current user account and credentials.

If you need to access the service using the `flightctl` CLI, select **Copy login command** to view the command to use.

### Upgrade Chart

Flightctl uses Helm **pre-upgrade hooks** and a controlled sequence of steps to keep data consistent and minimize downtime:

1. **Scale down selected services** — services listed in `upgradeHooks.scaleDown.deployments` are **scaled to 0 in order** for a clean shutdown.
2. **Migration dry-run** — validates database migrations to catch issues early.
3. **Database migration (expand-only)** — applies backward-compatible schema changes.
4. **Service update & restart** — workloads are updated to the new spec and rolled out.

Example upgrade hooks configuration:

```yaml
upgradeHooks:
  scaleDown:
    deployments:
      - flightctl-api
      - flightctl-worker
  databaseMigrationDryRun: true  # default true
```

Note: On fresh installs, migrations run as a regular Job (not a hook).

Basic upgrade command:

```bash
helm upgrade my-flightctl oci://quay.io/flightctl/charts/flightctl
```

Upgrade to a specific chart version:

```bash
helm upgrade \
  --version <new-version> \
  my-flightctl oci://quay.io/flightctl/charts/flightctl
```

**Best Practices:**

* Consider `--atomic` so Helm waits and **automatically rolls back** if the upgrade fails.
* Before major upgrades, back up the database and configuration to ensure a clean restore point.
* **Preview the diff before upgrading** with the [Helm diff plugin](https://github.com/databus23/helm-diff).

**Upgrade Notes (1.0 → 1.1):**

* When the UI is deployed as a plugin to multicluster engine, the TLS secret was renamed from `flightctl-ui-serving-cert` to `flightctl-ui-server-tls`. After upgrading, the old secret is orphaned. Once the UI pod is running successfully, you can safely delete it with `kubectl delete secret flightctl-ui-serving-cert -n <namespace>`.

### Rollbacks

Use rollbacks to revert to a previously successful revision if an upgrade causes issues. Use `helm history` to identify the target revision, then roll back if needed.

Show release history and see failure reasons in the DESCRIPTION column:

```bash
$ helm history my-flightctl
REVISION  UPDATED  STATUS    CHART          APP VERSION  DESCRIPTION
1         ...      deployed  flightctl-x.y.z  <appver>     Install complete
2         ...      failed    flightctl-x.y.z  <appver>     Upgrade "my-flightctl" failed: context deadline exceeded
```

Roll back to the previous successful revision (#1) and wait until it's healthy:

```bash
$ helm rollback my-flightctl 1 --wait
Rollback was a success! Happy Helming!
```

Verify that history reflects the rollback:

```bash
$ helm history my-flightctl
REVISION  UPDATED  STATUS      CHART          APP VERSION  DESCRIPTION
1         ...      superseded  flightctl-x.y.z  <appver>     Install complete
2         ...      failed      flightctl-x.y.z  <appver>     Upgrade "my-flightctl" failed: context deadline exceeded
3         ...      deployed    flightctl-x.y.z  <appver>     Rollback to 1
```

### Monitoring

Use these commands to inspect the current release state, values, and installed releases.

Show current release status and notes:

```bash
helm status my-flightctl
```

Show user-supplied values (add `--all` to include chart defaults as well):

```bash
helm get values my-flightctl
helm get values my-flightctl --all
```

List releases and observe revision bump/status after an upgrade attempt:

```bash
$ helm list
NAME        NAMESPACE  REVISION  UPDATED  STATUS    CHART           APP VERSION
my-flightctl   ...        1         ...      deployed  flightctl-x.y.z   <appver>
my-flightctl   ...        2         ...      failed    flightctl-x.y.z   <appver>
```

### Uninstall Chart

```bash
helm uninstall my-flightctl
```

## Usage

After installation, flightctl will be available in your cluster.

### Accessing Flight Control

1. **API Access**: The Flight Control API will be available at the configured endpoint
2. **UI Access**: If enabled, the web UI will be accessible through the configured route/ingress
3. **Agent Connection**: Devices can connect using the agent endpoint

### TLS/SSL Certificate Configuration

When using external PostgreSQL databases with TLS/SSL, Flight Control supports multiple certificate management options:

#### Option 1: Kubernetes ConfigMap/Secret (Production)

```bash
# Create certificate resources
kubectl create configmap postgres-ca-cert \
  --from-file=ca-cert.pem=/path/to/ca-cert.pem

kubectl create secret generic postgres-client-certs \
  --from-file=client-cert.pem=/path/to/client-cert.pem \
  --from-file=client-key.pem=/path/to/client-key.pem
```

```yaml
# Configure in values.yaml
db:
  type: "external"
  external:
    hostname: "postgres.example.com"
    sslmode: "verify-ca"
    tlsConfigMapName: "postgres-ca-cert"     # ConfigMap containing CA certificate
    tlsSecretName: "postgres-client-certs"   # Secret containing client certificates
```

**TLS/SSL Modes:**
- `disable` - No TLS/SSL (not recommended for production)
- `allow` - TLS/SSL if available, otherwise plain connection
- `prefer` - TLS/SSL preferred, fallback to plain connection
- `require` - TLS/SSL required, no certificate verification
- `verify-ca` - TLS/SSL required, verify server certificate against CA
- `verify-full` - TLS/SSL required, verify certificate and hostname

For complete TLS/SSL configuration details, see the [external database documentation](../../../docs/user/external-database.md).

For more detailed configuration options, see the [Values](#values) section below.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| alertExporter | object | `{"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-alert-exporter-el9","pullPolicy":"","tag":""}}` | Alert Exporter Configuration |
| alertExporter.enabled | bool | `true` | Enable alert exporter service |
| alertExporter.image.image | string | `"quay.io/flightctl/flightctl-alert-exporter-el9"` | Alert exporter container image |
| alertExporter.image.pullPolicy | string | `""` | Image pull policy for alert exporter container |
| alertExporter.image.tag | string | `""` | Alert exporter image tag |
| alertmanager | object | `{"additionalPVCLabels":null,"additionalRouteLabels":null,"enabled":true,"image":{"image":"quay.io/prometheus/alertmanager","pullPolicy":"","tag":"v0.28.1"},"selector":{"matchLabels":{}},"volumeName":""}` | Alertmanager Configuration |
| alertmanager.additionalPVCLabels | string | `nil` | Additional labels for Alert Manager PVCs. |
| alertmanager.additionalRouteLabels | string | `nil` | Additional labels for Alert Manager routes. |
| alertmanager.enabled | bool | `true` | Enable Alertmanager for alert handling |
| alertmanager.image.image | string | `"quay.io/prometheus/alertmanager"` | Alertmanager container image |
| alertmanager.image.pullPolicy | string | `""` | Image pull policy for Alertmanager container |
| alertmanager.image.tag | string | `"v0.28.1"` | Alertmanager image tag |
| alertmanager.selector.matchLabels | object | `{}` | Label selector for binding this PVC to a pre-provisioned PersistentVolume by matching labels on the PV. Same immutability caveat as volumeName applies. Leave empty to disable label-based selection. |
| alertmanager.volumeName | string | `""` | Name of a specific pre-provisioned PersistentVolume to bind this PVC to. Only takes effect when the PVC is first created — changing this on an already-bound PVC will make `helm upgrade` fail, because Kubernetes forbids mutating volumeName after creation. Leave empty for normal (dynamic or best-fit static) binding. Note: the target PV's capacity must be >= the fixed `2Gi` this PVC requests, or binding will fail. Setting this (or selector.matchLabels below) also makes the chart render storageClassName: "" on this PVC when global.storageClassName is left empty, so a cluster-default StorageClass can't get injected and mismatch the target PV. |
| alertmanagerProxy | object | `{"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-alertmanager-proxy-el9","pullPolicy":"","tag":""}}` | Alertmanager Proxy Configuration |
| alertmanagerProxy.enabled | bool | `true` | Enable Alertmanager proxy service |
| alertmanagerProxy.image.image | string | `"quay.io/flightctl/flightctl-alertmanager-proxy-el9"` | Alertmanager proxy container image |
| alertmanagerProxy.image.pullPolicy | string | `""` | Image pull policy for Alertmanager proxy container |
| alertmanagerProxy.image.tag | string | `""` | Alertmanager proxy image tag |
| api | object | `{"additionalPVCLabels":null,"additionalRouteLabels":null,"image":{"image":"quay.io/flightctl/flightctl-api-el9","pullPolicy":"","tag":""},"rateLimit":{"authRequests":20,"authWindow":"1h","enabled":true,"requests":300,"trustedProxies":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"],"window":"1m"}}` | API Server Configuration |
| api.additionalPVCLabels | string | `nil` | Additional labels for API PVCs. |
| api.additionalRouteLabels | string | `nil` | Additional labels for API routes. |
| api.image.image | string | `"quay.io/flightctl/flightctl-api-el9"` | API server container image |
| api.image.pullPolicy | string | `""` | Image pull policy for API server container |
| api.image.tag | string | `""` | API server image tag (leave empty to use chart appVersion) |
| api.rateLimit.authRequests | int | `20` | Maximum authentication requests per auth window Auth-specific rate limiting |
| api.rateLimit.authWindow | string | `"1h"` | Time window for authentication rate limiting |
| api.rateLimit.enabled | bool | `true` | Enable or disable rate limiting |
| api.rateLimit.requests | int | `300` | Maximum requests per window for general API endpoints General API rate limiting |
| api.rateLimit.trustedProxies | list | `["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"]` | List of trusted proxy IP ranges that can set X-Forwarded-For headers Trusted proxies that can set X-Forwarded-For/X-Real-IP headers This should include your load balancer and UI proxy IPs |
| api.rateLimit.window | string | `"1m"` | Time window for rate limiting (e.g., "1m", "1h") |
| cliArtifacts | object | `{"additionalRouteLabels":null,"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-cli-artifacts-el9","pullPolicy":"","tag":""}}` | CLI Artifacts Configuration |
| cliArtifacts.additionalRouteLabels | string | `nil` | Additional labels for CLI Artifacts routes. |
| cliArtifacts.enabled | bool | `true` | Enable CLI artifacts service |
| cliArtifacts.image.image | string | `"quay.io/flightctl/flightctl-cli-artifacts-el9"` | CLI artifacts container image |
| cliArtifacts.image.pullPolicy | string | `""` | Image pull policy for CLI artifacts container |
| cliArtifacts.image.tag | string | `""` | CLI artifacts image tag |
| clusterCli | object | `{"image":{"image":"quay.io/openshift/origin-cli","pullPolicy":"","tag":"4.20.0"}}` | Cluster CLI Configuration |
| clusterCli.image.image | string | `"quay.io/openshift/origin-cli"` | Cluster CLI container image |
| clusterCli.image.pullPolicy | string | `""` | Image pull policy for cluster CLI container |
| clusterCli.image.tag | string | `"4.20.0"` | Cluster CLI image tag |
| db | object | `{"builtin":{"additionalPVCLabels":null,"applicationUserSecretName":"","fsGroup":"","image":{"image":"quay.io/sclorg/postgresql-16-c9s","pullPolicy":"","tag":"20250214"},"masterUserSecretName":"","maxConnections":200,"migrationUserSecretName":"","resources":{"requests":{"cpu":"512m","memory":"512Mi"}},"selector":{"matchLabels":{}},"storage":{"size":"60Gi"},"volumeName":""},"external":{"applicationUserSecretName":"","hostname":"","migrationUserSecretName":"","port":5432,"service":{"enabled":true},"sslmode":"","tlsConfigMapName":"","tlsSecretName":""},"name":"flightctl","type":"builtin"}` | Database Configuration |
| db.builtin | object | `{"additionalPVCLabels":null,"applicationUserSecretName":"","fsGroup":"","image":{"image":"quay.io/sclorg/postgresql-16-c9s","pullPolicy":"","tag":"20250214"},"masterUserSecretName":"","maxConnections":200,"migrationUserSecretName":"","resources":{"requests":{"cpu":"512m","memory":"512Mi"}},"selector":{"matchLabels":{}},"storage":{"size":"60Gi"},"volumeName":""}` | Settings for builtin DB |
| db.builtin.additionalPVCLabels | string | `nil` | Additional labels for DB PVCs. |
| db.builtin.applicationUserSecretName | string | `""` | Database application user secret name containing username/password. If not provided, the secret will be generated |
| db.builtin.fsGroup | string | `""` | File system group ID for database pod security context |
| db.builtin.image.image | string | `"quay.io/sclorg/postgresql-16-c9s"` | PostgreSQL container image |
| db.builtin.image.pullPolicy | string | `""` | Image pull policy for database container |
| db.builtin.image.tag | string | `"20250214"` | PostgreSQL image tag |
| db.builtin.masterUserSecretName | string | `""` | Database master/admin secret name containing username/password. If not provided, the secret will be generated |
| db.builtin.maxConnections | int | `200` | Maximum number of database connections |
| db.builtin.migrationUserSecretName | string | `""` | Database migration user secret name containing username/password. If not provided, the secret will be generated |
| db.builtin.resources.requests.cpu | string | `"512m"` | CPU resource requests for database pod |
| db.builtin.resources.requests.memory | string | `"512Mi"` | Memory resource requests for database pod |
| db.builtin.selector.matchLabels | object | `{}` | Label selector for binding this PVC to a pre-provisioned PersistentVolume by matching labels on the PV. Same immutability caveat as volumeName applies. Leave empty to disable label-based selection. |
| db.builtin.storage.size | string | `"60Gi"` | Persistent volume size for database storage |
| db.builtin.volumeName | string | `""` | Name of a specific pre-provisioned PersistentVolume to bind this PVC to. Only takes effect when the PVC is first created — changing this on an already-bound PVC will make `helm upgrade` fail, because Kubernetes forbids mutating volumeName after creation. Leave empty for normal (dynamic or best-fit static) binding. Note: the target PV's capacity must be >= `storage.size` above, or binding will fail. Setting this (or selector.matchLabels below) also makes the chart render storageClassName: "" on this PVC when global.storageClassName is left empty, so a cluster-default StorageClass can't get injected and mismatch the target PV. |
| db.external.applicationUserSecretName | string | `""` | Database application user secret name containing username/password. |
| db.external.hostname | string | `""` | External database hostname |
| db.external.migrationUserSecretName | string | `""` | Database migration user secret name containing username/password. |
| db.external.port | int | `5432` | Database port number |
| db.external.service.enabled | bool | `true` | Create the flightctl-db ExternalName Service pointing to the external database hostname |
| db.external.sslmode | string | `""` | SSL mode for database connections (disable, allow, prefer, require, verify-ca, verify-full) |
| db.external.tlsConfigMapName | string | `""` | ConfigMap containing CA certificate (automatically mounted at /etc/ssl/postgres/) |
| db.external.tlsSecretName | string | `""` | Secret containing client certificates (automatically mounted at /etc/ssl/postgres/) |
| db.name | string | `"flightctl"` | Database name for Flight Control |
| db.type | string | `"builtin"` | Type of database to use. Can be 'builtin' or 'external'. Only PostgreSQL DB is supported. |
| dbSetup | object | `{"image":{"image":"quay.io/flightctl/flightctl-db-setup-el9","pullPolicy":"","tag":""},"migration":{"activeDeadlineSeconds":0,"backoffLimit":2147483647},"wait":{"sleep":2,"timeout":60}}` | Database Setup Configuration |
| dbSetup.image.image | string | `"quay.io/flightctl/flightctl-db-setup-el9"` | Database setup container image |
| dbSetup.image.pullPolicy | string | `""` | Image pull policy for database setup container |
| dbSetup.image.tag | string | `""` | Database setup image tag |
| dbSetup.migration.activeDeadlineSeconds | int | `0` | Maximum runtime in seconds for the migration Job (0 = no deadline) |
| dbSetup.migration.backoffLimit | int | `2147483647` | Number of retries for the migration Job on failure  |
| dbSetup.wait.sleep | int | `2` | Seconds to sleep between database connection attempts Default sleep interval between connection attempts |
| dbSetup.wait.timeout | int | `60` | Seconds to wait for database readiness before failing Default timeout for database wait (can be overridden per deployment) |
| deltaGeneration | object | `{"completionTimeout":"10m","defaultRepository":{"caCrt":"","namespace":"","registry":"","repository":"","scheme":"","secretName":"","skipServerVerification":false},"maxConcurrentDeltaGenerations":2,"timeout":"30m"}` | Default OCI write target for generated deltas when an organization has no deltaStorageTarget Repository. Username and password must come from the Secret named in secretName (keys: username, password); they are not written to config.yaml. |
| deltaGeneration.completionTimeout | string | `"10m"` | Timeout for terminal-generation completion fan-out. Defaults to 10m when omitted or <= 0. |
| deltaGeneration.defaultRepository.caCrt | string | `""` | Base64-encoded PEM of a custom registry CA (same encoding as Repository spec ca.crt). |
| deltaGeneration.defaultRepository.namespace | string | `""` | Optional namespace under registry (e.g. my-org). Mutually exclusive with repository. |
| deltaGeneration.defaultRepository.registry | string | `""` | Registry hostname used as the login/CA host and as the prefix of the push path. |
| deltaGeneration.defaultRepository.repository | string | `""` | Optional repository path under registry (e.g. my-org/diffs). Mutually exclusive with namespace. |
| deltaGeneration.defaultRepository.scheme | string | `""` | URL scheme for connecting to the registry. Allowed values: http, https. |
| deltaGeneration.defaultRepository.secretName | string | `""` | Name of the Kubernetes Secret containing 'username' and 'password' keys. |
| deltaGeneration.defaultRepository.skipServerVerification | bool | `false` | Skip TLS verification when connecting to the registry. |
| deltaGeneration.maxConcurrentDeltaGenerations | int | `2` | Maximum number of concurrent delta generation jobs. Defaults to 2 when omitted or <= 0. |
| deltaGeneration.timeout | string | `"30m"` | Per-job timeout for oci-delta/ORAS. Defaults to 30m when omitted or <= 0. |
| deltaWorker | object | `{"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-delta-worker-el9","pullPolicy":"","tag":""},"resources":{"limits":{"cpu":"2","memory":"2Gi"},"requests":{"cpu":"100m","memory":"256Mi"}}}` | Delta-worker Configuration |
| deltaWorker.enabled | bool | `true` | Enable the delta worker |
| deltaWorker.image.image | string | `"quay.io/flightctl/flightctl-delta-worker-el9"` | Delta-worker container image |
| deltaWorker.image.pullPolicy | string | `""` | Image pull policy for delta-worker container |
| deltaWorker.image.tag | string | `""` | Delta-worker image tag |
| deltaWorker.resources | object | `{"limits":{"cpu":"2","memory":"2Gi"},"requests":{"cpu":"100m","memory":"256Mi"}}` | Resource requests and limits for the delta-worker container |
| encryption | object | `{"activeKeyID":"default","keys":[{"file":"key","id":"default"}]}` | Encryption-at-rest key configuration. The flightctl-encryption-key Secret is mounted at /root/.flightctl/encryption/ in all services. Each key entry maps a logical key ID to a filename within that Secret. For key rotation: add a new key file to the Secret, add it here, then change activeKeyID. |
| encryption.activeKeyID | string | `"default"` | Key ID used for new encryptions. Must match one of the IDs in the keys list. |
| encryption.keys | list | `[{"file":"key","id":"default"}]` | List of available encryption keys. Old keys remain available for decryption during rotation. |
| global.additionalPVCLabels | string | `nil` | Additional labels for PVCs. |
| global.additionalRouteLabels | string | `nil` | Additional labels for routes. |
| global.agentApiUrl | string | `""` | External URL of the agent API without a path, overriding the one constructed from baseDomain. IPv6 literal addresses are not supported. |
| global.apiUrl | string | `""` | Base URL of the API, overriding the one constructed from baseDomain. IPv6 literal addresses are not supported. |
| global.auth.aap.apiUrl | string | `""` | The URL of the AAP Gateway API endpoint |
| global.auth.aap.authorizationUrl | string | `""` | OAuth2 authorization endpoint URL |
| global.auth.aap.clientId | string | `""` | OAuth2 client ID |
| global.auth.aap.clientSecret | string | `""` | OAuth2 client secret (prefer mounting from a secret) |
| global.auth.aap.enabled | bool | `true` | Whether the AAP provider is enabled |
| global.auth.aap.externalApiUrl | string | `""` | The URL of the AAP Gateway API endpoint that is reachable by clients |
| global.auth.aap.identityCacheTTL | string | `"45s"` | TTL for AAP identity cache (Go duration string, e.g. "45s", "2m") |
| global.auth.aap.organizationNamePrefix | string | `""` | Optional prefix for org names from this provider (e.g. "aap-"). Incoming org names are exposed as prefix + name. |
| global.auth.aap.scopes | list | `["read","write"]` | List of OAuth2 scopes to request |
| global.auth.aap.tokenUrl | string | `""` | OAuth2 token endpoint URL |
| global.auth.caCert | string | `""` | The custom CA cert. |
| global.auth.insecureSkipTlsVerify | bool | `false` | True if verification of authority TLS cert should be skipped. |
| global.auth.k8s.apiUrl | string | `"https://kubernetes.default.svc"` | API URL of k8s cluster that will be used as authentication authority |
| global.auth.k8s.createAdminUser | bool | `true` | Create default flightctl-admin ServiceAccount with admin access |
| global.auth.k8s.externalApiTokenSecretName | string | `""` | In case flightctl is not running within a cluster, you can provide a name of a secret that holds the API token |
| global.auth.k8s.organizationNamePrefix | string | `""` | Optional prefix for org names from this provider (e.g. "k8s-"). Incoming org name is exposed as prefix + name. |
| global.auth.k8s.rbacNs | string | `""` | Namespace that should be used for the RBAC checks |
| global.auth.oidc.clientId | string | `"flightctl-client"` | OIDC Client ID |
| global.auth.oidc.clientSecret | string | `""` | OIDC client secret (optional; prefer mounting from a secret) |
| global.auth.oidc.externalOidcAuthority | string | `""` | The base URL for the OIDC provider that is reachable by clients. Example: https://auth.foo.net/realms/flightctl |
| global.auth.oidc.issuer | string | `""` | The base URL for the OIDC provider that is reachable by flightctl services. Example: https://auth.foo.internal/realms/flightctl |
| global.auth.oidc.organizationAssignment | object | `{"organizationName":"default","type":"static"}` | Organization assignment configuration |
| global.auth.oidc.prompt | string | `"select_account"` | Authorization prompt exposed to login clients. Empty string omits the prompt parameter; omitted or null defaults to select_account. |
| global.auth.oidc.roleAssignment | object | `{"claimPath":["groups"],"type":"dynamic"}` | Role assignment configuration |
| global.auth.oidc.scopes | list | `["openid","profile","email","roles","offline_access"]` | List of OIDC scopes to request (e.g. openid, profile, email, roles, offline_access) |
| global.auth.oidc.usernameClaim | list | `["preferred_username"]` | Username claim to extract from OIDC token (default: "preferred_username") |
| global.auth.openshift.authorizationUrl | string | `""` | OAuth authorization URL (leave empty to auto-detect from OpenShift cluster) |
| global.auth.openshift.clientId | string | `""` | OAuth client ID (will be set to flightctl-{releaseName}) |
| global.auth.openshift.clientSecret | string | `""` | OAuth client secret (leave empty for auto-generation) |
| global.auth.openshift.clientSecretFile | string | `""` | Path to the projected ServiceAccount token used as the OAuth client credential when clientType=serviceaccount |
| global.auth.openshift.clientType | string | `"oauthclient"` | OAuth client registration type: 'oauthclient' or 'serviceaccount'. A serviceaccount client uses the flightctl-api ServiceAccount and its projected token, so no cluster-scoped OAuthClient is needed. |
| global.auth.openshift.clusterControlPlaneUrl | string | `"https://kubernetes.default.svc"` | OpenShift cluster control plane API URL for RBAC checks (leave empty for auto-detection) |
| global.auth.openshift.createAdminUser | bool | `true` | Create default flightctl-admin ServiceAccount with admin access |
| global.auth.openshift.externalApiTokenSecretName | string | `""` | In case flightctl is not running within a cluster, you can provide a name of a secret that holds the API token |
| global.auth.openshift.issuer | string | `""` | OAuth issuer URL (defaults to authorizationUrl if not specified) |
| global.auth.openshift.organizationNamePrefix | string | `""` | Optional prefix for org (project) names from this provider (e.g. "ocp-"). Incoming names are exposed as prefix + name. |
| global.auth.openshift.projectLabelFilter | string | `""` | Project label filter for OpenShift projects (leave empty to use default: io.flightctl/instance=<releaseName>) |
| global.auth.openshift.scopes | list | `[]` | OAuth scopes to request. Service-account clients default to user:info user:check-access user:list-projects. |
| global.auth.openshift.tokenUrl | string | `""` | OAuth token URL (leave empty to auto-detect from OpenShift cluster) |
| global.auth.type | string | `""` | Type of authentication to use. Allowed values: 'k8s', 'oidc', 'aap', 'openshift', 'oauth2', or 'none'. When left empty (default and recommended), authentication type is auto-detected: 'openshift' on OpenShift clusters, 'k8s' otherwise. In namespace-scoped installs, 'k8s' authentication uses SelfSubjectReview and needs no cluster-scoped RBAC. For 'openshift' browser login, clientType 'serviceaccount' needs no OAuthClient; clientType 'oauthclient' requires an externally provisioned OAuthClient in namespace-scoped installs. |
| global.baseDomain | string | `""` | Base domain to construct the FQDN for the service endpoints. |
| global.baseDomainTlsSecretName | string | `""` | Secret containing TLS ca/cert/key. It should be valid for *.${baseDomain}. This certificate is only used for non-mTLS endpoints, mTLS endpoints like agent-api, etc will use different certificates. |
| global.cliArtifactsUrl | string | `""` | Base URL of the CLI artifacts, overriding the one constructed from baseDomain. IPv6 literal addresses are not supported. |
| global.enableMulticlusterExtensions | string | `"auto"` | Enable MultiCluster Engine extensions - one of 'auto', 'true', 'false'. |
| global.enableOpenShiftExtensions | string | `"auto"` | Enable OpenShift extensions - one of 'auto', 'true', 'false'. |
| global.exposeServicesMethod | string | `"auto"` | How the Flight Control services should be exposed. Can be either 'auto', 'route', 'gateway' (experimental) or 'none' |
| global.firmwareUpdaterCatalog | object | `{"configMapName":"","key":"updaters.yaml"}` | Administrator-owned firmware updater catalog input. This is independent of the application Catalog API. |
| global.firmwareUpdaterCatalog.configMapName | string | `""` | Existing ConfigMap name in each runtime namespace. Empty uses retained database state. Use a new immutable ConfigMap name for each higher revision. |
| global.firmwareUpdaterCatalog.key | string | `"updaters.yaml"` | ConfigMap data key containing the complete validated administrator catalog document. |
| global.gateway | object | `{"gatewayClassName":"","ports":{"http":80,"tls":443}}` | Configuration for 'gateway' service exposure method |
| global.gateway.gatewayClassName | string | `""` | Gateway API class name for gateway exposure method |
| global.gateway.ports.http | int | `80` | HTTP port for Gateway API configuration |
| global.gateway.ports.tls | int | `443` | TLS port for Gateway API configuration |
| global.generateCertificates | string | `"auto"` | Certificate generation method - one of 'none', 'cert-manager', 'builtin', 'auto'. - none: Do not generate required certificates. The user must provide the Secrets containing the required certificates or the service will fail to start. - cert-manager: Request cert-manager to issue the required certificates. cert-manager must be installed on the cluster. - builtin: Generate required certificates using Helm's builtin library functions. - auto: If cert-manager is installed, use it; otherwise, fall back to builtin. |
| global.imagePullPolicy | string | `"IfNotPresent"` | Image pull policy for all containers |
| global.imagePullSecretName | string | `""` | Name of the secret that holds image pull secret for accessing private container registries |
| global.internalNamespace | string | `""` | A separate Namespace to which non-user-facing components should be deployed for increased security isolation. |
| global.multiclusterEngineNamespace | string | `"multicluster-engine"` | Namespace where MultiCluster Engine is installed. Used for creating discovery ConfigMap and RBAC bindings. |
| global.namespaceScoped | bool | `false` | Render only namespaced resources and skip cluster-scoped lookups. The installer must be authorized to create and delegate the rendered RBAC permissions. Requires global.baseDomain and disables cluster-scoped features such as SCCs, OAuthClient creation, and MultiCluster Engine extensions. |
| global.routeExternalCertificate | string | `"auto"` | Whether to use generated TLS certificates on edge-terminated routes via externalCertificate. - auto: use externalCertificate for synchronous builtin certificates, or configure it after the generated Secret exists for asynchronous certificates. - true: use externalCertificate; with cert-manager, configure it after the generated Secret exists. - false: never use externalCertificate (rely on default router cert). |
| global.sshKnownHosts.data | string | `""` | SSH known hosts file content for Git repository host key verification. |
| global.storageClassName | string | `""` | Storage class name for the PVCs. Keep empty to use the default storage class. Note: for a component that also sets volumeName or selector.matchLabels for static PV binding, leaving this empty makes the chart render storageClassName: "" for that PVC instead of omitting the field — see the volumeName comments below. |
| global.uiUrl | string | `""` | Base URL of the UI, overriding the one constructed from baseDomain. IPv6 literal addresses are not supported. |
| imageBuilderApi | object | `{"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-imagebuilder-api-el9","pullPolicy":"","tag":""}}` | ImageBuilder API Configuration |
| imageBuilderApi.enabled | bool | `true` | Enable imagebuilder API service |
| imageBuilderApi.image.image | string | `"quay.io/flightctl/flightctl-imagebuilder-api-el9"` | ImageBuilder API container image |
| imageBuilderApi.image.pullPolicy | string | `""` | Image pull policy for ImageBuilder API container |
| imageBuilderApi.image.tag | string | `""` | ImageBuilder API image tag |
| imageBuilderWorker | object | `{"defaultTTL":"168h","enabled":true,"image":{"image":"quay.io/flightctl/flightctl-imagebuilder-worker-el9","pullPolicy":"","tag":""},"imageBuilderTimeout":"3m","logLevel":"info","maxConcurrentBuilds":2,"privileged":true,"replicas":1,"resources":{},"rhsmCaSecretName":"","rhsmSecretName":"","sbom":{"enabled":true,"purlTransform":{"enabled":true},"pushToRegistry":true,"uploadToTrustify":true},"serviceImages":{"bootcImageBuilder":{"image":"","skipTlsVerify":false},"podman":{"image":"","skipTlsVerify":false},"pullSecretName":"","syft":{"image":"","skipTlsVerify":false}},"timeoutCheckTaskInterval":"1m","yumReposSecretName":""}` | ImageBuilder Worker Configuration |
| imageBuilderWorker.defaultTTL | string | `"168h"` | Default TTL for image build resources |
| imageBuilderWorker.enabled | bool | `true` | Enable imagebuilder worker service |
| imageBuilderWorker.image.image | string | `"quay.io/flightctl/flightctl-imagebuilder-worker-el9"` | ImageBuilder Worker container image |
| imageBuilderWorker.image.pullPolicy | string | `""` | Image pull policy for ImageBuilder Worker container |
| imageBuilderWorker.image.tag | string | `""` | ImageBuilder Worker image tag |
| imageBuilderWorker.imageBuilderTimeout | string | `"3m"` | Inactivity timeout for image builds and exports |
| imageBuilderWorker.logLevel | string | `"info"` | Log level for the imagebuilder worker |
| imageBuilderWorker.maxConcurrentBuilds | int | `2` | Maximum number of concurrent image builds |
| imageBuilderWorker.privileged | bool | `true` | Enable privileged mode for container-in-container builds |
| imageBuilderWorker.replicas | int | `1` | Number of worker replicas |
| imageBuilderWorker.resources | object | `{}` | Resource requests and limits |
| imageBuilderWorker.rhsmCaSecretName | string | `""` | Secret name containing RHSM CA certificates, mounted at /etc/rhsm/ca |
| imageBuilderWorker.rhsmSecretName | string | `""` | Secret name containing RHEL subscription manager configuration, mounted at /etc/rhsm |
| imageBuilderWorker.sbom | object | `{"enabled":true,"purlTransform":{"enabled":true},"pushToRegistry":true,"uploadToTrustify":true}` | SBOM generation after image push (Syft produces CycloneDX JSON; PURL normalization; optional OCI referrer push and Trustify upload when configured). |
| imageBuilderWorker.sbom.enabled | bool | `true` | Run SBOM generation after a successful image push. |
| imageBuilderWorker.sbom.purlTransform.enabled | bool | `true` | Normalize RPM PURLs (namespace/distro/qualifiers) before push/upload for advisory matching. |
| imageBuilderWorker.sbom.pushToRegistry | bool | `true` | Attach the SBOM to the pushed image as an OCI 1.1 referrer artifact on the destination registry. |
| imageBuilderWorker.sbom.uploadToTrustify | bool | `true` | Upload the SBOM to Trustify when vulnerability reporting is enabled and Trustify is configured (same settings as `vulnerabilityReporting` elsewhere in this chart). |
| imageBuilderWorker.serviceImages | object | `{"bootcImageBuilder":{"image":"","skipTlsVerify":false},"podman":{"image":"","skipTlsVerify":false},"pullSecretName":"","syft":{"image":"","skipTlsVerify":false}}` | Builder images (podman, bootc-image-builder, syft) and skip-TLS options |
| imageBuilderWorker.serviceImages.bootcImageBuilder.image | string | `""` | bootc-image-builder image (leave empty to use default). |
| imageBuilderWorker.serviceImages.bootcImageBuilder.skipTlsVerify | bool | `false` | Set to true to skip TLS verification when pulling the bootc-image-builder image. |
| imageBuilderWorker.serviceImages.podman.image | string | `""` | Podman builder image (leave empty to use default). |
| imageBuilderWorker.serviceImages.podman.skipTlsVerify | bool | `false` | Set to true to skip TLS verification when pulling the Podman builder image. |
| imageBuilderWorker.serviceImages.pullSecretName | string | `""` | Secret name containing registry credentials (auth.json) for pulling builder service images. Required when serviceImages are hosted in an authenticated or air-gapped registry. The secret must contain a key named `auth.json` in standard podman/Docker auth format. Mounted read-only at /root/.config/containers/auth.json inside the worker container. |
| imageBuilderWorker.serviceImages.syft.image | string | `""` | Syft image for SBOM generation. If empty, defaults to `docker.io/anchore/syft:v1.44.0`. |
| imageBuilderWorker.serviceImages.syft.skipTlsVerify | bool | `false` | Set to true to skip TLS verification when pulling the Syft image. |
| imageBuilderWorker.timeoutCheckTaskInterval | string | `"1m"` | Interval between image build and export timeout checks |
| imageBuilderWorker.yumReposSecretName | string | `""` | Secret name containing yum repository configuration files, mounted at /etc/yum.repos.d |
| kv | object | `{"fsGroup":"","image":{"image":"quay.io/sclorg/valkey-8-c10s","pullPolicy":"","tag":"20260121"},"loglevel":"warning","maxmemory":"1gb","maxmemoryPolicy":"allkeys-lru","passwordSecretName":""}` | Key-Value Store Configuration |
| kv.fsGroup | string | `""` | File system group ID for Valkey pod security context |
| kv.image.image | string | `"quay.io/sclorg/valkey-8-c10s"` | Valkey container image |
| kv.image.pullPolicy | string | `""` | Image pull policy for Valkey container |
| kv.image.tag | string | `"20260121"` | Valkey image tag |
| kv.loglevel | string | `"warning"` | Valkey log level (debug, verbose, notice, warning) |
| kv.maxmemory | string | `"1gb"` | Maximum memory usage for Valkey |
| kv.maxmemoryPolicy | string | `"allkeys-lru"` | Valkey memory eviction policy |
| kv.passwordSecretName | string | `""` | Secret containing password for Valkey (leave empty for auto-generation) |
| organizations | object | `{"initialLabelSyncMappings":[{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"system-info"},"spec":{"expression":"status.systemInfo.transformMapEntry(\n  k,\n  v,\n  k in [\n    \"agentVersion\",\n    \"architecture\",\n    \"biosVendor\",\n    \"biosVersion\",\n    \"cpuProcessors\",\n    \"deltaEligible\",\n    \"distroId\",\n    \"distroVersion\",\n    \"kernel\",\n    \"memoryTotalKb\",\n    \"productName\"\n  ],\n  {\"systeminfo.flightctl.io/\" + k: v}\n)","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"custom-info"},"spec":{"expression":"(has(status.systemInfo.customInfo) && status.systemInfo.customInfo != null\n  ? status.systemInfo.customInfo\n  : {}).transformMapEntry(\n  k,\n  v,\n  {\"custominfo.flightctl.io/\" + k: v}\n)","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"tpm-enabled"},"spec":{"expression":"has(status.systemInfo.tpmVendorInfo) && status.systemInfo.tpmVendorInfo != null\n  ? true\n  : dyn(null)","key":"feature.flightctl.io/tpm.enabled","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"gpu-present"},"spec":{"expression":"has(status.systemInfo.gpus) && status.systemInfo.gpus != null\n  ? size(status.systemInfo.gpus) > 0\n  : dyn(null)","key":"feature.flightctl.io/gpu.present","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"kvm-enabled"},"spec":{"expression":"has(status.systemInfo.kvm) && status.systemInfo.kvm != null\n  && has(status.systemInfo.kvm.enabled) && status.systemInfo.kvm.enabled != null\n  ? status.systemInfo.kvm.enabled\n  : dyn(null)","key":"feature.flightctl.io/kvm.enabled","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"os-mode"},"spec":{"expression":"has(status.systemInfo.osMode) && status.systemInfo.osMode != null\n  && status.systemInfo.osMode != \"\"\n  ? status.systemInfo.osMode\n  : has(status.capabilities) && status.capabilities != null\n    && has(status.capabilities.osMode) && status.capabilities.osMode != null\n    ? status.capabilities.osMode\n    : dyn(null)","key":"feature.flightctl.io/os.mode","resourceType":"Device"}}]}` | Initial LabelSyncMapping provisioning configuration |
| organizations.initialLabelSyncMappings | list | `[{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"system-info"},"spec":{"expression":"status.systemInfo.transformMapEntry(\n  k,\n  v,\n  k in [\n    \"agentVersion\",\n    \"architecture\",\n    \"biosVendor\",\n    \"biosVersion\",\n    \"cpuProcessors\",\n    \"deltaEligible\",\n    \"distroId\",\n    \"distroVersion\",\n    \"kernel\",\n    \"memoryTotalKb\",\n    \"productName\"\n  ],\n  {\"systeminfo.flightctl.io/\" + k: v}\n)","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"custom-info"},"spec":{"expression":"(has(status.systemInfo.customInfo) && status.systemInfo.customInfo != null\n  ? status.systemInfo.customInfo\n  : {}).transformMapEntry(\n  k,\n  v,\n  {\"custominfo.flightctl.io/\" + k: v}\n)","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"tpm-enabled"},"spec":{"expression":"has(status.systemInfo.tpmVendorInfo) && status.systemInfo.tpmVendorInfo != null\n  ? true\n  : dyn(null)","key":"feature.flightctl.io/tpm.enabled","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"gpu-present"},"spec":{"expression":"has(status.systemInfo.gpus) && status.systemInfo.gpus != null\n  ? size(status.systemInfo.gpus) > 0\n  : dyn(null)","key":"feature.flightctl.io/gpu.present","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"kvm-enabled"},"spec":{"expression":"has(status.systemInfo.kvm) && status.systemInfo.kvm != null\n  && has(status.systemInfo.kvm.enabled) && status.systemInfo.kvm.enabled != null\n  ? status.systemInfo.kvm.enabled\n  : dyn(null)","key":"feature.flightctl.io/kvm.enabled","resourceType":"Device"}},{"apiVersion":"flightctl.io/v1beta1","kind":"LabelSyncMapping","metadata":{"name":"os-mode"},"spec":{"expression":"has(status.systemInfo.osMode) && status.systemInfo.osMode != null\n  && status.systemInfo.osMode != \"\"\n  ? status.systemInfo.osMode\n  : has(status.capabilities) && status.capabilities != null\n    && has(status.capabilities.osMode) && status.capabilities.osMode != null\n    ? status.capabilities.osMode\n    : dyn(null)","key":"feature.flightctl.io/os.mode","resourceType":"Device"}}]` | YAML sequence of LabelSyncMapping resources attempted for each new or existing organization. Replaces the defaults; set to [] to disable automatic mapping creation. |
| periodic | object | `{"clusterLevelSecretAccess":false,"consumers":5,"image":{"image":"quay.io/flightctl/flightctl-periodic-el9","pullPolicy":"","tag":""},"metrics":{"address":":15690","enabled":true},"tasks":{"deltaPrepareDeadline":{"schedule":{"interval":"1m"}},"labelMappingScan":{"pageSize":1000,"schedule":{"interval":"2m"},"timeBudget":"30s"}}}` | Periodic Configuration |
| periodic.clusterLevelSecretAccess | bool | `false` | Allow flightctl-periodic to list/watch secrets at the cluster level for change detection |
| periodic.consumers | int | `5` | Number of periodic consumers |
| periodic.image.image | string | `"quay.io/flightctl/flightctl-periodic-el9"` | Periodic container image |
| periodic.image.pullPolicy | string | `""` | Image pull policy for periodic container |
| periodic.image.tag | string | `""` | Periodic image tag |
| periodic.metrics | object | `{"address":":15690","enabled":true}` | Metrics configuration for flightctl-periodic |
| periodic.metrics.address | string | `":15690"` | Address for the metrics HTTP server |
| periodic.metrics.enabled | bool | `true` | Enable Prometheus metrics endpoint |
| periodic.tasks.deltaPrepareDeadline | object | `{"schedule":{"interval":"1m"}}` | Delta prepare deadline sweep schedule |
| periodic.tasks.deltaPrepareDeadline.schedule.interval | string | `"1m"` | How often flightctl-periodic checks for expired delta prepares |
| periodic.tasks.labelMappingScan.pageSize | int | `1000` | Maximum number of devices in each label mapping scan page (1–1000) |
| periodic.tasks.labelMappingScan.schedule.interval | string | `"2m"` | How often to scan devices after a label mapping changes |
| periodic.tasks.labelMappingScan.timeBudget | string | `"30s"` | Maximum work time per label mapping scan invocation |
| remoteAccess | object | `{"enabled":true,"env":{},"image":{"image":"quay.io/flightctl/flightctl-remote-access-el9","pullPolicy":"","tag":""},"logLevel":"info","resources":{"limits":{"cpu":"500m","memory":"256Mi"},"requests":{"cpu":"100m","memory":"128Mi"}}}` | Remote Access Configuration |
| remoteAccess.enabled | bool | `true` | Enable remote access service |
| remoteAccess.env | object | `{}` | Additional environment variables for the remote access container |
| remoteAccess.image.image | string | `"quay.io/flightctl/flightctl-remote-access-el9"` | Remote access container image |
| remoteAccess.image.pullPolicy | string | `""` | Image pull policy for remote access container |
| remoteAccess.image.tag | string | `""` | Remote access image tag (leave empty to use chart appVersion) |
| remoteAccess.logLevel | string | `"info"` | Log level for the remote access service |
| remoteAccess.resources | object | `{"limits":{"cpu":"500m","memory":"256Mi"},"requests":{"cpu":"100m","memory":"128Mi"}}` | Resource requests and limits for the remote access container |
| telemetryGateway.additionalRouteLabels | string | `nil` |  |
| telemetryGateway.extraEnvs | list | `[]` | Extra environment variables for the telemetry gateway container. Use to inject secrets for forward header values via ${VAR} expansion. |
| telemetryGateway.extraVolumeMounts | list | `[]` | Extra volume mounts for the telemetry gateway container. Use to mount TLS certificates for mTLS forward connections. |
| telemetryGateway.extraVolumes | list | `[]` | Extra volumes for the telemetry gateway pod. |
| telemetryGateway.forward | object | `{"endpoint":"","headers":{},"tls":{"caFile":"","certFile":"","insecureSkipTlsVerify":false,"keyFile":""}}` | Forward telemetry to an upstream OTLP collector. Uses OTLP/gRPC for bare host:port endpoints, OTLP/HTTP for http(s):// URLs. Header values support ${ENV_VAR} expansion for secret injection. |
| telemetryGateway.forward.endpoint | string | `""` | Upstream OTLP endpoint (e.g. "collector:4317" for gRPC, "https://host/api/v2/otlp" for HTTP) |
| telemetryGateway.forward.headers | object | `{}` | Custom HTTP headers for authentication (only used with OTLP/HTTP endpoints). Values support ${ENV_VAR} expansion — use extraEnvs with secretKeyRef to avoid storing tokens in the ConfigMap. |
| telemetryGateway.forward.tls.caFile | string | `""` | Path to CA certificate file |
| telemetryGateway.forward.tls.certFile | string | `""` | Path to client certificate file (for mTLS) |
| telemetryGateway.forward.tls.insecureSkipTlsVerify | bool | `false` | Skip TLS certificate verification |
| telemetryGateway.forward.tls.keyFile | string | `""` | Path to client key file (for mTLS) |
| telemetryGateway.image.image | string | `"quay.io/flightctl/flightctl-telemetry-gateway-el9"` | Telemetry gateway container image |
| telemetryGateway.image.pullPolicy | string | `""` | Image pull policy for Telemetry gateway container |
| telemetryGateway.image.tag | string | `""` | Telemetry gateway image tag |
| ubiMinimal | object | `{"image":"registry.access.redhat.com/ubi9/ubi-minimal","tag":"9.8-1793578971"}` | UBI Minimal base image used by init containers (cert setup, etc.) Override this when deploying in an air-gapped environment where registry.access.redhat.com is unreachable — set image and tag to the mirrored location produced by the flightctl-mirror-images tool. |
| ubiMinimal.image | string | `"registry.access.redhat.com/ubi9/ubi-minimal"` | UBI minimal image repository |
| ubiMinimal.tag | string | `"9.8-1793578971"` | UBI minimal image tag (pinned to avoid unexpected updates) |
| ui | object | `{"additionalRouteLabels":null,"auth":{"caCert":"","insecureSkipTlsVerify":false},"enabled":true,"image":{"image":"quay.io/flightctl/flightctl-ui-el9","pluginImage":"quay.io/flightctl/flightctl-ocp-ui-el9","pullPolicy":"","tag":""},"trustXForwardedHeaders":true,"trustedProxyCidrs":""}` | UI Configuration |
| ui.additionalRouteLabels | string | `nil` | Additional labels for UI routes. |
| ui.auth.caCert | string | `""` | A custom CA cert for Auth TLS. |
| ui.auth.insecureSkipTlsVerify | bool | `false` | Set to true if auth TLS certificate validation should be skipped. |
| ui.enabled | bool | `true` | Enable web UI deployment |
| ui.image.image | string | `"quay.io/flightctl/flightctl-ui-el9"` | UI container image |
| ui.image.pluginImage | string | `"quay.io/flightctl/flightctl-ocp-ui-el9"` | UI Plugin container image |
| ui.image.pullPolicy | string | `""` | Image pull policy for UI container |
| ui.image.tag | string | `""` | UI container image tag |
| ui.trustXForwardedHeaders | bool | `true` | When true, the UI proxy uses X-Forwarded-Proto and X-Forwarded-Host for OAuth redirect validation (required when TLS terminates at an ingress). Disable if the UI is reached directly without a trusted reverse proxy. Optional trustedProxyCidrs restricts this to listed CIDRs. |
| ui.trustedProxyCidrs | string | `""` | Comma-separated CIDRs for immediate clients that may set forwarded headers (e.g. ingress pod network). Empty means any client when trustXForwardedHeaders is true. |
| upgradeHooks | object | `{"databaseMigrationDryRun":true,"scaleDown":{"condition":"chart","deployments":["flightctl-periodic","flightctl-worker","flightctl-delta-worker"],"timeoutSeconds":120}}` | Upgrade hooks |
| upgradeHooks.databaseMigrationDryRun | bool | `true` | Enable pre-upgrade DB migration dry-run as a hook |
| upgradeHooks.scaleDown.condition | string | `"chart"` | When to run pre-upgrade scale down job: "always", "never", or "chart" (default). "chart" runs only if helm.sh/chart changed. |
| upgradeHooks.scaleDown.deployments | list | `["flightctl-periodic","flightctl-worker","flightctl-delta-worker"]` | List of Deployments to scale down in order |
| upgradeHooks.scaleDown.timeoutSeconds | int | `120` | Timeout in seconds to wait for rollout per Deployment |
| vulnerabilityReporting | object | `{"backend":"","enabled":false,"quay":{"caCertConfigMapName":"","caFile":"","endpoint":"","maxConcurrentRequests":5,"secretName":"","skipTlsVerify":false},"syncInterval":"15m","trustify":{"auth":{"mode":"none","oidcIssuerUrl":"","secretName":""},"caCertConfigMapName":"","caFile":"","endpoint":"","skipTlsVerify":false}}` | Vulnerability Integration Configuration |
| vulnerabilityReporting.backend | string | `""` | Vulnerability scanning backend ("trustify" or "quay"); leave empty to default to Trustify when a trustify config with a non-empty endpoint is present. |
| vulnerabilityReporting.enabled | bool | `false` | Enable vulnerability integration (sync task + API endpoints). |
| vulnerabilityReporting.quay.caCertConfigMapName | string | `""` | Name of a ConfigMap containing key 'ca-cert.pem' with the CA bundle for the Quay server. When set, it is mounted and used instead of caFile. |
| vulnerabilityReporting.quay.caFile | string | `""` | Path to a CA bundle for verifying the Quay server certificate. If unset, system roots are used. |
| vulnerabilityReporting.quay.endpoint | string | `""` | Quay API base URL (e.g. "https://quay.io"). |
| vulnerabilityReporting.quay.maxConcurrentRequests | int | `5` | Maximum number of concurrent Quay API requests. Defaults to 5 when unset. |
| vulnerabilityReporting.quay.secretName | string | `""` | Name of the Kubernetes Secret containing the 'token' key for Quay Security API bearer authentication. |
| vulnerabilityReporting.quay.skipTlsVerify | bool | `false` | Skip TLS certificate verification (insecure, for lab/air-gap only). Defaults to false. |
| vulnerabilityReporting.syncInterval | string | `"15m"` | Sync interval for periodic Trustify fetch (e.g. "15m", "1h"). |
| vulnerabilityReporting.trustify.auth.mode | string | `"none"` | Authentication mode for Trustify. Allowed values: 'client-credentials', 'none'. |
| vulnerabilityReporting.trustify.auth.oidcIssuerUrl | string | `""` | OIDC issuer URL for client-credentials mode. |
| vulnerabilityReporting.trustify.auth.secretName | string | `""` | Name of the Kubernetes Secret containing 'client_id' and 'client_secret' keys. |
| vulnerabilityReporting.trustify.caCertConfigMapName | string | `""` | Name of a ConfigMap containing key 'ca-cert.pem' with the CA bundle for the Trustify server. When set, it is mounted and used instead of caFile. |
| vulnerabilityReporting.trustify.caFile | string | `""` | Path to a CA bundle for verifying the Trustify server certificate. If unset, system roots are used. |
| vulnerabilityReporting.trustify.endpoint | string | `""` | Trustify API base URL (do not include /api/v1 or /api/v2 paths). |
| vulnerabilityReporting.trustify.skipTlsVerify | bool | `false` | Skip TLS certificate verification (insecure, for lab/air-gap only). Defaults to false. |
| worker | object | `{"clusterLevelSecretAccess":false,"helmImageRefsCacheTTL":"15m","image":{"image":"quay.io/flightctl/flightctl-worker-el9","pullPolicy":"","tag":""},"imageDigestCacheTTL":"15m","renderTimeout":"60s","vmRender":{"launcherImage":"","launcherImages":{},"passtWorkarounds":false}}` | Worker Configuration |
| worker.clusterLevelSecretAccess | bool | `false` | Allow flightctl-worker to access secrets at the cluster level for embedding in device configs |
| worker.helmImageRefsCacheTTL | string | `"15m"` | Maximum age of cached Helm workload image references before the chart is rendered again (default "15m") |
| worker.image.image | string | `"quay.io/flightctl/flightctl-worker-el9"` | Worker container image |
| worker.image.pullPolicy | string | `""` | Image pull policy for worker container |
| worker.image.tag | string | `""` | Worker image tag |
| worker.imageDigestCacheTTL | string | `"15m"` | Maximum age of cached OCI image digest resolutions used during delta preparation (default "15m") |
| worker.renderTimeout | string | `"60s"` | Time budget for a single device render operation including VM conversion and DB writes (default "60s") |
| worker.vmRender | object | `{"launcherImage":"","launcherImages":{},"passtWorkarounds":false}` | VM application render options passed to vm-to-quadlet by both worker services |
| worker.vmRender.launcherImage | string | `""` | virt-launcher image used when converting VmApplications to Quadlet units (leave empty to use the worker default) |
| worker.vmRender.launcherImages | object | `{}` | virt-launcher images keyed by os-release ID and major from status.systemInfo (e.g. "rhel-9", "rhel-10") |
| worker.vmRender.passtWorkarounds | bool | `false` | Enable passt networking workarounds for older virt-launcher images (default false; enable only for older images) |

## Environment-Specific Values Files

This chart includes additional values files for different deployment scenarios:

### `values.dev.yaml`

Development environment configuration with:

- Local development settings
- Debug configurations
- Development-specific image tags

### `values.acm.yaml`

Advanced Cluster Management (ACM) integration configuration with:

- ACM-specific authentication settings
- Red Hat registry images
- ACM integration parameters

To use these files:

```bash
# Development deployment
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.dev.yaml

# ACM integration deployment
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.acm.yaml

# Combine multiple values files (later files override earlier ones)
helm install my-flightctl oci://quay.io/flightctl/charts/flightctl -f values.yaml -f values.acm.yaml -f my-custom.yaml
```

## Firmware updater catalog

Set `global.firmwareUpdaterCatalog.configMapName` to an administrator-created
ConfigMap containing the complete catalog under the data key selected by
`global.firmwareUpdaterCatalog.key` (default `updaters.yaml`). The API process
(including the agent API), worker, and periodic pods mount this input read-only.
This configuration is independent of the application Catalog API.

Provide identical ConfigMaps in the release namespace and, when different,
`global.internalNamespace`. Use a new immutable ConfigMap name for each higher
catalog revision so updating the Helm value rolls all authorization runtimes.
There is no file watcher. Removing the ConfigMap name uses previously accepted
database state; it does not erase authorization history or revoke releases.

See the [updater catalog contract](../../../docs/developer/architecture/updater-catalog.md)
for validation, retained revocations, failure recovery, and execution gates.

## Contributing

Please read the [contributing guidelines](https://github.com/flightctl/flightctl/blob/main/CONTRIBUTING.md) for details on our code of conduct and the process for submitting pull requests.

## License

This project is licensed under the Apache License 2.0 - see the [LICENSE](https://github.com/flightctl/flightctl/blob/main/LICENSE) file for details.
