package reporter

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestRunWritesNotConfiguredWhenDisabled(t *testing.T) {
	store := &channelStore{}
	r := newChannelReporter(t, store, &channelClient{}, clocktesting.NewFakeClock(time.Now()))
	r.cfg.Enabled = false

	require.NoError(t, r.Run(context.Background()))
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.False(t, state.Configured)
	require.Equal(t, domain.ParentConnectionStateNotConfigured, state.State)
}

func TestRunRequiresBootstrapBeforeApproval(t *testing.T) {
	store := &channelStore{}
	r := newChannelReporter(t, store, &channelClient{}, clocktesting.NewFakeClock(time.Now()))
	r.cfg.BootstrapCertificate = tls.Certificate{}

	err := r.Run(context.Background())
	require.Error(t, err)
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, "BootstrapMissing", state.LastErrorReason)
}

func TestRunStopsOnExpiredInstanceCertificate(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	r := newChannelReporter(t, store, &channelClient{}, clocktesting.NewFakeClock(time.Now().Add(2*time.Hour)))

	err := r.Run(context.Background())
	require.Error(t, err)
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, domain.ParentConnectionStateDisconnected, state.State)
	require.Equal(t, "CertificateExpired", state.LastErrorReason)
}

func TestRunStopsOnUnsupportedVersion(t *testing.T) {
	unsupported := &instancev1.UnsupportedVersion{
		RequestedVersion:  "v1",
		SupportedVersions: []string{"v2"},
	}
	st := status.New(codes.Unimplemented, "unsupported instance API version")
	withDetails, err := st.WithDetails(protoadapt.MessageV1Of(unsupported))
	require.NoError(t, err)

	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			return nil, withDetails.Err()
		},
	}
	r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))

	err = r.Run(context.Background())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrUnsupportedVersion))
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, domain.ParentConnectionStateDisconnected, state.State)
	require.Equal(t, "UnsupportedVersion", state.LastErrorReason)
	require.Contains(t, state.LastErrorMessage, "v2")
}

func TestRunStopsWhenHelloSendReturnsUnsupportedVersion(t *testing.T) {
	unsupported := &instancev1.UnsupportedVersion{
		RequestedVersion:  "v1",
		SupportedVersions: []string{"v2"},
	}
	st := status.New(codes.Unimplemented, "unsupported instance API version")
	withDetails, err := st.WithDetails(protoadapt.MessageV1Of(unsupported))
	require.NoError(t, err)

	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	stream := newFakeChannelStream()
	stream.sendErr = io.EOF
	stream.recvErr = withDetails.Err()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))

	err = r.Run(context.Background())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrUnsupportedVersion))
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, "UnsupportedVersion", state.LastErrorReason)
	require.Contains(t, state.LastErrorMessage, "v2")
}

func TestRunSendsHeartbeatsAndMarksConnected(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	stream := newFakeChannelStream()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.BootstrapCertificate = tls.Certificate{}
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	hello := nextChannelMessage(t, stream.sent)
	require.NotNil(t, hello.GetHello())
	require.Equal(t, identity.InstanceID.String(), hello.GetHello().GetInstanceId())
	require.NotNil(t, hello.GetHello().GetOrganizations())
	require.NotNil(t, hello.GetHello().GetInstancesBelow())

	report := nextChannelMessage(t, stream.sent)
	require.NotNil(t, report.GetReport())
	require.NotEmpty(t, report.GetReport().GetReportId())
	require.Empty(t, report.GetReport().GetOrganization())
	require.Empty(t, report.GetReport().GetDevices())
	require.Empty(t, report.GetReport().GetTombstones())

	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil && state.State == domain.ParentConnectionStateConnected && state.LastReportTime != nil
	}, 2*time.Second, time.Millisecond)

	var secondReport *instancev1.InstanceChannelMessage
	require.Eventually(t, func() bool {
		fakeClock.Step(20 * time.Millisecond)
		select {
		case secondReport = <-stream.sent:
			return true
		default:
			return false
		}
	}, 2*time.Second, time.Millisecond)
	require.NotNil(t, secondReport.GetReport())
	require.NotEqual(t, report.GetReport().GetReportId(), secondReport.GetReport().GetReportId())

	cancel()
	require.NoError(t, <-done)
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.NotEqual(t, "Canceled", state.LastErrorReason)
}

