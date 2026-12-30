#!/usr/bin/env bash
# Trade crash safety for speed on a machine that is thrown away after the job.
#
# The disk of the CI runners is slow compared to the gigabytes of images that a
# job writes. By default, a process that writes is stopped once a fifth of the
# memory waits to be written, and every flush of a database waits for the disk.
set -euo pipefail

if [[ "${CI:-}" != "true" ]]; then
    echo "Refusing to change the disk settings outside of CI" >&2
    exit 1
fi

# Writing starts as early as before, but the processes do not wait for it.
sudo sysctl -w vm.dirty_ratio=60 vm.dirty_background_ratio=5

root_options="$(findmnt -n -o FSTYPE,OPTIONS /)"
echo "Root file system: ${root_options}"
if [[ "${root_options}" == ext4* ]]; then
    sudo mount -o remount,nobarrier,commit=120 / ||
        echo "::warning::Could not relax the flushes of the root file system"
    findmnt -n -o OPTIONS /
fi
