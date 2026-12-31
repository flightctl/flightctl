#!/usr/bin/env bash
# The setup of a CI shard, apart from the backend cluster. What does not depend
# on each other runs side by side.
#
# Usage: prepare_e2e_shard.sh fetch <os id> <tag> <label filter hash> <node>
#        prepare_e2e_shard.sh services <os id>
#        prepare_e2e_shard.sh vm <node>
#        prepare_e2e_shard.sh connect
#
#   fetch     Start downloading the test binaries and the agent artifacts, each
#             as soon as it exists.
#   services  Start the shared auxiliary services, and upload the agent and app
#             images to their registry once "fetch" has them. The layers that do
#             not depend on the flightctl RPMs go first.
#   vm        Start booting the worker VMs, one for each of GINKGO_PROCS but not
#             more than the node has specs, and the extra VMs of a spec that
#             has the shard for itself. Needs a running backend.
#   connect   Make the backend use the registry, and wait until the registry has
#             all images. Needs a running backend.
#
# All except "connect" return while the work goes on in the background. Requires
# the environment of fetch_run_artifact.sh.
set -euo pipefail

phase="${1:?phase is required}"
shift

cd "$(dirname "$(readlink -f "$0")")/../.."
background=test/scripts/background_step.sh
fetch=test/scripts/fetch_run_artifact.sh
downloads=test-artifacts
export E2E_PREBUILT=true

# A shard starts together with the builds, so its inputs can take a long time.
export BACKGROUND_STEP_TIMEOUT_SECONDS=3600

case "${phase}" in
fetch)
    os_id="${1:?OS id is required}"
    tag="${2:?tag is required}"
    suffix="${3:?hash of the label filter is required}-${tag}"
    node="${4:?node number is required}"
    producer="build-agent-images-unified (${os_id}"
    mkdir -p "${downloads}"

    # shellcheck disable=SC2016
    "${background}" start e2e-binaries bash -euc '
        "$1" "e2e-discovery-$2" discover-e2e-tests .
        "$1" "e2e-binaries-$2" discover-e2e-tests "$3"
        test/scripts/e2e_binaries.sh unpack discovery.json assignments.json "$4" "$3"
        rm -rf "$3"
    ' fetch-binaries "${fetch}" "${suffix}" "${downloads}/binaries" "${node}"

    # Most of the disk and of the image bundle does not depend on the flightctl
    # RPMs. That part is there minutes before the rest, so it is downloaded and
    # unpacked by the time the rest arrives.
    "${background}" start agent-prebase-disk \
        "${fetch}" "agent-prebase-disk-${os_id}-${tag}" "${producer}" "${downloads}/disk"
    # shellcheck disable=SC2016
    "${background}" start agent-prebase-layers bash -euc '
        "$1" "agent-prebase-layers-$2-$3" "$4" "$5"
        zstd -q -d --rm "$5/agent-prebase-layers-$2.tar.zst"
    ' fetch-agent-prebase-layers "${fetch}" "${os_id}" "${tag}" "${producer}" "${downloads}"

    # shellcheck disable=SC2016
    "${background}" start agent-images bash -euc '
        "$1" "agent-images-bundle-$2-$3" "$4" "$5"
        zstd -q -d --rm "$5/agent-images-bundle-$2.tar.zst"
    ' fetch-agent-images "${fetch}" "${os_id}" "${tag}" "${producer}" "${downloads}"
    # shellcheck disable=SC2016
    "${background}" start agent-qcow2 bash -euc '
        "$1" "agent-qcow2-image-$2-$3" "$4" "$5"
        "$0" wait agent-prebase-disk
        test/scripts/combine_agent_artifacts.sh disk "$5"
    ' "${background}" "${fetch}" "${os_id}" "${tag}" "${producer}" "${downloads}/disk"
    "${background}" start app-images \
        "${fetch}" "app-images-bundle-${os_id}-${tag}" "${producer}" "${downloads}"
    ;;
services)
    os_id="${1:?OS id is required}"
    # The VMs need the same certificates, so do not create them twice.
    make bin/.ssh/id_rsa.pub bin/e2e-certs/ca.pem
    # Without the image bundles, "prepare" only starts the services and mirrors
    # the external images.
    # shellcheck disable=SC2016
    "${background}" start aux-services bash -euc '
        # Only needs the network, so do it while the binaries are on their way.
        test/scripts/test_images.sh fetch aux
        "$0" wait e2e-binaries
        # Load the git server image that the e2e binaries carry, so starting the
        # auxiliary services does not build it from a public base image.
        if [[ -f bin/git-server-image.tar ]]; then
            if [[ -n "${DOCKER_HOST:-}" ]]; then
                podman --url "${DOCKER_HOST}" load -i bin/git-server-image.tar
            else
                podman load -i bin/git-server-image.tar
            fi
        fi
        bin/aux-service prepare all
    ' "${background}"
    # shellcheck disable=SC2016
    "${background}" start aux-layers bash -euc '
        "$0" wait aux-services
        "$0" wait agent-prebase-layers
        bin/aux-service preload "$1/agent-prebase-layers-$2.tar"
    ' "${background}" "${downloads}" "${os_id}"
    # Both bundles have to be there together: the registry counts as complete
    # once something was uploaded.
    # shellcheck disable=SC2016
    "${background}" start aux-images bash -euc '
        "$0" wait aux-layers
        "$0" wait agent-images
        "$0" wait app-images
        test/scripts/combine_agent_artifacts.sh bundle "$1" "$2"
        mv "$1/app-images-bundle.tar" bin/
        bin/aux-service prepare all
    ' "${background}" "${downloads}" "${os_id}"
    ;;
vm)
    node="${1:?node number is required}"
    # shellcheck disable=SC2016
    "${background}" start agent-vm bash -euc '
        "$0" wait e2e-binaries
        # Only needs the backend, so do it while the disk is on its way.
        make bin/.e2e-agent-certs
        "$0" wait agent-qcow2
        make E2E_QCOW2_PREBUILT=true prepare-e2e-qcow-config
        specs="$(jq --arg node "$1" ".[\$node] | length" assignments.json)"
        # Same limit as in run_e2e_tests.sh.
        if (( specs > 0 && specs < ${GINKGO_PROCS:-1} )); then
            export GINKGO_PROCS="${specs}"
        fi
        # A spec with the label extra-vms-<n> starts n VMs next to that of its
        # worker. Which worker runs it is only known when it is alone.
        if (( specs == 1 )); then
            PREWARM_EXTRA_VMS="$(jq -r --arg node "$1" --slurpfile assignments assignments.json "
                \$assignments[0][\$node][0] as \$wanted |
                first(.[].SpecReports[]? |
                    select(([.ContainerHierarchyTexts[]?, .LeafNodeText] | join(\" \")) == \$wanted) |
                    .LeafNodeLabels[]? | select(startswith(\"extra-vms-\")) | ltrimstr(\"extra-vms-\"))
            " discovery.json)"
            export PREWARM_EXTRA_VMS
        fi
        printf "%(%T)T prewarm started\n" -1
        bin/prewarm-e2e-vm
    ' "${background}" "${node}"
    ;;
connect)
    "${background}" wait aux-services
    # This restarts workers of the backend, so do it while the images are on
    # their way.
    bin/aux-service connect registry
    "${background}" wait aux-images
    ;;
*)
    echo "Unknown phase: ${phase}" >&2
    exit 1
    ;;
esac