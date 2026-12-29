#!/usr/bin/env bash
# Do the part of a CI shard's setup that does not need the agent images, so that
# it overlaps with waiting for them: test certificates, helper binaries, the
# shared auxiliary services and compiling the suites of this shard.
#
# Usage: prepare_e2e_shard.sh compile <discovery.json> <assignments.json> <node>
#        prepare_e2e_shard.sh finish
#
# "compile" returns immediately and does not need the backend. "finish" waits
# for it and needs a running backend.
set -euo pipefail

phase="${1:?compile or finish is required}"
shift

cd "$(dirname "$(readlink -f "$0")")/../.."
background=test/scripts/background_step.sh

case "${phase}" in
compile)
    "${background}" start e2e-helpers go build -o bin/ ./cmd/aux-service ./test/cmd/prewarm-e2e-vm
    # Not at the same time as the helpers: they share most of their packages,
    # and two go commands would both compile them.
    # shellcheck disable=SC2016
    "${background}" start e2e-suites bash -c '
        "$0" wait e2e-helpers && test/scripts/compile_e2e_suites.sh "$@"
    ' "${background}" "$@"
    ;;
finish)
    make bin/.ssh/id_rsa.pub bin/e2e-certs/ca.pem
    "${background}" wait e2e-helpers
    # There are no image bundles yet, so this only starts the services and
    # mirrors the external images. The later start uploads the bundles.
    bin/aux-service start all
    "${background}" wait e2e-suites
    ;;
*)
    echo "Unknown phase: ${phase}" >&2
    exit 1
    ;;
esac
