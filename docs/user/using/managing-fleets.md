# Managing Device Fleets

## Understanding Fleets

Flight Control simplifies management of a large number of devices and workloads through the concept of "fleets". A fleet is a grouping of devices that get managed as one: When you push an operating system update to the fleet, all devices in the fleet will be updated. When you deploy an application to the fleet, all devices in the fleet will have the application deployed. Instead of observing the status of a large number of individual devices, you can observe the fleet's status that summarizes the statuses of all individual devices in the fleet.

Fleet-level management has several advantages:

* It scales your operations, because you perform operations only once per fleet instead of once per device.
* It minimizes the risk of configuration mistakes and configuration drift (differences between the desired and the target configuration that accumulate over time).
* It automatically applies the right configuration when you add devices to the fleet or replace devices in the fleet in the future.

There are scenarios in which fleet-level management may not be your best option:

* If your device configurations have very little in common.
* If you need tight control over the order and timing of updates.

Advantageously, you can have a mix of individually-managed and fleet-managed devices at the same time. You can join a device to a fleet, remove it from the fleet, or join it to another fleet later if needed. At any given time, a device cannot be member of more than one fleet, though (the device is said to be "owned" by the fleet).

Fleets are resources in Flight Control just like device, enrollment request, and others. You can give a fleet a name when you create it, but you cannot change that name later. You can organize your fleets using labels, just as described in [Organizing Devices](managing-devices.md#organizing-devices).

Most importantly, though, a fleet's specification consists of three parts that are detailed in later sections:

1. A **label selector** that determines which devices are part of the fleet (see [Selecting Devices into a Fleet](managing-fleets.md#selecting-devices-into-a-fleet)).
2. A **device template** that is the template for the device specifications of all devices in the fleet (see [Defining Device Templates](managing-fleets.md#defining-device-templates)).
3. A set of **policies** that govern how devices are managed, for example how changes to the device template are rolled out to devices (see [Defining Rollout Policies](managing-fleets.md#defining-rollout-policies)).

When a user updates a fleet's device template to a new version, a component called "fleet controller" starts the process of rolling out this version to all of the fleet's devices over time. When the controller has selected a device for update, it copies the new device template to the device's specification. The next time the device's agent checks in, it learns of the new specification and begins the update process.

The same thing happens when an individually managed device joins a fleet or a device changes fleets: The device template is copied to the device's specification and if that specification differs from the previous one as a result, the agent will perform an "update".

## Selecting Devices into a Fleet

In Flight Control, devices are not explicitly assigned to a fleet. Instead, each fleet has a "selector" that defines which labels a device must have to be selected into the fleet. This allows decoupling the concerns of organizing devices from operating them.

> [!TIP]
> Devices can automatically populate their labels during enrollment based on system information (hardware, OS, custom attributes) using the agent's `label-from-systeminfo` configuration. This enables zero-touch fleet assignment based on device characteristics. See [Enrollment-time label mapping](../installing/installing-agent.md#enrollment-time-label-mapping) for details.

Let us have a look at a practical example. Assume the following list of point-of-sales (PoS) terminal devices and their labels:

| Device | Labels |
| ------ | ------ |
| A | type: pos-terminal, region: east, stage: production |
| B | type: pos-terminal, region: east, stage: development |
| C | type: pos-terminal, region: west, stage: production |
| D | type: pos-terminal, region: west, stage: development |

If all PoS terminals used more or less the same configuration and were managed by the same operations team, it could make sense to define a single fleet `pos-terminals` with a label selector `type=pos-terminal`. The result is that the fleet would contain all devices A, B, C, and D.

Often, though, you would have separate organizations developing solutions and deploying and operating them. In this case, it could make sense to define two fleets `development-pos-terminals` with label selector `type=pos-terminal, stage=development` that selects devices C and D and similar for the production PoS terminals. This way, fleets can be managed independently.

Note that you have to define selectors so that no two fleets select the same device. Say you had one fleet select `region=east` and another `stage=production`, then both would select device A. When Flight Control detects this situation, it keeps the device in the fleet it is currently assigned to (if any) and signals the conflict by setting the "MultipleOwners" condition on affected devices to "true".

You can also select devices by labels that Flight Control maintains from reported `systemInfo` and `customInfo` values. Configure the relevant [dynamic label mappings](managing-dynamic-mappings.md), then use the resulting label keys in fleet selectors, rollout batches, and templates.

### Selecting Devices into a Fleet on the Web UI

### Selecting Devices into a Fleet on the CLI

Before adding a label selector to a fleet, you can test it by getting the list of devices matching that selector. To test the selector `type=pos-terminal, stage=development` in the above example, you would run:

```console
flightctl get devices -l type=pos-terminal -l stage=development
```

If the list of returned devices is OK, you could then define a `development-pos-terminals` fleet selecting these like this:

```yaml
apiVersion: flightctl.io/v1beta1
kind: Fleet
metadata:
  name: development-pos-terminals
spec:
  selector:
    matchLabels:
      type: pos-terminal
      stage: development
[...]
```

## Defining Device Templates

A fleet's device template contains a device specification that gets applied to all devices in the fleet when the template gets updated. In other words, you could take an existing device's specification and create a new fleet whose template is a copy of that specification. You can then join that device to the fleet and join additional devices to the fleet and Flight Control would enforce that they all eventually have the exact same specification.

For example, you could specify in a fleet's device template that all devices in the fleet shall run the OS image `quay.io/flightctl/rhel:9.5`. The Flight Control service would then roll out this specification to all devices in the fleet and the Flight Control agents would update the devices accordingly. The same would apply to the other specification items described in [Managing Devices](managing-devices.md).

However, it would be impractical if *all* of a fleet's devices had to have the *exact same specification*. Flight Control therefore allows templates to contain placeholders that get filled in based on a device's name or label values. The syntax for these placeholders matches that of [Go templates](https://pkg.go.dev/text/template). You may use simple text, actions, and conditionals (`if`/`else`/`else if` and `with`). Loops (`range`) and other control structures are not supported. You may reference a device's name with `{{ .metadata.name }}` and its labels with `{{ .metadata.labels.key }}`.

We also provide some helper functions:

* `upper`: Change to upper case. For example, `{{ upper .metadata.name }}`.
* `lower`: Change to lower case. For example, `{{ lower .metadata.labels.key }}`.
* `replace`: Replace all occurrences of a substring with another string. For example, `{{ replace "old" "new" .metadata.labels.key }}`.
* `getOrDefault`: Return a default value if accessing a missing label. For example, `{{ getOrDefault .metadata.labels "key" "default" }}`.
* `deviceHasImageMode`: Report whether the device can apply an OS image. It takes no arguments and returns false only for a device labeled `feature.flightctl.io/os.mode: package`. For example, `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}`.

You can also combine helpers in pipelines, for example `{{ getOrDefault .metadata.labels "key" "default" | upper | replace " " "-" }}`.

You can use conditionals to include content based on device metadata:

* Use `if` to conditionally include content: `{{if .metadata.labels.env}}env: {{.metadata.labels.env}}{{end}}`
* Use `else` for fallback content: `{{if .metadata.labels.env}}{{.metadata.labels.env}}{{else}}default{{end}}`
* Use `else if` for multiple branches: `{{if eq .metadata.labels.env "prod"}}production{{else if eq .metadata.labels.env "staging"}}staging{{else}}development{{end}}`
* Use `with` to conditionally scope into a value: `{{with .metadata.labels.region}}region: {{.}}{{else}}no region{{end}}`. Note that inside a `with` body the dot (`.`) is rebound to the scoped value. To access root fields, use `$`, for example: `{{with .metadata.labels.region}}region: {{.}} name: {{$.metadata.name}}{{end}}`

The following comparison functions are available for use in conditionals: `eq` (equal), `ne` (not equal), `lt` (less than), `gt` (greater than), `le` (less or equal), `ge` (greater or equal), `and`, `or`, `not`.

Note: Always make sure to use proper Go template syntax. For example, `{{ .metadata.labels.target-revision }}` is not valid because of the hyphen, and you would need to use something like `{{ index .metadata.labels "target-revision" }}` instead.

Here are some examples of what you can do with placeholders in device templates:

* You can label devices by their deployment stage (say, `stage: testing` and `stage: production`) and then use the label with the key `stage` as placeholder when referencing the OS image to use (say, `quay.io/myorg/myimage:latest-{{ .metadata.labels.stage }}`) or when referencing a folder with configuration in a Git repository.
* You can label devices by deployment site (say, `site: factory-berlin` and `site: factory-madrid`) and then use the label with the key `site` as parameter when referencing the secret with network access credentials in Kubernetes.
* You can label devices by application version (say, `app-version: 1.2.3`) and then use the label to specify the container image for an application (say, `quay.io/myorg/myapp:{{ .metadata.labels.app-version }}` using the `index` function as `quay.io/myorg/myapp:{{ index .metadata.labels "app-version" }}`).
* You can use the device name to create unique application configurations by templating the inline application content or path with `{{ .metadata.name }}`.

The following fields in device templates support placeholders (including within values, unless otherwise noted):

| Field                             | Placeholders supported in              |
|-----------------------------------|----------------------------------------|
| OS Image                          | repository name, image name, image tag |
| Git Config Provider               | targetRevision, path                   |
| HTTP Config Provider              | URL suffix, path                       |
| Inline Config Provider            | content, path                          |
| Image Application Provider        | image tag                              |
| Inline Application Provider       | content, path                          |
| Application Environment Variables | values                                 |
| Application Volumes               | image tag                              |

### Using Kubernetes Secrets

In addition to the templating mechanism, you can also reference Kubernetes secrets in your device templates. This is useful for injecting sensitive information like passwords or certificates into your devices.

> [!NOTE]
> When a Kubernetes secret referenced in a device template changes and auto-sync is configured (the secret is labeled for watching and `clusterLevelSecretAccess` is enabled), a new template version is created automatically. See [Auto-syncing External Dependencies](auto-syncing-dependencies.md) for setup details. If auto-sync is not configured for the secret, the change is picked up the next time a template version is created for another reason (for example, a fleet template update).

To use a Kubernetes secret, you can use the `secretRef` field in your device template. The `secretRef` field has the following subfields:

| Field       | Description                                                  |
|-------------|--------------------------------------------------------------|
| `name`      | The name of the Kubernetes secret.                           |
| `namespace` | The namespace where the Kubernetes secret is located.        |
| `mountPath` | The absolute path on the device where the secret should be mounted. |

Here is an example of a device template that uses a `secretRef`:

```yaml
spec:
  config:
    - name: my-secret
      secretRef:
        name: my-secret-name
        namespace: my-secret-namespace
        mountPath: /etc/my-secret
```

#### RBAC Permissions for Single-Namespace Access

For the Flight Control service to be able to access the Kubernetes secrets, the service account used by the Flight Control service needs the following RBAC permissions in the namespace where the secrets are stored. The following example shows how to grant read-only access to secrets within a single namespace.

Create a `Role` to define the permissions:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: flightctl-secret-reader
  namespace: <secret-namespace>
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get"]
```

Then, create a `RoleBinding` to grant these permissions to the Flight Control service account:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: flightctl-secret-reader-binding
  namespace: <secret-namespace>
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: flightctl-secret-reader
subjects:
- kind: ServiceAccount
  name: <flightctl-service-account-name>
  namespace: <flightctl-namespace>
```

Replace the following placeholders with the appropriate values for your environment:

* `<secret-namespace>`: The namespace where your secrets are stored.
* `<flightctl-service-account-name>`: The name of the Flight Control service account (typically found in the Flight Control deployment or Helm values).
* `<flightctl-namespace>`: The namespace where Flight Control is deployed.

#### RBAC Permissions for Cross-Namespace Access

A `ClusterRole` can grant access to cluster-scoped resources or to namespaced resources across all namespaces.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: flightctl-secret-reader
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get"]
```

A `ClusterRoleBinding` grants the permissions defined in a `ClusterRole` to a user or set of users.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: flightctl-secret-reader-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: flightctl-secret-reader
subjects:
- kind: ServiceAccount
  name: <flightctl-service-account-name>
  namespace: <flightctl-namespace>
```

Note: Both the Role/ClusterRole and its corresponding RoleBinding/ClusterRoleBinding are required for authentication and authorization. The Role or ClusterRole defines the permissions, while the Binding grants those permissions to the service account. When deciding whether to centralize RBAC management, consider using `Role` and `RoleBinding` for namespace-scoped access (more secure, better isolation) and `ClusterRole` with `ClusterRoleBinding` for cluster-wide access or when accessing resources across multiple namespaces (more efficient for centralized management).

**Best Practices for Cross-Namespace Access:**

* **Minimize Permissions**: The `ClusterRole` example above grants permission to read secrets in *all* namespaces. If you only need access to a few specific namespaces, it is more secure to create a `Role` and `RoleBinding` in each of those namespaces.
* **Service Account Namespace**: The service account must be specified with the namespace where it is deployed (`<flightctl-namespace>`). This service account can then be granted permissions in other namespaces via `RoleBinding` or across the cluster via `ClusterRoleBinding`.

### Auto-syncing external dependencies

Flight Control can automatically detect changes in referenced git repositories, HTTP endpoints, and Kubernetes secrets and create new template versions without manual intervention. For details on configuration, secret labeling, and troubleshooting, see [Auto-syncing External Dependencies](auto-syncing-dependencies.md).

## Mixed image-mode and package-mode fleets

Image-mode and package-mode devices can belong to the same fleet. Fleet
assignment uses label selectors only; OS mode does not restrict which fleet a
device can join. See [OS mode](managing-devices.md#os-mode) for how devices
report `status.capabilities.osMode`.

When a fleet device template does **not** set an OS target (`spec.os.image` or
`spec.os.catalogItemRef`), both modes receive the same configuration and
application targets. Package-mode and image-mode devices converge on those
targets the same way.

When a fleet device template **does** set an OS target, the service renders
the full template — including the OS target — to every member device:

* Image-mode devices apply the OS update and converge on the new template
  version.
* Package-mode devices reject the entire desired specification before
  applying configuration or applications. They stay on the previously
  committed specification and appear `OutOfDate` while the fleet template
  still includes an OS target.

See [Updating the OS](managing-devices.md#updating-the-os) for package-mode
limits on OS targets.

### Rollout batch behavior with package-mode devices

If package-mode devices are included in a rollout batch for a fleet whose
template sets an OS target, the batch can stall until the batch update
times out. The default timeout is 24 hours
(`rolloutPolicy.defaultUpdateTimeout`; see
[Defining Rollout Policies](#defining-rollout-policies)). An `OutOfDate`
status does not distinguish devices that are still rolling out from devices
that cannot converge on the OS target.

### Options when a mixed fleet includes an OS target

Operators can use any of the following actions so package-mode devices can
advance again:

* Keep OS target rollouts in fleets that contain only image-mode devices, and
  use a separate fleet without an OS target for shared configuration and
  applications across both modes.
* Remove the OS target from the fleet device template.
* Move package-mode devices to a fleet whose template does not set an OS
  target.

### Automatic guarding of mixed fleet templates

The service guards the OS target of a fleet template automatically, so that
package-mode devices render an empty OS image instead of rejecting the whole
specification. A fleet is guarded only when it already owns at least one
package-mode device, so a fleet whose members can all apply an OS image is left
alone and receives no rollout.

This check runs once per fleet, while the guarding pass is in progress. A fleet
that becomes mixed later, because its first package-mode device enrolls after
the pass has finished, is not revisited and is not guarded. To guard such a
fleet, either add the condition to its template yourself, or ask an
administrator to scan the organization again with
`flightctl-migrate reset-os-guard-scan`.

To remove guards that were applied, see
[Rolling back OS-mode guards](rolling-back-os-mode-guards.md).

## Defining Rollout Policies

You can define policies that govern how a change to a fleet's device template gets rolled out across devices of the fleet. This gives you control over

* groups of devices to update together (e.g. "one deployment site at a time"),
* the order in which groups are updated (e.g. "first sites in country A, then in country B"),
* the number or ratio of devices updating at a given time (e.g. "first 1%, then 10%, then the rest"), and
* the service availability during the rollout (e.g. "update no more than two devices per site at a time").

Rollout policies in Flight Control build on label selection of devices (see [Organizing Devices](managing-devices.md#organizing-devices)) and are thus adaptable to a wide range of use cases.

### Configuring delta generation

When a fleet's OS or application images change, Flight Control can generate deltas while preparing the rollout. This preparation uses the current and target image digests.

Before enabling generation, configure a valid, writable OCI [delta storage target](managing-repositories.md#configuring-a-delta-storage-target) for the organization or deployment. Ensure both the control plane and the device agent can reach the registry. See [Delta storage target access requirements](managing-repositories.md#configuring-a-delta-storage-target).

Configure generation under `spec.rolloutPolicy.deltaGeneration`:

| Field | Description |
| ----- | ----------- |
| `generateDelta` | Optional. Defaults to `true`, which requests control-plane delta generation during rollout preparation. Set `false` to disable new control-plane generation requests and start the rollout immediately. Devices can use existing deltas and discover matching CI-published deltas. |
| `maxWaitForDelta` | Optional maximum time to wait for generation before the rollout continues. If omitted, the fleet inherits the deployment's `deltaGeneration.maxWaitForDelta` setting. The default wait ends when all generation pairs reach a terminal state. A value of `0s` starts generation and continues the rollout immediately. Applies when `generateDelta` is `true`. |
| `deltaGenerationTimeout` | Optional deadline for each generation job. If omitted, the fleet inherits the deployment's `deltaGeneration.timeout` setting. |

Configuring a storage target enables generation for eligible fleet devices by default. With neither an organization target nor a deployment default configured, rollout preparation proceeds directly to the regular update path.

For example, the following fleet waits up to ten minutes for preparation, with a twenty-minute deadline per generation job. This is a fragment to merge into an existing Fleet resource:

```yaml
spec:
  rolloutPolicy:
    deltaGeneration:
      generateDelta: true
      maxWaitForDelta: 10m
      deltaGenerationTimeout: 20m
```

To start generation and continue the rollout immediately, set `maxWaitForDelta: 0s`. Generated deltas become available to devices that prepare their images after generation completes.

While a rollout is waiting for preparation, `fleet.status.conditions[]` includes `FleetDeltaPreparing` with status `True`. The `fleet.status.deltaGeneration.completed` and `fleet.status.deltaGeneration.total` fields report completed and total unique image pairs across OS and applications. Completed pairs include successful, failed, and rejected generation jobs. The condition message includes the same counts. `fleet.status.deltaGeneration.lastUpdated` records the last counter update. When `completed` equals `total`, every pair has reached a terminal state; inspect [Delta generation progress](troubleshooting.md#inspecting-delta-generation-progress) for per-pair results.

See [Deployment delta generation configuration](../installing/installing-service-on-linux-configuration.md#delta-generation-configuration) for defaults shared by fleets and standalone devices. For generated hints and results, see [OS deltas](managing-devices.md#using-control-plane-generated-os-deltas) and [Application image deltas](managing-devices.md#using-application-image-deltas).

#### Known limitations

Rollout preparation generates deltas for the devices that are members of the fleet at that time. When a device joins the fleet afterward, Flight Control does not generate a new delta for it. The device uses an existing delta if one matches its current and target image digests; otherwise, it fetches the full image.

To generate a delta for a newly joined device, apply an update to the fleet's device template after the device joins the fleet. Rollout preparation then runs again and includes the device's image pair.

### Defining a Device Selection Strategy

Currently, Flight Control only supports the `BatchSequence` strategy for device selection. This strategy defines a stepwise rollout process where devices are grouped into batches based on specific criteria.

Batches are updated sequentially. After each batch completes, the rollout proceeds to the next batch, but only if the success ratio of the previous batch meets or exceeds the specified *success threshold*:

```text
# of successful updates in the batch
------------------------------------  * 100% >= success threshold [%]
     # of devices in the batch
```

In a batch sequence, the final batch is an implicit batch. It is not specified in the batch sequence. It selects all devices in a fleet that have not been selected by the explicit batches in the sequence.

To roll out updates in a sequence of batches, add a rollout policy to your fleet specification that defines a device selection strategy. Select the strategy `BatchSequence` and add a list of batch definitions. A device selection strategy uses the following parameters:

| Parameter | Description |
| --------- | ----------- |
| Strategy | The device selection strategy. Must be `BatchSequence`. |
| Sequence | A list of explicit batch definitions that will be processed in sequence. |

A batch definition takes the following parameters, of which at least one must be defined:

| Parameter | Description |
| --------- | ----------- |
| Selector | (Optional) A label selector that selects devices to be included into the batch. Label selection works analogous to [Selecting Devices into a Fleet](managing-fleets.md#selecting-devices-into-a-fleet), but limited to the device population of all devices in the fleet. |
| Limit | (Optional) Defines how many devices should be included in a batch at most. The limit can be specified either as an absolute number of devices or as percentage of the device population. If a selector is specified as well, that device population is the devices in the fleet that match the selector, otherwise it is all devices in the fleet. |

#### Defining a Device Selection Strategy on the CLI

To define a device selection strategy for the rollout, add a `rolloutPolicy` section to the fleet's specification that defines a `deviceSelection` strategy and a `successThreshold`.

The following example defines a rollout policy with 5 batches (4 explicit and 1 implicit), so that updates are rolled out across the fleet as follows:

1. Update 1 device from the set of devices labeled `stage: canary`.
2. Update 10% of devices from the set of devices labeled `region: emea`.
3. Update all remaining devices from the set of devices labeled `region: emea`.
4. Update 10% of all devices in the fleet (might be none, if the previous batch already updated 10% of the total population of the fleet).
5. (Implicit) Update all remaining devices in the fleet (might be none).

```yaml
apiVersion: v1beta1
kind: Fleet
metadata:
  name: default
spec:
  selector:
    [...]
  template:
    [...]
  rolloutPolicy:
    deviceSelection:
      strategy: 'BatchSequence'
      sequence:
        - selector:
            matchLabels:
              stage: canary
          limit: 1
        - selector:
            matchLabels:
              region: emea
          limit: 1%
        - selector:
            matchLabels:
              region: emea
        - limit: 10%
    successThreshold: 95%
```

### Defining a Disruption Budget

You can define a disruption budget to limit the number of devices that may be updated in parallel, ensuring a minimal level of service availability.

A disruption budget takes the following parameters:

| Parameter | Description |
| --------- | ----------- |
| GroupBy | Defines how devices are grouped when applying the disruption budget. The grouping is done by label keys. |
| MinAvailable | (Optional) Specifies the minimum number of devices per group that must remain available during a rollout. |
| MaxUnavailable | (Optional) Limits the number of devices per group that can be unavailable at the same time. |

#### Defining a Disruption Budget on the CLI

To define a disruption budget for the rollout, add a `rolloutPolicy` section to the fleet's specification that defines a `disruptionBudget` section.

The following example assumes a fleet of smart displays in retail stores that are labeled with the store they are located in (`store: some-store-location`). To ensure a minimum of 2 displays in each store remain available during a rollout, define a disruption budget that groups displays store (`groupBy: ["store"]`), each group having `minAvailable: 2`:

```yaml
apiVersion: v1beta1
kind: Fleet
metadata:
  name: smart-display-fleet
spec:
  selector:
    [...]
  template:
    [...]
  rolloutPolicy:
    disruptionBudget:
      groupBy: ["store"]
      minAvailable: 2
```

## Deleting a Fleet

When you delete a fleet, its devices stay enrolled and keep their current specification. What happens next depends on the selectors of the other fleets:

- **One fleet matches the device**: The device joins this fleet.
- **No fleet matches the device**: The device is no longer managed by a fleet.
- **Several fleets match the device**: Flight Control signals the conflict with the `MultipleOwners` condition. The device joins no fleet until you resolve the conflict.

If you delete a fleet and create it again with the same name, the new fleet is a different object with its own unique identifier (UID). It gets only the devices that match its selector.

> [!NOTE]
> The deletion releases all devices of the fleet at the same time. Until it finishes, status updates of these devices wait. In tests, this took less than a second for a fleet with 5,000 devices, and about 10 seconds for a fleet with 50,000 devices.
