package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	grpc_v1 "github.com/flightctl/flightctl/api/grpc/v1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/org"
	orgmodel "github.com/flightctl/flightctl/internal/org/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const (
	configDir = "/etc/flightctl"
	certsDir  = "certs"
	certFile  = "some.crt"
	certData  = "certdata"
)

func TestValidConfig(t *testing.T) {
	require := require.New(t)

	testRootDir := t.TempDir()
	require.NoError(os.MkdirAll(filepath.Join(testRootDir, configDir, certsDir), 0700))
	require.NoError(os.WriteFile(filepath.Join(testRootDir, configDir, certsDir, certFile), []byte(certData), 0600))

	tests := []struct {
		name   string
		config Config
	}{
		{name: "only server", config: Config{Service: Service{Server: "https://localhost:3443"}}},
		{name: "server with CA cert data", config: Config{Service: Service{Server: "https://localhost:3443", CertificateAuthorityData: []byte(certData)}, testRootDir: testRootDir}},
		{name: "server with absolute path to CA file", config: Config{Service: Service{Server: "https://localhost:3443", CertificateAuthority: filepath.Join(configDir, certsDir, certFile)}, testRootDir: testRootDir}},
		{name: "server with relative path to CA file", config: Config{Service: Service{Server: "https://localhost:3443", CertificateAuthority: filepath.Join(certsDir, certFile)}, baseDir: configDir, testRootDir: testRootDir}},
		{name: "server with valid organization ID", config: Config{Service: Service{Server: "https://localhost:3443"}, Organization: "123e4567-e89b-12d3-a456-426614174000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NoError(t, tt.config.Validate())
		})
	}
}

func TestInvalidConfig(t *testing.T) {
	assert := assert.New(t)
	tests := []struct {
		name                   string
		config                 Config
		expectedErrorSubstring string
	}{
		{name: "no server", config: Config{}, expectedErrorSubstring: "no server found"},
		{name: "invalid server", config: Config{Service: Service{Server: "--"}}, expectedErrorSubstring: "invalid server"},
		{name: "conflicting ca", config: Config{Service: Service{Server: "https://localhost", CertificateAuthority: "ca", CertificateAuthorityData: []byte{0}}}, expectedErrorSubstring: "both specified"},
		{name: "conflicting cert", config: Config{Service: Service{Server: "https://localhost"}, AuthInfo: AuthInfo{ClientCertificate: "cert", ClientCertificateData: []byte{0}}}, expectedErrorSubstring: "both specified"},
		{name: "conflicting key", config: Config{Service: Service{Server: "https://localhost"}, AuthInfo: AuthInfo{ClientCertificate: "cert", ClientKey: "key", ClientKeyData: []byte{0}}}, expectedErrorSubstring: "both specified"},
		{name: "unreadable ca", config: Config{Service: Service{Server: "https://localhost", CertificateAuthority: "does_not_exist"}}, expectedErrorSubstring: "unable to read"},
		{name: "unreadable cert", config: Config{Service: Service{Server: "https://localhost"}, AuthInfo: AuthInfo{ClientCertificate: "does_not_exist"}}, expectedErrorSubstring: "unable to read"},
		{name: "unreadable key", config: Config{Service: Service{Server: "https://localhost"}, AuthInfo: AuthInfo{ClientCertificate: "cert", ClientKey: "does_not_exist"}}, expectedErrorSubstring: "unable to read"},
		{name: "invalid organization ID", config: Config{Service: Service{Server: "https://localhost"}, Organization: "not-a-uuid"}, expectedErrorSubstring: "invalid organization ID"},
		{name: "malformed organization UUID", config: Config{Service: Service{Server: "https://localhost"}, Organization: "12345678-1234-1234-1234-12345678901"}, expectedErrorSubstring: "invalid organization ID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorContains(tt.config.Validate(), tt.expectedErrorSubstring)
		})
	}
}

func TestFlattenedConfig(t *testing.T) {
	require := require.New(t)

	testRootDir := t.TempDir()
	os.Setenv(TestRootDirEnvKey, testRootDir)
	require.NoError(os.MkdirAll(filepath.Join(testRootDir, configDir, certsDir), 0700))
	require.NoError(os.WriteFile(filepath.Join(testRootDir, configDir, certsDir, certFile), []byte(certData), 0600))

	config := NewDefault()
	config.Service = Service{
		Server:               "https://localhost",
		CertificateAuthority: filepath.Join(configDir, certsDir, certFile),
	}
	require.NoError(config.Flatten())
	require.Equal(config.Service.CertificateAuthorityData, []byte(certData))
}

