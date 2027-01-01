#!/usr/bin/env bash
# Write the layers of the device images that do not depend on the flightctl RPMs.
# They are more than 90% of the bundle, so CI ships them to the test jobs while
# the RPMs are still being built. With E2E_SPLIT_ARTIFACTS=true, the bundle then
# only has the rest. combine_agent_artifacts.sh puts both parts together.
#
# Has to run as the background step agent-prebase-layers, after
# "build.sh --prebase" with E2E_SPLIT_ARTIFACTS=true. "qcow2.sh --prepare" does
# the same for the disk.
#
# Output: bin/agent-artifacts/agent-prebase-layers-${OS_ID}.tar.zst
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../../../.." && pwd)"
ARTIFACTS_OUTPUT_DIR="${ARTIFACTS_OUTPUT_DIR:-${ROOT_DIR}/bin/agent-artifacts}"
IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
OS_ID="${OS_ID:?OS_ID is required}"

# create_bundle in build_and_qcow2.sh continues with this layout.
layout="${ARTIFACTS_OUTPUT_DIR}/prebase-${OS_ID}/oci"
rm -rf "${layout}"
mkdir -p "${layout}"
sudo skopeo copy --preserve-digests \
    "containers-storage:${IMAGE_REPO}:prebase-${OS_ID}" "oci:${layout}:prebase"
sudo chown -R "$(id -un):$(id -gn)" "${layout}"
# Only the blobs: the index is that of the complete bundle.
tar -C "$(dirname "${layout}")" -cf - oci/blobs |
    zstd -q -f -T0 -3 -o "${ARTIFACTS_OUTPUT_DIR}/agent-prebase-layers-${OS_ID}.tar.zst"
ls -lh "${ARTIFACTS_OUTPUT_DIR}/agent-prebase-layers-${OS_ID}.tar.zst"
