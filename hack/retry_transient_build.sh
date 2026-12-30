#!/usr/bin/env bash
# Run a build command and retry it only after one of these errors, which a new
# attempt normally does not hit again:
#
# - dnf could not download repository metadata. EPEL mirrors that are a day
#   behind hand out an index whose files no longer exist anywhere; a new attempt
#   normally gets a different mirror.
# - "layer not known" from Podman. Builds that run in parallel share one image
#   store, and a build can fail while it looks up an image that another process
#   is changing. The new attempt reuses the layers built so far.
# - "image not known" for a layer that was just built, from the same cause: while
#   Podman pushes it to the registry cache, which only main does, or starts the
#   next step from it. The same words with the name of an image instead of an ID
#   can mean an image that is really missing.
#
# Every other failure is returned right away.
#
# The output of the command goes to stderr.
#
# Usage: retry_transient_build.sh <command> [args...]
set -euo pipefail

attempts="${BUILD_RETRY_ATTEMPTS:-4}"
delay="${BUILD_RETRY_SECONDS:-15}"
transient='Failed to download metadata for repo|^Error: .*layer not known|^Error: failed pushing cache to .*image not known|^Error: .*creating build container: [0-9a-f]{64}: image not known'

for ((attempt = 1; ; attempt++)); do
  # First line: number of transient errors. Second line: status of the command.
  # The probe must survive both a failed build and grep finding no matches, so
  # the subshell opts out of -e and the assignment is guarded.
  result="$(
    set +e
    "$@" 2>&1 | tee >(cat >&2) | grep -cE "${transient}"
    printf '%s\n' "${PIPESTATUS[0]}"
  )" || true
  errors="${result%%$'\n'*}"
  status="${result##*$'\n'}"
  if ((status == 0 || errors == 0 || attempt >= attempts)); then
    exit "${status}"
  fi
  echo "The build hit a transient error (attempt ${attempt}/${attempts}); retrying in ${delay}s" >&2
  sleep "${delay}"
done
