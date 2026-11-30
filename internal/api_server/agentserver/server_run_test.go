package agentserver

import (
	"context"
	gocrypto "crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	fcmiddleware "github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/config"
	cacfg "github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/crypto"
	fcsigner "github.com/flightctl/flightctl/internal/crypto/signer"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/service"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	fccrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// runPhaseGateTimeout bounds how long a held fixture operation waits, so
// a mistake in the test fails it rather than hanging the package.
const runPhaseGateTimeout = 30 * time.Second

// runPhaseKV is the key-value dependency Run closes last.
//
// It records the two operations whose relative order is the contract, and
// records each only once it has actually happened: the lease release is
// recorded after the registration is really gone, not when the call was
// entered, so the recording proves completion rather than arrival. Both
// operations can be held open, which lets the test observe what has and
// has not happened while one is still running instead of inferring an
// order from timing.
type runPhaseKV struct {
	kvstore.KVStore

	mu     sync.Mutex
	values map[string][]byte
	events []string
	// registrationGoneAtClose records what Close saw: whether the
	// dispatch registration had already been removed by the time the
	// store was closed.
	registrationGoneAtClose bool

	releaseStarted  chan struct{}
	releaseGate     chan struct{}
	closeStarted    chan struct{}
	closeGate       chan struct{}
	releaseOnce     sync.Once
	releaseGateOnce sync.Once
	closeOnce       sync.Once
	closeGateOnce   sync.Once
}

func newRunPhaseKV() *runPhaseKV {
	return &runPhaseKV{
		values:         map[string][]byte{},
		releaseStarted: make(chan struct{}),
		releaseGate:    make(chan struct{}),
		closeStarted:   make(chan struct{}),
		closeGate:      make(chan struct{}),
	}
}

func (f *runPhaseKV) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *runPhaseKV) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *runPhaseKV) sawRegistrationGoneAtClose() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registrationGoneAtClose
}

// openReleaseGate and openCloseGate each let exactly one held operation
// finish. The body opens them one at a time, so that while one is running
// the other is still held and the test can prove what Run is waiting for.
func (f *runPhaseKV) openReleaseGate() { f.releaseGateOnce.Do(func() { close(f.releaseGate) }) }
func (f *runPhaseKV) openCloseGate()   { f.closeGateOnce.Do(func() { close(f.closeGate) }) }

// openGates releases everything. It is reserved for unconditional
// cleanup: safe to call more than once and in any state, so teardown can
// run it even when an assertion has already failed with an operation
// still waiting.
func (f *runPhaseKV) openGates() {
	f.openReleaseGate()
	f.openCloseGate()
}

// waitGate blocks until the gate opens, bounded so a mistake in the test
// cannot hang the package.
func waitGate(gate <-chan struct{}, what string) error {
	select {
	case <-gate:
		return nil
	case <-time.After(runPhaseGateTimeout):
		return fmt.Errorf("%s gate was never opened", what)
	}
}

// Close is the last thing Run does to this dependency. It captures
// whether the registration had already been removed when it was called,
// which is the fact the ordering contract is about, and can be held open
// so the test can prove Run waits for the close itself.
func (f *runPhaseKV) Close() {
	f.mu.Lock()
	f.registrationGoneAtClose = len(f.values) == 0
	f.mu.Unlock()

	f.closeOnce.Do(func() { close(f.closeStarted) })
	if err := waitGate(f.closeGate, "close"); err != nil {
		return
	}
	f.record("close")
}

// StreamRead stands in for the owner's blocking read of its request stream:
// nothing is ever forwarded to this replica in the test, so it waits for the
// owner's context to end, as a real blocking read with no entries would.
func (f *runPhaseKV) StreamRead(ctx context.Context, _ string, _ string, _ time.Duration, _ int64) ([]kvstore.StreamEntry, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (f *runPhaseKV) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key] = append([]byte(nil), value...)
	return nil
}

