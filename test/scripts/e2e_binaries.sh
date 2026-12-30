#!/usr/bin/env bash
# Compile the e2e binaries once per CI run instead of once per shard.
#
# Usage: e2e_binaries.sh pack <discovery.json> <assignments.json> <directory>
#        e2e_binaries.sh unpack <discovery.json> <assignments.json> <node> <directory>
#
# "pack" writes the test helpers and all assigned suites to the directory. It
# expects the suites where "ginkgo build" puts them. "unpack" restores the
# helpers and the suites of one node to the same places.
set -euo pipefail

action="${1:?pack or unpack is required}"
discovery="${2:?discovery file is required}"
assignments="${3:?assignments file is required}"
shift 3

cd "$(dirname "$(readlink -f "$0")")/../.."
helpers=(bin/ginkgo bin/aux-service bin/prewarm-e2e-vm bin/flightctl-test-editor bin/coredns bin/git-server-image.tar)

# suites <node>: the binaries of the suites with specs for the node, or for any
# node when it is empty. Same suite selection as run_e2e_tests.sh.
suites() {
    jq -r --arg node "$1" --arg root "${PWD}/" --slurpfile assignments "${assignments}" '
        (if $node == "" then [$assignments[0][][]] else $assignments[0][$node] // [] end) as $wanted |
        [ .[] | .SuitePath as $suite_path | .SpecReports[]? |
          select(.LeafNodeType == "It") |
          ([.ContainerHierarchyTexts[], .LeafNodeText] | join(" ")) as $name |
          select($wanted | index($name)) | $suite_path
        ] | unique[] | ltrimstr($root) | "\(.)/\(split("/") | last).test"
    ' "${discovery}"
}

case "${action}" in
pack)
    directory="${1:?directory is required}"
    go build -ldflags="-s -w" -o bin/ github.com/onsi/ginkgo/v2/ginkgo ./cmd/aux-service ./test/cmd/prewarm-e2e-vm ./test/cmd/flightctl-test-editor

    # The shards need CoreDNS for their local DNS, and a git server image for
    # the auxiliary services. Both are fetched or built here, where the network
    # is available, instead of on every shard.
    coredns_version=1.14.7
    curl -fsSL --retry 3 --retry-all-errors --retry-delay 2 \
        -o /tmp/coredns.tgz "https://github.com/coredns/coredns/releases/download/v${coredns_version}/coredns_${coredns_version}_linux_amd64.tgz"
    tar -xzf /tmp/coredns.tgz -C bin coredns
    chmod +x bin/coredns
    rm -f /tmp/coredns.tgz

    podman build -q -f test/scripts/Containerfile.gitserver -t localhost/git-server:latest test/scripts
    podman save --format oci-archive -o bin/git-server-image.tar localhost/git-server:latest

    list="$(suites "")"
    mapfile -t files <<< "${list}"
    for file in "${helpers[@]}" "${files[@]}"; do
        mkdir -p "${directory}/$(dirname "${file}")"
        zstd -q -T0 -3 -o "${directory}/${file}.zst" "${file}"
    done
    du -sh "${directory}"
    ;;
unpack)
    node="${1:?node number is required}"
    directory="${2:?directory is required}"
    list="$(suites "${node}")"
    files=()
    [[ -z "${list}" ]] || mapfile -t files <<< "${list}"
    for file in "${helpers[@]}" "${files[@]}"; do
        mkdir -p "$(dirname "${file}")"
        zstd -q -d -f -o "${file}" "${directory}/${file}.zst"
        chmod +x "${file}"
        echo "Unpacked ${file}"
    done
    ;;
*)
    echo "Unknown action: ${action}" >&2
    exit 1
    ;;
esac