func TestRunReconnectsAfterTransientChannelFailure(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	stream := newFakeChannelStream()

	var calls atomic.Int32
	client := &channelClient{}
	client.openChannel = func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
		if calls.Add(1) == 1 {
			return nil, status.Error(codes.Unavailable, "parent unavailable")
		}
		stream.ctx = ctx
		return stream, nil
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		fakeClock.Step(time.Millisecond)
		return calls.Load() >= 2
	}, 2*time.Second, time.Millisecond)

	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil && state.State == domain.ParentConnectionStateConnected
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
	require.GreaterOrEqual(t, calls.Load(), int32(2))
}

func TestRunRetriesTransientIdentityStoreFailure(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{
		identity:          identity,
		getIdentityErrors: []error{errors.New("database unavailable")},
	}
	stream := newFakeChannelStream()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		fakeClock.Step(20 * time.Millisecond)
		return store.identityCallsSnapshot() >= 2
	}, 2*time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil && state.State == domain.ParentConnectionStateConnected
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestRunRetriesTransientStateStoreFailure(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{
		identity:             identity,
		saveExportStateError: []error{errors.New("database unavailable")},
	}
	stream := newFakeChannelStream()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		fakeClock.Step(20 * time.Millisecond)
		_, state := store.snapshot()
		return state != nil && state.State == domain.ParentConnectionStateConnected
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestSendChannelMessageTimesOutBlockedSend(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	r := newChannelReporter(t, store, &channelClient{}, clocktesting.NewFakeClock(time.Now()))
	r.cfg.ReportInterval = 20 * time.Millisecond

	stream := newFakeChannelStream()
	stream.blockSend = true
	stream.sendReturned = make(chan struct{})
	streamCtx, streamCancel := context.WithCancel(context.Background())
	stream.ctx = streamCtx

	done := make(chan error, 1)
	go func() {
		done <- r.sendChannelMessage(context.Background(), streamCancel, stream, &instancev1.InstanceChannelMessage{})
	}()

	select {
	case err := <-done:
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the send deadline")
	}

	select {
	case <-stream.sendReturned:
	case <-time.After(time.Second):
		t.Fatal("canceling the stream did not unblock the send")
	}
}

func TestRunReconnectsAfterAcknowledgementTimeout(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	sent := make(chan *instancev1.InstanceChannelMessage, 10)

	var calls atomic.Int32
	client := &channelClient{}
	client.openChannel = func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
		calls.Add(1)
		stream := newFakeChannelStream()
		stream.ctx = ctx
		stream.sent = sent
		stream.skipAck = true
		return stream, nil
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.NotNil(t, nextChannelMessage(t, sent).GetHello())
	require.NotNil(t, nextChannelMessage(t, sent).GetReport())

	require.Eventually(t, func() bool {
		fakeClock.Step(100 * time.Millisecond)
		return calls.Load() >= 2
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, "ReportAckTimeout", state.LastErrorReason)
	require.Equal(t, domain.ParentConnectionStateDisconnected, state.State)
}

func TestRunReconnectsAfterHandshakeTimeout(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	sent := make(chan *instancev1.InstanceChannelMessage, 10)

	var calls atomic.Int32
	client := &channelClient{}
	client.openChannel = func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
		calls.Add(1)
		stream := newFakeChannelStream()
		stream.ctx = ctx
		stream.sent = sent
		stream.skipWelcome = true
		return stream, nil
	}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, client, fakeClock)
	r.cfg.ReportInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.NotNil(t, nextChannelMessage(t, sent).GetHello())
	require.Eventually(t, func() bool {
		fakeClock.Step(100 * time.Millisecond)
		return calls.Load() >= 2
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, "HandshakeTimeout", state.LastErrorReason)
	require.Equal(t, domain.ParentConnectionStateDisconnected, state.State)
}

func TestRunHandlesHandshakeErrors(t *testing.T) {
	tests := []struct {
		name         string
		retryable    bool
		wantTerminal bool
	}{
		{name: "When the parent error is retryable it should reconnect", retryable: true, wantTerminal: false},
		{name: "When the parent error is not retryable it should stop", retryable: false, wantTerminal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity, _ := newIdentityWithCertificate(t)
			store := &channelStore{identity: identity}
			stream := newFakeChannelStream()
			stream.skipWelcome = true
			stream.onSend = func(msg *instancev1.InstanceChannelMessage) {
				if msg.GetHello() == nil {
					return
				}
				stream.recv <- &instancev1.InstanceChannelMessage{
					Payload: &instancev1.InstanceChannelMessage_Error{Error: &instancev1.Error{
						Code:      "Unavailable",
						Message:   "parent is busy",
						Retryable: tt.retryable,
					}},
				}
			}
			client := &channelClient{
				openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
					stream.ctx = ctx
					return stream, nil
				},
			}
			r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))

			connected, err := r.runChannel(context.Background(), identity)

			require.False(t, connected)
			require.Error(t, err)
			var terminal *terminalChannelError
			require.Equal(t, tt.wantTerminal, errors.As(err, &terminal))
			_, state := store.snapshot()
			require.NotNil(t, state)
			require.Equal(t, "Unavailable", state.LastErrorReason)
		})
	}
}

