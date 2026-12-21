# Configuring installation registry credential seeding

Installation credential seeding copies allowlisted registry credentials from the Flight Control installation into each organization as ordinary OCI Repositories. Devices can then use those Repositories for automatic registry configuration, without a separate copy of the credential in every organization.

A common use case is virtual machine applications that use the Red Hat virt-launcher image on `registry.redhat.io`. The worker seeds the installation credential so devices can pull the launcher image without per-device pull-secret setup.

Seed management is disabled by default. You can enable, restrict, or disable it in the deployment configuration.

## How seeding works

The worker reads the configured credential source at startup and when it processes organization-creation events. Startup reconciliation covers existing organizations and repairs missing seeds. New-organization seeding creates missing seeds without overwriting existing Repositories. The source is not watched between reads.

For each allowlisted registry with a usable credential, the worker creates or refreshes one registry-wide OCI Repository with these properties:

| Property | Value |
| -------- | ----- |
| Name | `installation-registry-redhat-io` for `registry.redhat.io`. For other registries, a stable name derived from the endpoint. |
| Annotation | `flightctl.io/installation-seed: <registry>`, which is server-managed. |
| Access mode | `Read`. |
| Scope | The registry endpoint, with no `namespace` or `repository` path. |
| Device delivery | `devicePullAccess: true` when the seed is created or recreated. |
| Credentials | Only the credential for that registry. The full installation pull secret is not copied. |

Startup refresh updates only the credential. It preserves the Repository's `devicePullAccess` value and other settings. If the credential is unchanged, the worker skips the write.

A seeded Repository is ordinary and editable. You can change its credentials, delivery setting, scope, or delete it through the UI, CLI, or API. If an unannotated Repository already uses the seed name, or if a seed has been changed to a different registry or path, the worker logs a warning and leaves that Repository untouched. Other Repositories can share the same registry scope.

### Identifying seeded Repositories

You can identify a seeded Repository in all three interfaces:

* **API:** The `metadata.annotations` field contains `flightctl.io/installation-seed`.
* **CLI:** The Repository table shows `Installation seed` in the `ORIGIN` column. YAML output includes the annotation.
* **Web console:** The Repository list and details show a **Preconfigured** badge, and the details page shows **Origin: Preconfigured**.

### Seeding and device delivery

Seeding creates a Repository; it does not by itself deliver credentials to devices. Delivery still requires both of these conditions:

* The seeded Repository has `devicePullAccess: true`. Creation and recreation enable it, but an operator can disable it. Startup refresh preserves that choice.
* A device has a discovered pull need for the registry, such as the Red Hat virt-launcher image. Devices without a matching need receive no credentials.

The deployment-level seed setting and the Repository's `devicePullAccess` setting are independent. Disabling seed management does not change existing Repositories or their delivery settings.

## Configuring seeding on Kubernetes and OpenShift

Configure seeding in the Helm values under `registryCredentials.seed`:

| Value | Description |
| ----- | ----------- |
| `registryCredentials.seed.enabled` | Enables seed management. Default is `false`. |
| `registryCredentials.seed.registries` | Registry endpoints to seed. If omitted, defaults to `["registry.redhat.io"]`. An explicit list replaces the default and must contain at least one entry. |
| `registryCredentials.seed.source` | The credential source. On OpenShift, leave this empty to use the default pull secret. Otherwise, configure exactly one of `secretRef` or `authFile`. |

Each entry in `registries` is a lowercase registry host or IP address with an optional port, without a scheme or path. The worker resolves each entry independently. A missing or unusable credential for one entry does not prevent seeding for the other entries.

### OpenShift pull secret

On OpenShift, if `source` is empty, the chart uses the `openshift-config/pull-secret` Secret and the `.dockerconfigjson` key:

```yaml
registryCredentials:
  seed:
    enabled: true
```

### Explicit Secret source

On other Kubernetes distributions, or to use a different Secret, set `source.secretRef`:

```yaml
registryCredentials:
  seed:
    enabled: true
    registries:
      - registry.redhat.io
      - registry.example.com
    source:
      secretRef:
        namespace: <secret_namespace>
        name: <secret_name>
        key: <secret_key>
```

