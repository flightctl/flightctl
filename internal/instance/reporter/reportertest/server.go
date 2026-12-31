package reportertest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
)

type TestHelper interface {
	Helper()
	Cleanup(func())
	Error(args ...any)
	Errorf(format string, args ...any)
	FailNow()
	Fatalf(format string, args ...any)
}

type Server struct {
	instancev1.UnimplementedInstanceServiceServer

	listener          net.Listener
	grpcServer        *grpc.Server
	served            chan struct{}
	serveErr          chan error
	caCert            *x509.Certificate
	caKey             *ecdsa.PrivateKey
	caPEM             []byte
	supportedVersions []string
	defaultState      instancev1.RegistrationState

	mu            sync.Mutex
	registrations map[string]*registration
	reports       []ReportRecord
	grants        []*instancev1.Grant
	dropAcks      int
	reportHandler ReportHandler
}

type registration struct {
	request *instancev1.RegisterRequest
	state   instancev1.RegistrationState
	reason  string
	certPEM []byte
}

type ReportRecord struct {
	InstanceID string
	ReportID   string
	ReceivedAt time.Time
	Report     *instancev1.DeviceReport
}

// ReportContext is the authenticated child and its latest Hello for a report.
type ReportContext struct {
	InstanceID string
	Hello      *instancev1.Hello
}

// ReportHandler lets a test replace the default accept-everything report
// behavior with real parent ingestion. Returning an error terminates the
// stream; a nil acknowledgement leaves the report unanswered.
type ReportHandler func(ctx context.Context, child ReportContext, report *instancev1.DeviceReport) (*instancev1.ReportAck, error)

type Option func(*Server)

func WithSupportedVersions(versions ...string) Option {
	return func(s *Server) {
		s.supportedVersions = append([]string(nil), versions...)
	}
}

func WithRegistrationState(state instancev1.RegistrationState) Option {
	return func(s *Server) {
		s.defaultState = state
	}
}

// WithGrants sets the organization grants returned in Welcome.
func WithGrants(grants ...*instancev1.Grant) Option {
	return func(s *Server) {
		s.grants = append([]*instancev1.Grant(nil), grants...)
	}
}

// WithDroppedReportAcks drops acknowledgements for the first count reports.
// The reports are still recorded, which lets tests exercise reconnect and
// idempotent reapplication.
func WithDroppedReportAcks(count int) Option {
	return func(s *Server) {
		s.dropAcks = count
	}
}

// WithReportHandler delegates report processing to a parent implementation.
// The default behavior accepts every item.
func WithReportHandler(handler ReportHandler) Option {
	return func(s *Server) {
		s.reportHandler = handler
	}
}

func NewServer(t TestHelper, opts ...Option) *Server {
	t.Helper()

	caCert, caKey, caPEM, err := newCA()
	require.NoError(t, err)
	serverCert, err := newServerCertificate(caCert, caKey)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	clientCAs := x509.NewCertPool()
	require.True(t, clientCAs.AppendCertsFromPEM(caPEM))

	s := &Server{
		listener:      listener,
		served:        make(chan struct{}),
		serveErr:      make(chan error, 1),
		caCert:        caCert,
		caKey:         caKey,
		caPEM:         caPEM,
		defaultState:  instancev1.RegistrationState_REGISTRATION_STATE_PENDING,
		registrations: make(map[string]*registration),
	}
	for _, opt := range opts {
		opt(s)
	}

	s.grpcServer = grpc.NewServer(
		grpc.Creds(credentials.NewTLS(serverTLSConfig(serverCert, clientCAs))),
		// The child sends 30-second keepalives on the long-lived channel.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	instancev1.RegisterInstanceServiceServer(s.grpcServer, s)

	go func() {
		defer close(s.served)
		s.serveErr <- s.grpcServer.Serve(listener)
	}()

	t.Cleanup(func() {
		s.grpcServer.Stop()
		select {
		case <-s.served:
			if err := <-s.serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				t.Errorf("test instance server failed: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("test instance server did not stop")
		}
	})

	return s
}

func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

func (s *Server) CABundle() []byte {
	return append([]byte(nil), s.caPEM...)
}

func (s *Server) NewClientCertificate(t TestHelper, commonName string) ([]byte, []byte) {
	t.Helper()
	certPEM, keyPEM, err := newClientCertificate(s.caCert, s.caKey, commonName)
	require.NoError(t, err)
	return certPEM, keyPEM
}

func (s *Server) SetRegistrationState(state instancev1.RegistrationState, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, reg := range s.registrations {
		reg.state = state
		reg.reason = reason
		if state != instancev1.RegistrationState_REGISTRATION_STATE_APPROVED {
			reg.certPEM = nil
			continue
		}
		if len(reg.certPEM) == 0 {
			certPEM, err := signCSR(s.caCert, s.caKey, reg.request.GetCsrPem())
			if err != nil {
				reg.state = instancev1.RegistrationState_REGISTRATION_STATE_REJECTED
				reg.reason = err.Error()
				continue
			}
			reg.certPEM = certPEM
		}
	}
}

func (s *Server) Reports() []ReportRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ReportRecord(nil), s.reports...)
}

