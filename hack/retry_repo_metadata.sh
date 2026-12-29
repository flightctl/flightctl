#!/usr/bin/env bash
# Run a build command and retry it only when dnf could not download repository
# metadata. EPEL mirrors that are a day behind hand out an index whose files no
# longer exist anywhere; a new attempt normally gets a different mirror. Every
# other failure is returned right away.
#
# The output of the command goes to stderr.
#
# Usage: retry_repo_metadata.sh <command> [args...]
set -uo pipefail

attempts="${REPO_METADATA_ATTEMPTS:-4}"
delay="${REPO_METADATA_RETRY_SECONDS:-15}"

for ((attempt = 1; ; attempt++)); do
  # First line: number of metadata errors. Second line: status of the command.
  result="$(
    "$@" 2>&1 | tee >(cat >&2) | grep -c "Failed to download metadata for repo"
    echo "${PIPESTATUS[0]}"
  )"
  errors="${result%%$'\n'*}"
  status="${result##*$'\n'}"
  if ((status == 0 || errors == 0 || attempt >= attempts)); then
    exit "${status}"
  fi
  echo "Repository metadata download failed (attempt ${attempt}/${attempts}); retrying in ${delay}s" >&2
  sleep "${delay}"
done
