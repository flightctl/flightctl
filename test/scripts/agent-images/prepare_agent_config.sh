#!/usr/bin/env bash
set -e -x -o pipefail

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
source "${SCRIPT_DIR}"/../functions

# Dup stderr to fd 3 so run_on_quadlet trace lines (test/scripts/functions) are printed, including
# when stderr is redirected (e.g. 2>/dev/null on a command substitution). Same as e2e_startup.sh.
exec 3>&2

mkdir -p bin/agent/etc/flightctl/certs

echo Requesting enrollment enrollment certificate/key and config for agent =====

ensure_organization_set

# remove any previous CSR with the same name in case it existed
./bin/flightctl delete csr/client-enrollment || true

./bin/flightctl certificate request -n client-enrollment  -d bin/agent/etc/flightctl/certs/ | tee bin/agent/etc/flightctl/config.yaml

status_update_interval=500ms
spec_fetch_interval=500ms
# Enrollment-verify overrides are opt-in (e2e only). When unset, the agent keeps its
# production defaults (interval 10s / cap 1m / steps 6).
enrollment_verify_interval=
enrollment_verify_cap=
enrollment_verify_steps=
# Use external getopt for long options
options=$(getopt -o h --long status-update-interval:,spec-fetch-interval:,enrollment-verify-interval:,enrollment-verify-cap:,enrollment-verify-steps:,help -n "$0" -- "$@")
eval set -- "$options"
while true; do
  case "$1" in
  -h|--help) echo "Usage: $0 --status-update-interval=500ms"; exit 1 ;;
  --status-update-interval) status_update_interval=$2; shift 2 ;;
  --spec-fetch-interval) spec_fetch_interval=$2; shift 2 ;;
  --enrollment-verify-interval) enrollment_verify_interval=$2; shift 2 ;;
  --enrollment-verify-cap) enrollment_verify_cap=$2; shift 2 ;;
  --enrollment-verify-steps) enrollment_verify_steps=$2; shift 2 ;;
  --) shift; break ;;
  *) echo "Invalid option: $1" >&2; exit 1 ;;
  esac
done

# - Enforce the agent to fetch the spec and update status every 500ms to improve the E2E test speed
# - Include the custom system info collectors that were defined in the container image
# - Enrollment-verify-* are appended only when explicitly passed (e2e agent-images.mk), so
#   prepare-agent-config for local/kind deploy keeps production enrollment backoff defaults.
{
  cat <<EOF
spec-fetch-interval: $spec_fetch_interval
status-update-interval: $status_update_interval
# E2E agents should reconnect quickly after a service restart/restore instead
# of backing off to the production 5m cap. Tests still verify the reconnect.
# The base delay has a 2s validation floor; only spec/status polling is 500ms.
spec-fetch-error-base-delay: 2s
spec-fetch-error-max-delay: 0m10s
# A restarted service can leave a connection attempt at an address that no longer
# answers. Linux only gives up after about 2 minutes, and production keeps that.
connect-timeout: 10s
# Keep system-info collection at its historical e2e cadence; only the
# spec/status polls need to be fast.
system-info-periodic:
  interval: 2s
EOF
  if [[ -n "$enrollment_verify_interval" ]]; then
    echo "enrollment-verify-interval: $enrollment_verify_interval"
  fi
  if [[ -n "$enrollment_verify_cap" ]]; then
    echo "enrollment-verify-cap: $enrollment_verify_cap"
  fi
  if [[ -n "$enrollment_verify_steps" ]]; then
    echo "enrollment-verify-steps: $enrollment_verify_steps"
  fi
  cat <<EOF
system-info-custom:
  - siteName
  - emptyValue
EOF
} | tee -a bin/agent/etc/flightctl/config.yaml
