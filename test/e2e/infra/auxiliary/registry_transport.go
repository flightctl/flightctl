package auxiliary

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"time"

	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// AnonymousEndpoint is a spec-owned HTTP or HTTPS view of the shared registry.
// Each HTTPS endpoint has a fresh CA independent of the E2E deployment CA.
type AnonymousEndpoint struct {
	RegistryEndpoint
	CA []byte
}

// Terminate removes the spec's proxy container and leaves the shared registry running.
func (e AnonymousEndpoint) Terminate() error {
	return testcontainers.TerminateContainer(e.container)
}

// StartAnonymousEndpoint publishes a temporary listener on a dynamically assigned port.
func (r *Registry) StartAnonymousEndpoint(ctx context.Context, useTLS bool) (AnonymousEndpoint, error) {
	host := GetHostIP()
	readiness := wait.ForHTTP("/v2/").WithPort(privateRegistryPort)
	conf := generateNginxConf(net.JoinHostPort(r.Host, r.Port), useTLS, false)
	req := testcontainers.ContainerRequest{
		Image:        privateRegistryNginxImage,
		ExposedPorts: []string{privateRegistryPort},
		Files: []testcontainers.ContainerFile{
			{Reader: strings.NewReader(conf), ContainerFilePath: "/etc/nginx/nginx.conf", FileMode: 0644},
		},
		WaitingFor: readiness,
	}
	var ca []byte
	if useTLS {
		var cert, key []byte
		var err error
		ca, cert, key, err = newRegistryListenerTLS(host)
		if err != nil {
			return AnonymousEndpoint{}, err
		}
		req.Files = append(req.Files,
			testcontainers.ContainerFile{Reader: bytes.NewReader(cert), ContainerFilePath: "/certs/registry.crt", FileMode: 0644},
			testcontainers.ContainerFile{Reader: bytes.NewReader(key), ContainerFilePath: "/certs/registry.key", FileMode: 0600},
		)
		readiness.WithTLS(true).WithAllowInsecure(true)
	}

	network := GetDockerNetwork()
	if network == "host" {
		// Port publishing uses the default bridge for Quadlet deployments.
		network = ""
	}
	container, err := containers.GenericStart(ctx, req, false, WithNetwork(network), WithHostAccess())
	if err != nil {
		return AnonymousEndpoint{}, errors.Join(err, testcontainers.TerminateContainer(container))
	}
	port, err := container.MappedPort(ctx, privateRegistryPort)
	if err != nil {
		return AnonymousEndpoint{}, errors.Join(err, testcontainers.TerminateContainer(container))
	}
	return AnonymousEndpoint{
		RegistryEndpoint: RegistryEndpoint{HostPort: net.JoinHostPort(host, port.Port()), container: container},
		CA:               ca,
	}, nil
}

// newRegistryListenerTLS creates an independent CA and issues a server certificate for the listener's DNS name or IP address.
func newRegistryListenerTLS(host string) (caPEM, certPEM, keyPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Flight Control E2E Registry Listener CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    ca.NotBefore,
		NotAfter:     ca.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		leaf.IPAddresses = []net.IP{ip}
	} else {
		leaf.DNSNames = []string{host}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}
