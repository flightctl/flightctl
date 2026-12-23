# Delivering registry configuration to devices

OCI Repositories can supply registry authentication, certificate authority (CA) trust, and transport settings to devices. When you enable device delivery on a Repository, Flight Control selects the settings each device needs and delivers them with the device's rendered configuration. The agent writes the native files required by Podman, bootc, Helm, and the container runtime, so you do not have to place and maintain `auth.json` files on devices as the primary method for private registry access.

Device delivery is disabled by default. You enable it separately for each Repository, for both Read and ReadWrite access modes.

## What device delivery covers

Device delivery applies to:

* Container, inline Compose and Quadlet, and virtual machine application images and image volumes.
* OCI Helm chart downloads.
* OS images and OS deltas.
* Application and OS OCI deltas at the registry endpoint that hosts the delta, including Helm workload images referenced by OCI delta hints.

Device delivery does not cover the following references:

* Images referenced inside OCI-packaged Quadlet and Compose applications.
* Images discovered by rendering Helm chart templates, unless they are included in OCI delta hints.
* Registry mirrors configured locally on devices, for example in `registries.conf`.

For private pulls that delivery does not cover, add an `auth.json` file through device or fleet configuration. Per-application Repository hints and credential-supplier preferences are not supported.

For other manual configuration, see [Using image pull secrets](managing-devices.md#using-image-pull-secrets).

## Enabling device delivery

The device must run Flight Control agent 1.5 or later and report `status.systemInfo.configResourcesSupported: true`. See [Agent capability requirements](#agent-capability-requirements).

Set `spec.devicePullAccess` to `true` in the Repository manifest:

```yaml
apiVersion: flightctl.io/v1beta1
kind: Repository
metadata:
  name: private-registry
spec:
  type: oci
  registry: registry.example.com
  accessMode: Read
  devicePullAccess: true
  ociAuth:
    authType: docker
    username: <registry_username>
    password: <registry_token>
```

Apply the manifest:

```console
flightctl apply -f repository.yaml
```

You can also enable delivery with `flightctl edit repository private-registry` or through the API. The existing `get`, `edit`, and `apply` commands expose the field. There are no separate credential commands.

If `devicePullAccess` is omitted or `false`, the Repository does not deliver settings to devices. This applies to both Read and ReadWrite Repositories. Existing Repositories remain disabled until you explicitly enable them. Enabling delivery does not change the permissions of the configured credential or the service-side use of the Repository.

> [!IMPORTANT]
> Device delivery is organization-wide. Every device that needs the matching registry path can receive the Repository's credentials, CA trust, and transport settings. Use Read access and narrow path scopes when possible, especially for credentials that can push images. The access mode describes intended use; it does not verify the token's actual registry permissions.

## How settings are selected

Flight Control matches a Repository to an image reference by registry endpoint and path. The path is the Repository's `repository` or `namespace` value, compared one component at a time. The most-specific matching scope supplies the settings.

At the most-specific matching scope:

* Only Repositories with `devicePullAccess: true` contribute settings. Disabled peers do not block enabled peers.
* If every Repository at that scope is disabled, the device receives no settings for the path and does not fall back to a broader scope. Use this behavior to prevent a path from inheriting registry-wide settings.
* Among enabled Repositories with credentials, Read access takes precedence over ReadWrite access. An anonymous Read Repository is not a credential candidate, so it does not suppress an authenticated ReadWrite Repository. If more than one credential-bearing Repository remains, rendering fails with an ambiguity error that names the Repositories, even when the credentials are identical.
* If the matching Repositories have no credentials, the device receives no authentication, but applicable CA trust and transport settings still apply.
* If no Repository matches, no settings are delivered. The pull uses configuration already on the device and fails through the existing client behavior if authentication is required.

CA trust and transport are composed per registry endpoint, independently of the credential supplier:

* Flight Control combines CA certificates from all applicable enabled Repositories into one bundle with duplicates removed. Trust applies to the whole endpoint, but a path blocked for credential delivery receives that trust only when another allowed need on the same endpoint publishes the configuration.
* An omitted `scheme` means `https`, and an omitted `skipServerVerification` means `false`. Conflicting values among enabled Repositories for the same endpoint fail rendering.
* For containers/image consumers, `skipServerVerification: true` or `scheme: http` maps to `insecure = true`. This permits unverified HTTPS and can fall back to plain HTTP, even when the Repository uses `scheme: https`. Other clients use their own scheme and verification controls. Verified HTTPS remains the default.

Helm chart credentials are keyed by registry host, so only registry-wide Repositories can authenticate chart pulls. A Repository with a `namespace` or `repository` path never supplies chart credentials. Images used by charts follow the normal image matching rules.

## Generated files and overrides

The agent writes the following files:

| Pull context | Generated destination | Notes |
| ------------ | --------------------- | ----- |
| Container, Compose, Quadlet, and VM | `.config/containers/auth.json` in the execution user's home directory | Mode `0600`, owned by the execution user. |
| OS images and deltas | `/etc/ostree/auth.json` | Mode `0600`. CA and transport settings are staged for the existing Podman and Skopeo downloads. |
| Helm charts | `/root/.config/helm/registry/config.json` | Contains registry-wide chart credentials only. |
| Helm workload images on CRI-O | `/etc/containers/certs.d/<host[:port]>/ca.crt` and `/etc/containers/registries.conf.d/90-flightctl.conf` | The policy aggregate contains generated `insecure = true` entries. The main `registries.conf` is not modified. |
| Helm workload images on containerd | `/etc/containerd/flightctl-certs.d/<host[:port]>/hosts.toml` and `ca.crt` | The agent writes files only under this dedicated root. |

Native CA and policy files are written only when an endpoint requires them. Credential-only endpoints use the generated auth file or per-request CRI credentials without native trust files.

For container pulls, the agent creates one auth file per execution account. If a named user does not exist on the device, preparation fails. The agent does not fall back to another user. On image-mode systems, trusted home-directory links such as `/root` to `/var/roothome` are supported. The agent removes entries and files when their last consumer no longer needs them.

### Authored files

Files supplied through Device or Fleet configuration providers are called authored files. An authored file at a generated destination takes precedence over the generated output. Authored files can come from inline, Git, or HTTP configuration providers.

* **Container authentication:** The agent checks `.config/containers/auth.json` first, then `.docker/config.json`, in the execution user's home. The selected file replaces generated authentication for that account only. The agent uses it as-is, without merging entries or falling back to generated credentials, even if it is stale or incomplete.
* **OS authentication:** An authored `/etc/ostree/auth.json` replaces generated OS authentication without merging or fallback. Delivered CA trust and transport settings still apply.
* **Helm chart authentication:** An authored `/root/.config/helm/registry/config.json` or `/root/.config/containers/auth.json` replaces generated chart authentication for the whole Helm chart context. If both are authored, the Helm registry file wins. Generated workload-image credentials are not used as a fallback for chart pulls.
* **Registry policy:** Any authored `/etc/containers/registries.conf` file, or a file directly matching `/etc/containers/registries.conf.d/*.conf`, suppresses the entire generated `90-flightctl.conf` aggregate. This applies even when the authored file covers only one registry. Generated authentication and CA files are unaffected. Generation resumes after the last authored policy file is removed.

Files that exist only on disk, such as image-provided or externally edited files, do not receive the same protection. Normal writes and cleanup can overwrite or remove them.

## Update behavior and shared runtime effects

Registry files follow the existing device update lifecycle. Preparation can install CRI-O or containerd registry files before update approval, so they can affect concurrent pulls through the shared runtime, including pulls for workloads that are not part of the update. Unrelated configuration still waits for update approval.

## OS image updates and deltas

OS image downloads use delivered authentication, CA trust, and transport settings. The agent generates `/etc/ostree/auth.json` for these downloads. OS delta artifacts use the settings for their own registry endpoint, including when the delta is hosted separately from the target image. If the agent falls back to a full image pull, it uses the target image's settings.

An authored `/etc/ostree/auth.json` overrides generated OS authentication. Delivered trust and transport settings still apply. The existing OS staging, switching, and activation lifecycle is unchanged.

## Helm workload images and CRI runtime setup

Chart credentials do not authenticate workload images, and generated workload-image credentials are not a fallback for chart pulls. For Helm workload images, the agent supplies credentials with each CRI pull request. It detects the runtime from the configured CRI endpoint, the same endpoint used by `crictl`. If the runtime cannot be detected and native settings are required, Helm image preparation fails with an ordinary configuration error. Credentials-only delivery does not require runtime detection.

### CRI-O

CRI-O uses the containers/image locations also used by Podman and Skopeo:

* CA certificates: `/etc/containers/certs.d/<host[:port]>/ca.crt`
* Registry policy: `/etc/containers/registries.conf.d/90-flightctl.conf`

The policy aggregate contains all generated `insecure = true` entries. Because these locations are shared, the generated policy and certificates can affect other containers/image consumers on the device. The main `/etc/containers/registries.conf` is never modified. An authored registry policy file suppresses the whole aggregate, as described in [Authored files](#authored-files).

After a policy change, deletion, or rollback restoration, the agent requests a best-effort CRI-O reload before required pulls. The agent does not wait for the reload to complete. A failed or delayed reload is logged, and the subsequent pulls determine whether preparation succeeds. Existing clients can continue using cached policy, including after rollback. A CRI-O reload also applies unrelated CRI-O configuration supported by SIGHUP. CA-only changes need no reload because new clients read the certificate directory.

### containerd

The agent writes `hosts.toml` and any referenced CA certificate under:

```text
/etc/containerd/flightctl-certs.d/<host[:port]>/
```

This dedicated root is separate from `/etc/containerd/certs.d`. Flight Control does not edit the containerd daemon configuration or restart containerd. Configure containerd to read the managed root, including any version-specific imports and ordering. For a single root, set `config_path` in the CRI registry configuration. For example, with containerd version 2:

```toml
version = 3
[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/flightctl-certs.d"
```

For containerd version 1, use the corresponding `io.containerd.grpc.v1.cri` plugin path. Restart containerd after changing its configuration. Once the root is active, updates to files inside it do not require another restart.

A missing or shadowed root causes ordinary image pull failures. The agent does not merge generated files with other containerd registry roots.

### Helm chart dependencies

Publish charts with their dependencies vendored. The agent still runs the existing Helm dependency-update step, and dependency errors remain visible. Transport settings for the direct chart pull are not applied to dependency downloads, and mixed-registry dependency transport is not adapted.

Explicit HTTPS verification skip requires Helm 3.12 or later. Explicit plain HTTP requires Helm 3.13 or later. Ordinary OCI chart pulls require Helm 3.8 or later.

## Rotating, withdrawing, and revoking credentials

### Rotating credentials or CA certificates

Update the Repository with the new credential or CA certificate. Flight Control queues rendering for devices with a known pull need on the affected registry endpoint. Devices reconcile without workload edits, subject to connectivity and the configured download and update policies. There is no separate delivery-time guarantee.

Rotation does not reinstall applications, restart workloads, or force a pull when the image is already cached. The agent uses refreshed settings for subsequent pulls that need them.

If the rendered output is unchanged, Flight Control does not publish a new rendered version. If a device misses an update, a later Repository change on the affected endpoint or normal device reconciliation can refresh it. Creating an enabled Repository that matches a previously unmet need can recover devices without workload edits.

Automatic refresh covers references visible to normal rendering, including direct image references, inline Compose and Quadlet definitions, image volumes, VM launcher images, and OCI delta references resolved by the existing flow. It does not inspect downloaded application packages. Helm chart templates are rendered only to resolve OCI delta hints, not to discover general workload image references.

### Withdrawing delivered credentials

Replacement and removal of delivered settings require a successful, coherent render. If rendering fails, even because of an unrelated configuration error, the device keeps the last successful payload and rendered version, including its credentials. This retention can continue indefinitely until you repair the error. The next successful render replaces or removes the managed settings through normal reconciliation.

Deleting or disabling a Repository does not revoke its registry token, and it does not erase saved rendered or rollback history. For a compromised credential, revoke the token at the registry first, then update or delete the Repository. Saved rendered and rollback history can still contain the old credential.

Settings that other workloads still need remain on the device. Authored desired files are preserved during cleanup.

## Agent capability requirements

The agent reports support through `status.systemInfo.configResourcesSupported`. The service requires this support before it publishes generated registry configuration or removes previously generated configuration. If the agent does not report support, the device is held with an `AgentCompatible=False` condition, reason `UnsupportedCapabilities`, and a message that identifies the missing capability. The last successful rendered version remains in place, and the device is excluded from rollout busy and batch completion counts.

While the device is held, no rendered changes are delivered, including authored-file changes. Devices with no registry configuration to publish or remove are not held. For an unsupported agent, decommissioning revisions are still delivered with registry resources removed. When you upgrade an agent and it reports support, Flight Control re-renders the device and publishes a fresh rendered version so the agent receives the complete payload.

## Troubleshooting

Start with the Repository and the device status:

```console
flightctl get repository <repository_name> -o yaml
```

```console
flightctl get device <device_name> -o yaml
```

Check the following:

| Symptom | What to check |
| ------- | ------------- |
| Private pulls fail with an authentication error | Verify that the Repository has `devicePullAccess: true`, that its registry and path match the image, and that the agent reports `configResourcesSupported`. Check whether a more-specific disabled Repository is blocking fallback. |
| `AgentCompatible=False`, reason `UnsupportedCapabilities` | Upgrade the agent to a version that supports registry configuration resources. Held devices receive no rendered changes, including authored-file changes. Devices with no registry configuration to publish or remove are not held. For an unsupported agent, decommissioning revisions are still delivered with registry resources removed. |
| `SpecValid=False`, reason `Invalid`, with an ambiguity message | Two or more credential-bearing Repositories remain at the same most-specific scope after Read-over-ReadWrite precedence. Remove or change one of the named Repositories. |
| `SpecValid=False`, reason `Invalid`, with a transport conflict | Align `scheme` and `skipServerVerification` across all enabled Repositories for the named endpoint. |
| No generated settings for an image | Verify the image reference is in the supported scope. Check for a disabled most-specific scope, an authored override, or a locally configured mirror that Flight Control cannot see. |
| Helm chart pull fails | Verify a registry-wide Repository supplies chart credentials. Check for an authored Helm registry file or root container auth that overrides generated credentials. Verify chart dependencies are vendored. |
| Helm workload image pull fails on containerd | Verify containerd reads `/etc/containerd/flightctl-certs.d`, the directory is not shadowed, and the runtime is detected from the configured CRI endpoint. |
| CRI-O uses old policy after a change | Check the agent log for reload failures and retry the pull. A delayed or failed reload can leave cached policy active until a later successful reload. |
| Generated auth file is missing for a non-root workload | Verify the `runAs` or Compose user exists on the device, has a writable home directory, and that the home path is not an untrusted symbolic link. |

`configResources` is generated by the service and cannot be authored in Device or Fleet specifications. To inspect it, use:

```console
flightctl get device <device_name> -o yaml --rendered
```

Access to the rendered device requires the `GetRenderedDevice` permission. Rendered output can contain credentials, while Repository credentials remain masked in Repository API responses.

On the device, inspect the generated files listed in [Generated files and overrides](#generated-files-and-overrides). The agent journal also reports preparation, account, runtime, and pull errors.
