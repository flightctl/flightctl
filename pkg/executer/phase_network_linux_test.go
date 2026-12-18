//go:build linux

package executer

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhaseNetworkPathPresence(t *testing.T) {
	dir := t.TempDir()
	present, err := phaseNetworkPathPresent(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	require.False(t, present)

	path := filepath.Join(dir, "present")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	present, err = phaseNetworkPathPresent(path)
	require.NoError(t, err)
	require.True(t, present)

	// A path below a regular file is an inspection failure, not confirmed absence.
	present, err = phaseNetworkPathPresent(filepath.Join(path, "child"))
	require.Error(t, err)
	require.True(t, present)
}

func TestPhaseNetworkTableMissing(t *testing.T) {
	const name = "flightctl-acq-0123456789abcdef"
	for _, tc := range []struct {
		name   string
		output string
		want   bool
	}{
		{name: "When nft reports the missing table it should prove absence",
			output: "Error: No such file or directory\nlist table inet " + name + "\n                    ^^^^^^^^^^^^^\n", want: true},
		{name: "When the loader cannot find a library it should leave the state unknown",
			output: "/usr/sbin/nft: error while loading shared libraries: libnftables.so.1: cannot open shared object file: No such file or directory\n"},
		{name: "When nft reports another failure it should leave the state unknown",
			output: "Error: Could not process rule: Operation not permitted\nlist table inet " + name + "\n"},
		{name: "When nft echoes another table it should leave the state unknown",
			output: "Error: No such file or directory\nlist table inet other-table\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, phaseNetworkTableMissing([]byte(tc.output), name))
		})
	}
}

func TestAcquisitionEgressRules(t *testing.T) {
	destinations := []netip.AddrPort{netip.MustParseAddrPort("192.0.2.10:443"), netip.MustParseAddrPort("192.0.2.20:8443"), netip.MustParseAddrPort("[2001:db8::10]:443")}
	routes := phaseNetworkRoutes{ipv4: netip.MustParseAddr("169.254.249.2"), ipv6: netip.MustParseAddr("fd00::2")}
	inside, host := acquisitionEgressRules("fc_test", "fctest", routes, destinations)
	require.Contains(t, inside, "hook output priority filter; policy drop;")
	require.Contains(t, inside, "ip daddr 192.0.2.10 tcp dport 443 accept")
	require.Contains(t, inside, "ip daddr 192.0.2.20 tcp dport 8443 accept")
	require.Contains(t, inside, "ip6 daddr 2001:db8::10 tcp dport 443 accept")
	require.NotContains(t, inside, "ip daddr 192.0.2.10 tcp dport 8443")
	require.Contains(t, host, `iifname "fctest" ip saddr 169.254.249.2 ip daddr 192.0.2.20 tcp dport 8443 accept`)
	require.Contains(t, host, `iifname "fctest" drop`)
	require.Contains(t, host, `oifname "fctest" drop`)
	require.Contains(t, inside, "ct state established accept")
	require.Contains(t, inside, "ct state related icmp type destination-unreachable icmp code frag-needed accept")
	require.Contains(t, inside, "ct state related icmpv6 type packet-too-big accept")
	require.Contains(t, host, `oifname "fctest" ct state related icmp type destination-unreachable icmp code frag-needed accept`)
	require.Contains(t, host, `oifname "fctest" ct state related icmpv6 type packet-too-big accept`)
}

func TestUsableAcquisitionDestinations(t *testing.T) {
	destinations := []netip.AddrPort{netip.MustParseAddrPort("192.0.2.10:443"), netip.MustParseAddrPort("[2001:db8::10]:443")}
	for _, tc := range []struct {
		name      string
		ipv4      bool
		ipv6      bool
		remaining []netip.AddrPort
		wantError bool
	}{
		{name: "When both families forward it should keep every destination", ipv4: true, ipv6: true, remaining: destinations},
		{name: "When only IPv4 forwards it should drop IPv6 destinations", ipv4: true, remaining: destinations[:1]},
		{name: "When only IPv6 forwards it should drop IPv4 destinations", ipv6: true, remaining: destinations[1:]},
		{name: "When no family forwards it should reject the dispatch", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usable, err := usableAcquisitionDestinations(destinations, func(path string) bool {
				return (path == ipv4Forwarding && tc.ipv4) || (path == ipv6Forwarding && tc.ipv6)
			})
			if tc.wantError {
				require.ErrorIs(t, err, ErrPhaseUnsupported)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.remaining, usable)
		})
	}
	_, err := usableAcquisitionDestinations(destinations[1:], func(path string) bool { return path == ipv4Forwarding })
	require.ErrorIs(t, err, ErrPhaseUnsupported, "a dispatch with no usable destination family must fail closed")
}

func TestAcquisitionRejectsUnusableDestinations(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "0.0.0.0:443", "192.0.2.1:0", "[::1]:443", "[fe80::1%eth0]:443", "224.0.0.1:443"} {
		require.Error(t, validateAcquisitionDestinations([]netip.AddrPort{netip.MustParseAddrPort(address)}), address)
	}
	require.NoError(t, validateAcquisitionDestinations([]netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:443")}))
}
