package crypto

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"testing"
	"time"

	oscrypto "github.com/openshift/library-go/pkg/crypto"
	"github.com/stretchr/testify/require"
)

func newRSACSR(t *testing.T, bits int) *x509.CertificateRequest {
	t.Helper()
	deviceKey, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	request, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: "test-device"},
		SignatureAlgorithm: x509.SHA256WithRSAPSS,
	}, deviceKey)
	require.NoError(t, err)
	csr, err := x509.ParseCertificateRequest(request)
	require.NoError(t, err)
	require.NoError(t, csr.CheckSignature())
	return csr
}

func TestInternalCA_WhenSigningAnRSACSR(t *testing.T) {
	csr := newRSACSR(t, 2048)
	weakCSR := newRSACSR(t, 1024)
	ecdsaCA, err := makeSelfSignedCAConfig(pkix.Name{CommonName: "ecdsa-ca"}, time.Hour, 1)
	require.NoError(t, err)
	rsaCA, err := oscrypto.MakeSelfSignedCAConfig("rsa-ca", 1)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		ca   *oscrypto.TLSCertificateConfig
		want x509.SignatureAlgorithm
	}{
		{"ECDSA issuer", ecdsaCA, x509.ECDSAWithSHA256},
		{"RSA issuer", rsaCA, x509.SHA256WithRSAPSS},
	} {
		ca := internalCA{Config: (*TLSCertificateConfig)(tc.ca), SerialGenerator: &oscrypto.RandomSerialGenerator{}}
		t.Run(tc.name+" accepts RSA-2048", func(t *testing.T) {
			cert, err := ca.IssueRequestedCertificateAsX509(t.Context(), csr, 3600, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
			require.NoError(t, err)
			require.Equal(t, tc.want, cert.SignatureAlgorithm)
			require.Equal(t, csr.PublicKey, cert.PublicKey)
			require.NoError(t, cert.CheckSignatureFrom(tc.ca.Certs[0]))
		})
		t.Run(tc.name+" rejects RSA-1024", func(t *testing.T) {
			cert, err := ca.IssueRequestedCertificateAsX509(t.Context(), weakCSR, 3600, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
			require.ErrorContains(t, err, "rsa keys smaller than 2048 bits are not allowed")
			require.Nil(t, cert)
		})
	}
}
