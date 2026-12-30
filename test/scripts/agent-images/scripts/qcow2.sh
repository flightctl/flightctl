#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "$SCRIPT_DIR/../../../.." && pwd)"
BIB_IMAGE="ghcr.io/osbuild/bootc-image-builder:v93.0.0"

# Only fetch the image builder, for callers that can do so ahead of the build.
if [ "${1:-}" = "--pull" ]; then
    sudo podman pull "${BIB_IMAGE}"
    exit 0
fi

OS_ID="${OS_ID:?OS_ID is required}"
OUTPUT_DIR="${OUTPUT_DIR:-${ROOT_DIR}/bin/output/agent-qcow2-${OS_ID}}"

TAG="${TAG:-$(${ROOT_DIR}/hack/current-version)}"
IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
BASE_IMAGE="${IMAGE_REPO}:base-${OS_ID}-${TAG}"

mkdir -p "${OUTPUT_DIR}"
mkdir -p "${ROOT_DIR}/dnf-cache" "${ROOT_DIR}/osbuild-cache"

echo -e "\033[32mProducing qcow2 image for ${BASE_IMAGE}, writing to ${OUTPUT_DIR}\033[m"

# bootc-image-builder infers the root filesystem type from the source image's
# distro. The centos-bootc images carry that default, but Fedora bootc images do
# not, so BIB aborts on them with "failed to initialize bootc distro: missing
# required info: DefaultRootFs". Callers that build a Fedora flavor (the WiFi
# onboarding image) set ROOTFS to pass an explicit --rootfs; cs9/cs10 leave it
# unset and keep BIB's inferred default.
BIB_EXTRA_ARGS=()
if [ -n "${ROOTFS:-}" ]; then
    BIB_EXTRA_ARGS+=(--rootfs "${ROOTFS}")
fi

# BIB's qcow2 writer spends about 35 seconds compressing with zlib. Let it
# write raw instead and compress once with zstd, which is much faster and
# produces a same-size image that QEMU reads natively.
BIB_TYPE=qcow2
if [ "${QCOW2_COMPRESSION_TYPE:-zstd}" = "zstd" ]; then
    BIB_TYPE=raw
fi

# The builder installs the image to a disk image in its store, converts that to
# qcow2 there and flushes in between. With enough memory, BIB_STORE_TMPFS_SIZE
# (for example "10g") avoids the disk for all of it.
if [ -n "${BIB_STORE_TMPFS_SIZE:-}" ]; then
    BIB_STORE_ARGS=(--tmpfs "/store:rw,exec,suid,dev,size=${BIB_STORE_TMPFS_SIZE}")
else
    BIB_STORE_ARGS=()
fi

sudo podman run --rm \
                -it \
                --privileged \
                --pull=newer \
                --security-opt label=type:unconfined_t \
                -v "${OUTPUT_DIR}":/output \
                -v "${ROOT_DIR}"/dnf-cache:/var/cache/dnf:Z \
                -v "${ROOT_DIR}"/osbuild-cache:/var/cache/osbuild:Z \
                -v /var/lib/containers/storage:/var/lib/containers/storage \
                "${BIB_STORE_ARGS[@]}" \
                "${BIB_IMAGE}" \
                build \
                --type "${BIB_TYPE}" \
                "${BIB_EXTRA_ARGS[@]}" \
                "${BASE_IMAGE}"

if [ "${BIB_TYPE}" = "raw" ]; then
    mkdir -p "${OUTPUT_DIR}/qcow2"
    sudo podman run --rm \
        --entrypoint qemu-img \
        -v "${OUTPUT_DIR}:/output:Z" \
        "${BIB_IMAGE}" \
        convert -f raw -O qcow2 -c -o compression_type=zstd \
        /output/image/disk.raw /output/qcow2/disk.qcow2
    sudo rm -f "${OUTPUT_DIR}/image/disk.raw"
fi

sudo chown -R "${USER}:$(id -gn ${USER})" "${OUTPUT_DIR}"

echo -e "\033[32mqcow2 image created at ${OUTPUT_DIR}/qcow2/disk.qcow2\033[m"

ls -lh "${OUTPUT_DIR}"




