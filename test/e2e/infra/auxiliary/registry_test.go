package auxiliary

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	registryCertificateHostname = "registry.example.test"
	registryCertificateIPv4     = "192.168.129.73"
)

func TestRegistryCertificateSANs(t *testing.T) {
	tests := []struct {
		host       string
		wantDNS    string
		wantIP     string
		wantDNSLen int
		wantIPLen  int
	}{
		{
			host:       registryCertificateHostname,
			wantDNS:    registryCertificateHostname,
			wantDNSLen: 3,
			wantIPLen:  1,
		},
		{
			host:       registryCertificateIPv4,
			wantIP:     registryCertificateIPv4,
			wantDNSLen: 2,
			wantIPLen:  2,
		},
	}

	for _, test := range tests {
		dnsNames, ipAddresses := registryCertificateSANs(test.host)
		if len(dnsNames) != test.wantDNSLen {
			t.Errorf("registryCertificateSANs(%q) DNS SAN count = %d, want %d", test.host, len(dnsNames), test.wantDNSLen)
		}
		if test.wantDNS != "" && !containsString(dnsNames, test.wantDNS) {
			t.Errorf("registryCertificateSANs(%q) DNS SANs = %v, want %q", test.host, dnsNames, test.wantDNS)
		}
		if len(ipAddresses) != test.wantIPLen {
			t.Errorf("registryCertificateSANs(%q) IP SAN count = %d, want %d", test.host, len(ipAddresses), test.wantIPLen)
		}
		if test.wantIP != "" && !containsIP(ipAddresses, net.ParseIP(test.wantIP)) {
			t.Errorf("registryCertificateSANs(%q) IP SANs = %v, want %q", test.host, ipAddresses, test.wantIP)
		}
	}
}

func TestRegistryCertificateMatchesHost(t *testing.T) {
	tests := []struct {
		name    string
		cert    *x509.Certificate
		host    string
		want    bool
		wantErr bool
	}{
		{name: "When the current IPv4 host is in the certificate it should reuse the registry", cert: &x509.Certificate{IPAddresses: []net.IP{net.ParseIP(registryCertificateIPv4)}}, host: registryCertificateIPv4, want: true},
		{name: "When the current IPv4 host is absent it should recreate the registry", cert: &x509.Certificate{IPAddresses: []net.IP{net.ParseIP("192.168.122.140")}}, host: registryCertificateIPv4},
		{name: "When the current DNS host is in the certificate it should reuse the registry", cert: &x509.Certificate{DNSNames: []string{registryCertificateHostname}}, host: registryCertificateHostname, want: true},
		{name: "When the certificate is missing it should return an error", host: registryCertificateIPv4, wantErr: true},
	}

	for _, test := range tests {
		got, err := registryCertificateMatchesHost(test.cert, test.host)
		if test.wantErr {
			if err == nil {
				t.Errorf("%s: registryCertificateMatchesHost() error = nil, want error", test.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: registryCertificateMatchesHost() error = %v", test.name, err)
			continue
		}
		if got != test.want {
			t.Errorf("%s: registryCertificateMatchesHost() = %t, want %t", test.name, got, test.want)
		}
	}
}

// TestRegistryListenerTLS verifies that DNS and IP listener certificates validate
// against their own CA and are rejected by an unrelated CA.
func TestRegistryListenerTLS(t *testing.T) {
	for _, tc := range []struct{ name, host string }{
		{name: "When using a DNS name it should verify with its own CA", host: registryCertificateHostname},
		{name: "When using an IPv4 address it should verify with its own CA", host: registryCertificateIPv4},
		{name: "When using an IPv6 address it should verify with its own CA", host: "2001:db8::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca, cert, key, err := newRegistryListenerTLS(tc.host)
			require.NoError(t, err)
			pair, err := tls.X509KeyPair(cert, key)
			require.NoError(t, err)
			leaf, err := x509.ParseCertificate(pair.Certificate[0])
			require.NoError(t, err)
			roots := x509.NewCertPool()
			require.True(t, roots.AppendCertsFromPEM(ca))
			_, err = leaf.Verify(x509.VerifyOptions{DNSName: tc.host, Roots: roots})
			require.NoError(t, err)

			otherCA, _, _, err := newRegistryListenerTLS(tc.host)
			require.NoError(t, err)
			otherRoots := x509.NewCertPool()
			require.True(t, otherRoots.AppendCertsFromPEM(otherCA))
			_, err = leaf.Verify(x509.VerifyOptions{DNSName: tc.host, Roots: otherRoots})
			require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
		})
	}
}

func containsIP(addresses []net.IP, want net.IP) bool {
	for _, address := range addresses {
		if address.Equal(want) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
