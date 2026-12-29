#!/usr/bin/env bash
# Run part of a CI job next to its other steps.
#
# Usage: background_step.sh start <name> <command> [args...]
#        background_step.sh wait <name>
#        background_step.sh finished <name>
#        background_step.sh stop <name>
#
# "wait" prints the output of the command and exits with its status. "finished"
# succeeds when the command ended, with any status. "stop" ends a command that
# still runs, and does nothing otherwise.
set -euo pipefail

action="${1:?action is required}"
name="${2:?name is required}"
shift 2

dir="${RUNNER_TEMP:-/tmp}/flightctl-background-steps"
log="${dir}/${name}.log"
status="${dir}/${name}.status"
pid="${dir}/${name}.pid"

case "${action}" in
start)
    mkdir -p "${dir}"
    rm -f "${status}"
    # The output goes straight to a file: a daemon that the command leaves
    # behind would keep a pipe open.
    # shellcheck disable=SC2016
    setsid bash -c '
        status="$1"; shift
        code=0
        printf "%(%T)T started\n" -1
        "$@" || code=$?
        printf "%(%T)T finished with status %d\n" -1 "${code}"
        echo "${code}" > "${status}.tmp"
        mv "${status}.tmp" "${status}"
    ' background-step "${status}" "$@" > "${log}" 2>&1 < /dev/null &
    echo "$!" > "${pid}"
    echo "Started ${name} in the background"
    ;;
wait)
    timeout="${BACKGROUND_STEP_TIMEOUT_SECONDS:-1200}"
    start="${SECONDS}"
    failure=""
    until [[ -f "${status}" ]]; do
        if ! kill -0 "$(cat "${pid}")" 2>/dev/null; then
            [[ -f "${status}" ]] || failure="stopped without a status"
            break
        fi
        if ((SECONDS - start >= timeout)); then
            failure="did not finish within ${timeout}s"
            break
        fi
        sleep 1
    done
    echo "Waited $((SECONDS - start))s for ${name}"
    cat "${log}"
    if [[ -n "${failure}" ]]; then
        echo "ERROR: ${name} ${failure}" >&2
        exit 1
    fi
    exit "$(<"${status}")"
    ;;
finished)
    [[ -f "${status}" ]]
    ;;
stop)
    if [[ -f "${pid}" && ! -f "${status}" ]]; then
        kill -TERM -- "-$(<"${pid}")" 2>/dev/null || true
    fi
    ;;
*)
    echo "Unknown action: ${action}" >&2
    exit 1
    ;;
esac