func TestNewHTTPClientForServerSetsProxyFromEnvironment(t *testing.T) {
	require := require.New(t)

	config := &Config{
		Service: Service{
			Server:             "https://localhost:3443",
			InsecureSkipVerify: true,
		},
	}
	httpClient, err := NewHTTPClientForServer(config, config.Service.Server)
	require.NoError(err)
	require.NotNil(httpClient)

	baseTransport := httpClient.Transport
	for {
		unwrapper, ok := baseTransport.(interface{ UnwrapTransport() http.RoundTripper })
		if !ok {
			break
		}
		baseTransport = unwrapper.UnwrapTransport()
	}

	httpTransport, ok := baseTransport.(*http.Transport)
	require.True(ok)
	require.NotNil(httpTransport.Proxy, "Transport.Proxy must be set so the agent respects HTTPS_PROXY/HTTP_PROXY/NO_PROXY")
}

func TestClientConfig(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name           string
		server         string
		serverWant     string
		serverName     string
		serverNameWant string
	}{
		{
			name:           "local service",
			server:         "https://localhost:3443",
			serverName:     "",
			serverWant:     "https://localhost:3443" + apiclient.ServerUrlApiv1 + "/",
			serverNameWant: "localhost",
		},
		{
			name:           "remote service",
			server:         "https://api.flightctl.edge-devices.net/devicemanagement/",
			serverName:     "flightctl.edge-devices.net",
			serverWant:     "https://api.flightctl.edge-devices.net/devicemanagement" + apiclient.ServerUrlApiv1 + "/",
			serverNameWant: "flightctl.edge-devices.net",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create context with dummy mapped identity for certificate signing
			orgID := org.DefaultID
			orgEntity := &orgmodel.Organization{
				ID:         orgID,
				ExternalID: orgID.String(),
			}
			mappedIdentity := identity.NewMappedIdentity("test-user", "test-uid", []*orgmodel.Organization{orgEntity}, map[string][]string{}, false, identity.NewIssuer("test", "test-issuer"))
			ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mappedIdentity)
			ctx = util.WithOrganizationID(ctx, orgID)

			testDirPath := t.TempDir()
			configFile := filepath.Join(testDirPath, "client.yaml")

			// generate the CA and client certs
			cfg := ca.NewDefault(testDirPath)
			ca, _, err := crypto.EnsureCA(cfg)
			require.NoError(err)
			clientCert, _, err := ca.EnsureClientCertificate(ctx, filepath.Join(testDirPath, "client-enrollment.crt"), filepath.Join(testDirPath, "client-enrollment.key"), cfg.ClientBootstrapCertName, cfg.ClientBootstrapValidityDays)
			require.NoError(err)

			// write client config to disk
			bundle, err := ca.GetCABundle()
			require.NoError(err)
			err = WriteConfig(configFile, tt.server, tt.serverName, bundle, clientCert)
			require.NoError(err)

			// read client config from disk and create API client from it
			client, err := NewFromConfigFile(configFile)
			require.NoError(err)
			require.NotNil(client)

			// test results match expected
			c, ok := client.ClientInterface.(*apiclient.Client)
			require.True(ok)
			require.Equal(tt.serverWant, c.Server)

			httpClient, ok := c.Client.(*http.Client)
			require.True(ok)

			// Unwrap any transport wrappers to get the base http.Transport.
			baseTransport := httpClient.Transport
			for {
				unwrapper, ok := baseTransport.(interface{ UnwrapTransport() http.RoundTripper })
				if !ok {
					break
				}
				baseTransport = unwrapper.UnwrapTransport()
			}

			httpTransport, ok := baseTransport.(*http.Transport)
			require.True(ok)
			require.Equal(tt.serverNameWant, httpTransport.TLSClientConfig.ServerName)
			require.NotEmpty(httpTransport.TLSClientConfig.Certificates)
			require.ElementsMatch(clientCert.Certs[0].Raw, httpTransport.TLSClientConfig.Certificates[0].Certificate[0])
			require.NotNil(httpTransport.TLSClientConfig.RootCAs)
			caPool := x509.NewCertPool()
			for _, caCert := range ca.GetCABundleX509() {
				caPool.AddCert(caCert)
			}
			require.True(caPool.Equal(httpTransport.TLSClientConfig.RootCAs))
		})
	}
}

