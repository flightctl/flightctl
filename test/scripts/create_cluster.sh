#!/usr/bin/env bash
# Create the kind cluster.
#
# Usage: create_cluster.sh [kind config]
set -euo pipefail

config="${1:-test/scripts/kind_cluster.yaml}"
scripts="$(dirname "$(readlink -f "$0")")"

cli="${KIND_EXPERIMENTAL_PROVIDER:-}"
if [[ -z "${cli}" ]]; then
    cli="$(command -v docker >/dev/null && echo docker || echo podman)"
fi

# kind only runs the node image it was built for, and has no command to print
# its name. Fetching the image first takes it from the mirror. If the name is not
# found, or that does not work, kind pulls the image itself.
args=()
node_image="$(grep -aoE 'kindest/node:v[0-9.]+@sha256:[0-9a-f]{64}' "$(command -v kind)" | head -n 1 || true)"
node_image="docker.io/${node_image%@*}"
if grep -q "^${node_image} " "${scripts}/../harness/containers/images.lock" &&
    "${scripts}/test_images.sh" pull "${cli}" "${node_image}"; then
    args=(--image "${node_image}")
fi
kind create cluster --config "${config}" ${args[@]+"${args[@]}"}

if [[ -n "${GATEWAY:-}" ]]; then
    "${scripts}/gateway/install-gateway.sh"
fi

echo ""
