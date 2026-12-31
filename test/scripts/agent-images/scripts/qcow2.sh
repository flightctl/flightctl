#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "$SCRIPT_DIR/../../../.." && pwd)"
# Only used for the qemu-img that it contains.
QEMU_IMG_IMAGE="ghcr.io/osbuild/bootc-image-builder:v93.0.0"

# Only fetch the image with qemu-img, for callers that can do so ahead of the build.
# It comes from the test image mirror when it is in images.lock.
if [ "${1:-}" = "--pull" ]; then
    sudo -E "${ROOT_DIR}/test/scripts/test_images.sh" pull podman "${QEMU_IMG_IMAGE}"
    exit 0
fi

OS_ID="${OS_ID:?OS_ID is required}"
OUTPUT_DIR="${OUTPUT_DIR:-${ROOT_DIR}/bin/output/agent-qcow2-${OS_ID}}"

TAG="${TAG:-$(${ROOT_DIR}/hack/current-version)}"
IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
BASE_IMAGE="${IMAGE_REPO}:base-${OS_ID}-${TAG}"

# The root filesystem of the centos-bootc images. Callers that need another one
# (the WiFi onboarding image) set ROOTFS.
ROOTFS="${ROOTFS:-xfs}"

mkdir -p "${OUTPUT_DIR}/qcow2"

echo -e "\033[32mProducing qcow2 image for ${BASE_IMAGE}, writing to ${OUTPUT_DIR}\033[m"

# Let the image install itself. bootc-image-builder does the same, but first
# copies the image into a build root of its own, and copies the finished disk
# once more. The partitions are the ones that it creates.
#
# bootc requires this access to the host: it finds the image in the container
# storage through the mounts of process 1 (--pid=host), and the partitions of
# the loop device appear in the /dev of the host. bootc-image-builder was also
# privileged. The container only runs the image that was just built.
sudo podman run --rm -i \
                --privileged \
                --pid=host \
                --pull=never \
                --security-opt label=type:unconfined_t \
                -v /dev:/dev \
                -v /var/lib/containers:/var/lib/containers \
                -v "${OUTPUT_DIR}":/output \
                --entrypoint /bin/bash \
                "${BASE_IMAGE}" \
                -s -- "${ROOTFS}" <<'EOF'
set -euo pipefail
rootfs="$1"
raw=/output/image/disk.raw
target=/run/target

mkdir -p "$(dirname "${raw}")"
rm -f "${raw}"
truncate -s 10G "${raw}"
# BIOS boot, EFI system, /boot and the root filesystem.
sfdisk --quiet "${raw}" <<'LAYOUT'
label: gpt
start=2048, size=2048, bootable, type=21686148-6449-6E6F-744E-656564454649
size=1026048, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B
size=2097152, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
LAYOUT

loop="$(losetup --find --show --partscan "${raw}")"
trap 'umount -R "${target}" 2>/dev/null || true; losetup -d "${loop}"' EXIT
# udev reads the partition table again after losetup closes the device, and the
# partitions disappear for a moment. It leaves a locked device alone, so hold a
# lock until they are mounted.
exec 9< "${loop}"
flock 9
for ((i = 0; i < 50; i++)); do
    if partx --update "${loop}" && [[ -b "${loop}p2" && -b "${loop}p3" && -b "${loop}p4" ]]; then
        break
    fi
    sleep 0.2
done
mkfs.vfat -n EFI-SYSTEM "${loop}p2"
"mkfs.${rootfs}" -q -L boot "${loop}p3"
"mkfs.${rootfs}" -q -L root "${loop}p4"
mkdir -p "${target}"
mount "${loop}p4" "${target}"
mkdir "${target}/boot"
mount "${loop}p3" "${target}/boot"
mkdir "${target}/boot/efi"
mount "${loop}p2" "${target}/boot/efi"
exec 9<&-

# stdin is the rest of this script.
bootc install to-filesystem --generic-image --skip-fetch-check \
    --karg rw --karg console=tty0 --karg console=ttyS0 "${target}" < /dev/null
EOF

# Compressing with zstd is much faster than with zlib and gives the same size.
sudo podman run --rm \
    --entrypoint qemu-img \
    -v "${OUTPUT_DIR}:/output:Z" \
    "${QEMU_IMG_IMAGE}" \
    convert -f raw -O qcow2 -c -o "compression_type=${QCOW2_COMPRESSION_TYPE:-zstd}" -W -m 16 \
    /output/image/disk.raw /output/qcow2/disk.qcow2
sudo rm -f "${OUTPUT_DIR}/image/disk.raw"

sudo chown -R "${USER}:$(id -gn ${USER})" "${OUTPUT_DIR}"

echo -e "\033[32mqcow2 image created at ${OUTPUT_DIR}/qcow2/disk.qcow2\033[m"

ls -lh "${OUTPUT_DIR}"