func (s *Server) HasRegistration(instanceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.registrations[instanceID]
	return ok
}

func (s *Server) Register(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error) {
	if err := s.checkVersion(ctx); err != nil {
		return nil, err
	}
	if err := requireBootstrapCredential(ctx); err != nil {
		return nil, err
	}
	if req.GetInstanceId() == "" {
		return nil, status.Error(codes.InvalidArgument, "instance ID is required")
	}
	if err := validateCSR(req.GetCsrPem(), req.GetInstanceId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	reg, exists := s.registrations[req.GetInstanceId()]
	if !exists {
		reg = &registration{request: req, state: s.defaultState}
		s.registrations[req.GetInstanceId()] = reg
	} else if reg.request.GetCsrPem() != req.GetCsrPem() {
		if reg.state != instancev1.RegistrationState_REGISTRATION_STATE_REVOKED {
			return nil, status.Error(codes.AlreadyExists, "instance ID is already registered with a different CSR")
		}
		reg = &registration{request: req, state: s.defaultState}
		s.registrations[req.GetInstanceId()] = reg
	} else {
		reg.request = req
	}
	if reg.state == instancev1.RegistrationState_REGISTRATION_STATE_APPROVED && len(reg.certPEM) == 0 {
		certPEM, err := signCSR(s.caCert, s.caKey, req.GetCsrPem())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "sign CSR: %v", err)
		}
		reg.certPEM = certPEM
	}

	return &instancev1.RegisterResponse{
		Instance: &instancev1.Instance{
			Id:          req.GetInstanceId(),
			DisplayName: req.GetDisplayName(),
			Status: &instancev1.InstanceStatus{
				Connection: instancev1.ConnectionState_CONNECTION_STATE_NEVER_REPORTED,
			},
		},
	}, nil
}

func (s *Server) GetRegistration(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
	if err := s.checkVersion(ctx); err != nil {
		return nil, err
	}
	if err := requireBootstrapCredential(ctx); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	reg, ok := s.registrations[req.GetInstanceId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "registration not found")
	}
	var certPEM []byte
	if reg.state == instancev1.RegistrationState_REGISTRATION_STATE_APPROVED {
		certPEM = reg.certPEM
	}
	return &instancev1.GetRegistrationResponse{
		State:          reg.state,
		CertificatePem: string(certPEM),
		Reason:         reg.reason,
	}, nil
}

func (s *Server) InstanceChannel(stream grpc.BidiStreamingServer[instancev1.InstanceChannelMessage, instancev1.InstanceChannelMessage]) error {
	if err := s.checkVersion(stream.Context()); err != nil {
		return err
	}
	instanceID, err := s.authorizeInstance(stream.Context())
	if err != nil {
		return err
	}

	var hello *instancev1.Hello
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		switch payload := msg.GetPayload().(type) {
		case *instancev1.InstanceChannelMessage_Hello:
			if payload.Hello.GetInstanceId() != instanceID {
				return status.Error(codes.PermissionDenied, "hello instance ID does not match the client certificate")
			}
			hello = payload.Hello
			if err := stream.Send(&instancev1.InstanceChannelMessage{
				Payload: &instancev1.InstanceChannelMessage_Welcome{
					Welcome: &instancev1.Welcome{
						ParentVersion:          "1.6.0",
						Features:               []string{},
						Grants:                 &instancev1.GrantSet{Revision: 1, Grants: append([]*instancev1.Grant(nil), s.grants...)},
						ExpectedCadenceSeconds: 300,
					},
				},
			}); err != nil {
				return err
			}
		case *instancev1.InstanceChannelMessage_Report:
			s.mu.Lock()
			s.reports = append(s.reports, ReportRecord{
				InstanceID: instanceID,
				ReportID:   payload.Report.GetReportId(),
				ReceivedAt: time.Now(),
				Report:     payload.Report,
			})
			dropAck := s.dropAcks > 0
			if dropAck {
				s.dropAcks--
			}
			handler := s.reportHandler
			s.mu.Unlock()
			if dropAck {
				continue
			}
			if handler != nil {
				ack, err := handler(stream.Context(), ReportContext{InstanceID: instanceID, Hello: hello}, payload.Report)
				if err != nil {
					return status.Error(codes.Internal, err.Error())
				}
				if ack == nil {
					continue
				}
				if err := stream.Send(&instancev1.InstanceChannelMessage{
					Payload: &instancev1.InstanceChannelMessage_ReportAck{ReportAck: ack},
				}); err != nil {
					return err
				}
				continue
			}
			results := make([]*instancev1.DeviceResult, 0, len(payload.Report.GetDevices())+len(payload.Report.GetTombstones()))
			for _, device := range payload.Report.GetDevices() {
				results = append(results, &instancev1.DeviceResult{
					Fingerprint: device.GetFingerprint(),
					Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
					Token:       device.GetToken(),
					Name:        device.GetName(),
				})
			}
			for _, tombstone := range payload.Report.GetTombstones() {
				results = append(results, &instancev1.DeviceResult{
					Fingerprint: tombstone.GetFingerprint(),
					Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
					Deleted:     true,
					Token:       tombstone.GetToken(),
					Name:        tombstone.GetFingerprint(),
				})
			}
			if err := stream.Send(&instancev1.InstanceChannelMessage{
				Payload: &instancev1.InstanceChannelMessage_ReportAck{
					ReportAck: &instancev1.ReportAck{
						ReportId: payload.Report.GetReportId(),
						Results:  results,
					},
				},
			}); err != nil {
				return err
			}
		case *instancev1.InstanceChannelMessage_CommandAck:
			// Reserved for the future control phase.
		case *instancev1.InstanceChannelMessage_Error:
			// Error is valid in both directions.
		default:
			return status.Errorf(codes.InvalidArgument, "unexpected message from child: %T", payload)
		}
	}
}

