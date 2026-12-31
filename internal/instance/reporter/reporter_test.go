package reporter

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"math/rand/v2"
	"runtime"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store/model"
	flightctlcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestEnsureIdentityCreatesOnce(t *testing.T) {
	store := &fakeStore{}
	r := newTestReporter(t, store, &fakeClient{}, nil)

	first, err := r.EnsureIdentity(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, first.InstanceID)
	require.NotEmpty(t, first.PrivateKey)
	require.NotEmpty(t, first.CSR)

	second, err := r.EnsureIdentity(context.Background())
	require.NoError(t, err)
	require.Equal(t, first.InstanceID, second.InstanceID)
	require.Equal(t, first.PrivateKey, second.PrivateKey)
	require.Equal(t, 1, store.createCalls)
}

func TestRegisterSendsIdentityAndOrganizations(t *testing.T) {
	orgID := uuid.NewString()
	orgName := "Default"
	orgSvc := organizationservice.NewMockService(gomock.NewController(t))
	orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{
		Items: []domain.Organization{{
			Metadata: domain.ObjectMeta{Name: &orgID},
			Spec:     &domain.OrganizationSpec{DisplayName: &orgName},
		}},
	}, domain.StatusOK())

	client := &fakeClient{}
	store := &fakeStore{identity: &model.InstanceIdentity{
		ID:         model.InstanceIdentityRowID,
		InstanceID: uuid.New(),
		CSR:        []byte("csr"),
	}}
	r := newTestReporter(t, store, client, orgSvc)
	r.cfg.DisplayName = "child"

	_, err := r.Register(context.Background())
	require.NoError(t, err)
	require.NotNil(t, client.registerRequest)
	require.Equal(t, store.identity.InstanceID.String(), client.registerRequest.GetInstanceId())
	require.Equal(t, "csr", client.registerRequest.GetCsrPem())
	require.Equal(t, "child", client.registerRequest.GetDisplayName())
	require.Equal(t, uint32(300), client.registerRequest.GetCadenceSeconds())
	require.Len(t, client.registerRequest.GetOrganizations(), 1)
	require.Equal(t, orgID, client.registerRequest.GetOrganizations()[0].GetId())
	require.Equal(t, "Default", client.registerRequest.GetOrganizations()[0].GetDisplayName())
}

func TestWaitForApproval(t *testing.T) {
	t.Run("When the parent approves it should store the certificate", func(t *testing.T) {
		identity, certPEM := newIdentityWithCertificate(t)
		client := &fakeClient{
			getRegistration: func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
				return &instancev1.GetRegistrationResponse{
					State:          instancev1.RegistrationState_REGISTRATION_STATE_APPROVED,
					CertificatePem: string(certPEM),
				}, nil
			},
		}
		store := &fakeStore{identity: identity}
		r := newTestReporter(t, store, client, nil)
		r.cfg.ApprovalPoll = fastPoll()

		resp, err := waitForApprovalWithFakeClock(t, r)
		require.NoError(t, err)
		require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, resp.GetState())
		require.Equal(t, certPEM, store.identity.Certificate)
	})

	t.Run("When the parent rejects it should record the reason and stop", func(t *testing.T) {
		client := &fakeClient{
			getRegistration: func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
				return &instancev1.GetRegistrationResponse{
					State:  instancev1.RegistrationState_REGISTRATION_STATE_REJECTED,
					Reason: "not allowed",
				}, nil
			},
		}
		store := &fakeStore{identity: &model.InstanceIdentity{ID: model.InstanceIdentityRowID, InstanceID: uuid.New(), CSR: []byte("csr")}}
		r := newTestReporter(t, store, client, nil)
		r.cfg.ApprovalPoll = fastPoll()

		resp, err := waitForApprovalWithFakeClock(t, r)
		require.NoError(t, err)
		require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_REJECTED, resp.GetState())
		require.Equal(t, domain.ParentConnectionStateRejected, store.state.State)
		require.Equal(t, "not allowed", store.state.LastErrorReason)
	})

	t.Run("When the registration is not found it should register again with the same identity", func(t *testing.T) {
		identity, certPEM := newIdentityWithCertificate(t)
		client := &fakeClient{}
		client.getRegistration = func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
			if client.registerCalls == 1 {
				return nil, status.Error(codes.NotFound, "registration not found")
			}
			return &instancev1.GetRegistrationResponse{
				State:          instancev1.RegistrationState_REGISTRATION_STATE_APPROVED,
				CertificatePem: string(certPEM),
			}, nil
		}
		store := &fakeStore{identity: identity}
		r := newTestReporter(t, store, client, nil)
		r.cfg.ApprovalPoll = fastPoll()

		resp, err := waitForApprovalWithFakeClock(t, r)
		require.NoError(t, err)
		require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, resp.GetState())
		require.Equal(t, 2, client.registerCalls)
	})
}