func TestRunRefreshesConfigDerivedState(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{
		identity: identity,
		state: &model.InstanceExportState{
			Configured:            true,
			State:                 domain.ParentConnectionStateConnected,
			DisplayName:           "old-name",
			ParentURL:             "https://old-parent:7445",
			ReportIntervalSeconds: 1,
		},
	}
	stream := newFakeChannelStream()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))
	r.cfg.DisplayName = "new-name"
	r.cfg.ParentURL = "https://new-parent:7445"
	r.cfg.ReportInterval = 2 * time.Minute

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil &&
			state.DisplayName == "new-name" &&
			state.ParentURL == "https://new-parent:7445" &&
			state.ReportIntervalSeconds == 120 &&
			state.CertificateExpirationTime != nil
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestEnsureLoadableConfigRetriesUntilCredentialsAreAvailable(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	raw := config.InstanceReportingConfig{
		Enabled:        true,
		ParentURL:      "https://parent:7445",
		CABundle:       caPath,
		ReportInterval: util.Duration(time.Minute),
	}
	store := &channelStore{}
	fakeClock := clocktesting.NewFakeClock(time.Now())
	r := newChannelReporter(t, store, &channelClient{}, fakeClock)
	r.cfg.Source = &raw

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.ensureLoadableConfig(ctx)
	}()

	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil && state.LastErrorReason == "ConfigurationError"
	}, 2*time.Second, time.Millisecond)

	require.NoError(t, os.WriteFile(caPath, newCertificatePEM(t), 0o600))
	require.Eventually(t, func() bool {
		fakeClock.Step(20 * time.Millisecond)
		select {
		case err := <-done:
			require.NoError(t, err)
			return true
		default:
			return false
		}
	}, 2*time.Second, time.Millisecond)
	require.NotEmpty(t, r.cfg.CABundle)
}

