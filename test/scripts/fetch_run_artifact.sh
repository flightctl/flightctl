#!/usr/bin/env bash
# Download an artifact of the current workflow run as soon as another job of the
# run has uploaded it, so that a job can start before its inputs are ready.
#
# Usage: fetch_run_artifact.sh <artifact> <producer> <destination>
#
#   producer  Start of the name of the job that uploads the artifact. Waiting
#             stops when that job ended without producing it.
#
# Requires GH_TOKEN with actions:read. Many jobs share one API request budget
# per repository, so polling uses conditional requests: GitHub does not count
# the "304 Not Modified" answers.
set -euo pipefail

artifact="${1:?artifact name is required}"
producer="${2:?producer job name is required}"
destination="${3:?destination directory is required}"

run_url="${GITHUB_API_URL:-https://api.github.com}/repos/${GITHUB_REPOSITORY:?}/actions/runs/${GITHUB_RUN_ID:?}"
timeout="${ARTIFACT_TIMEOUT_SECONDS:-2700}"
interval="${ARTIFACT_POLL_SECONDS:-10}"
producer_interval="${ARTIFACT_PRODUCER_POLL_SECONDS:-120}"

scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT

# get <url> <file>: fetch url into file. A failed or unmodified request leaves
# the previous content in place, and the next attempt tries again.
get() {
  local url="$1" file="$2" etag="" code
  [[ -f "${file}.etag" ]] && etag="$(<"${file}.etag")"
  code="$(curl -sS --max-time 30 -o "${file}.new" -D "${file}.headers" -w '%{http_code}' \
    -H "Authorization: Bearer ${GH_TOKEN:?}" -H "Accept: application/vnd.github+json" \
    ${etag:+-H "If-None-Match: ${etag}"} "${url}" || true)"
  if [[ "${code}" == "200" ]]; then
    mv "${file}.new" "${file}"
    sed -n 's/^[Ee][Tt][Aa][Gg]: *//p' "${file}.headers" | tr -d '\r' > "${file}.etag"
  elif [[ "${code}" != "304" ]]; then
    echo "GitHub API answered '${code}' for ${url##*/}; retrying"
  fi
}

available() {
  get "${run_url}/artifacts?name=${artifact//+/%2B}&per_page=1" "${scratch}/artifacts"
  jq -e '[.artifacts[]? | select(.expired == false)] | length > 0' "${scratch}/artifacts" >/dev/null 2>&1
}

producer_stopped() {
  get "${run_url}/jobs?per_page=100" "${scratch}/jobs"
  jq -e --arg producer "${producer}" \
    '[.jobs[]? | select(.name | startswith($producer)) | select(.status == "completed" and .conclusion != "success")] | length > 0' \
    "${scratch}/jobs" >/dev/null 2>&1
}

echo "Waiting for artifact ${artifact}"
start="${SECONDS}"
next_producer_check="${producer_interval}"
until available; do
  waited=$((SECONDS - start))
  if ((waited >= timeout)); then
    echo "Timed out after ${waited}s waiting for artifact ${artifact}"
    exit 1
  fi
  if ((waited >= next_producer_check)); then
    next_producer_check=$((waited + producer_interval))
    # The upload may have happened between the two requests.
    if producer_stopped && ! available; then
      echo "Job '${producer}' ended without artifact ${artifact}"
      exit 1
    fi
  fi
  sleep "${interval}"
done

echo "Artifact ${artifact} is available after $((SECONDS - start))s; downloading"
mkdir -p "${destination}"
gh run download "${GITHUB_RUN_ID}" --repo "${GITHUB_REPOSITORY}" --name "${artifact}" --dir "${destination}"
echo "Downloaded ${artifact} after $((SECONDS - start))s"
