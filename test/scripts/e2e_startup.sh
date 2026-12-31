#!/usr/bin/env bash
set -euo pipefail

# Get the project root directory (where the bin/ directory is located)
SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"
source "${SCRIPT_DIR}"/functions
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=test/scripts/functions
source "${SCRIPT_DIR}/functions"
FLIGHTCTL_BIN="${PROJECT_ROOT}/bin/flightctl"

# Check if flightctl binary exists
if [[ ! -x "${FLIGHTCTL_BIN}" ]]; then
    echo "❌ [Startup] Error: flightctl binary not found at ${FLIGHTCTL_BIN}"
    echo "    Please run 'make build-cli' first to build the flightctl CLI"
    exit 1
fi

echo "🔄 [Startup] Starting global E2E environment setup..."

# Ensure CLI is configured with correct endpoint
# API_ENDPOINT should be set by run_e2e_tests.sh or environment
if [[ -n "${API_ENDPOINT:-}" ]]; then
    echo "🔄 [Startup] Using API endpoint: ${API_ENDPOINT}"
    # Try to login/configure the CLI if not already configured
    # Use --insecure-skip-tls-verify for self-signed certs
    if ! "${FLIGHTCTL_BIN}" get device -o name &>/dev/null; then
        echo "🔄 [Startup] CLI not configured, attempting login..."
        
        # Check if we're in Quadlet mode
        if [[ "${E2E_ENVIRONMENT:-}" == "quadlet" ]]; then
            PAM_LOGIN_NEEDED=true
            # Check if AAP token is provided for Quadlet AAP authentication
            if [[ -n "${E2E_AAP_TOKEN:-}" ]]; then
                echo "🔄 [Startup] Using AAP token authentication for Quadlet environment..."
                if LOGIN_OUTPUT=$("${FLIGHTCTL_BIN}" login "${API_ENDPOINT}" --insecure-skip-tls-verify --token "${E2E_AAP_TOKEN}" 2>&1); then
                    echo "✅ [Startup] CLI login successful with AAP token"
                    PAM_LOGIN_NEEDED=false
                else
                    echo "⚠️  [Startup] Warning: Could not login to API at ${API_ENDPOINT} with AAP token"
                    echo "    Login error output:"
                    echo "${LOGIN_OUTPUT}" | sed 's/^/    /'
                    echo "    Falling back to PAM login."
                fi
            fi

            if [[ "${PAM_LOGIN_NEEDED}" == "true" ]]; then
                # PAM mode
                echo "🔄 [Startup] Setting up PAM admin user for Quadlet environment..."
                PAM_USER="${E2E_PAM_USER:-admin}"
                PAM_PASS="${E2E_PAM_PASSWORD:-${E2E_DEFAULT_PAM_PASSWORD:-flightctl-e2e}}"
                # Dup stderr to fd 3 so run_on_quadlet trace (in test/scripts/functions) survives per-call 2>/dev/null.
                exec 3>&2
                setup_pam_admin_user || echo "⚠️  [Startup] Warning: PAM admin user setup did not complete (see messages above)"

                # Login with PAM credentials (capture output so we can print the exact error on failure)
                set +e
                LOGIN_OUTPUT=$("${FLIGHTCTL_BIN}" login "${API_ENDPOINT}" --insecure-skip-tls-verify -u "${PAM_USER}" -p "${PAM_PASS}" 2>&1)
                LOGIN_EXIT=$?
                set -e
                if [[ "${LOGIN_EXIT}" -ne 0 ]]; then
                    echo "⚠️  [Startup] Warning: Could not login to API at ${API_ENDPOINT} with PAM user '${PAM_USER}'"
                    echo "    Login error output:"
                    echo "${LOGIN_OUTPUT}" | sed 's/^/    /'
                    echo "    Tests may fail if CLI is not configured."
                else
                    echo "✅ [Startup] CLI login successful with PAM user '${PAM_USER}'"
                fi
            fi
        else
            # Non-Quadlet (K8s) - try no-auth first, then token login (e.g. after deploy, token may be expired)
            if "${FLIGHTCTL_BIN}" login "${API_ENDPOINT}" --insecure-skip-tls-verify &>/dev/null; then
                echo "✅ [Startup] CLI login successful (no-auth)"
            else
                echo "🔄 [Startup] No-auth failed, trying token login (kubectl create token)..."
                # FLIGHTCTL_NS is the logical application namespace used by the
                # shared shell helpers. On Kind, the API runs in the external
                # namespace instead, so fall back when the logical namespace does
                # not exist.
                FLIGHTCTL_NS_FOR_TOKEN="${FLIGHTCTL_NS_FOR_TOKEN:-}"
                if [[ -z "${FLIGHTCTL_NS_FOR_TOKEN}" ]]; then
                    if [[ -n "${FLIGHTCTL_NS:-}" ]] && kubectl get ns "${FLIGHTCTL_NS}" &>/dev/null; then
                        FLIGHTCTL_NS_FOR_TOKEN="${FLIGHTCTL_NS}"
                    elif kubectl get ns flightctl-external &>/dev/null; then
                        FLIGHTCTL_NS_FOR_TOKEN="flightctl-external"
                    fi
                fi
                TOKEN=""
                if [[ -n "${FLIGHTCTL_NS_FOR_TOKEN}" ]] && kubectl get ns "${FLIGHTCTL_NS_FOR_TOKEN}" &>/dev/null; then
                    if command -v oc &>/dev/null; then
                        TOKEN=$(get_token 2>/dev/null || true)
                    else
                        TOKEN=$(kubectl -n "${FLIGHTCTL_NS_FOR_TOKEN}" create token flightctl-admin --duration=8h 2>/dev/null || true)
                    fi
                fi
                if [[ -n "${TOKEN}" ]] && "${FLIGHTCTL_BIN}" login "${API_ENDPOINT}" --insecure-skip-tls-verify --token "${TOKEN}" &>/dev/null; then
                    echo "✅ [Startup] CLI login successful (token)"
                else
                    echo "⚠️  [Startup] Warning: Could not login to API at ${API_ENDPOINT}"
                    echo "    Tests may fail if CLI is not configured. You may need to login manually."
                fi
            fi
        fi
    fi
