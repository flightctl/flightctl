//go:build linux

package executer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const phaseIP = "/usr/sbin/ip"
const phaseNFT = "/usr/sbin/nft"
const ipv4Forwarding = "/proc/sys/net/ipv4/ip_forward"
const ipv6Forwarding = "/proc/sys/net/ipv6/conf/all/forwarding"

type phaseNetworkRoutes struct {
	ipv4 netip.Addr
	ipv6 netip.Addr
}

type phaseNetworkLease struct {
	name          string
	link          string
	path          string
	namespace     PhaseNamespaceID
	nsStarted     bool
	linkStarted   bool
	filterStarted bool
}

// CheckAcquisitionHost checks the current prerequisites for a qualified boot.
func CheckAcquisitionHost(ctx context.Context, workspace string) error {
	if err := checkPhaseHost(); err != nil {
		return err
	}
	host, err := CurrentHostPhaseNamespaceIdentity()
	actual, actualErr := CurrentPhaseNamespaceIdentity()
	if err != nil || actualErr != nil || host != actual {
		return ErrPhaseUnsupported
	}
	selinux, err := os.ReadFile("/sys/fs/selinux/enforce")
	if err != nil || strings.TrimSpace(string(selinux)) != "1" {
		return ErrPhaseUnsupported
	}
	for _, command := range []string{phaseIP, phaseNFT} {
		if stat, err := os.Stat(command); err != nil || !stat.Mode().IsRegular() || stat.Mode().Perm()&0o111 == 0 {
			return ErrPhaseUnsupported
		}
	}
	if err := runPhaseNetworkCommand(ctx, phaseNFT, "", "list", "tables"); err != nil {
		return err
	}
	if !phaseForwardingEnabled(ipv4Forwarding) && !phaseForwardingEnabled(ipv6Forwarding) {
		return fmt.Errorf("%w: acquisition requires host routing", ErrPhaseUnsupported)
	}
	return CheckAcquisitionWorkspace(workspace)
}

func phaseForwardingEnabled(path string) bool {
	value, err := os.ReadFile(path) // #nosec G304 -- callers use fixed IPv4 and IPv6 sysctl paths.
	return err == nil && strings.TrimSpace(string(value)) == "1"
}

// usableAcquisitionDestinations drops admitted addresses whose family cannot be
// forwarded on this host. Readiness admits a host when either family routes;
// provisioning fails closed only when no admitted destination remains usable.
func usableAcquisitionDestinations(destinations []netip.AddrPort, forwarding func(string) bool) ([]netip.AddrPort, error) {
	ipv4, ipv6 := forwarding(ipv4Forwarding), forwarding(ipv6Forwarding)
	if !ipv4 && !ipv6 {
		return nil, fmt.Errorf("%w: acquisition requires host routing", ErrPhaseUnsupported)
	}
	usable := make([]netip.AddrPort, 0, len(destinations))
	for _, target := range destinations {
		if target.Addr().Is6() {
			if ipv6 {
				usable = append(usable, target)
			}
			continue
		}
		if ipv4 {
			usable = append(usable, target)
		}
	}
	if len(usable) == 0 {
		return nil, fmt.Errorf("%w: acquisition requires host routing for the admitted destination family", ErrPhaseUnsupported)
	}
	return usable, nil
}

func validateAcquisitionDestinations(destinations []netip.AddrPort) error {
	if len(destinations) == 0 || len(destinations) > 256 {
		return errors.New("invalid acquisition endpoint count")
	}
	for _, target := range destinations {
		addr := target.Addr()
		if !addr.IsGlobalUnicast() || addr.Is4In6() || addr.Zone() != "" || target.Port() == 0 {
			return errors.New("acquisition has an unusable destination")
		}
	}
	return nil
}

