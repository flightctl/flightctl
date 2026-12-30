#!/usr/bin/env bash
# Handle the images that tests take from public registries. They are pinned in
# test/harness/containers/images.lock, and the main branch keeps a copy of each
# in one repository, the mirror. The Go tests use the same file and mirror, see
# test/harness/containers/images.go.
#
# Usage: test_images.sh pull <docker|podman> <image>...
#        test_images.sh pull-node <docker|podman> <kind node> <image>...
#        test_images.sh preload-e2e
#        test_images.sh publish
#        test_images.sh update
#
#   pull       Make images available locally under their usual names. Takes them
#              from the mirror, or from their own registry if that fails. Does
#              nothing for images that already exist with the locked content.
#   pull-node  The same for the containerd of a kind node.
#   preload-e2e  Pull the images of the auxiliary services before the tests. CI
#              does this; elsewhere the services pull them when they start.
#   publish    Copy the images that the mirror does not have yet. Only the main
#              branch does this. Needs a registry login.
#   update     Pin the images to what their tags point to now.
set -euo pipefail

mirror="${TEST_IMAGE_MIRROR:-ghcr.io/flightctl/ci-images}"
script="$(readlink -f "$0")"
lock="$(dirname "${script}")/../harness/containers/images.lock"
attempts=3
wait_seconds="${TEST_IMAGE_WAIT_SECONDS:-5}"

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

pull_local() {
    "${cli}" pull -q "$1" >/dev/null || return 1
    # A digest reference is already the name the tests use.
    [[ "$2" == *@* ]] || "${cli}" tag "$1" "$2"
}

pull_node() {
    "${cli}" exec "${node}" crictl pull "$1" >/dev/null || return 1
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
        get pull_node "${image}"
    done
    ;;
preload-e2e)
    # Images that auxiliary services start while the tests run. They are
    # pulled into the container store during setup, so a sealed test phase
    # does not need an external registry.
    cli=podman
    for image in \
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
        registry.access.redhat.com/ubi9/python-312:latest; do
        is_current "${image}" || get pull_local "${image}"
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