else
    echo "⚠️  [Startup] Warning: API_ENDPOINT not set, using CLI default configuration"
fi

# Ensure the built-in role identities exist on OpenShift deployments. The
# setup is idempotent and leaves prepared clusters untouched; suites create
# their own org-level role bindings for these users. Auto-discovery runs only
# when the environment is unset — an explicit kind, k8s, or quadlet run must
# never modify an unrelated OpenShift cluster that the ambient oc context
# happens to point at.
if [[ "${E2E_ENVIRONMENT:-}" == "ocp" ]] || \
   { [[ -z "${E2E_ENVIRONMENT:-}" ]] && \
     command -v oc &>/dev/null && \
     oc get --raw /apis/project.openshift.io/v1 &>/dev/null; }; then
    setup_openshift_role_users || echo "⚠️  [Startup] Warning: OpenShift role user setup did not complete (see messages above)"
fi

# Resource types to clean up (in order of dependencies)
RESOURCE_TYPES=(
    "imageexport"
    "imagebuild"
    "resourcesync"
    "fleet"
    "device"
    "enrollmentrequest"
    "repository"
    "certificatesigningrequest"
)

# Function to clean up resources of a specific type
cleanup_resource_type() {
    local resource_type="$1"
    echo "🔄 [Startup] Cleaning up ${resource_type} resources..."
    
    # Get all resources of this type
    local resources
    if ! resources=$("${FLIGHTCTL_BIN}" get "$resource_type" -o name 2>/dev/null); then
        echo "⚠️  [Startup] Warning: failed to get $resource_type resources (API may not be ready)"
        return 0
    fi
    
    resources=$(echo "$resources" | tr -d '\r' | grep -v '^$' || true)

    # Enrollment credentials baked into the agent images are issued by
    # client-enrollment-<id> CSRs. Enrollment mTLS requires the issuing CSR to
    # stay approved, so deleting it would revoke every agent's bootstrap.
    if [[ "${resource_type}" == "certificatesigningrequest" ]]; then
        local preserved
        preserved=$(echo "$resources" | grep -E '(^|/)client-enrollment(-[0-9a-f]+)?$' || true)
        if [[ -n "$preserved" ]]; then
            echo "ℹ️  [Startup] Preserving enrollment credential CSRs:"
            echo "$preserved"
        fi
        resources=$(echo "$resources" | grep -vE '(^|/)client-enrollment(-[0-9a-f]+)?$' || true)
    fi

    if [[ -z "$resources" ]]; then
        echo "ℹ️  [Startup] No $resource_type resources found to delete"
        return 0
    fi
    
    echo "🔍 [Startup] Found $resource_type resources to delete:"
    echo "$resources"
    
    # Delete the resources
    if ! echo "$resources" | xargs "${FLIGHTCTL_BIN}" delete "$resource_type" 2>/dev/null; then
        echo "⚠️  [Startup] Warning: failed to delete some $resource_type resources"
        return 0
    fi
    
    echo "✅ [Startup] Successfully deleted $resource_type resources"
}

# Clean up all resource types
for resource_type in "${RESOURCE_TYPES[@]}"; do
    cleanup_resource_type "$resource_type"
done

echo "✅ [Startup] Global E2E environment setup completed"