func TestDeriveConnectionState(t *testing.T) {
	now := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)
	old := now.Add(-10 * time.Minute)
	recent := now.Add(-time.Minute)

	tests := []struct {
		name  string
		state *model.InstanceExportState
		want  domain.ParentConnectionState
	}{
		{name: "When no state exists it should be NotConfigured", state: nil, want: domain.ParentConnectionStateNotConfigured},
		{name: "When configuration is absent it should be NotConfigured", state: &model.InstanceExportState{Configured: false}, want: domain.ParentConnectionStateNotConfigured},
		{name: "When pending it should stay pending", state: &model.InstanceExportState{Configured: true, State: domain.ParentConnectionStatePending}, want: domain.ParentConnectionStatePending},
		{name: "When rejected it should stay rejected", state: &model.InstanceExportState{Configured: true, State: domain.ParentConnectionStateRejected}, want: domain.ParentConnectionStateRejected},
		{name: "When the last report is recent it should be connected", state: &model.InstanceExportState{Configured: true, State: domain.ParentConnectionStateConnected, LastReportTime: &recent, ReportIntervalSeconds: 300}, want: domain.ParentConnectionStateConnected},
		{name: "When the last report is old it should be disconnected", state: &model.InstanceExportState{Configured: true, State: domain.ParentConnectionStateConnected, LastReportTime: &old, ReportIntervalSeconds: 60}, want: domain.ParentConnectionStateDisconnected},
		{name: "When explicitly disconnected it should stay disconnected", state: &model.InstanceExportState{Configured: true, State: domain.ParentConnectionStateDisconnected, LastReportTime: &recent, ReportIntervalSeconds: 300}, want: domain.ParentConnectionStateDisconnected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, DeriveConnectionState(tc.state, now))
		})
	}
}

type fakeStore struct {
	identity    *model.InstanceIdentity
	state       *model.InstanceExportState
	createCalls int
	connected   chan struct{}
}

func (f *fakeStore) InitialMigration(ctx context.Context) error { return nil }
func (f *fakeStore) GetIdentity(ctx context.Context) (*model.InstanceIdentity, error) {
	return f.identity, nil
}
func (f *fakeStore) CreateIdentity(ctx context.Context, identity *model.InstanceIdentity) error {
	f.createCalls++
	identity.ID = model.InstanceIdentityRowID
	f.identity = identity
	return nil
}
func (f *fakeStore) UpdateIdentityCertificate(ctx context.Context, id int, csr, certificate []byte) error {
	f.identity.CSR = csr
	f.identity.Certificate = certificate
	return nil
}
func (f *fakeStore) GetExportState(ctx context.Context) (*model.InstanceExportState, error) {
	return f.state, nil
}
func (f *fakeStore) SaveExportState(ctx context.Context, state *model.InstanceExportState) error {
	state.ID = model.InstanceExportStateRowID
	f.state = state
	if state.State == domain.ParentConnectionStateConnected && f.connected != nil {
		select {
		case f.connected <- struct{}{}:
		default:
		}
	}
	return nil
}

