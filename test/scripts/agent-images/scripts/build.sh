#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
ROOT_DIR="$(cd "$SCRIPT_DIR/../../../.." && pwd)"
BASE_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

IMAGE_REPO="${IMAGE_REPO:-quay.io/flightctl/flightctl-device}"
CACHE_IMAGE_REPO="${CACHE_IMAGE_REPO:-quay.io/flightctl-tests/flightctl-device-cache}"
APP_REPO="${APP_REPO:-quay.io/flightctl}"
AGENT_OS_ID="${AGENT_OS_ID:-cs9-bootc}"
VARIANTS="${VARIANTS:-v2 v3 v4 v5 v6 v7 v8 v9 v10 v11 v12 v13 package}"

current_tree_state() {
  (cd "${ROOT_DIR}" && {
    if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
      echo "clean"
    elif [ -z "$(git status --porcelain)" ]; then
      echo "clean"
    else
      echo "dirty"
    fi
  })
}

SOURCE_GIT_TAG="${SOURCE_GIT_TAG:-$(${ROOT_DIR}/hack/current-version)}"
SOURCE_GIT_TREE_STATE="${SOURCE_GIT_TREE_STATE:-$(current_tree_state)}"
SOURCE_GIT_COMMIT="${SOURCE_GIT_COMMIT:-$( (cd "${ROOT_DIR}" && git rev-parse "HEAD^{commit}" 2>/dev/null || echo "unknown") | cut -c1-9)}"
TAG="${TAG:-$SOURCE_GIT_TAG}"

