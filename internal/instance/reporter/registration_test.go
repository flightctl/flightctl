package reporter

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/reporter/reportertest"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store/model"
	flightctlcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"k8s.io/utils/clock"
)

func TestRegisterPersistsPendingState(t *testing.T) {
	store := &fakeStore{}
	r := newTestReporter(t, store, &fakeClient{}, nil)
	r.cfg.DisplayName = "child"

	_, err := r.Register(context.Background())
	require.NoError(t, err)
	require.NotNil(t, store.state)
	require.True(t, store.state.Configured)
	require.Equal(t, domain.ParentConnectionStatePending, store.state.State)
	require.Equal(t, store.identity.InstanceID, store.state.InstanceID)
	require.Equal(t, "child", store.state.DisplayName)
	require.Equal(t, "https://parent:7445", store.state.ParentURL)
	require.Equal(t, 300, store.state.ReportIntervalSeconds)
}

func TestEnsureIdentityUsesUUIDv4AndP256CSR(t *testing.T) {
	store := &fakeStore{}
	r := newTestReporter(t, store, &fakeClient{}, nil)

	identity, err := r.EnsureIdentity(context.Background())
	require.NoError(t, err)
	require.Equal(t, uuid.Version(4), identity.InstanceID.Version())

	key, err := flightctlcrypto.ParseKeyPEM([]byte(identity.PrivateKey))
	require.NoError(t, err)
	require.IsType(t, &ecdsa.PrivateKey{}, key)
	require.Equal(t, elliptic.P256(), key.(*ecdsa.PrivateKey).Curve)

	csr, err := flightctlcrypto.ParseCSR(identity.CSR)
	require.NoError(t, err)
	require.Equal(t, "instance:"+identity.InstanceID.String(), csr.Subject.CommonName)
	require.NoError(t, flightctlcrypto.ValidateX509CSR(csr))
}

func TestApprovalBackoffIsCapped(t *testing.T) {
	r := &Reporter{cfg: Config{ApprovalPoll: poll.Config{
		BaseDelay:    5 * time.Second,
		Factor:       2,
		MaxDelay:     time.Minute,
		JitterFactor: 0,
		Rand:         rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
	}}}

	delays := []time.Duration{
		r.approvalDelay(1),
		r.approvalDelay(2),
		r.approvalDelay(3),
		r.approvalDelay(4),
		r.approvalDelay(5),
		r.approvalDelay(6),
	}
	require.Equal(t, []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute}, delays)
}

func TestWaitForApprovalRetriesTransientRegistrationFailure(t *testing.T) {
	identity, certPEM := newIdentityWithCertificate(t)
	client := &fakeClient{}
	client.register = func(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error) {
		if client.registerCalls == 1 {
			return nil, status.Error(codes.FailedPrecondition, "instance removal is still in progress")
		}
		return &instancev1.RegisterResponse{
			Instance: &instancev1.Instance{Id: req.GetInstanceId(), DisplayName: req.GetDisplayName()},
		}, nil
	}
	client.getRegistration = func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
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
}

func TestWaitForApprovalStopsOnUnsupportedVersion(t *testing.T) {
	unsupported := &instancev1.UnsupportedVersion{
		RequestedVersion:  "v1",
		SupportedVersions: []string{"v2", "v3"},
	}
	st := status.New(codes.Unimplemented, "unsupported instance API version")
	withDetails, err := st.WithDetails(protoadapt.MessageV1Of(unsupported))
	require.NoError(t, err)

	client := &fakeClient{
		getRegistration: func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
			return nil, withDetails.Err()
		},
	}
	store := &fakeStore{identity: &model.InstanceIdentity{
		ID:         model.InstanceIdentityRowID,
		InstanceID: uuid.New(),
		CSR:        []byte("csr"),
	}}
	r := newTestReporter(t, store, client, nil)
	r.cfg.ApprovalPoll = fastPoll()

	_, err = waitForApprovalWithFakeClock(t, r)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrUnsupportedVersion))
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.NotNil(t, store.state)
	require.Equal(t, "UnsupportedVersion", store.state.LastErrorReason)
	require.Contains(t, store.state.LastErrorMessage, "v2")
	require.Contains(t, store.state.LastErrorMessage, "v3")
}

