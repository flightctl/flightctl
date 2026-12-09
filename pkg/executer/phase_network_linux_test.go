//go:build linux

package executer

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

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
}

func TestAcquisitionRejectsUnusableDestinations(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "0.0.0.0:443", "192.0.2.1:0", "[::1]:443", "[fe80::1%eth0]:443", "224.0.0.1:443"} {
		require.Error(t, validateAcquisitionDestinations([]netip.AddrPort{netip.MustParseAddrPort(address)}), address)
	}
	require.NoError(t, validateAcquisitionDestinations([]netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:443")}))
}