func (s *Server) checkVersion(ctx context.Context) error {
	if len(s.supportedVersions) == 0 {
		return nil
	}
	requested := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if values := md.Get("flightctl-api-version"); len(values) > 0 {
			requested = values[0]
		}
	}
	if requested == "" {
		return nil
	}
	for _, version := range s.supportedVersions {
		if requested == version {
			return nil
		}
	}

	st := status.New(codes.Unimplemented, fmt.Sprintf("unsupported instance API version %q", requested))
	withDetails, err := st.WithDetails(protoadapt.MessageV1Of(&instancev1.UnsupportedVersion{
		RequestedVersion:  requested,
		SupportedVersions: append([]string(nil), s.supportedVersions...),
	}))
	if err != nil {
		// The plain status is the intended fallback when details cannot be attached.
		return st.Err()
	}
	return withDetails.Err()
}

func requireBootstrapCredential(ctx context.Context) error {
	cert, err := peerCertificate(ctx)
	if err != nil {
		return err
	}
	if cert.Subject.CommonName == "" || strings.HasPrefix(cert.Subject.CommonName, "instance:") {
		return status.Error(codes.Unauthenticated, "registration requires a bootstrap certificate")
	}
	return nil
}

func (s *Server) authorizeInstance(ctx context.Context) (string, error) {
	cert, err := peerCertificate(ctx)
	if err != nil {
		return "", err
	}
	cn := cert.Subject.CommonName
	if !strings.HasPrefix(cn, "instance:") {
		return "", status.Error(codes.Unauthenticated, "instance channel requires an instance certificate")
	}
	instanceID := strings.TrimPrefix(cn, "instance:")
	if instanceID == "" {
		return "", status.Error(codes.Unauthenticated, "instance certificate has no identity")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	reg, ok := s.registrations[instanceID]
	if !ok || reg.state != instancev1.RegistrationState_REGISTRATION_STATE_APPROVED {
		return "", status.Error(codes.PermissionDenied, "instance is not approved")
	}
	approved, err := parseCertificate(reg.certPEM)
	if err != nil {
		return "", status.Error(codes.PermissionDenied, "approved certificate is invalid")
	}
	if !bytes.Equal(cert.Raw, approved.Raw) {
		return "", status.Error(codes.PermissionDenied, "certificate does not match the approved instance")
	}
	return instanceID, nil
}

func peerCertificate(ctx context.Context) (*x509.Certificate, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing peer")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return nil, status.Error(codes.Unauthenticated, "missing client certificate")
	}
	return tlsInfo.State.PeerCertificates[0], nil
}

func validateCSR(csrPEM, instanceID string) error {
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return err
	}
	expected := "instance:" + instanceID
	if csr.Subject.CommonName != expected {
		return fmt.Errorf("CSR common name %q does not match %q", csr.Subject.CommonName, expected)
	}
	return nil
}

func parseCSR(csrPEM string) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil {
		return nil, fmt.Errorf("invalid CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, err
	}
	return csr, nil
}

func parseCertificate(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, fmt.Errorf("invalid certificate PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}

func newCA() (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "instance-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func newServerCertificate(ca *x509.Certificate, caKey *ecdsa.PrivateKey) (tls.Certificate, error) {
	certPEM, keyPEM, err := issueCertificate(ca, caKey, "localhost", true)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

func newClientCertificate(ca *x509.Certificate, caKey *ecdsa.PrivateKey, commonName string) ([]byte, []byte, error) {
	return issueCertificate(ca, caKey, commonName, false)
}

func issueCertificate(ca *x509.Certificate, caKey *ecdsa.PrivateKey, commonName string, server bool) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	if server {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		template.DNSNames = []string{"localhost"}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

func signCSR(ca *x509.Certificate, caKey *ecdsa.PrivateKey, csrPEM string) ([]byte, error) {
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      csr.Subject,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, csr.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func serverTLSConfig(cert tls.Certificate, clientCAs *x509.CertPool) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
		MinVersion:   tls.VersionTLS13,
	}
}
