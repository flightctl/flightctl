#!/usr/bin/env bash
# Put together what an e2e run in CI ships in two parts: the part that does not
# depend on the flightctl RPMs, and the rest. The result is the same as that of
# "make e2e-agent-images".
#
# Usage: combine_agent_artifacts.sh disk <directory>
#        combine_agent_artifacts.sh bundle <directory> <os id>
#
#   disk    prebase.qcow2 and disk.qcow2 become bin/output/qcow2/disk.qcow2.
#   bundle  agent-prebase-layers-<os id>.tar and agent-images-bundle-<os id>.tar
#           become bin/agent-artifacts/agent-images-bundle-<os id>.tar.
#
# The files in the directory are used up.
set -euo pipefail

mode="${1:?mode is required}"
dir="$(readlink -f "${2:?directory is required}")"
cd "$(dirname "$(readlink -f "$0")")/../.."

case "${mode}" in
disk)
    # disk.qcow2 has the changed blocks on top of prebase.qcow2. This writes
    # them into it. Nothing is lost without a flush unless the host crashes.
    qemu-img commit -q -d -t unsafe -f qcow2 "${dir}/disk.qcow2"
    mkdir -p bin/output/qcow2
    mv "${dir}/prebase.qcow2" bin/output/qcow2/disk.qcow2
    rm -f "${dir}/disk.qcow2"
    ;;
bundle)
    os_id="${3:?OS id is required}"
    layers="${dir}/agent-prebase-layers-${os_id}.tar"
    images="${dir}/agent-images-bundle-${os_id}.tar"
    # Append the smaller one.
    tar --concatenate -f "${layers}" "${images}"
    mkdir -p bin/agent-artifacts
    mv "${layers}" "bin/agent-artifacts/agent-images-bundle-${os_id}.tar"
    rm -f "${images}"
    ;;
*)
    echo "Unknown mode: ${mode}" >&2
    exit 1
    ;;
esac
