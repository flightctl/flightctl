#!/usr/bin/env bash
# Handle the images that tests and development deployments take from public registries. They are pinned in
# test/harness/containers/images.lock, and the main branch keeps a copy of each
# in one repository, the mirror. The Go tests use the same file and mirror, see
# test/harness/containers/images.go.
#
# Usage: test_images.sh pull <docker|podman> <image>...
#        test_images.sh pull-node <docker|podman> <kind node> <image>...
#        test_images.sh fetch [aux|kind|quadlets]...
#        test_images.sh publish
#        test_images.sh update
#
#   pull       Make images available locally under their usual names. Takes them
#              from the mirror, or from their own registry if that fails. Does
#              nothing for images that already exist with the locked content.
#   pull-node  The same for the containerd of a kind node.
#   fetch      Make all images available that something needs, so it does not
#              have to pull them when it starts: the auxiliary services of the
#              e2e tests (aux), Flight Control in kind (kind), or Flight Control
#              in quadlets (quadlets, needs root, and OS selects the images).
#              The default is aux, and kind if there is a cluster. A failure is
#              only a warning: whatever needs the image pulls it later.
#   publish    Copy the images that the mirror does not have yet. Only the main
#              branch does this. Needs a registry login.
#   update     Pin the images to what their tags point to now.
set -euo pipefail

mirror="${TEST_IMAGE_MIRROR:-ghcr.io/flightctl/ci-images}"
script="$(readlink -f "$0")"
root="$(dirname "${script}")/../.."
lock="${root}/test/harness/containers/images.lock"
attempts=3
wait_seconds="${TEST_IMAGE_WAIT_SECONDS:-5}"
# A registry that hangs must not keep the others from being tried.
pull_timeout="${TEST_IMAGE_PULL_TIMEOUT:-10m}"

digest_of() { awk -v image="$1" '$1 == image { print $2 }' "${lock}"; }
locked_images() { awk 'NF == 2 && $1 !~ /^#/ { print $1 }' "${lock}"; }

# repository_of returns an image reference without its tag or digest.
repository_of() {
    local image="$1"
    if [[ "${image}" == *@* ]]; then
        printf '%s\n' "${image%@*}"
    else
        printf '%s\n' "${image%:*}"
    fi
}

# Whether the image exists locally with its locked content. Without an entry in
# the lock file, any content will do.
is_current() {
    local digests
    digests="$("${cli}" image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$1" 2>/dev/null)" &&
        [[ "${digests}" == *"$(digest_of "$1")"* ]]
}

limited() { timeout --foreground --kill-after=10s "${pull_timeout}" "$@"; }

pull_local() {
    limited "${cli}" pull -q "$1" >/dev/null || return 1
    # A digest reference is already the name the tests use.
    [[ "$2" == *@* ]] || "${cli}" tag "$1" "$2"
}

# The same for the containerd of the node.
is_current_on_node() {
    local entry digest
    entry="$("${cli}" exec "${node}" ctr -n k8s.io images list "name==$1" 2>/dev/null)" &&
        digest="$(digest_of "$1")" && [[ -n "${digest}" && "${entry}" == *"${digest}"* ]]
}

pull_node() {
    limited "${cli}" exec "${node}" crictl pull "$1" >/dev/null || return 1
    # containerd serves a pulled manifest by its digest without a tag.
    [[ "$2" == *@* ]] || "${cli}" exec "${node}" ctr -n k8s.io images tag --force "$1" "$2" >/dev/null
}

# get <function> <image>: call the function with each source until one works.
get() {
    local fetch="$1" image="$2" digest attempt source
    digest="$(digest_of "${image}")"
    local sources=("${mirror}@${digest}" "$(repository_of "${image}")@${digest}")
    if [[ -z "${digest}" ]]; then
        echo "::warning::${image} is not in images.lock, so it has no copy in the mirror" >&2
        sources=("${image}")
    fi
    for ((attempt = 1; attempt <= attempts; attempt++)); do
        for source in "${sources[@]}"; do
            if "${fetch}" "${source}" "${image}"; then
                echo "Got ${image} from ${source}"
                return 0
            fi
        done
        ((attempt == attempts)) || sleep "${wait_seconds}"
    done
    echo "ERROR: could not get ${image}" >&2
    return 1
}