func (f *runPhaseKV) Get(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values[key], nil
}

func (f *runPhaseKV) ExpireIfMatch(_ context.Context, key string, expected []byte, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.values[key]) == string(expected), nil
}

// DeleteIfMatch is the lease release. It announces that it has started,
// waits for the test to let it through, and only records itself once the
// registration has actually been removed.
func (f *runPhaseKV) DeleteIfMatch(_ context.Context, key string, expected []byte) (bool, error) {
	f.releaseOnce.Do(func() { close(f.releaseStarted) })
	if err := waitGate(f.releaseGate, "release"); err != nil {
		return false, err
	}

	f.mu.Lock()
	matched := string(f.values[key]) == string(expected)
	if matched {
		delete(f.values, key)
	}
	f.mu.Unlock()

	if matched {
		f.record("release")
	}
	return matched, nil
}

func (f *runPhaseKV) dispatchKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.values))
	for k := range f.values {
		keys = append(keys, k)
	}
	return keys
}

// runPhaseOrgService answers the one lookup the identity mapping
// middleware makes for an agent, which reports a single internal
// organization. Everything else is unused on this path.
type runPhaseOrgService struct {
	organizationservice.Service
	orgID uuid.UUID
}

func (s *runPhaseOrgService) ListByIDs(_ context.Context, ids []string) ([]*model.Organization, error) {
	orgs := make([]*model.Organization, 0, len(ids))
	for range ids {
		orgs = append(orgs, &model.Organization{ID: s.orgID})
	}
	return orgs, nil
}