The Secret must contain a Docker auth document under the specified key. The worker is granted read access to that Secret only.

### Auth file source

To read the credential from a file in the worker container, set `source.authFile`:

```yaml
registryCredentials:
  seed:
    enabled: true
    source:
      authFile: /etc/flightctl/registry-auth/auth.json
```

Mount the file into the worker container at that path. The chart does not create the mount for you.

Apply the values with your normal Helm upgrade process and ensure the worker restarts so it reads the new configuration.

## Configuring seeding on Podman Quadlet

On Quadlet deployments, configure seeding in `/etc/flightctl/service-config.yaml`:

```yaml
registryCredentials:
  seed:
    enabled: true
    registries:
      - registry.redhat.io
      - registry.example.com
```

If you omit `registries`, the default is `registry.redhat.io`. An explicit list replaces the default. Then restart the worker:

```console
sudo systemctl restart flightctl-worker.service
```

Quadlet uses the host's rootful Podman authentication, including configured credential helpers. You do not configure a source in `service-config.yaml`.

When seeding is enabled, only credentials for the allowlisted registries are made available to the worker. A missing credential does not prevent the worker from starting, and other allowlisted registries can still be seeded. When seeding is disabled, no credentials are read.

## Rotating seeded credentials

You can rotate a seeded Repository credential between worker restarts through a normal Repository update. Devices receive the change through the normal reconciliation process.

An enabled worker startup refreshes the seed from the configured source and overwrites manual credential edits when the source contains usable authentication for that registry. To make a rotation persist across restarts, update the source Secret or auth file before restarting the worker.

If the source has no usable credential for a registry, the worker leaves the existing seed unchanged.

## Disabling seeding or removing a seed

Disabling seed management or removing a registry from the allowlist leaves existing Repositories intact. It stops startup refresh and recreation for the affected registry.

To prevent a deleted seed from being recreated:

1. Disable seed management or remove the registry from the allowlist in the deployment configuration.
2. Apply the change and restart the worker.
3. Delete the seeded Repository through the UI, CLI, or API.

Deleting a seed in the UI does not change the deployment configuration. If seed management remains enabled and the source has a usable credential, the next enabled worker startup recreates the seed.

## Troubleshooting

| Symptom | What to check |
| ------- | ------------- |
| No seed is created | Verify `registryCredentials.seed.enabled` is `true`, the source is readable, and the source contains a usable entry whose key exactly matches the allowlisted registry. Check worker logs for sanitized warnings. |
| A Secret source cannot be read | Verify the `secretRef` namespace, name, and key. Verify the worker Role and RoleBinding exist in the Secret namespace and grant `get` on the named Secret. |
| A seed is not refreshed after a source change | Restart the worker. The source is read at startup and during organization-creation handling, not watched continuously. |
| A seed is recreated after deletion | Disable seed management or remove the registry from the allowlist before deleting the Repository. |
| A seed keeps a disabled delivery setting after restart | This is expected. Startup refresh preserves `devicePullAccess`. Creation or recreation enables it. |
| A Repository with the seed name is not updated | Check for a missing or mismatched `flightctl.io/installation-seed` annotation, or a changed registry or path. The worker leaves conflicting resources untouched. |
| Devices do not receive the seeded credential | Verify the seed has `devicePullAccess: true`, the device has a matching pull need, and the agent reports `configResourcesSupported`. See [Delivering registry configuration to devices](../using/delivering-registry-configuration.md). |

## Security considerations

* Only credentials for allowlisted registries are copied into organizations. The full installation pull secret is not copied.
* Seeded Repositories use the existing Repository permissions. Operators and administrators can manage them, and read-only users see masked credentials.
* The seed annotation is server-managed. Ordinary Repository writes cannot add, remove, or change it.
* Seeding does not distribute credentials to every device. Delivery requires an enabled Repository and a matching device pull need.
* Disabling seeding or deleting a seed does not revoke the registry credential. Revoke a compromised credential at the registry.