aux_images() {
    printf '%s\n' \
        cr.jaegertracing.io/jaegertracing/jaeger:2.16.0 \
        docker.io/busybox:latest \
        docker.io/library/postgres:16 \
        docker.io/library/postgres:17-alpine \
        docker.io/prom/prometheus:latest \
        ghcr.io/guacsec/trustd:0.4.11 \
        ghcr.io/kubeflow/hub/server:v0.3.10 \
        quay.io/flightctl/e2eregistry:2 \
        quay.io/flightctl-tests/nginx:1.28-alpine-slim \
        quay.io/keycloak/keycloak:26.5.5 \
        registry.access.redhat.com/ubi9/python-312:latest
}

# The domain has no effect on the images, but the chart requires one.
kind_images() {
    helm template flightctl "${root}/deploy/helm/flightctl" \
        --values "${root}/deploy/helm/flightctl/values.nodeport.yaml" \
        --set global.baseDomain=example.com --set ui.enabled=false |
        sed -nE 's/^ *(- )?image: *"?([^"[:space:]]+)"? *$/\2/p'
}

quadlet_images() {
    awk '$1 == "image:" { image = $2 } $1 == "tag:" { gsub(/"/, "", $2); print image ":" $2 }' \
        "${root}/packaging/images/${OS:-el9}/local-images.yaml"
    sed -n '/{{/d; s/^Image=//p' "${root}"/deploy/podman/*/*.container
}

# only_locked drops the images that have no copy in the mirror.
only_locked() {
    local image
    sort -u | while read -r image; do
        if [[ -n "$(digest_of "${image}")" ]]; then
            printf '%s\n' "${image}"
        elif [[ "${image}" != *flightctl-* ]]; then
            echo "${image} is not in images.lock, so it is not fetched in advance" >&2
        fi
    done
}

# fetch_with <pull arguments>...: pull the images from stdin, several at a time.
fetch_with() { only_locked | xargs -r -P 5 -I{} "${script}" "$@" {}; }

fetch() {
    local nodes
    case "$1" in
    aux) aux_images | fetch_with pull podman ;;
    quadlets) quadlet_images | fetch_with pull podman ;;
    kind)
        nodes="$(kind get nodes 2>/dev/null)"
        for node in ${nodes}; do
            for cli in docker podman; do
                "${cli}" container inspect "${node}" >/dev/null 2>&1 && break
            done
            kind_images | fetch_with pull-node "${cli}" "${node}"
        done
        ;;
    *)
        echo "Unknown user of images: $1" >&2
        return 1
        ;;
    esac
}

publish_one() {
    local image="$1" digest tag
    digest="$(digest_of "${image}")"
    if skopeo inspect --raw "docker://${mirror}@${digest}" >/dev/null 2>&1; then
        echo "${image} is up to date"
        return 0
    fi
    # Tests use the digest. The tag keeps the image from being cleaned up, and
    # shows what it is.
    tag="$(tr '/:@' '---' <<<"${image}")-${digest:7:12}"
    echo "Copying ${image} to ${mirror}:${tag}"
    # Recent skopeo versions fail to copy the signatures of Red Hat images. The
    # digest pins the content anyway.
    skopeo copy --quiet --all --preserve-digests --remove-signatures --retry-times 5 \
        "docker://$(repository_of "${image}")@${digest}" "docker://${mirror}:${tag}"
}

action="${1:?action is required}"
shift
case "${action}" in
pull)
    cli="${1:?container CLI is required}"
    shift
    for image in "$@"; do
        is_current "${image}" || get pull_local "${image}"
    done
    ;;
pull-node)
    cli="${1:?container CLI is required}"
    node="${2:?node is required}"
    shift 2
    for image in "$@"; do
        is_current_on_node "${image}" || get pull_node "${image}"
    done
    ;;
fetch)
    if (($# == 0)); then
        set -- aux
        [[ -z "$(kind get nodes 2>/dev/null)" ]] || set -- aux kind
    fi
    for user in "$@"; do
        fetch "${user}" || echo "::warning::Could not fetch all images for ${user} in advance" >&2
    done
    ;;
publish)
    locked_images | xargs -P 4 -I{} "${script}" publish-one {}
    ;;
publish-one)
    publish_one "${1:?image is required}"
    ;;
update)
    updated="$(mktemp)"
    trap 'rm -f "${updated}"' EXIT
    while read -r line; do
        image="${line%% *}"
        if [[ -z "${line}" || "${line}" == "#"* ]]; then
            printf '%s\n' "${line}"
            continue
        fi
        digest="$(skopeo inspect --retry-times 3 --raw "docker://${image}" | skopeo manifest-digest /dev/stdin)"
        printf '%s %s\n' "${image}" "${digest}"
    done <"${lock}" >"${updated}"
    cat "${updated}" >"${lock}"
    ;;
*)
    echo "Unknown action: ${action}" >&2
    exit 1
    ;;
esac
