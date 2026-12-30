#!/usr/bin/env bash
# Block this machine's egress to external networks, so a test can show what it
# still needs from the internet. Loopback, private networks (kind, libvirt,
# Podman) and the GitHub services that run the job stay reachable.
#
# Usage: network_seal.sh start|stop
#
# This is a test tool: the caller decides when to seal and when to open. The
# network audit (network_audit.py) records what was attempted while sealed.
set -euo pipefail

CHAIN=E2E-SEAL

stop() {
    sudo -n iptables -D OUTPUT -j "${CHAIN}" 2>/dev/null || true
    sudo -n iptables -D FORWARD -j "${CHAIN}" 2>/dev/null || true
    sudo -n iptables -F "${CHAIN}" 2>/dev/null || true
    sudo -n iptables -X "${CHAIN}" 2>/dev/null || true
}

case "${1:-}" in
stop)
    stop
    exit 0
    ;;
start) ;;
*)
    echo "Usage: $0 start|stop" >&2
    exit 2
    ;;
esac

stop
sudo -n iptables -N "${CHAIN}"
allow() { sudo -n iptables -A "${CHAIN}" -d "$1" -j RETURN; }

sudo -n iptables -A "${CHAIN}" -o lo -j RETURN
sudo -n iptables -A "${CHAIN}" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
# Resolving a name is not using the service: the connection is still blocked.
sudo -n iptables -A "${CHAIN}" -p udp --dport 53 -j RETURN
sudo -n iptables -A "${CHAIN}" -p tcp --dport 53 -j RETURN
for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 100.64.0.0/10; do
    allow "${net}"
done
for ip in $(hostname -I | tr " " "\n" | grep -E "^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$" || true); do
    allow "${ip}"
done
# Name resolution alone is not an external dependency, and the runner needs it
# to find its own service endpoints.
for ip in $(awk '/^nameserver/ {print $2}' /etc/resolv.conf | grep -E "^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$" || true); do
    allow "${ip}"
done

# The runner talks to the URLs it was given, and to the GitHub address ranges.
urls=("${ACTIONS_RUNTIME_URL:-}" "${ACTIONS_RESULTS_URL:-}" "${ACTIONS_CACHE_URL:-}" "${GITHUB_SERVER_URL:-}")
for url in "${urls[@]}"; do
    host="${url#*://}"
    host="${host%%/*}"
    host="${host%%:*}"
    [[ -n "${host}" ]] || continue
    for ip in $(getent ahostsv4 "${host}" | awk '{print $1}' | sort -u); do
        allow "${ip}"
    done
done
for ip in $(curl -fsSL --retry 3 https://api.github.com/meta |
    jq -r '.actions[], .web[], .api[], .git[]' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$' | sort -u); do
    allow "${ip}"
done
# Extra hosts can be allowed by name, for example the artifact storage of the
# runner's region.
for host in ${SEAL_ALLOW_HOSTS:-}; do
    for ip in $(getent ahostsv4 "${host}" | awk '{print $1}' | sort -u); do
        allow "${ip}"
    done
done

sudo -n iptables -A "${CHAIN}" -j REJECT --reject-with icmp-admin-prohibited
sudo -n iptables -I OUTPUT -j "${CHAIN}"
sudo -n iptables -I FORWARD -j "${CHAIN}"
echo "Network sealed"