#!/usr/bin/env bash
set -euo pipefail

# Orchestrates per-flavor build: variants+bundle and qcow2 in parallel.
# Requirements:
#   - Environment:
#       TAG            (image tag)
#       IMAGE_REPO     (quay.io/flightctl/flightctl-device by default in callers)
#       OS_ID          (flavor id, e.g., cs9-bootc or cs10-bootc)
#   - Tools:
#       ./build.sh, ./bundle.sh, ./qcow2.sh, ./upload-images.sh in the same directory
#
# Usage:
#   OS_ID=cs9-bootc TAG=vX IMAGE_REPO=... ./build_and_qcow2.sh
#   ./build_and_qcow2.sh --os-id cs10-bootc --push
#

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "$SCRIPT_DIR/../../../.." && pwd)"

# Separate paths for different outputs
ARTIFACTS_OUTPUT_DIR="${ARTIFACTS_OUTPUT_DIR:-${ROOT_DIR}/bin/agent-artifacts}"

OS_ID_ENV="${OS_ID:-}"
SOURCE_GIT_TAG="${SOURCE_GIT_TAG:-$(${ROOT_DIR}/hack/current-version)}"
TAG="${TAG:-$SOURCE_GIT_TAG}"
IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
DO_PUSH=false
SKIP_QCOW_BUILD="${SKIP_QCOW_BUILD:-false}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --os-id)
      OS_ID_ENV="$2"
      shift 2
      ;;
    --push)
      DO_PUSH=true
      shift
      ;;
    *)
      echo "Unknown option: $1" >&2
      echo "Usage: $0 [--os-id OS_ID] [--push]" >&2
      exit 1
      ;;
  esac
done

if [ -z "${OS_ID_ENV}" ]; then
  echo "OS_ID must be provided via env or --os-id" >&2
  exit 1
fi

export OS_ID="${OS_ID_ENV}"
export AGENT_OS_ID="${OS_ID}"

# Handle v7/v12 variant exclusion for CS10 (no MicroShift support)
if [ -z "${EXCLUDE_VARIANTS+x}" ]; then
    if [ "${AGENT_OS_ID}" = "cs10-bootc" ]; then
        export EXCLUDE_VARIANTS="v7 v12"
        echo "cs10: v7,v12 excluded (no MicroShift for cs10)"
    fi
fi

# Set QCOW2 output directory now that OS_ID is available
QCOW2_OUTPUT_DIR="${QCOW2_OUTPUT_DIR:-${ROOT_DIR}/bin/output/agent-qcow2-${OS_ID}}"

LOG_DIR="${ARTIFACTS_OUTPUT_DIR}/logs-${OS_ID}"
mkdir -p "${LOG_DIR}"
variants_log="${LOG_DIR}/variants.log"
qcow2_log="${LOG_DIR}/qcow2.log"
BUNDLE_STAGING_DIR=""

echo "Building variants, bundle, and qcow2 for ${OS_ID}"
echo "Variants log: ${variants_log}"
echo "QCOW2 log: ${qcow2_log}"

sudo rm -f "${variants_log}" "${qcow2_log}"

(
  set -euo pipefail
  echo "Building variants for ${OS_ID}"
  if [ "${E2E_SPLIT_ARTIFACTS:-false}" = "true" ]; then
    # Two builds must not use the package cache at the same time.
    "${ROOT_DIR}/test/scripts/background_step.sh" wait agent-variant-packages > /dev/null ||
      echo "::warning::Could not download the packages of the variants early, so their build takes longer" >&2
  fi
  # The disk image takes longer, so let it go first where both need the CPU.
  sudo -E nice -n 10 "${SCRIPT_DIR}/build.sh" --variants 2>&1 | tee "${variants_log}"
  sudo chown -R "$(id -un)":"$(id -gn)" "${ARTIFACTS_OUTPUT_DIR}" || true
) &
VARIANTS_PID=$!