// TestRunReleasesTheLinkRegistrationBeforeClosingKVAndOnlyThenReturns is
// the end-to-end ordering regression for the agent link's shutdown path.
//
// It drives the real AgentServer.Run over a real TLS listener with real
// mutual authentication, establishes a genuine agent link, and then closes
// the listener while the parent context stays live -- the production case
// where ServeTLS returns on its own rather than being told to stop. The
// ordering it pins is the one the cleanup goroutine exists to guarantee:
// the active link is drained and its registration released before the
// key-value store those operations depend on is closed, and Run returns
// only after both. Cancelling a context or calling WaitForLinks directly
// would prove neither.
func TestRunReleasesTheLinkRegistrationBeforeClosingKVAndOnlyThenReturns(t *testing.T) {
	require := require.New(t)

	log := logrus.New()
	log.SetLevel(logrus.ErrorLevel)

	tempDir := t.TempDir()
	caClient, _, err := crypto.EnsureCA(cacfg.NewDefault(tempDir))
	require.NoError(err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	// Closed unconditionally, so a setup assertion that fails before the
	// shutdown path is exercised still releases the port.
	t.Cleanup(func() { _ = listener.Close() })
	addr := listener.Addr().String()

	serverTLS, caPool := runPhaseServerTLS(t, caClient, tempDir)
	clientCert := runPhaseClientCert(t, caClient, uuid.MustParse(testOrg))

	kv := newRunPhaseKV()
	// Released unconditionally: a failed assertion must never leave a
	// held operation waiting out its bound.
	t.Cleanup(kv.openGates)

	statusCache, err := fcmiddleware.NewRedisEnrollmentCSRStatusCache(kv, time.Minute)
	require.NoError(err)
	enrollmentAuth, err := fcmiddleware.NewEnrollmentAuthMiddleware(caClient, &agentServerFakeCSRService{}, statusCache, log)
	require.NoError(err)

	cfg := config.NewDefault()
	cfg.Service.AgentEndpointAddress = addr

	grpcServer := grpc.NewServer()
	t.Cleanup(grpcServer.Stop)

	s := &AgentServer{
		log:                      log,
		cfg:                      cfg,
		ca:                       caClient,
		listener:                 listener,
		tlsConfig:                serverTLS,
		kvStore:                  kv,
		organizationSvc:          &runPhaseOrgService{orgID: uuid.MustParse(testOrg)},
		orgProvisioner:           &service.OrgProvisioner{},
		enrollmentAuthMiddleware: enrollmentAuth,
		agentGrpcServer:          &AgentGrpcServer{log: log, server: grpcServer},
	}
	// init wires the dispatch layer in production; this test supplies the
	// parts Run and the link route depend on, under one replica identity.
	replicaID := util.GetHostname()
	s.linkRegistry = agentlink.NewRegistry(kv, replicaID, log)
	s.linkHolder = agentlink.NewHolder()
	s.linkOwner = agentlink.NewOwner(kv, s.linkHolder, replicaID, log)

	// The parent context stays live for the whole body: the listener
	// closing is what must drive shutdown. It is cancelled only in
	// cleanup, as a backstop for a failure that never gets that far.
	parentCtx, cancelParent := context.WithCancel(context.Background())

	// runDone is closed when Run returns; runErr is read only after it,
	// so the signal can be awaited any number of times.
	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		runErr = s.Run(parentCtx)
	}()
	// Registered last, so on failure this runs first: release everything,
	// cancel, close the listener and join, leaving no goroutine behind.
	t.Cleanup(func() {
		kv.openGates()
		cancelParent()
		_ = listener.Close()
		select {
		case <-runDone:
		case <-time.After(runPhaseGateTimeout):
		}
	})

	// Assertion 1 (linkRegistered): a genuine mutually authenticated agent
	// link reaches the route and registers itself.
	conn := runPhaseDialLink(t, addr, clientCert, caPool)
	t.Cleanup(func() { _ = conn.Close() })

	require.Eventually(func() bool { return len(kv.dispatchKeys()) > 0 },
		runPhaseGateTimeout, 10*time.Millisecond,
		"the established link must register before shutdown is exercised")

	// Closing the listener makes ServeTLS return on its own, with the
	// parent context still live.
	require.NoError(listener.Close())

	// Assertion 2 (releaseStarted): shutdown reaches the lease release.
	select {
	case <-kv.releaseStarted:
	case <-time.After(runPhaseGateTimeout):
		t.Fatal("shutdown never reached the link's registration release")
	}

	// Assertion 3 (nothingCompletedWhileReleaseHeld): with the release
	// held open, neither it nor the close has completed.
	require.Empty(kv.recorded(),
		"nothing may complete while the registration release is still running")

	// Assertion 4 (runBlockedOnRelease): Run has not returned either.
	// A short bounded negative check is sound here because the gate is
	// held: there is no state in which Run could legitimately proceed.
	select {
	case <-runDone:
		t.Fatal("Run returned while the registration release was still running")
	case <-time.After(100 * time.Millisecond):
	}

	// Let the release finish, but keep the close held so the next
	// assertions can tell the two apart.
	kv.openReleaseGate()

	// Assertion 5 (closeSawRegistrationGone): the close is reached only
	// after the release has actually removed the registration -- proved
	// by what Close observed, not by timing.
	select {
	case <-kv.closeStarted:
	case <-time.After(runPhaseGateTimeout):
		t.Fatal("shutdown never reached the key-value store close")
	}
	require.Equal([]string{"release"}, kv.recorded(),
		"only the release may have completed when the store close begins")
	require.True(kv.sawRegistrationGoneAtClose(),
		"the registration was still present when the key-value store was closed")

	// Assertion 6 (runBlockedOnClose): with the close still held, Run has
	// not returned. This is what proves Run waits for the close itself
	// and not merely for the link cleanup that precedes it.
	select {
	case <-runDone:
		t.Fatal("Run returned while the key-value store close was still running")
	case <-time.After(100 * time.Millisecond):
	}

	kv.openCloseGate()

	// Assertion 7 (runReturnsAfterBoth): only once the release and the
	// close have both completed does Run return, and a closed listener is
	// not an error.
	select {
	case <-runDone:
		require.NoError(runErr, "a closed listener is an ordinary shutdown, not an error")
	case <-time.After(runPhaseGateTimeout):
		t.Fatal("Run did not return after cleanup completed")
	}

	// Assertion 8 (eventOrder): both completed, release strictly first.
	require.Equal([]string{"release", "close"}, kv.recorded(),
		"the registration must be released before the key-value store is closed")

	// Assertion 9 (registrationRemoved): no replica is left advertising a
	// link that no longer exists.
	require.Empty(kv.dispatchKeys(), "the dispatch registration must be removed")
}

