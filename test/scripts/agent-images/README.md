# E2E Agent images

We generate multiple agent images for testing purposes, each with a different
services running, but all connected to our flightctl service for management.

The bootc base image includes `oci-delta` at `/usr/bin/oci-delta`.

This work is performed by the `create_agent_images.sh` script in this
directory.

And can be triggered from the top-level makefile with: `make e2e-agent-images`

The `AGENT_OS_ID` parameter controls which OS flavor to build:

```bash
# Build for default OS (cs9-bootc): bootc base + variants (incl. package) + qcow2 + agent bundle
make e2e-agent-images

# Build for CS10 bootc (agent bundle also includes the package variant)
AGENT_OS_ID=cs10-bootc make e2e-agent-images
```

## Build Process

`make e2e-agent-images` delegates to:

1. **Agent images**: `create_agent_images.sh` → `scripts/build.sh --base` (bootc base), then
   `scripts/build_and_qcow2.sh` (variants including `package`, agent bundle, qcow2)
2. **App images**: `create_application_image.sh`

Bootc `AGENT_OS_ID` values are `cs9-bootc` (default) and `cs10-bootc`. Package-mode is
the `package` variant under `variants/package/` (layered on the bootc base with
`bootc`/`rpm-ostree` removed from PATH so the agent reports `osMode=package`).

## OS Flavors and Tagging

Bootc flavors with dedicated Containerfiles:

- **cs9-bootc** - Based on CentOS Stream 9 bootc (default)
- **cs10-bootc** - Based on CentOS Stream 10 bootc

Package-mode testcontainer image:

- **`package`** variant under `variants/package/` (bootc base; image-OS tools disabled)

### Building Different Flavors

```bash
# Build cs9-bootc base (default, community)
./scripts/build.sh --base

# Build cs10-bootc base (community)
AGENT_OS_ID=cs10-bootc ./scripts/build.sh --base

# Build variants (includes package) against the bootc base for this OS_ID
./scripts/build.sh --variants

# Build Red Hat variants
DISTRO=redhat AGENT_OS_ID=cs9-bootc ./scripts/build.sh --base
DISTRO=redhat AGENT_OS_ID=cs10-bootc ./scripts/build.sh --base
```

### Split artifacts in CI

More than 90% of the disk image and of the agent images bundle does not depend on the flightctl RPMs. The e2e workflow sets `E2E_SPLIT_ARTIFACTS=true` to ship that part to the test jobs while the RPMs are still being built:

| Artifact               | Content                                                        | Needs the RPMs |
|------------------------|----------------------------------------------------------------|----------------|
| `agent-prebase-layers` | The layers of the `prebase` stage                              | No             |
| `agent-prebase-disk`   | A disk with the `prebase` stage installed                      | No             |
| `agent-qcow2-image`    | The blocks of the final disk that differ from the first disk   | Yes            |
| `agent-images-bundle`  | The images, without the layers that were already shipped       | Yes            |

The job uploads each artifact as soon as it is ready, in the order of the table. `test/scripts/combine_agent_artifacts.sh` puts them together. The result has the same content as a local build, which always writes complete files. The summary of the image build job in a workflow run has the commands to download and combine them.

### Image Tagging

Images are tagged with OS flavor identifiers for easy selection:

**Base Images:**
- `quay.io/flightctl/flightctl-device:base-cs9-bootc-${TAG}` (canonical)
- `quay.io/flightctl/flightctl-device:base-cs10-bootc-${TAG}` (canonical)
- `quay.io/flightctl/flightctl-device:base` (latest flavor)
- `quay.io/flightctl/flightctl-device:base-cs9-bootc`
- `quay.io/flightctl/flightctl-device:base-${TAG}`

**Variant Images:**
- `quay.io/flightctl/flightctl-device:v2-cs9-bootc-${TAG}`
- `quay.io/flightctl/flightctl-device:v2-cs10-bootc-${TAG}`
- `quay.io/flightctl/flightctl-device:v2` (latest flavor)
- `quay.io/flightctl/flightctl-device:v2-cs9-bootc`
- `quay.io/flightctl/flightctl-device:package` / `:package-${OS_ID}` / `:package-${OS_ID}-${TAG}` (package-mode OCI)

This allows selecting specific OS versions in deployment configurations.

## Directory Structure

The build system now uses a modular structure:

```text
agent-images/
├── base/                  # Shared files for base images
├── containerfiles/        # OS flavor-specific Containerfiles
│   ├── cs9-bootc/         # CentOS Stream 9 bootc
│   │   └── Containerfile
│   ├── cs9-bootc-redhat/  # RHEL 9 bootc
│   │   └── Containerfile
│   ├── cs10-bootc/        # CentOS Stream 10 bootc
│   │   └── Containerfile
│   └── cs10-bootc-redhat/ # RHEL 10 bootc
│       └── Containerfile
├── variants/              # Variant-specific files
│   ├── v2/, v3/, ..., v13/  # Layered on bootc base; v13 contains enrollment-hook fixtures
│   └── package/             # Package-mode (bootc base; no image-OS switch)
├── apps/                  # Application images (Containerfile.<app-name>.<version>)
├── common/                # Shared files used by variants/apps
├── scripts/               # Build automation scripts
│   ├── build.sh           # Main build script (base, variants, apps)
│   ├── build_and_qcow2.sh # Orchestrates parallel builds
│   ├── bundle.sh          # Create image bundles
│   ├── qcow2.sh           # Generate QCOW2 disk images
│   ├── export_prebase_layers.sh  # RPM-independent part of the bundle (CI)
│   └── upload-images.sh   # Upload images to registry
├── create_agent_images.sh        # Agent images wrapper
└── create_application_image.sh   # App OCI images
```

