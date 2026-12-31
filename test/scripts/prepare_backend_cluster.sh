#!/usr/bin/env bash
# Do everything that the deploy-backend-with-helm action needs before the Helm
# install: download the build artifacts, create the kind cluster and load the
# images into it. What does not depend on each other runs side by side, and the
# script itself can overlap with the other setup steps of the job.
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

fetch() { test/scripts/fetch_run_artifact.sh "$1-${tag}" "build-" artifacts; }

fetch_cli() {
    fetch "$1-linux-amd64"
    chmod +x "artifacts/$1-linux-amd64"
    mv "artifacts/$1-linux-amd64" "bin/$1"
}

phase "Downloading artifacts and creating the cluster"
fetch flightctl-images-bundle & images_pid=$!
fetch helm-chart & chart_pid=$!
cli_pids=()
for cli in flightctl flightctl-restore flightctl-backup flightctl-migrate; do
    fetch_cli "${cli}" & cli_pids+=("$!")
done
# The tests build the simulator themselves when it is missing.
fetch "devicesimulator" & cli_pids+=("$!")
test/scripts/create_cluster.sh "${kind_config}"

phase "Cluster created"
test/scripts/setup_local_dns.sh "${ip}" & dns_pid=$!
test/scripts/test_images.sh fetch kind & fetch_pid=$!

wait "${images_pid}"
phase "Loading the backend images"
kind load image-archive artifacts/flightctl-images-bundle.tar
rm artifacts/flightctl-images-bundle.tar

phase "Backend images loaded"
wait "${chart_pid}"
wait "${dns_pid}"
for pid in "${cli_pids[@]}"; do
    wait "${pid}"
done
chmod +x artifacts/devicesimulator
mv artifacts/devicesimulator bin/devicesimulator
wait "${fetch_pid}"
phase "Cluster is ready for the deployment"