func TestConfigEqual_RemoteAccessService(t *testing.T) {
	svcA := &Service{Server: "https://remote-access-a.example.com"}
	svcB := &Service{Server: "https://remote-access-b.example.com"}

	tests := []struct {
		name   string
		c1     Config
		c2     Config
		wantEq bool
	}{
		{
			name:   "When both RemoteAccessService fields are nil the configs should be equal",
			c1:     Config{Service: Service{Server: "https://api.example.com"}},
			c2:     Config{Service: Service{Server: "https://api.example.com"}},
			wantEq: true,
		},
		{
			name:   "When only c1 has RemoteAccessService the configs should not be equal",
			c1:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: svcA},
			c2:     Config{Service: Service{Server: "https://api.example.com"}},
			wantEq: false,
		},
		{
			name:   "When only c2 has RemoteAccessService the configs should not be equal",
			c1:     Config{Service: Service{Server: "https://api.example.com"}},
			c2:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: svcA},
			wantEq: false,
		},
		{
			name:   "When both RemoteAccessService fields are equal the configs should be equal",
			c1:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: svcA},
			c2:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: &Service{Server: "https://remote-access-a.example.com"}},
			wantEq: true,
		},
		{
			name:   "When RemoteAccessService fields differ the configs should not be equal",
			c1:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: svcA},
			c2:     Config{Service: Service{Server: "https://api.example.com"}, RemoteAccessService: svcB},
			wantEq: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantEq, tt.c1.Equal(&tt.c2))
		})
	}
}

func TestGetRemoteAccessServer(t *testing.T) {
	tests := []struct {
		name   string
		config Config
		want   string
	}{
		{
			name:   "When RemoteAccessService is nil it should return empty string",
			config: Config{},
			want:   "",
		},
		{
			name:   "When RemoteAccessService has empty Server it should return empty string",
			config: Config{RemoteAccessService: &Service{Server: ""}},
			want:   "",
		},
		{
			name:   "When RemoteAccessService has a server URL it should return it",
			config: Config{RemoteAccessService: &Service{Server: "https://remote-access.example.com"}},
			want:   "https://remote-access.example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.config.GetRemoteAccessServer())
		})
	}
}

func TestWithConfiguredServerName(t *testing.T) {
	testCases := []struct {
		name          string
		tlsServerName string
		want          string
	}{
		{
			name:          "When the service names a server it should be checked against that name",
			tlsServerName: "logs.example.com",
			want:          "logs.example.com",
		},
		{
			name:          "When the service names no server it should keep the endpoint's own name",
			tlsServerName: "",
			want:          "endpoint.example.com",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// The endpoint-derived name is what dialGRPCFromConfig has already
			// put in place when the option runs.
			tlsConfig := tls.Config{MinVersion: tls.VersionTLS13, ServerName: "endpoint.example.com"}
			config := &Config{Service: Service{
				Server:        "https://endpoint.example.com:7444",
				TLSServerName: tc.tlsServerName,
			}}

			withConfiguredServerName(&tlsConfig, config)

			require.Equal(t, tc.want, tlsConfig.ServerName)
			require.Equal(t, uint16(tls.VersionTLS13), tlsConfig.MinVersion,
				"the option must not touch the negotiated minimum")
			require.False(t, tlsConfig.InsecureSkipVerify,
				"the option must not relax certificate verification")
		})
	}
}

// testLogServer answers one Serve stream so a client that completed its
// handshake observes an ordinary successful call.
type testLogServer struct {
	grpc_v1.UnimplementedDeviceLogsServiceServer
}

func (testLogServer) Serve(stream grpc.BidiStreamingServer[grpc_v1.DeviceLogsMessage, grpc_v1.DeviceLogsQuery]) error {
	return stream.Send(&grpc_v1.DeviceLogsQuery{})
}

// testServerCertificate mints a throwaway CA and a server certificate for the
// names given. Everything is generated in memory for one test and nothing is
// written anywhere; no material here is reused or persisted.
func testServerCertificate(t *testing.T, dnsNames []string, ips []net.IP) (tls.Certificate, []byte) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "flightctl test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, &caTemplate, &caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serverTemplate := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "flightctl test server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, &serverTemplate, caCert, &serverKey.PublicKey, caKey)
	require.NoError(t, err)
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	require.NoError(t, err)

	serverPair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER}),
	)
	require.NoError(t, err)
	return serverPair, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

// startTestLogServer serves the real device log service over TLS on loopback
// and returns the endpoint to dial. The listener and the server are stopped
// and joined when the test ends.
func startTestLogServer(t *testing.T, serverCert tls.Certificate) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS13,
	})))
	grpc_v1.RegisterDeviceLogsServiceServer(server, testLogServer{})

	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("the test log server did not stop")
		}
	})
	return "https://" + listener.Addr().String()
}

