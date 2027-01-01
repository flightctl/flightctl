#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "$SCRIPT_DIR/../../../.." && pwd)"
# Only used for the qemu-img that it contains.
QEMU_IMG_IMAGE="ghcr.io/osbuild/bootc-image-builder:v93.0.0"

# CI builds the disk in two steps, because most of it does not depend on the
# flightctl RPMs that take minutes to build:
#
#   qcow2.sh --prepare  installs the image without the RPMs, and writes the disk
#                       to bin/output/qcow2/prebase.qcow2. Has to run as the
#                       background step agent-prebase-disk.
#   qcow2.sh            with E2E_SPLIT_ARTIFACTS=true, updates that disk to the
#                       final image as soon as it is installed. The result,
#                       bin/output/qcow2/disk.qcow2, only has the difference,
#                       with prebase.qcow2 as its backing file.
#                       combine_agent_artifacts.sh puts them together.
#
# Otherwise this script writes the complete disk.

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
# Whether the container storage of the device has the layers of its image.
STORE_LAYERS="${STORE_LAYERS:-true}"

PREBASE_IMAGE="${IMAGE_REPO}:prebase-${OS_ID}"
PREBASE_QCOW2="${ROOT_DIR}/bin/output/qcow2/prebase.qcow2"

mkdir -p "${OUTPUT_DIR}/image" "${OUTPUT_DIR}/qcow2"

