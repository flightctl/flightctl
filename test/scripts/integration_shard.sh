#!/usr/bin/env bash
# Print the integration test packages that belong to one CI shard.
#
# Usage: integration_shard.sh INDEX TOTAL   (INDEX is 0-based)
#
# The package list always comes from "go list", so a new suite is assigned to a
# shard without being registered here. Weights only balance the shards: they are
# approximate suite durations in seconds, and unlisted packages get the default.
# "Heaviest package to the least loaded shard" is deterministic, so all shards of
# a run agree on the assignment.
set -euo pipefail

if [[ $# -ne 2 || ! "$1" =~ ^[0-9]+$ || ! "$2" =~ ^[1-9][0-9]*$ || "$1" -ge "$2" ]]; then
  echo "usage: $0 INDEX TOTAL (0 <= INDEX < TOTAL)" >&2
  exit 2
fi

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

prefix="$(go list -m)/test/integration"
packages="$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./test/integration/...)"

awk -v prefix="${prefix}/" '
  BEGIN {
    weight["agent"] = 40
    weight["firmwareupdater"] = 30
    weight["registryauth"] = 40
    weight["service"] = 50
    weight["store"] = 50
    weight["tasks"] = 25
    weight["tasks/vmrender"] = 15
  }
  NF {
    name = $0
    sub("^" prefix, "", name)
    printf "%d %s\n", (name in weight) ? weight[name] : 8, $0
  }
' <<<"${packages}" | sort -k1,1nr -k2,2 | awk -v shard="$1" -v total="$2" '
  {
    target = 0
    for (i = 1; i < total; i++) if (load[i] < load[target]) target = i
    load[target] += $1
    if (target == shard) print $2
  }
'