func TestWaitForApprovalRegistersAgainWhenOrganizationsChange(t *testing.T) {
	identity, certPEM := newIdentityWithCertificate(t)
	orgAID := uuid.NewString()
	orgBID := uuid.NewString()
	orgAName := "Org A"
	orgBName := "Org B"

	orgSvc := organizationservice.NewMockService(gomock.NewController(t))
	gomock.InOrder(
		orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{
			Items: []domain.Organization{{Metadata: domain.ObjectMeta{Name: &orgAID}, Spec: &domain.OrganizationSpec{DisplayName: &orgAName}}},
		}, domain.StatusOK()),
		orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{
			Items: []domain.Organization{{Metadata: domain.ObjectMeta{Name: &orgBID}, Spec: &domain.OrganizationSpec{DisplayName: &orgBName}}},
		}, domain.StatusOK()),
		orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{
			Items: []domain.Organization{{Metadata: domain.ObjectMeta{Name: &orgBID}, Spec: &domain.OrganizationSpec{DisplayName: &orgBName}}},
		}, domain.StatusOK()),
		orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{
			Items: []domain.Organization{{Metadata: domain.ObjectMeta{Name: &orgBID}, Spec: &domain.OrganizationSpec{DisplayName: &orgBName}}},
		}, domain.StatusOK()),
	)

	client := &fakeClient{
		getRegistration: func(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
			return &instancev1.GetRegistrationResponse{
				State:          instancev1.RegistrationState_REGISTRATION_STATE_APPROVED,
				CertificatePem: string(certPEM),
			}, nil
		},
	}
	store := &fakeStore{identity: identity}
	r := newTestReporter(t, store, client, orgSvc)
	r.cfg.ApprovalPoll = fastPoll()

	resp, err := waitForApprovalWithFakeClock(t, r)
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, resp.GetState())
	require.Equal(t, 2, client.registerCalls)
	require.Len(t, client.registerRequest.GetOrganizations(), 1)
	require.Equal(t, orgBID, client.registerRequest.GetOrganizations()[0].GetId())
}

func TestReporterOverTLSRegistersAndApproves(t *testing.T) {
	server := reportertest.NewServer(t)
	bootstrapCertPEM, bootstrapKeyPEM := server.NewClientCertificate(t, "bootstrap:test")
	bootstrapCert, err := tls.X509KeyPair(bootstrapCertPEM, bootstrapKeyPEM)
	require.NoError(t, err)

	store := &fakeStore{}
	r := newTestReporter(t, store, nil, nil)
	r.cfg.ParentURL = "https://" + server.Addr()
	r.cfg.CABundle = server.CABundle()
	r.cfg.BootstrapCertificate = bootstrapCert
	r.cfg.ApprovalPoll = fastPoll()
	r.deps.Clients = NewClientFactory()

	identity, err := r.EnsureIdentity(context.Background())
	require.NoError(t, err)

	_, err = r.Register(context.Background())
	require.NoError(t, err)

	server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")
	resp, err := waitForApprovalWithFakeClock(t, r)
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, resp.GetState())
	require.NotEmpty(t, store.identity.Certificate)
	require.Equal(t, identity.InstanceID, store.identity.InstanceID)
	require.NotNil(t, store.state)
	require.Equal(t, domain.ParentConnectionStateDisconnected, store.state.State)
	require.NotNil(t, store.state.CertificateExpirationTime)
}

