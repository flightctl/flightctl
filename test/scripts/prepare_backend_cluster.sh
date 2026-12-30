#!/usr/bin/env bash
# Do everything that the deploy-backend-with-helm action needs before the Helm
# install: download the build artifacts, create the kind cluster and load the
# images into it. What does not depend on each other runs side by side, and the
# script itself can overlap with the other setup steps of the job. It can also
# start before the artifacts exist: each is used as soon as it is there.
#
# Usage: prepare_backend_cluster.sh <tag> <kind config> <ip>
#
# Requires the environment of fetch_run_artifact.sh.
set -euo pipefail

tag="${1:?tag is required}"
kind_config="${2:?kind config is required}"
ip="${3:?IP address is required}"

cd "$(dirname "$(readlink -f "$0")")/../.."
mkdir -p artifacts bin

phase() { printf '%(%T)T == %s\n' -1 "$*"; }

# fetch <artifact> <job that uploads it>
fetch() { test/scripts/fetch_run_artifact.sh "$1-${tag}" "$2" artifacts; }

# fetch_binary <artifact> <job> <name in bin>
fetch_binary() {
    fetch "$1" "$2"
    chmod +x "artifacts/$1"
    mv "artifacts/$1" "bin/$3"
}

build="build-images-and-charts /"
cluster_ready="$(mktemp -u)"

# The backend images come in several bundles, see build-images-and-charts.yaml.
load_images() {
    local bundle="flightctl-images-bundle-$1"
    fetch "${bundle}" "${build} build-backend-containers ($1)"
    until [[ -e "${cluster_ready}" ]]; do sleep 1; done
    kind load image-archive "artifacts/${bundle}.tar"
    rm "artifacts/${bundle}.tar"
    phase "Loaded the backend images of ${bundle}"
}

# The images that do not come from this build. Pulling them now saves the pods
# from doing it one after the other. This is only an optimization: kubelet pulls
# whatever is missing.
pull_external_images() {
    local node images
    node="$(kind get nodes)"
    images="$(helm template flightctl artifacts/flightctl-chart.tgz \
        --values deploy/helm/flightctl/values.nodeport.yaml \
        --set "global.baseDomain=${ip}.nip.io" --set ui.enabled=false |
        sed -nE 's/^ *(- )?image: *"?([^"[:space:]]+)"? *$/\2/p' | grep -v '^quay.io/flightctl/' | sort -u)"
    xargs -P 5 -I{} docker exec "${node}" crictl pull {} <<<"${images}"
}

phase "Downloading artifacts and creating the cluster"
pids=()
for part in workers runtimes rest; do
    load_images "${part}" & pids+=("$!")
done
fetch helm-chart "${build} build-helm-charts" & chart_pid=$!
fetch_binary flightctl-linux-amd64 "${build} build-cli" flightctl & pids+=("$!")
fetch_binary flightctl-restore-linux-amd64 "${build} build-restore" flightctl-restore & pids+=("$!")
fetch_binary flightctl-backup-linux-amd64 build-flightctl-cli flightctl-backup & pids+=("$!")
fetch_binary flightctl-migrate-linux-amd64 build-flightctl-cli flightctl-migrate & pids+=("$!")
# The tests build the simulator themselves when it is missing.
fetch_binary devicesimulator "${build} build-simulator" devicesimulator & pids+=("$!")
kind create cluster --config "${kind_config}"
touch "${cluster_ready}"

phase "Cluster created"
test/scripts/setup_local_dns.sh "${ip}" & pids+=("$!")
wait "${chart_pid}"
pull_external_images & pull_pid=$!

for pid in "${pids[@]}"; do
    wait "${pid}"
done
wait "${pull_pid}" || echo "::warning::Could not pull all external images ahead of the deployment"
phase "Cluster is ready for the deployment"