// runPhaseServerTLS issues a server certificate for the loopback listener
// and requires a client certificate from the same CA, exactly as the agent
// endpoint does.
func runPhaseServerTLS(t *testing.T, caClient *crypto.CAClient, dir string) (*tls.Config, *x509.CertPool) {
	t.Helper()

	serverCert, err := caClient.MakeServerCertificate(context.Background(),
		[]string{"localhost", "127.0.0.1"}, 1)
	require.NoError(t, err)
	tlsCert := runPhaseTLSPair(t, serverCert)

	pool := x509.NewCertPool()
	pool.AddCert(caClient.GetCABundleX509()[0])

	return &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS13,
	}, pool
}

// runPhaseClientCert issues the device's management client certificate
// through the CA's real device-management signer, which is what the agent
// authentication middleware requires. Nothing about the authentication or
// TLS policy is relaxed for the test: the certificate is the one the
// production chain accepts.
func runPhaseClientCert(t *testing.T, caClient *crypto.CAClient, orgID uuid.UUID) tls.Certificate {
	t.Helper()

	_, priv, err := fccrypto.NewKeyPair()
	require.NoError(t, err)

	encodedOrg, err := asn1.Marshal(orgID.String())
	require.NoError(t, err)

	template := &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: testDevice},
		ExtraExtensions: []pkix.Extension{
			{Id: fcsigner.OIDOrgID, Value: encodedOrg},
		},
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, template, priv.(gocrypto.Signer))
	require.NoError(t, err)
	csr, err := x509.ParseCertificateRequest(csrDER)
	require.NoError(t, err)

	cfg := caClient.Cfg
	request, err := fcsigner.NewSignRequest(cfg.DeviceManagementSignerName, *csr,
		fcsigner.WithResourceName(testDevice))
	require.NoError(t, err)

	cert, err := caClient.GetSigner(cfg.DeviceManagementSignerName).
		Sign(util.WithOrganizationID(context.Background(), orgID), request)
	require.NoError(t, err)

	certPEM, err := fccrypto.EncodeCertificatePEM(cert)
	require.NoError(t, err)
	keyPEM, err := fccrypto.PEMEncodeKey(priv)
	require.NoError(t, err)

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return pair
}

// runPhaseTLSPair turns an issued certificate into a usable keypair.
func runPhaseTLSPair(t *testing.T, cert *crypto.TLSCertificateConfig) tls.Certificate {
	t.Helper()
	certPEM, keyPEM, err := cert.GetPEMBytes()
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return pair
}

// runPhaseDialLink completes a real agent link handshake against the
// running server.
func runPhaseDialLink(t *testing.T, addr string, clientCert tls.Certificate, caPool *x509.CertPool) *websocket.Conn {
	t.Helper()

	dialer := &websocket.Dialer{
		Subprotocols: []string{protocol.Subprotocol},
		TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{clientCert},
			RootCAs:      caPool,
			ServerName:   "localhost",
			MinVersion:   tls.VersionTLS13,
		},
		HandshakeTimeout: 30 * time.Second,
	}

	u := url.URL{Scheme: "wss", Host: addr, Path: AgentLinkPath}
	conn, resp, err := dialer.Dial(u.String(), nil)
	if resp != nil {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		_ = resp.Body.Close()
		require.NoError(t, err, "the agent link handshake must succeed: status=%d body=%s", resp.StatusCode, string(body))
	}
	require.NoError(t, err, "the agent link handshake must succeed")
	return conn
}