The images are built using the `Containerfile` files in the respective directories. For functionality or service deployment changes, update the appropriate `containerfiles/*/Containerfile`, `variants/*/Containerfile`, or create new variants as needed.

## Build Scripts

The `scripts/` directory contains modular build automation:

- **`build.sh`** - Main build script with options: `--prebase` (only the layers that do not need the flightctl RPMs), `--base`, `--variants`, `--apps`
- **`build_and_qcow2.sh`** - Orchestrates bootc variant, bundle, and QCOW2 builds
- **`bundle.sh`** - Creates tar bundles of built images for distribution
- **`qcow2.sh`** - Generates bootable QCOW2 disk images by letting the base image install itself with `bootc install`
- **`export_prebase_layers.sh`** - Writes the part of the bundle that does not need the flightctl RPMs, see [Split artifacts in CI](#split-artifacts-in-ci)
- **`upload-images.sh`** - Uploads image bundles to container registries

Use `./scripts/build.sh --help` for detailed usage and options.

### Image Tagging

Each image is tagged with multiple tags for flexibility:

| Tag Pattern               | Example                                             |
|---------------------------|-----------------------------------------------------|
| `<name>-${OS_ID}-${TAG}`  | `quay.io/flightctl/flightctl-device:base-cs9-bootc-v0.5.0` |
| `<name>`                  | `quay.io/flightctl/flightctl-device:base`           |
| `<name>-${OS_ID}`         | `quay.io/flightctl/flightctl-device:base-cs9-bootc` |
| `<name>-${TAG}`           | `quay.io/flightctl/flightctl-device:base-v0.5.0`    |

Where `<name>` is `base`, `v2`, `v3`, …, or `package`.

### Build Outputs

| Name    | QCOW2 Image                      | Container Image Tags                        |
|---------|----------------------------------|---------------------------------------------|
| base    | `bin/output/qcow2/disk.qcow2`    | `base`, `base-${OS_ID}`, `base-${TAG}`, `base-${OS_ID}-${TAG}` |
| v2      | N/A                              | `v2`, `v2-${OS_ID}`, `v2-${TAG}`, `v2-${OS_ID}-${TAG}` |
| v3      | N/A                              | `v3`, `v3-${OS_ID}`, `v3-${TAG}`, `v3-${OS_ID}-${TAG}` |
| package | N/A                              | `package`, `package-${OS_ID}`, `package-${TAG}`, `package-${OS_ID}-${TAG}` |

> **Note:** The container storage of the disk image already has the layers that all images share, as `localhost/flightctl-e2e-layers`. The agent pulls every OS image with podman before it switches to it, and would otherwise download the complete image for each update.

> **Note:** `qcow2.sh` writes the disk image to `bin/output/agent-qcow2-${OS_ID}/qcow2/disk.qcow2`.
> When using `create_agent_images.sh` for bootc flavors, the image is moved to `bin/output/qcow2/disk.qcow2`.
> The `package` variant is included in `bin/agent-artifacts/agent-images-bundle-${AGENT_OS_ID}.tar`.

### Local Usage and Registry Remapping

Images are built locally with the default repository prefix `quay.io/flightctl/flightctl-device`
(configurable via `IMAGE_REPO`). For e2e testing, images are typically uploaded to a local
registry and the `quay.io/flightctl` prefix is remapped to the local registry address.

To configure registry remapping in a QCOW2 image, use `inject_agent_files_into_qcow.sh`:

```bash
./test/scripts/inject_agent_files_into_qcow.sh --registry-address <host>:5000
```

This creates a containers registry config at `/etc/containers/registries.conf.d/flightctl-remap.conf`
that remaps `quay.io/flightctl` to the local registry:

```toml
[[registry]]
prefix = "quay.io/flightctl"
location = "<host>:5000/flightctl"
```

With this config, when the agent pulls `quay.io/flightctl/flightctl-device:v2`, it will
actually pull from `<host>:5000/flightctl/flightctl-device:v2`.

## Credentials

All images are built with the following credentials:
- user: `user`
- password: `user`

## Image descriptions
### base
This image is the base image for all other images. It contains the following services:
- `flightctl-agent` - The agent service that connects to the flightctl service configured
   with the `test/script/prepare_agent_config.sh` script to be connected to our local
   flightctl service.

The installed flightctl-agent will be either a locally compiled rpm or a downloaded
rpm based on the `FLIGHTCTL_RPM` variable, please see [test-docs](../../README.md) for more information.

It is configured to trust our locally generated CA created in `test/scripts/create_e2e_certs.sh`

### v2
This image builds on top of the base image, and adds the following services, useful
to test agent reporting of systemd services:
 * test-e2e-dummy which just runs a sleep 3600 for 1h
 * test-e2e-crashing which runs /bin/false and attempts restart every few minutes

### v3
This image builds on top of the base image, and adds the following services, useful
 * test-e2e-another-dummy which just runs a sleep 3600 for 1h