func TestRunClearsLastErrorAfterSuccessfulReport(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	now := time.Now()
	store := &channelStore{
		identity: identity,
		state: &model.InstanceExportState{
			ID:               model.InstanceExportStateRowID,
			Configured:       true,
			State:            domain.ParentConnectionStateDisconnected,
			LastErrorTime:    &now,
			LastErrorReason:  "Unavailable",
			LastErrorMessage: "parent unavailable",
		},
	}
	stream := newFakeChannelStream()
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		_, state := store.snapshot()
		return state != nil &&
			state.State == domain.ParentConnectionStateConnected &&
			state.LastErrorReason == "" &&
			state.LastErrorMessage == "" &&
			state.LastErrorTime == nil
	}, 2*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestRunRejectsWrongDirectionMessage(t *testing.T) {
	identity, _ := newIdentityWithCertificate(t)
	store := &channelStore{identity: identity}
	stream := newFakeChannelStream()
	stream.onSend = func(msg *instancev1.InstanceChannelMessage) {
		if msg.GetReport() == nil {
			return
		}
		stream.recv <- &instancev1.InstanceChannelMessage{
			Payload: &instancev1.InstanceChannelMessage_Report{
				Report: &instancev1.DeviceReport{ReportId: "parent-originated-report"},
			},
		}
	}
	client := &channelClient{
		openChannel: func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
			stream.ctx = ctx
			return stream, nil
		},
	}
	r := newChannelReporter(t, store, client, clocktesting.NewFakeClock(time.Now()))

	err := r.Run(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unexpected message from parent")
	_, state := store.snapshot()
	require.NotNil(t, state)
	require.Equal(t, "ProtocolError", state.LastErrorReason)
	require.Equal(t, domain.ParentConnectionStateDisconnected, state.State)
}

func TestReportDelayIsCapped(t *testing.T) {
	r := &Reporter{cfg: Config{ReportPoll: poll.Config{
		BaseDelay:    time.Second,
		Factor:       2,
		MaxDelay:     20 * time.Millisecond,
		JitterFactor: 0,
		Rand:         rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
	}}}

	for attempt := 1; attempt <= 6; attempt++ {
		require.LessOrEqual(t, r.reportDelay(attempt), 20*time.Millisecond)
	}
}

type channelStore struct {
	mu                   sync.RWMutex
	identity             *model.InstanceIdentity
	state                *model.InstanceExportState
	getIdentityErrors    []error
	getIdentityCalls     int
	saveExportStateError []error
}

func (s *channelStore) InitialMigration(ctx context.Context) error { return nil }
func (s *channelStore) GetIdentity(ctx context.Context) (*model.InstanceIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getIdentityCalls++
	if len(s.getIdentityErrors) > 0 {
		err := s.getIdentityErrors[0]
		s.getIdentityErrors = s.getIdentityErrors[1:]
		return nil, err
	}
	if s.identity == nil {
		return nil, nil
	}
	identity := *s.identity
	return &identity, nil
}
func (s *channelStore) CreateIdentity(ctx context.Context, identity *model.InstanceIdentity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	identity.ID = model.InstanceIdentityRowID
	identityCopy := *identity
	s.identity = &identityCopy
	return nil
}
func (s *channelStore) UpdateIdentityCertificate(ctx context.Context, id int, csr, certificate []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.CSR = append([]byte(nil), csr...)
	s.identity.Certificate = append([]byte(nil), certificate...)
	return nil
}
func (s *channelStore) GetExportState(ctx context.Context) (*model.InstanceExportState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state == nil {
		return nil, nil
	}
	state := *s.state
	return &state, nil
}
func (s *channelStore) SaveExportState(ctx context.Context, state *model.InstanceExportState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.saveExportStateError) > 0 {
		err := s.saveExportStateError[0]
		s.saveExportStateError = s.saveExportStateError[1:]
		return err
	}
	state.ID = model.InstanceExportStateRowID
	stateCopy := *state
	s.state = &stateCopy
	return nil
}
func (s *channelStore) identityCallsSnapshot() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getIdentityCalls
}

func (s *channelStore) snapshot() (*model.InstanceIdentity, *model.InstanceExportState) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var identity *model.InstanceIdentity
	if s.identity != nil {
		identityCopy := *s.identity
		identity = &identityCopy
	}
	var state *model.InstanceExportState
	if s.state != nil {
		stateCopy := *s.state
		state = &stateCopy
	}
	return identity, state
}

type channelClient struct {
	openChannel func(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error)
}