create_bundle() {
  local bundle_tar="${ARTIFACTS_OUTPUT_DIR}/agent-images-bundle-${OS_ID}.tar"
  local listing
  local -a refs=()
  local -A bundle_tags=([base]=1)
  local ref tag variant
  # E2E resolves plain tags only. Keep those refs and omit the duplicate
  # <tag>-<os>, <tag>-<version>, and <tag>-<os>-<version> aliases from the
  # transport bundle. Custom VARIANTS remain supported.
  for variant in ${VARIANTS:-v2 v3 v4 v5 v6 v7 v8 v9 v10 v11 v12 v13 package}; do
    bundle_tags["${variant}"]=1
  done
  printf '%s\n' "----------" "Creating bundle" "----------"

  listing="$(sudo podman images --format '{{.Repository}}:{{.Tag}}' \
    --filter "label=io.flightctl.e2e.component=device")" || {
    echo "::error::Failed to list device images" | tee -a "${variants_log}"
    exit 1
  }
  while IFS= read -r line; do
    [ -n "${line}" ] || continue
    [ "${line}" = "<none>:<none>" ] && continue
    case "${line}" in
      "${IMAGE_REPO}:"*)
        tag="${line##*:}"
        if [[ -n "${bundle_tags[${tag}]:-}" ]]; then
          refs+=("${line}")
        fi
        ;;
    esac
  done <<< "${listing}"

  mapfile -t refs < <(printf '%s\n' "${refs[@]}" | sort -u)
  if [ "${#refs[@]}" -eq 0 ] || [ -z "${refs[0]:-}" ]; then
    echo "::error::No ${OS_ID}/package device images found to bundle" | tee -a "${variants_log}"
    exit 1
  fi
  if [[ " ${refs[*]} " != *" ${IMAGE_REPO}:base "* ]]; then
    echo "::error::Base image ${IMAGE_REPO}:base is missing from the bundle refs" | tee -a "${variants_log}"
    exit 1
  fi
  {
    echo "Bundling ${#refs[@]} images (OCI layout, preserve-digests):"
    for ref in "${refs[@]}"; do
      printf '\t- %s\n' "${ref}"
    done
  } | tee -a "${variants_log}"

  if [ "${E2E_SPLIT_ARTIFACTS:-false}" = "true" ]; then
    # Next to the prepared layers, to link instead of copy them.
    BUNDLE_STAGING_DIR="$(mktemp -d "${ARTIFACTS_OUTPUT_DIR}/bundle.XXXXXX")"
  else
    BUNDLE_STAGING_DIR="$(mktemp -d)"
  fi
  local staging="${BUNDLE_STAGING_DIR}"
  mkdir -p "${staging}/oci"
  # Leave out the layers that export_prebase_layers.sh already shipped. skopeo
  # does not copy layers that the layout has.
  local prebase="${ARTIFACTS_OUTPUT_DIR}/prebase-${OS_ID}"
  local -a exclude=()
  if [ "${E2E_SPLIT_ARTIFACTS:-false}" = "true" ]; then
    "${ROOT_DIR}/test/scripts/background_step.sh" wait agent-prebase-layers
    (cd "${prebase}" && find oci/blobs -type f) > "${staging}/shipped"
    exclude=(--exclude-from="${staging}/shipped")
    cp -al "${prebase}/oci/blobs" "${staging}/oci/blobs"
  fi
  : > "${staging}/e2e-refs.tsv"
  for ref in "${refs[@]}"; do
    tag="${ref##*:}"
    sudo skopeo copy --preserve-digests \
      "containers-storage:${ref}" "oci:${staging}/oci:${tag}" 2>&1 | tee -a "${variants_log}"
    printf '%s\t%s\n' "${tag}" "${ref}" >> "${staging}/e2e-refs.tsv"
  done
  rm -f "${bundle_tar}"
  sudo chown -R "$(id -un)":"$(id -gn)" "${staging}"
  tar -C "${staging}" ${exclude[@]+"${exclude[@]}"} -cf "${bundle_tar}" e2e-refs.tsv oci
  ls -lh "${bundle_tar}"
  rm -rf "${staging}"
  BUNDLE_STAGING_DIR=""
  sudo chown -R "$(id -un)":"$(id -gn)" "${ARTIFACTS_OUTPUT_DIR}" || true

  if [ "${DO_PUSH}" = "true" ]; then
    if [ -f "${bundle_tar}" ]; then
      echo "Pushing images from bundle..."
      "${SCRIPT_DIR}/upload-images.sh" "${bundle_tar}" 2>&1 | tee -a "${variants_log}"
    else
      echo "Warning: Bundle not found at ${bundle_tar}, skipping push"
    fi
  fi
}

QCOW2_PID=""
cleanup_background_builds() {
  local pid
  local status
  if [ -n "${BUNDLE_STAGING_DIR}" ]; then
    rm -rf -- "${BUNDLE_STAGING_DIR}"
  fi
  for pid in "${QCOW2_PID}" "${VARIANTS_PID}"; do
    if [ -n "${pid}" ] && kill -0 "${pid}" 2>/dev/null; then
      kill "${pid}" 2>/dev/null
      status=$?
      if [ "${status}" -ne 0 ]; then
        echo "cleanup_background_builds: kill ${pid} failed" >&2
      fi
      wait "${pid}" 2>/dev/null
      status=$?
      if [ "${status}" -ne 0 ]; then
        echo "cleanup_background_builds: wait ${pid} returned ${status}" >&2
      fi
    fi
  done
}
trap cleanup_background_builds EXIT

if [ "${SKIP_QCOW_BUILD}" != "true" ]; then
  (
    set -euo pipefail
    echo "Building qcow2 for ${OS_ID}"
    OUTPUT_DIR="${QCOW2_OUTPUT_DIR}" "${SCRIPT_DIR}/qcow2.sh" 2>&1 | tee "${qcow2_log}"
    sudo chown -R "$(id -un)":"$(id -gn)" "${QCOW2_OUTPUT_DIR}" || true
    echo "endgroup"
  ) &
  QCOW2_PID=$!
else
  echo "Skipping qcow2 build for ${OS_ID} (SKIP_QCOW_BUILD=true)"
fi

variants_exit=0
qcow2_exit=0
if [ -n "${VARIANTS_PID}" ]; then
  wait "${VARIANTS_PID}" || variants_exit=$?
  VARIANTS_PID=""
fi

if [ "${variants_exit}" -ne 0 ]; then
  echo "::error::Variants build failed with exit code ${variants_exit}"
  echo "The logs for the variants build are saved to ${variants_log}"
  cleanup_background_builds
  QCOW2_PID=""
  trap - EXIT
  exit "${variants_exit}"
fi

create_bundle

if [ -n "${QCOW2_PID}" ]; then
  wait "${QCOW2_PID}" || qcow2_exit=$?
  QCOW2_PID=""
fi
if [ "${qcow2_exit}" -ne 0 ]; then
  echo "::error::QCOW2 build failed with exit code ${qcow2_exit}"
  echo "The logs for the qcow2 build are saved to ${qcow2_log}"
  exit "${qcow2_exit}"
fi

trap - EXIT
echo "Build and qcow2 for ${OS_ID} completed successfully."