type fakeClient struct {
	registerCalls   int
	registerRequest *instancev1.RegisterRequest
	register        func(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error)
	getRegistration func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error)
}

func (f *fakeClient) Register(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error) {
	f.registerCalls++
	f.registerRequest = req
	if f.register != nil {
		return f.register(ctx, req)
	}
	return &instancev1.RegisterResponse{Instance: &instancev1.Instance{Id: req.GetInstanceId(), DisplayName: req.GetDisplayName()}}, nil
}

func (f *fakeClient) GetRegistration(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
	if f.getRegistration != nil {
		return f.getRegistration(ctx, req)
	}
	return &instancev1.GetRegistrationResponse{State: instancev1.RegistrationState_REGISTRATION_STATE_PENDING}, nil
}

func (f *fakeClient) OpenChannel(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
	return nil, nil
}

func (f *fakeClient) Close() error { return nil }

type fakeClientFactory struct {
	client *fakeClient
}

func (f *fakeClientFactory) NewClient(serverURL string, caBundle []byte, cert tls.Certificate) (Client, error) {
	return f.client, nil
}

func waitForApprovalWithFakeClock(t *testing.T, r *Reporter) (*instancev1.GetRegistrationResponse, error) {
	t.Helper()
	type result struct {
		response *instancev1.GetRegistrationResponse
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := r.WaitForApproval(context.Background())
		done <- result{response: response, err: err}
	}()

	fakeClock := r.deps.Clock.(*clocktesting.FakeClock)
	timeout := time.After(5 * time.Second)
	for {
		select {
		case result := <-done:
			return result.response, result.err
		case <-timeout:
			t.Fatal("timed out waiting for approval")
		default:
			if fakeClock.HasWaiters() {
				fakeClock.Step(time.Millisecond)
			} else {
				runtime.Gosched()
			}
		}
	}
}

func newTestReporter(t *testing.T, store *fakeStore, client *fakeClient, orgs *organizationservice.MockService) *Reporter {
	t.Helper()
	if orgs == nil {
		orgs = organizationservice.NewMockService(gomock.NewController(t))
		orgs.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{}, domain.StatusOK()).AnyTimes()
	}
	deps := Dependencies{
		Store:         store,
		Organizations: orgs,
		Clients:       &fakeClientFactory{client: client},
		Clock:         clocktesting.NewFakeClock(time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)),
		Rand:          rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
		Log:           logrus.New(),
	}
	r, err := New(Config{
		Enabled:        true,
		ParentURL:      "https://parent:7445",
		CABundle:       []byte("ca"),
		ReportInterval: 5 * time.Minute,
		DisplayName:    "child",
	}, deps)
	require.NoError(t, err)
	return r
}

func fastPoll() poll.Config {
	return poll.Config{
		BaseDelay:    time.Millisecond,
		Factor:       1,
		MaxDelay:     time.Millisecond,
		JitterFactor: 0,
		Rand:         rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
	}
}

func newIdentityWithCertificate(t *testing.T) (*model.InstanceIdentity, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	keyPEM, err := flightctlcrypto.PEMEncodeKey(key)
	require.NoError(t, err)
	identity := &model.InstanceIdentity{
		ID:         model.InstanceIdentityRowID,
		InstanceID: uuid.New(),
		PrivateKey: string(keyPEM),
		CSR:        []byte("csr"),
	}
	certPEM := newCertificatePEMForCN(t, key, "instance:"+identity.InstanceID.String())
	identity.Certificate = certPEM
	return identity, certPEM
}

func newCertificatePEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	return newCertificatePEMForCN(t, key, "instance:test")
}

func newCertificatePEMForCN(t *testing.T, key *ecdsa.PrivateKey, commonName string) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	certDER, err := x509.CreateCertificate(cryptorand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
}
