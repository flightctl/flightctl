#!/usr/bin/env bash
# The setup of a CI shard, apart from the backend cluster. What does not depend
# on each other runs side by side.
#
# Usage: prepare_e2e_shard.sh fetch <os id> <tag> <discovery artifact suffix> <node>
#        prepare_e2e_shard.sh vm
#        prepare_e2e_shard.sh services
#        prepare_e2e_shard.sh images <os id>
#
#   fetch     Start downloading the test binaries and the agent artifacts, each
#             as soon as it exists.
#   vm        Start booting the worker VMs. Needs a running backend.
#   services  Start the shared auxiliary services. Needs a running backend.
#   images    Upload the agent and app images to the registry of the services.
#
# "fetch" and "vm" return immediately. Requires the environment of
# fetch_run_artifact.sh.
set -euo pipefail

phase="${1:?phase is required}"
shift

cd "$(dirname "$(readlink -f "$0")")/../.."
background=test/scripts/background_step.sh
fetch=test/scripts/fetch_run_artifact.sh
downloads=test-artifacts

# The agent images may still be in the making for a long time.
wait_for() { BACKGROUND_STEP_TIMEOUT_SECONDS=3600 "${background}" wait "$1"; }

case "${phase}" in
fetch)
    os_id="${1:?OS id is required}"
    tag="${2:?tag is required}"
    binaries="${3:?name of the binaries artifact is required}"
    node="${4:?node number is required}"
    producer="build-agent-images-unified (${os_id}"
    mkdir -p "${downloads}"

    # shellcheck disable=SC2016
    "${background}" start e2e-binaries bash -euc '
        "$1" "$2" discover-e2e-tests "$3"
        test/scripts/e2e_binaries.sh unpack discovery.json assignments.json "$4" "$3"
        rm -rf "$3"
    ' fetch-binaries "${fetch}" "${binaries}" "${downloads}/binaries" "${node}"

    # Every shard polls for these three artifacts.
    export ARTIFACT_POLL_SECONDS=20
    # shellcheck disable=SC2016
    "${background}" start agent-images bash -euc '
        "$1" "agent-images-bundle-$2-$3" "$4" "$5"
        zstd -q -d --rm "$5/agent-images-bundle-$2.tar.zst"
    ' fetch-agent-images "${fetch}" "${os_id}" "${tag}" "${producer}" "${downloads}"
    "${background}" start agent-qcow2 \
        "${fetch}" "agent-qcow2-image-${os_id}-${tag}" "${producer}" bin/output/qcow2
    "${background}" start app-images \
        "${fetch}" "app-images-bundle-${os_id}-${tag}" "${producer}" "${downloads}"
    ;;
vm)
    # The services need the same certificates, so do not create them twice.
    make bin/.ssh/id_rsa.pub bin/e2e-certs/ca.pem
    # shellcheck disable=SC2016
    "${background}" start agent-vm bash -euc '
        BACKGROUND_STEP_TIMEOUT_SECONDS=3600 "$0" wait agent-qcow2
        "$0" wait e2e-binaries
        make E2E_QCOW2_PREBUILT=true prepare-e2e-qcow-config
        printf "%(%T)T prewarm started\n" -1
        bin/prewarm-e2e-vm
    ' "${background}"
    ;;
services)
    "${background}" wait e2e-binaries
    # Load the git server image that the e2e binaries carry, so starting the
    # auxiliary services does not build it from a public base image.
    if [[ -f bin/git-server-image.tar ]]; then
        if [[ -n "${DOCKER_HOST:-}" ]]; then
            podman --url "${DOCKER_HOST}" load -i bin/git-server-image.tar
        else
            podman load -i bin/git-server-image.tar
        fi
    fi
    # Auxiliary services that suites start during the tests must already be in
    # the container store: a sealed test phase cannot pull them.
    test/scripts/test_images.sh preload-e2e
    # Without the image bundles, this only starts the services and mirrors the
    # external images.
    bin/aux-service start all
    ;;
images)
    os_id="${1:?OS id is required}"
    wait_for agent-images
    wait_for app-images
    # Only now, and both together: starting the services uploads whatever is
    # there, and the registry counts as complete after that.
    mkdir -p bin/agent-artifacts
    mv "${downloads}/agent-images-bundle-${os_id}.tar" bin/agent-artifacts/
    mv "${downloads}/app-images-bundle.tar" bin/
    bin/aux-service start all
    ;;
*)
    echo "Unknown phase: ${phase}" >&2
    exit 1
    ;;
esac