# Buildah versions before 1.39 key RUN --mount=type=bind cache entries on the
# instruction text only, not the mounted file contents. Hash the files the
# Containerfile reads from the project-bin context and COPY that hash into the
# image so the parent layer changes whenever an RPM/CA/config changes.
build_context_hash() {
  local rel
  {
    for rel in "${RPM_DIR:-rpm}" "${TRUST_CA_FROM:-}" "${AGENT_CONFIG_FROM:-}" "${AGENT_CERTS_FROM:-}"; do
      [ -n "${rel}" ] || continue
      case "${rel}" in
        /*|*..*) continue ;;
      esac
      if [ -e "${ROOT_DIR}/bin/${rel}" ]; then
        (cd "${ROOT_DIR}/bin" && find "${rel}" -type f -print0 | sort -z | xargs -0 -r sha256sum)
      fi
    done
    printf 'copr=%s/%s\ndistro=%s\nrhem=%s\n' \
      "${RPM_COPR_REPO:-}" "${RPM_COPR_PACKAGE:-}" "${DISTRO:-}" "${RHEM:-}"
  } | sha256sum | awk '{print $1}'
}

PODMAN_LOG_LEVEL="${PODMAN_LOG_LEVEL:-info}"
PODMAN_BUILD_EXTRA_FLAGS="${PODMAN_BUILD_EXTRA_FLAGS:-}"
CACHE_MODE="${CACHE_MODE:-use}"          # use | disable | populate
CACHE_TTL="${CACHE_TTL:-168h}"           # 7 days

JOBS="${JOBS:-$(command -v nproc >/dev/null && nproc || echo 1)}"

# CLI args
BUILD_PREBASE=false
BUILD_BASE=false
BUILD_VARIANTS=false
BUILD_APPS=false
WARM_VARIANTS=false

# If no options specified, default to building base only
if [ $# -eq 0 ]; then
  BUILD_BASE=true
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prebase)
      BUILD_PREBASE=true
      shift
      ;;
    --base)
      BUILD_BASE=true
      shift
      ;;
    --variants)
      BUILD_VARIANTS=true
      shift
      ;;
    --apps)
      BUILD_APPS=true
      shift
      ;;
    --warm-variants)
      WARM_VARIANTS=true
      shift
      ;;
    --jobs)
      JOBS="$2"
      shift 2
      ;;
    --cache)
      CACHE_MODE="$2"
      case "${CACHE_MODE}" in
        use|disable|populate) ;;
        *)
          echo "Invalid cache mode: ${CACHE_MODE}. Valid values: use, disable, populate" >&2
          exit 1
          ;;
      esac
      shift 2
      ;;
    *)
      echo "Unknown option: $1" >&2
      echo "Usage: $0 [--prebase] [--base] [--variants] [--apps] [--warm-variants] [--jobs N] [--cache use|disable|populate]" >&2
      exit 1
      ;;
  esac
done

PODMAN_BUILD_FLAGS=(--jobs "${JOBS}" --log-level "${PODMAN_LOG_LEVEL}" --pull=missing --layers=true --network=host)

# registry cache flags for the prebase stage
CACHE_FLAGS=()
case "${CACHE_MODE}" in
  use)
    CACHE_FLAGS=(--layers --cache-from "${CACHE_IMAGE_REPO}" --cache-ttl "${CACHE_TTL}")
    ;;
  populate)
    # Read existing layers while refreshing them, so main warms the cache for
    # PRs without paying a fully cold build itself.
    CACHE_FLAGS=(--layers --cache-from "${CACHE_IMAGE_REPO}" --cache-to "${CACHE_IMAGE_REPO}" --cache-ttl "${CACHE_TTL}")
    ;;
  disable)
    CACHE_FLAGS=()
    ;;
esac

echo "Build configuration:"
echo "  BUILD_PREBASE: ${BUILD_PREBASE}"
echo "  BUILD_BASE: ${BUILD_BASE}"
echo "  BUILD_VARIANTS: ${BUILD_VARIANTS}"
echo "  BUILD_APPS: ${BUILD_APPS}"
echo "  AGENT_OS_ID: ${AGENT_OS_ID}"
echo "  TAG: ${TAG}"
echo "  IMAGE_REPO: ${IMAGE_REPO}"
echo "  APP_REPO: ${APP_REPO}"
echo "  JOBS: ${JOBS}"
echo "  CACHE_MODE: ${CACHE_MODE}"
echo "  CACHE_IMAGE_REPO: ${CACHE_IMAGE_REPO}"
echo "  CACHE_TTL: ${CACHE_TTL}"

cd "$ROOT_DIR"

# Validate AGENT_OS_ID and set containerfile path
# Check if Red Hat variant is requested
DISTRO_SUFFIX=""
if [ "${DISTRO:-}" = "redhat" ] || [ -n "${RHEM:-}" ]; then
  DISTRO_SUFFIX="-redhat"
fi

case "${AGENT_OS_ID}" in
  cs9-bootc)
    CONTAINERFILE_DIR="${BASE_DIR}/containerfiles/cs9-bootc${DISTRO_SUFFIX}"
    OS_ID="cs9-bootc"
    ;;
  cs10-bootc)
    CONTAINERFILE_DIR="${BASE_DIR}/containerfiles/cs10-bootc${DISTRO_SUFFIX}"
    OS_ID="cs10-bootc"
    ;;
  fedora-bootc)
    # Fedora onboarding flavor: only source of a usable mac80211_hwsim radio for
    # the onboarding WiFi specs (cs9/cs10 kernels filter it out). No -redhat variant.
    CONTAINERFILE_DIR="${BASE_DIR}/containerfiles/fedora-bootc"
    OS_ID="fedora-bootc"
    ;;
  *)
    echo "[ERROR] Unsupported AGENT_OS_ID: ${AGENT_OS_ID}" >&2
    echo "Supported values: cs9-bootc, cs10-bootc, fedora-bootc" >&2
    exit 1
    ;;
esac

if [ ! -f "${CONTAINERFILE_DIR}/Containerfile" ]; then
  echo "[ERROR] Containerfile not found: ${CONTAINERFILE_DIR}/Containerfile" >&2
  exit 1
fi

echo "Using containerfile: ${CONTAINERFILE_DIR}/Containerfile"

base_img_canonical="${IMAGE_REPO}:base-${OS_ID}-${TAG}"
base_img_plain="${IMAGE_REPO}:base"
base_img_os="${IMAGE_REPO}:base-${OS_ID}"
base_img_ver="${IMAGE_REPO}:base-${TAG}"

variants_list="${VARIANTS}"
if [ -n "${ONLY_VARIANTS:-}" ]; then
  variants_list="${ONLY_VARIANTS}"
fi
if [ -n "${EXCLUDE_VARIANTS:-}" ]; then
  tmp=""
  for v in ${variants_list}; do
    skip=0
    for ex in ${EXCLUDE_VARIANTS}; do
      if [ "$v" = "$ex" ]; then skip=1; break; fi
    done
    [ $skip -eq 0 ] && tmp="${tmp} ${v}"
  done
  variants_list="$(echo "${tmp}" | xargs -n999 echo)"
  echo "  EXCLUDE_VARIANTS: ${EXCLUDE_VARIANTS}"
fi
echo "  Variants to build: ${variants_list:-none}"

  # Flags that decide whether a later --base build reuses the --prebase layers.
  BASE_BUILD_FLAGS=(
    --build-context "project-bin=${ROOT_DIR}/bin"
    --build-context "variant-context=${BASE_DIR}/base"
    --build-arg SOURCE_GIT_TAG="${SOURCE_GIT_TAG}"
    --build-arg SOURCE_GIT_TREE_STATE="${SOURCE_GIT_TREE_STATE}"
    --build-arg SOURCE_GIT_COMMIT="${SOURCE_GIT_COMMIT}"
    -f "${CONTAINERFILE_DIR}/Containerfile"
  )

  # The prebase stage does not use the flightctl RPMs, so CI can fill the layer
  # cache with it while they are still being built.
  #
  # Only this stage uses the registry cache. All later layers contain the RPMs
  # and version of one commit: the registry never has them, and asking for each
  # of them takes a second.
  if [ "${BUILD_PREBASE}" = "true" ] || [ "${BUILD_BASE}" = "true" ]; then
    echo -e "\033[32m[${OS_ID}] Building the RPM-independent base layers\033[m"
    # Only CI uses this stage by itself, see export_prebase_layers.sh.
    PREBASE_TAG_FLAGS=()
    if [ "${E2E_SPLIT_ARTIFACTS:-false}" = "true" ]; then
      PREBASE_TAG_FLAGS=(-t "${IMAGE_REPO}:prebase-${OS_ID}")
    fi
    "${ROOT_DIR}/hack/retry_transient_build.sh" podman build "${PODMAN_BUILD_FLAGS[@]}" ${PODMAN_BUILD_EXTRA_FLAGS} \
      "${CACHE_FLAGS[@]}" \
      "${BASE_BUILD_FLAGS[@]}" \
      ${PREBASE_TAG_FLAGS[@]+"${PREBASE_TAG_FLAGS[@]}"} \
      --target prebase \
      "${BASE_DIR}"
  fi

  # Most of the time that v12 takes is for downloading repository metadata and
  # packages. Put them in the package cache while the RPMs are still being built.
  # Without them the build still works, so a failure does not matter.
  if [ "${WARM_VARIANTS}" = "true" ] && [ "${OS_ID}" = "cs9-bootc" ]; then
    podman build "${PODMAN_BUILD_FLAGS[@]}" --pull=never \
      --build-context "variant-context=${BASE_DIR}/variants/v12" \
      --build-context "common=${BASE_DIR}/common" \
      --build-arg BASE_IMAGE="${IMAGE_REPO}:prebase-${OS_ID}" \
      --build-arg DOWNLOAD_ONLY=true \
      --target microshift \
      -f "${BASE_DIR}/variants/v12/Containerfile" \
      "${BASE_DIR}" || echo "Could not fill the package cache for v12" >&2
  fi

  if [ "${BUILD_BASE}" = "true" ]; then
    echo -e "\033[32m[${OS_ID}] Building base ${base_img_canonical}\033[m"

    build_context_hash > "${ROOT_DIR}/bin/.build-context.hash"
    if [ -n "${SUDO_UID:-}" ] && [ -n "${SUDO_GID:-}" ]; then
      # Best-effort ownership fix for rootless builds.
      chown "${SUDO_UID}:${SUDO_GID}" "${ROOT_DIR}/bin/.build-context.hash" || true
    fi

    "${ROOT_DIR}/hack/retry_transient_build.sh" podman build "${PODMAN_BUILD_FLAGS[@]}" ${PODMAN_BUILD_EXTRA_FLAGS} \
      "${BASE_BUILD_FLAGS[@]}" \
      --label "io.flightctl.e2e.component=device" \
      -t "${base_img_canonical}" \
      -t "${base_img_plain}" \
      -t "${base_img_os}" \
      -t "${base_img_ver}" \
      "${BASE_DIR}"
  fi

  if [ "${BUILD_VARIANTS}" = "true" ]; then
    # Ensure the base image exists locally to avoid registry pulls
    if ! podman image exists "${base_img_canonical}"; then
      echo "[ERROR] Base image not found locally: ${base_img_canonical}" >&2
      echo "        Cannot build variants without base image." >&2
      echo "        Run with --base first or ensure base image exists." >&2
      exit 1
    fi
    echo -e "\033[32m[${OS_ID}] Building variants: ${variants_list}\033[m"

    # Join build flags into strings for safe interpolation in xargs
    PODMAN_BUILD_FLAGS_JOINED=""
    if [ "${#PODMAN_BUILD_FLAGS[@]}" -gt 0 ]; then
      for f in "${PODMAN_BUILD_FLAGS[@]}"; do
        PODMAN_BUILD_FLAGS_JOINED+=" ${f}"
      done
    fi

    EXTRA_FLAGS="${PODMAN_BUILD_EXTRA_FLAGS:-}"

    export IMAGE_REPO TAG OS_ID BASE_DIR ROOT_DIR base_img_canonical PODMAN_BUILD_FLAGS_JOINED EXTRA_FLAGS BUILD_ARG_FILE
    printf '%s\n' ${variants_list} | xargs -n1 -P "${JOBS}" -I {} bash -lc '\
      set -euo pipefail; \
      v_img_canonical="${IMAGE_REPO}:{}-'"${OS_ID}"'-'"${TAG}"'"; \
      v_img_plain="${IMAGE_REPO}:{}"; \
      v_img_os="${IMAGE_REPO}:{}-'"${OS_ID}"'"; \
      v_img_ver="${IMAGE_REPO}:{}-'"${TAG}"'"; \
      prefix() { while IFS= read -r line; do printf "[%s]\t%s\n" "$v_img_canonical" "$line"; done; }; \
      printf "\033[32m['"${OS_ID}"'] Building variant %s\033[m\n" "$v_img_canonical" | prefix; \
      "${ROOT_DIR}/hack/retry_transient_build.sh" podman build '"${PODMAN_BUILD_FLAGS_JOINED}"' --pull=never '"${EXTRA_FLAGS}"' \
        --build-context "project-root='"${ROOT_DIR}"'" \
        --build-context "variant-context='"${BASE_DIR}"'/variants/{}" \
        --build-context "common='"${BASE_DIR}"'/common" \
        --build-arg BASE_IMAGE="'"${base_img_canonical}"'" \
        --label "io.flightctl.e2e.component=device" \
        -f "'"${BASE_DIR}"'/variants/{}/Containerfile" \
        -t "$v_img_canonical" \
        -t "$v_img_plain" \
        -t "$v_img_os" \
        -t "$v_img_ver" \
        "'"${BASE_DIR}"'" 2>&1 | prefix'
  fi

# Build apps if requested
if [ "${BUILD_APPS}" = "true" ]; then
  echo -e "\033[32mBuilding app images\033[m"
  
  # Auto-detect app Containerfiles in apps directory
  # Pattern: Containerfile.<app-name>.<version>
  for containerfile in "${BASE_DIR}/apps/Containerfile."*; do
    [ -e "${containerfile}" ] || continue
    
    filename=$(basename "${containerfile}")
    
    # Extract app name and version from Containerfile.<app-name>.<version>
    # Remove "Containerfile." prefix
    name_version="${filename#Containerfile.}"
    
    # Extract version (everything after last dot)
    version="${name_version##*.}"
    
    # Extract app name (everything before last dot)
    app_name="${name_version%.*}"
    
    if [ -z "${app_name}" ] || [ -z "${version}" ]; then
      echo "Warning: Could not parse app name/version from ${filename}, skipping..."
      continue
    fi

    app_img_canonical="${APP_REPO}/${app_name}:${version}-${TAG}"
    app_img_plain="${APP_REPO}/${app_name}:${version}"

    echo -e "\033[32mBuilding app image ${app_img_canonical} (${app_name}, version ${version})\033[m"

    podman build ${PODMAN_BUILD_EXTRA_FLAGS} \
      --build-context "common=${BASE_DIR}/common" \
      --build-arg SOURCE_GIT_TAG="${SOURCE_GIT_TAG}" \
      --build-arg SOURCE_GIT_TREE_STATE="${SOURCE_GIT_TREE_STATE}" \
      --build-arg SOURCE_GIT_COMMIT="${SOURCE_GIT_COMMIT}" \
      --label "io.flightctl.e2e.component=app" \
      -f "${containerfile}" \
      -t "${app_img_canonical}" \
      -t "${app_img_plain}" \
      "${BASE_DIR}"

    echo -e "\033[32mSuccessfully built ${app_img_canonical}\033[m"
  done
fi

echo -e "\033[32mBuild completed successfully.\033[m"
