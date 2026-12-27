#!/usr/bin/env bash
# Runs the store, service, and task suites of the previous release on an
# integration database with the schema of this checkout. During an upgrade,
# services of the previous release use the new schema.
#
# Usage: run_previous_release_integration.sh [suite...]
# Environment: PREVIOUS_RELEASE (branch), INTEGRATION_PROCS, REPORTS
set -euo pipefail

PREVIOUS_RELEASE="${PREVIOUS_RELEASE:-release-1.5}"
root="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)"
reports="${REPORTS:-${root}/reports}"
suites=("$@")
[ ${#suites[@]} -gt 0 ] || suites=(store service tasks)

# These tests check the migration or the schema of the previous release, or
# store catalog items without a catalog.
skipped=(
	"When migrating pre-constraint policies it should preserve stored bindings and accounting"
	"When a full catalog is revoked it should deliver policy and migrate at capacity"
	"When migration detects an unexpected policy digest mismatch it should fail closed"
	"When mappings are stored it should persist stable identity, lifecycle revisions, and DeviceLabel ownership"
	"When fleets reference catalog items it should filter across all reference types and organizations"
)

revision="origin/${PREVIOUS_RELEASE}"
if ! git -C "${root}" rev-parse --verify --quiet "${revision}^{commit}" >/dev/null; then
	git -C "${root}" fetch origin "${PREVIOUS_RELEASE}:refs/remotes/${revision}"
fi
worktree="$(mktemp -d)/${PREVIOUS_RELEASE}"
trap 'git -C "${root}" worktree remove --force "${worktree}"; rmdir "$(dirname "${worktree}")"' EXIT
git -C "${root}" worktree add --detach "${worktree}" "${revision}"

skip_flags=()
for test in "${skipped[@]}"; do
	if ! grep -rqF "${test}" "${worktree}/test/integration"; then
		echo "error: ${PREVIOUS_RELEASE} has no test \"${test}\"; update the list in $0" >&2
		exit 1
	fi
	skip_flags+=("--skip=${test}")
done

(cd "${root}" && go run ./test/integration/preflight ensure)

mkdir -p "${reports}"
cd "${worktree}"
go run github.com/onsi/ginkgo/v2/ginkgo run \
	--race \
	--procs="${INTEGRATION_PROCS:-4}" \
	--timeout="${TIMEOUT:-30m}" \
	--output-dir="${reports}" \
	--junit-report=junit_previous_release_test.xml \
	--keep-going \
	"${skip_flags[@]}" \
	"${suites[@]/#/./test/integration/}"
