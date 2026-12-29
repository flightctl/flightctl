#!/usr/bin/env bash
# Compile the e2e suites that a CI shard runs into the Go build cache.
#
# Usage: compile_e2e_suites.sh <discovery.json> <assignments.json> <node>
set -euo pipefail

discovery="${1:?discovery file is required}"
assignments="${2:?assignments file is required}"
node="${3:?node number is required}"

# Same suite selection as run_e2e_tests.sh.
mapfile -t suites < <(jq -r --arg node "${node}" --slurpfile assignments "${assignments}" '
    ($assignments[0][$node] // []) as $wanted |
    [ .[] | .SuitePath as $suite_path | .SpecReports[]? |
      select(.LeafNodeType == "It") |
      ([.ContainerHierarchyTexts[], .LeafNodeText] | join(" ")) as $name |
      select($wanted | index($name)) | $suite_path
    ] | unique[]
' "${discovery}")

if ((${#suites[@]} > 0)); then
    echo "Compiling ${#suites[@]} suites: ${suites[*]}"
    # With /dev/null as output, go compiles into its build cache without linking.
    go test -c -o /dev/null "${suites[@]}"
fi