func TestReporterUsesReplacementBootstrapCertificate(t *testing.T) {
	server := reportertest.NewServer(t)
	store := &fakeStore{}

	firstCertPEM, firstKeyPEM := server.NewClientCertificate(t, "bootstrap:first")
	firstCert, err := tls.X509KeyPair(firstCertPEM, firstKeyPEM)
	require.NoError(t, err)
	first := newTestReporter(t, store, nil, nil)
	first.cfg.ParentURL = "https://" + server.Addr()
	first.cfg.CABundle = server.CABundle()
	first.cfg.BootstrapCertificate = firstCert
	first.deps.Clients = NewClientFactory()

	identity, err := first.EnsureIdentity(context.Background())
	require.NoError(t, err)
	_, err = first.Register(context.Background())
	require.NoError(t, err)

	secondCertPEM, secondKeyPEM := server.NewClientCertificate(t, "bootstrap:second")
	secondCert, err := tls.X509KeyPair(secondCertPEM, secondKeyPEM)
	require.NoError(t, err)
	second := newTestReporter(t, store, nil, nil)
	second.cfg.ParentURL = "https://" + server.Addr()
	second.cfg.CABundle = server.CABundle()
	second.cfg.BootstrapCertificate = secondCert
	second.deps.Clients = NewClientFactory()

	reloadedIdentity, err := second.EnsureIdentity(context.Background())
	require.NoError(t, err)
	require.Equal(t, identity.InstanceID, reloadedIdentity.InstanceID)
	require.Equal(t, identity.PrivateKey, reloadedIdentity.PrivateKey)
	require.Equal(t, identity.CSR, reloadedIdentity.CSR)
	_, err = second.Register(context.Background())
	require.NoError(t, err)
}

func TestReporterOverTLSReportsHeartbeat(t *testing.T) {
	server := reportertest.NewServer(t)
	bootstrapCertPEM, bootstrapKeyPEM := server.NewClientCertificate(t, "bootstrap:test")
	bootstrapCert, err := tls.X509KeyPair(bootstrapCertPEM, bootstrapKeyPEM)
	require.NoError(t, err)

	store := &fakeStore{connected: make(chan struct{}, 1)}
	r := newTestReporter(t, store, nil, nil)
	r.cfg.ParentURL = "https://" + server.Addr()
	r.cfg.CABundle = server.CABundle()
	r.cfg.BootstrapCertificate = bootstrapCert
	r.cfg.ApprovalPoll = fastPoll()
	r.cfg.ReportPoll = fastPoll()
	r.cfg.ReportInterval = 20 * time.Millisecond
	r.deps.Clients = NewClientFactory()

	identity, err := r.EnsureIdentity(context.Background())
	require.NoError(t, err)
	_, err = r.Register(context.Background())
	require.NoError(t, err)

	server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")
	resp, err := waitForApprovalWithFakeClock(t, r)
	require.NoError(t, err)
	require.Equal(t, instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, resp.GetState())

	// The approved certificate uses real time, so run the channel with a real clock.
	r.deps.Clock = clock.RealClock{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		return len(server.Reports()) > 0
	}, 5*time.Second, 10*time.Millisecond)

	select {
	case <-store.connected:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the reporter to mark the connection connected")
	}

	cancel()
	require.NoError(t, <-done)
	require.Equal(t, identity.InstanceID, store.identity.InstanceID)
	require.NotNil(t, store.state)
	require.Equal(t, domain.ParentConnectionStateConnected, store.state.State)
}

func TestReporterOverTLSReportsUnsupportedVersion(t *testing.T) {
	server := reportertest.NewServer(t, reportertest.WithSupportedVersions("v2"))
	bootstrapCertPEM, bootstrapKeyPEM := server.NewClientCertificate(t, "bootstrap:test")
	bootstrapCert, err := tls.X509KeyPair(bootstrapCertPEM, bootstrapKeyPEM)
	require.NoError(t, err)

	store := &fakeStore{}
	r := newTestReporter(t, store, nil, nil)
	r.cfg.ParentURL = "https://" + server.Addr()
	r.cfg.CABundle = server.CABundle()
	r.cfg.BootstrapCertificate = bootstrapCert
	r.deps.Clients = NewClientFactory()

	_, err = r.Register(context.Background())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrUnsupportedVersion))
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.NotNil(t, store.state)
	require.Equal(t, "UnsupportedVersion", store.state.LastErrorReason)
	require.Contains(t, store.state.LastErrorMessage, "v2")
}
