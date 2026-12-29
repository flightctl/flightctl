#!/usr/bin/env bash
# Do the part of a CI shard's setup that does not need the agent images, so that
# it overlaps with waiting for them: test certificates, helper binaries, the
# shared auxiliary services and compiling the suites of this shard.
#
# Usage: prepare_e2e_shard.sh <discovery.json> <assignments.json> <node>
set -euo pipefail

discovery="${1:?discovery file is required}"
assignments="${2:?assignments file is required}"
node="${3:?node number is required}"

ROOT_DIR="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"

# Same suite selection as run_e2e_tests.sh.
mapfile -t suites < <(jq -r --arg node "${node}" --slurpfile assignments "${assignments}" '
    ($assignments[0][$node] // []) as $wanted |
    [ .[] | .SuitePath as $suite_path | .SpecReports[]? |
      select(.LeafNodeType == "It") |
      ([.ContainerHierarchyTexts[], .LeafNodeText] | join(" ")) as $name |
      select($wanted | index($name)) | $suite_path
    ] | unique[]
' "${discovery}")

cd "${ROOT_DIR}"
make bin/.ssh/id_rsa.pub bin/e2e-certs/ca.pem
go build -o bin/ ./cmd/aux-service ./test/cmd/prewarm-e2e-vm

# There are no image bundles yet, so this only starts the services and mirrors
# the external images. The later start uploads the bundles.
bin/aux-service start all &
aux_pid=$!

if ((${#suites[@]} > 0)); then
    echo "Compiling ${#suites[@]} suites: ${suites[*]#"${ROOT_DIR}/"}"
    # With /dev/null as output, go compiles into its build cache without linking.
    go test -c -o /dev/null "${suites[@]}"
fi

wait "${aux_pid}"