func (c *channelClient) Register(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error) {
	return &instancev1.RegisterResponse{}, nil
}
func (c *channelClient) GetRegistration(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
	return &instancev1.GetRegistrationResponse{}, nil
}
func (c *channelClient) OpenChannel(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
	if c.openChannel != nil {
		return c.openChannel(ctx)
	}
	return nil, status.Error(codes.Unavailable, "not configured")
}
func (c *channelClient) Close() error { return nil }

type channelClientFactory struct {
	client Client
}

func (f *channelClientFactory) NewClient(serverURL string, caBundle []byte, cert tls.Certificate) (Client, error) {
	return f.client, nil
}

type fakeChannelStream struct {
	ctx          context.Context
	sent         chan *instancev1.InstanceChannelMessage
	recv         chan *instancev1.InstanceChannelMessage
	skipWelcome  bool
	skipAck      bool
	blockSend    bool
	sendErr      error
	recvErr      error
	sendReturned chan struct{}
	onSend       func(msg *instancev1.InstanceChannelMessage)
}

func newFakeChannelStream() *fakeChannelStream {
	return &fakeChannelStream{
		ctx:  context.Background(),
		sent: make(chan *instancev1.InstanceChannelMessage, 10),
		recv: make(chan *instancev1.InstanceChannelMessage, 10),
	}
}

func (f *fakeChannelStream) Send(msg *instancev1.InstanceChannelMessage) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	if f.blockSend {
		<-f.ctx.Done()
		if f.sendReturned != nil {
			close(f.sendReturned)
		}
		return f.ctx.Err()
	}
	f.sent <- msg
	if hello := msg.GetHello(); hello != nil && !f.skipWelcome {
		f.recv <- &instancev1.InstanceChannelMessage{
			Payload: &instancev1.InstanceChannelMessage_Welcome{Welcome: &instancev1.Welcome{
				ParentVersion:          "1.6.0",
				Features:               []string{},
				Grants:                 &instancev1.GrantSet{Revision: 1},
				ExpectedCadenceSeconds: 300,
			}},
		}
	}
	if report := msg.GetReport(); report != nil && !f.skipAck {
		f.recv <- &instancev1.InstanceChannelMessage{
			Payload: &instancev1.InstanceChannelMessage_ReportAck{ReportAck: &instancev1.ReportAck{
				ReportId: report.GetReportId(),
			}},
		}
	}
	if f.onSend != nil {
		f.onSend(msg)
	}
	return nil
}

func (f *fakeChannelStream) Recv() (*instancev1.InstanceChannelMessage, error) {
	if f.recvErr != nil {
		return nil, f.recvErr
	}
	select {
	case msg := <-f.recv:
		return msg, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func (f *fakeChannelStream) Header() (metadata.MD, error) { return nil, nil }
func (f *fakeChannelStream) Trailer() metadata.MD         { return nil }
func (f *fakeChannelStream) CloseSend() error             { return nil }
func (f *fakeChannelStream) Context() context.Context     { return f.ctx }
func (f *fakeChannelStream) SendMsg(m any) error          { return nil }
func (f *fakeChannelStream) RecvMsg(m any) error          { return nil }

func newChannelReporter(t *testing.T, store *channelStore, client Client, clk clock.Clock) *Reporter {
	t.Helper()
	orgSvc := organizationservice.NewMockService(gomock.NewController(t))
	orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{}, domain.StatusOK()).AnyTimes()
	r, err := New(Config{
		Enabled:        true,
		ParentURL:      "https://parent:7445",
		CABundle:       []byte("ca"),
		ReportInterval: 20 * time.Millisecond,
		DisplayName:    "child",
	}, Dependencies{
		Store:         store,
		Organizations: orgSvc,
		Clients:       &channelClientFactory{client: client},
		Clock:         clk,
		Rand:          rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
		Log:           logrus.New(),
	})
	require.NoError(t, err)
	return r
}

func nextChannelMessage(t *testing.T, messages <-chan *instancev1.InstanceChannelMessage) *instancev1.InstanceChannelMessage {
	t.Helper()
	select {
	case msg := <-messages:
		return msg
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for channel message")
		return nil
	}
}
