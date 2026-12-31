#!/usr/bin/env bash
# Prepare the parts of the disk and of the image bundle that do not depend on the
# flightctl RPMs. They are more than 90% of both, so CI ships them to the test
# jobs while the RPMs are still being built. With E2E_SPLIT_ARTIFACTS=true, the
# later build only produces the rest. combine_agent_artifacts.sh puts both parts
# together.
#
# Requires the image of "build.sh --prebase" with E2E_SPLIT_ARTIFACTS=true.
#
# Output: bin/output/qcow2/prebase.qcow2
#         bin/agent-artifacts/agent-prebase-layers-${OS_ID}.tar.zst
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../../../.." && pwd)"
ARTIFACTS_OUTPUT_DIR="${ARTIFACTS_OUTPUT_DIR:-${ROOT_DIR}/bin/agent-artifacts}"
IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
export OS_ID="${OS_ID:?OS_ID is required}"

"${SCRIPT_DIR}/qcow2.sh" --prepare &
disk_pid=$!
trap 'kill "${disk_pid}" 2>/dev/null || true' EXIT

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

trap - EXIT
wait "${disk_pid}"