// callLogStream opens one stream on the real device log client and reads the
// single query the server sends, so the result reflects a completed handshake
// rather than a constructed client.
func callLogStream(t *testing.T, logs grpc_v1.DeviceLogsServiceClient) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stream, err := logs.Serve(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = stream.CloseSend() }()
	_, err = stream.Recv()
	return err
}

func TestDeviceLogsClientChecksTheServerAgainstTheConfiguredName(t *testing.T) {
	require := require.New(t)

	// The certificate is valid for the configured name only, so reaching the
	// server proves that name was the one checked: the endpoint is an address
	// the certificate does not cover.
	serverCert, caPEM := testServerCertificate(t, []string{"logs.example.com"}, nil)
	endpoint := startTestLogServer(t, serverCert)

	config := &Config{Service: Service{
		Server:                   endpoint,
		TLSServerName:            "logs.example.com",
		CertificateAuthorityData: caPEM,
	}}

	logs, err := NewDeviceLogsGRPCClientFromConfig(config, "")
	require.NoError(err)
	require.NoError(callLogStream(t, logs),
		"the log stream should complete when the configured name matches the certificate")

	// Scope: the other callers of the same dial keep the endpoint-derived
	// name, so the very same configuration does not let them through.
	//
	// Which error arrives matters. This fixture serves only the device log
	// service, so a router call that got past the handshake would be answered
	// Unimplemented by the server, and merely requiring some error would pass
	// on that alone and say nothing about the name checked. A connection the
	// transport refused is reported Unavailable instead, so the code is what
	// distinguishes a rejected certificate from a service that is not there.
	router, err := NewGRPCClientFromConfig(config, "")
	require.NoError(err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, routerErr := router.Stream(ctx)
	require.Error(routerErr, "the router caller must still check the endpoint-derived name")
	require.NotEqual(codes.Unimplemented, status.Code(routerErr),
		"the router must be stopped by the handshake, not answered by this fixture: %v", routerErr)
	require.Equal(codes.Unavailable, status.Code(routerErr),
		"a certificate the endpoint name does not match should fail the transport: %v", routerErr)
	require.Contains(routerErr.Error(), "x509",
		"the refusal should come from certificate verification: %v", routerErr)

	// The enrollment caller is left alone by this change. gRPC connects
	// lazily, so this asserts that construction still succeeds and nothing
	// more; the router call above is what demonstrates the unchanged name.
	enrollment, closer, err := NewEnrollmentGRPCClientFromConfig(config, "")
	require.NoError(err)
	t.Cleanup(func() { _ = closer.Close() })
	require.NotNil(enrollment)
}

func TestDeviceLogsClientFallsBackToTheEndpointHost(t *testing.T) {
	require := require.New(t)

	// No configured name: the certificate covers the endpoint address, which
	// is the name the dial derives on its own.
	serverCert, caPEM := testServerCertificate(t, nil, []net.IP{net.ParseIP("127.0.0.1")})
	endpoint := startTestLogServer(t, serverCert)

	config := &Config{Service: Service{
		Server:                   endpoint,
		CertificateAuthorityData: caPEM,
	}}

	logs, err := NewDeviceLogsGRPCClientFromConfig(config, "")
	require.NoError(err)
	require.NoError(callLogStream(t, logs),
		"an empty setting should keep checking the endpoint's own host")
}

func writeTestClientKeyPair(t *testing.T, dir, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "client.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "client.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return der
}

func TestWithReloadedClientCert(t *testing.T) {
	t.Run("When the certificate files are replaced it should present the new certificate on the next handshake", func(t *testing.T) {
		dir := t.TempDir()
		first := writeTestClientKeyPair(t, dir, "first")

		config := NewDefault()
		config.AuthInfo.ClientCertificate = filepath.Join(dir, "client.crt")
		config.AuthInfo.ClientKey = filepath.Join(dir, "client.key")

		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
		withReloadedClientCert(config.DeepCopy())(tlsConfig, nil)
		require.NotNil(t, tlsConfig.GetClientCertificate)

		got, err := tlsConfig.GetClientCertificate(nil)
		require.NoError(t, err)
		assert.Equal(t, first, got.Certificate[0])

		second := writeTestClientKeyPair(t, dir, "second")
		got, err = tlsConfig.GetClientCertificate(nil)
		require.NoError(t, err)
		assert.Equal(t, second, got.Certificate[0])
		assert.NotEqual(t, first, second)
	})

	t.Run("When there is no client certificate it should not install a callback", func(t *testing.T) {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
		withReloadedClientCert(NewDefault())(tlsConfig, nil)
		assert.Nil(t, tlsConfig.GetClientCertificate)
	})
}