func provisionPhaseNetwork(ctx context.Context, token []byte, destinations []netip.AddrPort, cleanup time.Duration) (cleanupLease *phaseNetworkLease, err error) {
	if err := validateAcquisitionDestinations(destinations); err != nil {
		return nil, err
	}
	destinations, err = usableAcquisitionDestinations(destinations, phaseForwardingEnabled)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("fc_%x", token[:8])
	lease := &phaseNetworkLease{name: name, link: fmt.Sprintf("fc%x", token[:6]), path: filepath.Join("/run/netns", name)}
	defer func() {
		if err == nil {
			return
		}
		cleanupErr := lease.close(cleanup)
		err = errors.Join(err, cleanupErr)
		if cleanupErr != nil {
			// Keep the lease with the caller so the job close path can retry
			// cleanup after a failed setup rollback.
			cleanupLease = lease
		}
	}()
	// Record each resource before its creating command runs. A cancelled
	// command can still change the kernel and return an error.
	lease.nsStarted = true
	if err := runPhaseNetworkCommand(ctx, phaseIP, "", "netns", "add", name); err != nil {
		return nil, err
	}
	var namespace unix.Stat_t
	if err := unix.Stat(lease.path, &namespace); err != nil {
		return nil, fmt.Errorf("inspect acquisition network namespace: %w", err)
	}
	lease.namespace = PhaseNamespaceID{Device: uint64(namespace.Dev), Inode: namespace.Ino} //nolint:unconvert // Stat_t widths differ by architecture.
	peer := "fw-peer"
	lease.linkStarted = true
	if err := runPhaseNetworkCommand(ctx, phaseIP, "", "link", "add", lease.link, "type", "veth", "peer", "name", peer, "netns", name); err != nil {
		return nil, err
	}
	var routes phaseNetworkRoutes
	var defaultRoutes [][]string
	for _, family := range []struct {
		version, sysctl, prefix string
		host, peer              netip.Addr
		enabled                 func(netip.Addr) bool
		result                  *netip.Addr
	}{
		{"-4", ipv4Forwarding, "30",
			netip.AddrFrom4([4]byte{169, 254, 240 | token[8]&15, token[9]&0xfc | 1}), netip.AddrFrom4([4]byte{169, 254, 240 | token[8]&15, token[9]&0xfc | 2}), netip.Addr.Is4, &routes.ipv4},
		{"-6", ipv6Forwarding, "126",
			phaseULA(token, 1), phaseULA(token, 2), netip.Addr.Is6, &routes.ipv6},
	} {
		needed := false
		for _, destination := range destinations {
			needed = needed || family.enabled(destination.Addr())
		}
		if !needed {
			continue
		}
		if !phaseForwardingEnabled(family.sysctl) {
			return nil, fmt.Errorf("%w: acquisition requires host routing for %s", ErrPhaseUnsupported, family.version)
		}
		if err := lease.configureLinkAddresses(ctx, peer, family.version, family.host, family.peer, family.prefix, token); err != nil {
			return nil, err
		}
		*family.result = family.peer
		defaultRoutes = append(defaultRoutes, []string{"-n", name, family.version, "route", "add", "default", "via", family.host.String(), "dev", peer})
	}
	inside, host := acquisitionEgressRules(name, lease.link, routes, destinations)
	lease.filterStarted = true
	if err := runPhaseNetworkCommand(ctx, phaseIP, inside, "netns", "exec", name, phaseNFT, "-f", "-"); err != nil {
		return nil, err
	}
	if err := runPhaseNetworkCommand(ctx, phaseNFT, host, "-f", "-"); err != nil {
		return nil, err
	}
	if err := runPhaseNetworkCommand(ctx, phaseIP, "", "link", "set", lease.link, "up"); err != nil {
		return nil, err
	}
	if err := runPhaseNetworkCommand(ctx, phaseIP, "", "-n", name, "link", "set", peer, "up"); err != nil {
		return nil, err
	}
	for _, route := range defaultRoutes {
		if err := runPhaseNetworkCommand(ctx, phaseIP, "", route...); err != nil {
			return nil, err
		}
	}
	return lease, nil
}