# write_disk install|update <image> <disk>: write a new raw disk, or update one
# that a block device has. The disk is an absolute path in the container, which
# has the output directory as /output.
#
# Let the image install itself. bootc-image-builder does the same, but first
# copies the image into a build root of its own, and copies the finished disk
# once more. The partitions are the ones that it creates.
#
# bootc requires this access to the host: it finds the image in the container
# storage through the mounts of process 1 (--pid=host), and the partitions of
# the loop device appear in the /dev of the host. bootc-image-builder was also
# privileged. The container only runs the image that was just built.
write_disk() {
    sudo podman run --rm -i \
                    --privileged \
                    --pid=host \
                    --pull=never \
                    --security-opt label=type:unconfined_t \
                    -v /dev:/dev \
                    -v /var/lib/containers:/var/lib/containers \
                    -v "${OUTPUT_DIR}":/output \
                    --entrypoint /bin/bash \
                    "$2" \
                    -s -- "$1" "$2" "$3" "${ROOTFS}" "${STORE_LAYERS}" <<'EOF'
set -euo pipefail
mode="$1"
image="$2"
disk="$3"
rootfs="$4"
store_layers="$5"
target=/run/target

if [[ "${mode}" == install ]]; then
    rm -f "${disk}"
    # Large enough for the tests that need a disk that is mostly empty.
    truncate -s 24G "${disk}"
    # BIOS boot, EFI system, /boot and the root filesystem.
    sfdisk --quiet "${disk}" <<'LAYOUT'
label: gpt
start=2048, size=2048, bootable, type=21686148-6449-6E6F-744E-656564454649
size=1026048, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B
size=2097152, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
LAYOUT
fi

loop="$(losetup --find --show --partscan "${disk}")"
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
if [[ "${mode}" == install ]]; then
    mkfs.vfat -n EFI-SYSTEM "${loop}p2"
    "mkfs.${rootfs}" -q -L boot "${loop}p3"
    "mkfs.${rootfs}" -q -L root "${loop}p4"
fi
mkdir -p "${target}"
# Do not ship what gets deleted.
mount -o discard "${loop}p4" "${target}"
mkdir -p "${target}/boot"
mount -o discard "${loop}p3" "${target}/boot"
mkdir -p "${target}/boot/efi"
mount "${loop}p2" "${target}/boot/efi"
exec 9<&-

stateroot="${target}/ostree/deploy/default"
var="${stateroot}/var"

# stdin is the rest of this script, so no command may read it.
if [[ "${mode}" == install ]]; then
    bootc install to-filesystem --generic-image --skip-fetch-check --skip-finalize \
        --karg rw --karg console=tty0 --karg console=ttyS0 "${target}" < /dev/null

    # For an OS update, the agent first pulls the complete image with podman. The
    # images of the tests share almost all layers, so have them in the storage
    # of the device, as if it had pulled an image before. The name is one that
    # no test uses: the agent still has to pull every image that it is given.
    if [[ "${store_layers}" == true ]]; then
        storage="${var}/lib/containers/storage"
        skopeo copy -q "containers-storage:${image}" \
            "containers-storage:[overlay@${storage}+/run/layers]localhost/flightctl-e2e-layers:latest" < /dev/null
        # Podman records its network backend here when it is used for the first
        # time. With images but without this record it takes the storage for that
        # of an old version, and uses CNI.
        printf netavark > "${storage}/defaultNetworkBackend"
        chmod 755 "${var}/lib/containers"
        # The labels that podman would have given them. setfiles reads the policy
        # of the image, but does not work when that of the host has fewer types.
        chcon -Rh system_u:object_r:container_var_lib_t:s0 "${var}/lib/containers"
        chcon -Rh system_u:object_r:container_ro_file_t:s0 "${storage}"/overlay{,-images,-layers}
    fi
    exit
fi

# Deploy the image next to the one on the disk, as an update of a running system
# does, and then remove the old one. Only layers that the disk does not have are
# copied. The kernel arguments are kept.
bootc=/usr/bin/bootc
if grep -qw selinuxfs /proc/filesystems; then
    # The policy of the host does not know all labels of the image, and only
    # lets an installer write them. "bootc install" does the same for itself.
    bootc=/output/image/bootc
    cp /usr/bin/bootc "${bootc}"
    chcon system_u:object_r:install_exec_t:s0 "${bootc}"
fi
repo="${target}/ostree/repo"
# ostree only fills an empty /var with the files of the image. Nothing has booted
# from this disk, so remove those of the old image, to get the files of this one.
# Only keep the container storage, which is not from the image.
mv "${var}/lib/containers" "${target}/containers"
find "${var}" -mindepth 1 -delete
old="$("${bootc}" internals ostree-ext container image list --repo "${repo}" < /dev/null)"
"${bootc}" internals ostree-ext container image deploy --sysroot "${target}" --stateroot default \
    --imgref "ostree-unverified-image:containers-storage:${image}" \
    --target-imgref "ostree-unverified-image:docker://${image}" < /dev/null
ostree admin undeploy --sysroot="${target}" 1 < /dev/null
# To keep the changes in /etc, ostree has also compiled the SELinux policy again.
# There are no changes, so use the policy of the image.
for etc in "${stateroot}"/deploy/*/etc; do
    rm -rf "${etc}/selinux"
    cp -a "${etc%/etc}/usr/etc/selinux" "${etc}/selinux"
done
# shellcheck disable=SC2086
"${bootc}" internals ostree-ext container image remove --repo "${repo}" ${old} < /dev/null
ostree admin cleanup --sysroot="${target}" < /dev/null
rm -f /output/image/bootc
mv -T "${target}/containers" "${var}/lib/containers"
EOF
}

# The disk only has to reach another process of this host, so do not flush it.
qemu_img() {
    sudo podman run --rm \
        --entrypoint qemu-img \
        -v "${OUTPUT_DIR}:/output:z" \
        "${QEMU_IMG_IMAGE}" "$@"
}

# update_overlay <image> <name>: update the disk in image/<name>.qcow2. The kernel
# sees it as a block device, and QEMU only stores what gets written, next to the
# unchanged disk that is the backing file.
update_overlay() {
    local container="qcow2-overlay-${OS_ID}" device=""
    sudo modprobe nbd
    for device in /sys/block/nbd*; do
        [[ -e "${device}/pid" ]] || break
    done
    device="/dev/${device##*/}"
    # Without --verbose, qemu-nbd moves to the background and the container ends.
    sudo podman run --rm -d --name "${container}" \
        --cap-add SYS_ADMIN \
        --device "${device}" \
        --security-opt label=type:unconfined_t \
        --entrypoint qemu-nbd \
        -v "${OUTPUT_DIR}:/output" \
        "${QEMU_IMG_IMAGE}" \
        --verbose --connect="${device}" --cache=unsafe --discard=unmap --format=qcow2 "/output/image/$2.qcow2" > /dev/null
    until [[ "$(cat "/sys/block/${device##*/}/size")" != 0 ]]; do
        if ! sudo podman container exists "${container}"; then
            echo "qemu-nbd did not start" >&2
            return 1
        fi
        sleep 0.1
    done
    local result=0
    write_disk update "$1" "${device}" || result=$?
    sudo blockdev --flushbufs "${device}" || result=$?
    # The server ends after the last block is in the file.
    sudo podman exec "${container}" qemu-nbd --disconnect "${device}" > /dev/null || result=$?
    sudo podman wait --ignore "${container}" > /dev/null
    return "${result}"
}

# Compressing with zstd is much faster than with zlib and gives the same size.
compression="compression_type=${QCOW2_COMPRESSION_TYPE:-zstd}"

# convert_disk <name>: compress image/<name>.raw to qcow2/<name>.qcow2.
convert_disk() {
    qemu_img convert -t unsafe -f raw -O qcow2 -c -o "${compression}" -W -m 16 \
        "/output/image/$1.raw" "/output/qcow2/$1.qcow2"
}

if [ "${1:-}" = "--prepare" ]; then
    echo -e "\033[32mInstalling ${PREBASE_IMAGE} ahead of the flightctl RPMs\033[m"
    sudo rm -f "${OUTPUT_DIR}/image/overlay.qcow2"
    write_disk install "${PREBASE_IMAGE}" /output/image/prebase.raw
    # The update starts when this appears, and writes to it.
    qemu_img create -q -f qcow2 -b /output/image/prebase.raw -F raw /output/image/overlay.qcow2
    printf '%(%T)T compressing the prepared disk\n' -1
    convert_disk prebase
    mkdir -p "$(dirname "${PREBASE_QCOW2}")"
    mv "${OUTPUT_DIR}/qcow2/prebase.qcow2" "${PREBASE_QCOW2}"
    ls -lh "${PREBASE_QCOW2}"
    exit 0
fi

echo -e "\033[32mProducing qcow2 image for ${BASE_IMAGE}, writing to ${OUTPUT_DIR}\033[m"

if [[ "${E2E_SPLIT_ARTIFACTS:-false}" == "true" ]]; then
    background="${ROOT_DIR}/test/scripts/background_step.sh"
    until [[ -f "${OUTPUT_DIR}/image/overlay.qcow2" ]] || "${background}" finished agent-prebase-disk; do
        sleep 1
    done
    if [[ ! -f "${OUTPUT_DIR}/image/overlay.qcow2" ]]; then
        echo "There is no prepared disk to update" >&2
        exit 1
    fi
    printf '%(%T)T updating the prepared disk\n' -1
    update_overlay "${BASE_IMAGE}" overlay
    printf '%(%T)T compressing the difference\n' -1
    sudo rm -f "${OUTPUT_DIR}/qcow2/disk.qcow2"
    qemu_img convert -t unsafe -T unsafe -f qcow2 -O qcow2 -c -o "${compression}" -W -m 16 \
        -B /output/image/prebase.raw -F raw /output/image/overlay.qcow2 /output/qcow2/disk.qcow2
    # The disk of --prepare is still in use until it is compressed.
    "${background}" wait agent-prebase-disk > /dev/null
    qemu_img rebase -u -f qcow2 -b "$(basename "${PREBASE_QCOW2}")" -F qcow2 /output/qcow2/disk.qcow2
    printf '%(%T)T done\n' -1
else
    write_disk install "${BASE_IMAGE}" /output/image/disk.raw
    convert_disk disk
fi
sudo rm -f "${OUTPUT_DIR}"/image/{disk.raw,prebase.raw,overlay.qcow2}
sudo chown -R "${USER}:$(id -gn "${USER}")" "${OUTPUT_DIR}"

echo -e "\033[32mqcow2 image created at ${OUTPUT_DIR}/qcow2/disk.qcow2\033[m"

ls -lh "${OUTPUT_DIR}" "${OUTPUT_DIR}/qcow2"

if [[ "${E2E_SPLIT_ARTIFACTS:-false}" == "true" ]]; then
    # CI uploads the disk from here, while the other images are still being built.
    mv "${OUTPUT_DIR}/qcow2/disk.qcow2" "$(dirname "${PREBASE_QCOW2}")/disk.qcow2"
fi
