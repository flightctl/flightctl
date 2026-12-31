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
# the "304 Not Modified" answers. All fetches of a job share the two lists that
# they poll, so waiting for many artifacts costs as much as waiting for one.
set -euo pipefail

artifact="${1:?artifact name is required}"
producer="${2:?producer job name is required}"
destination="${3:?destination directory is required}"

run_url="${GITHUB_API_URL:-https://api.github.com}/repos/${GITHUB_REPOSITORY:?}/actions/runs/${GITHUB_RUN_ID:?}"
timeout="${ARTIFACT_TIMEOUT_SECONDS:-2700}"
interval="${ARTIFACT_POLL_SECONDS:-5}"
producer_interval="${ARTIFACT_PRODUCER_POLL_SECONDS:-60}"
attempt="${GITHUB_RUN_ATTEMPT:-1}"

shared="${RUNNER_TEMP:-/tmp}/run-artifacts-${GITHUB_RUN_ID}-${attempt}"
mkdir -p "${shared}"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT

# get <url> <name> <seconds>: refresh the shared copy of url, unless another
# process did so in the last seconds, and copy it to the scratch directory. A
# failed or unmodified request keeps the previous content, and the next attempt
# tries again.
get() {
  local url="$1" file="${shared}/$2" age="$3" etag="" code
  (
    flock 9
    if [[ ! -f "${file}.checked" ]] || (($(date +%s) - $(stat -c %Y "${file}.checked") >= age)); then
      [[ ! -f "${file}.etag" ]] || etag="$(<"${file}.etag")"
      code="$(curl -sS --max-time 30 -o "${file}.new" -D "${file}.headers" -w '%{http_code}' \
        -H "Authorization: Bearer ${GH_TOKEN:?}" -H "Accept: application/vnd.github+json" \
        ${etag:+-H "If-None-Match: ${etag}"} "${url}" || true)"
      if [[ "${code}" == "200" ]]; then
        mv "${file}.new" "${file}"
        sed -n 's/^[Ee][Tt][Aa][Gg]: *//p' "${file}.headers" | tr -d '\r' > "${file}.etag"
      elif [[ "${code}" != "304" ]]; then
        echo "GitHub API answered '${code}' for ${url##*/}; retrying"
      fi
      touch "${file}.checked"
    fi
    [[ ! -f "${file}" ]] || cp "${file}" "${scratch}/$2"
  ) 9> "${file}.lock"
}

# A run that is started again keeps the artifacts of its earlier attempts. Then
# only one that is newer than the start of its current producer counts: a
# producer that did not run again still has its old start time.
oldest_valid() {
  if ((attempt <= 1)); then
    echo ""
    return
  fi
  get "${run_url}/jobs?per_page=100" jobs "${interval}" >&2
  jq -r --arg producer "${producer}" \
    '[.jobs[]? | select(.name | startswith($producer)) | .started_at // "9999"] | min // "9999"' "${scratch}/jobs"
}

# select_artifact <list>: write the newest matching entry of the list.
select_artifact() {
  jq -e --arg name "${artifact}" --arg since "${since}" \
    '[.artifacts[]? | select(.name == $name and .expired == false and .created_at >= $since)] |
      max_by(.created_at) // empty' "${scratch}/$1" > "${scratch}/artifact" 2>/dev/null
}

available() {
  local since
  since="$(oldest_valid)" || return 1
  get "${run_url}/artifacts?per_page=100" artifacts "${interval}"
  [[ -f "${scratch}/artifacts" ]] || return 1
  if select_artifact artifacts; then
    return 0
  fi
  # The list has the newest 100 artifacts, more than a run normally produces.
  if jq -e '.total_count > 100' "${scratch}/artifacts" >/dev/null; then
    get "${run_url}/artifacts?name=${artifact//+/%2B}&per_page=100" "artifacts-${artifact}" "${interval}"
    [[ -f "${scratch}/artifacts-${artifact}" ]] && select_artifact "artifacts-${artifact}"
    return
  fi
  return 1
}

producer_stopped() {
  get "${run_url}/jobs?per_page=100" jobs "${producer_interval}"
  jq -e --arg producer "${producer}" \
    '[.jobs[]? | select(.name | startswith($producer)) | select(.status == "completed" and .conclusion != "success")] | length > 0' \
    "${scratch}/jobs" >/dev/null 2>&1
}

# One connection to the artifact storage is much slower than the network of the
# runner, and so is unpacking while downloading. The zip checksums verify the
# result.
download_ranges() {
  local size url zip chunk connections offset pid pids=() result=0
  size="$(jq -er '.size_in_bytes' "${scratch}/artifact")" || return 1
  url="$(curl -sS --max-time 30 -o /dev/null -w '%{redirect_url}' -H "Authorization: Bearer ${GH_TOKEN:?}" \
    "$(jq -r '.archive_download_url' "${scratch}/artifact")")" || return 1
  [[ -n "${url}" ]] || return 1

  # The URL expires after a minute, so all ranges start right away.
  connections=$((size / (16 << 20) + 1))
  ((connections <= 8)) || connections=8
  chunk=$((size / connections + 1))
  zip="$(mktemp "${destination}/.artifact.XXXXXX")"
  for ((offset = 0; offset < size; offset += chunk)); do
    curl -fsS --speed-limit 100000 --speed-time 30 -r "${offset}-$((offset + chunk - 1))" "${url}" |
      dd of="${zip}" bs=1M iflag=fullblock oflag=seek_bytes seek="${offset}" conv=notrunc status=none &
    pids+=("$!")
  done
  for pid in "${pids[@]}"; do
    wait "${pid}" || result=1
  done
  if ((result == 0)); then
    unzip -q -o "${zip}" -d "${destination}" || result=1
  fi
  rm -f "${zip}"
  return "${result}"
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
    if producer_stopped && sleep "${interval}" && ! available; then
      echo "Job '${producer}' ended without artifact ${artifact}"
      exit 1
    fi
  fi
  sleep "${interval}"
done

echo "Artifact ${artifact} is available after $((SECONDS - start))s; downloading"
mkdir -p "${destination}"
# An artifact can be in the list a moment before it can be downloaded, so the
# first answers may be "404 Not Found".
for try in 1 2 3 4 5; do
  download_ranges && break
  echo "Downloading ${artifact} in ranges failed; downloading it with gh"
  gh run download "${GITHUB_RUN_ID}" --repo "${GITHUB_REPOSITORY}" --name "${artifact}" --dir "${destination}" && break
  if ((try == 5)); then
    echo "Downloading ${artifact} failed ${try} times"
    exit 1
  fi
  sleep "$((try * interval))"
done
echo "Downloaded ${artifact} after $((SECONDS - start))s"
if [[ -f "${shared}/artifacts.headers" ]]; then
  sed -nE 's/^x-ratelimit-(limit|remaining): *([0-9]+).*/GitHub API requests \1: \2/Ip' "${shared}/artifacts.headers"
fi