func phaseULA(token []byte, suffix byte) netip.Addr {
	var addr [16]byte
	addr[0], addr[15] = 0xfd, suffix
	copy(addr[1:8], token)
	return netip.AddrFrom16(addr)
}

func (n *phaseNetworkLease) configureLinkAddresses(ctx context.Context, peer, version string, host, client netip.Addr, prefix string, token []byte) error {
	hostMAC := fmt.Sprintf("02:%02x:%02x:%02x:%02x:01", token[0], token[1], token[2], token[3])
	peerMAC := strings.TrimSuffix(hostMAC, "01") + "02"
	hostAddress := []string{version, "addr", "add", host.String() + "/" + prefix, "dev", n.link}
	peerAddress := []string{"-n", n.name, version, "addr", "add", client.String() + "/" + prefix, "dev", peer}
	if version == "-6" {
		hostAddress = append(hostAddress, "nodad")
		peerAddress = append(peerAddress, "nodad")
	}
	for _, args := range [][]string{
		{"link", "set", n.link, "address", hostMAC},
		{"-n", n.name, "link", "set", peer, "address", peerMAC},
		hostAddress, peerAddress,
		{version, "neigh", "replace", client.String(), "lladdr", peerMAC, "nud", "permanent", "dev", n.link},
		{"-n", n.name, version, "neigh", "replace", host.String(), "lladdr", hostMAC, "nud", "permanent", "dev", peer},
	} {
		if err := runPhaseNetworkCommand(ctx, phaseIP, "", args...); err != nil {
			return err
		}
	}
	return nil
}

func acquisitionEgressRules(name, link string, routes phaseNetworkRoutes, targets []netip.AddrPort) (inside, host string) {
	var output, forward, nat strings.Builder
	for _, target := range targets {
		family, source := "ip", routes.ipv4
		if target.Addr().Is6() {
			family, source = "ip6", routes.ipv6
		}
		fmt.Fprintf(&output, "  %s daddr %s tcp dport %d accept\n", family, target.Addr(), target.Port())
		fmt.Fprintf(&forward, "  iifname %q %s saddr %s %s daddr %s tcp dport %d accept\n", link, family, source, family, target.Addr(), target.Port())
		fmt.Fprintf(&forward, "  oifname %q %s saddr %s %s daddr %s tcp sport %d ct state established accept\n", link, family, target.Addr(), family, source, target.Port())
	}
	if routes.ipv4.IsValid() {
		fmt.Fprintf(&nat, "  iifname %q ip saddr %s masquerade\n", link, routes.ipv4)
	}
	if routes.ipv6.IsValid() {
		fmt.Fprintf(&nat, "  iifname %q ip6 saddr %s masquerade\n", link, routes.ipv6)
	}
	inside = fmt.Sprintf(`table inet %s {
 chain output { type filter hook output priority filter; policy drop;
%s }
 chain input { type filter hook input priority filter; policy drop;
  ct state established accept
  ct state related icmp type destination-unreachable icmp code frag-needed accept
  ct state related icmpv6 type packet-too-big accept
 }
}`, name, output.String())
	host = fmt.Sprintf(`table inet %s {
 chain input { type filter hook input priority -150; policy accept; iifname %q drop; }
 chain output { type filter hook output priority -150; policy accept; oifname %q drop; }
 chain forward { type filter hook forward priority -150; policy accept;
%s  oifname %q ct state related icmp type destination-unreachable icmp code frag-needed accept
  oifname %q ct state related icmpv6 type packet-too-big accept
  iifname %q drop
  oifname %q drop
 }
 chain postrouting { type nat hook postrouting priority srcnat; policy accept;
%s }
}`, name, link, link, forward.String(), link, link, link, link, nat.String())
	return inside, host
}

const (
	phaseNetworkCleanupAttempts = 3
	phaseNetworkCleanupDelay    = 100 * time.Millisecond
)

func (n *phaseNetworkLease) close(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var errs []error
	for attempt := 0; attempt < phaseNetworkCleanupAttempts; attempt++ {
		errs = n.closeOnce(ctx)
		if len(errs) == 0 || ctx.Err() != nil || !n.pending() || attempt == phaseNetworkCleanupAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(phaseNetworkCleanupDelay):
		}
	}
	return errors.Join(errs...)
}

func (n *phaseNetworkLease) closeOnce(ctx context.Context) []error {
	var errs []error
	if n.linkStarted {
		if err := runPhaseNetworkCommand(ctx, phaseIP, "", "link", "delete", n.link); err != nil {
			if present, presentErr := phaseNetworkLinkPresent(n.link); presentErr == nil && !present {
				n.linkStarted = false
			} else {
				errs = append(errs, errors.Join(ErrPhaseCleanup, err, presentErr))
			}
		} else {
			n.linkStarted = false
		}
	}
	if n.nsStarted {
		if err := runPhaseNetworkCommand(ctx, phaseIP, "", "netns", "delete", n.name); err != nil {
			if present, presentErr := phaseNetworkPathPresent(n.path); presentErr == nil && !present {
				n.nsStarted = false
			} else {
				errs = append(errs, errors.Join(ErrPhaseCleanup, err, presentErr))
			}
		} else {
			n.nsStarted = false
		}
	}
	// Keep the host table while the veth may still carry traffic; it holds the
	// containment drops for the live interface.
	if n.filterStarted && !n.linkStarted {
		if err := runPhaseNetworkCommand(ctx, phaseNFT, "", "delete", "table", "inet", n.name); err != nil {
			if present, presentErr := phaseNetworkTablePresent(ctx, n.name); presentErr == nil && !present {
				n.filterStarted = false
			} else {
				errs = append(errs, errors.Join(ErrPhaseCleanup, err, presentErr))
			}
		} else {
			n.filterStarted = false
		}
	}
	return errs
}

func (n *phaseNetworkLease) pending() bool {
	return n.linkStarted || n.nsStarted || n.filterStarted
}

// phaseNetworkPathPresent reports whether path exists. Only fs.ErrNotExist
// proves absence; other inspection errors leave the state unknown.
func phaseNetworkPathPresent(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return true, fmt.Errorf("inspect %s: %w", path, err)
	}
}

func phaseNetworkLinkPresent(link string) (bool, error) {
	return phaseNetworkPathPresent(filepath.Join("/sys/class/net", link))
}

// phaseNetworkTablePresent reports whether the executor-owned table exists.
// nft reports a missing table with this diagnostic; other failures leave the
// state unknown.
func phaseNetworkTablePresent(ctx context.Context, name string) (bool, error) {
	// #nosec G204 -- executable is a fixed system binary and the table name is executor-generated.
	command := exec.CommandContext(ctx, phaseNFT, "list", "table", "inet", name)
	output, err := command.CombinedOutput()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return true, err
	}
	if phaseNetworkTableMissing(output, name) {
		return false, nil
	}
	return true, fmt.Errorf("inspect acquisition nftables table: %w", err)
}

// phaseNetworkTableMissing reports whether nft's output proves the table is
// absent. Only a diagnostic that echoes this exact list command counts: loader
// and library failures also print "No such file or directory".
func phaseNetworkTableMissing(output []byte, name string) bool {
	return bytes.Contains(output, []byte("No such file or directory")) &&
		bytes.Contains(output, []byte("list table inet "+name))
}

func runPhaseNetworkCommand(ctx context.Context, executable, input string, args ...string) error {
	// #nosec G204 -- executable is a fixed system binary and arguments are executor-generated.
	command := exec.CommandContext(ctx, executable, args...)
	command.Stdin = strings.NewReader(input)
	if err := command.Run(); err != nil {
		return fmt.Errorf("%w: acquisition network setup command %s failed: %w", ErrPhaseUnsupported, filepath.Base(executable), err)
	}
	return nil
}
