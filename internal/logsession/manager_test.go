package logsession

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
)

type recordingNotifier struct {
	mu       sync.Mutex
	notified []string
	cleared  []string
	notifErr error
}

func (n *recordingNotifier) NotifyDeviceLogs(_ context.Context, _ uuid.UUID, name string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notified = append(n.notified, name)
	return n.notifErr
}

func (n *recordingNotifier) ClearDeviceLogsNotification(_ context.Context, _ uuid.UUID, name string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cleared = append(n.cleared, name)
	return nil
}

func (n *recordingNotifier) notifications() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string{}, n.notified...)
}

func deviceWithAnnotations(name string, annotations map[string]string) *domain.Device {
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), Annotations: &annotations},
		Spec:     &domain.DeviceSpec{},
	}
}

func sessionsFrom(t *testing.T, device domain.Device) []domain.DeviceLogSession {
	t.Helper()
	raw := lo.FromPtr(device.Metadata.Annotations)[domain.DeviceAnnotationLogs]
	if raw == "" {
		return nil
	}
	var sessions []domain.DeviceLogSession
	require.NoError(t, json.Unmarshal([]byte(raw), &sessions))
	return sessions
}

func newTestManager(t *testing.T) (*Manager, *deviceservice.MockService, *recordingNotifier, *Registry) {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	devices := deviceservice.NewMockService(ctrl)
	notifier := &recordingNotifier{}
	registry := NewRegistry()
	manager, err := NewManager(devices, registry, notifier, logrus.New())
	require.NoError(t, err)
	return manager, devices, notifier, registry
}

func TestNewManagerRequiresItsDependencies(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	devices := deviceservice.NewMockService(ctrl)

	_, err := NewManager(nil, NewRegistry(), &recordingNotifier{}, logrus.New())
	require.Error(err)
	_, err = NewManager(devices, nil, &recordingNotifier{}, logrus.New())
	require.Error(err)
	_, err = NewManager(devices, NewRegistry(), nil, logrus.New())
	require.Error(err)
	_, err = NewManager(devices, NewRegistry(), &recordingNotifier{}, nil)
	require.Error(err)
}

func TestStartSessionPublishesTheIdentifierAndWakesTheDevice(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()
	device := deviceWithAnnotations("dev", map[string]string{})

	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").Return(device, domain.StatusOK()).AnyTimes()
	var written domain.Device
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			written = d
			return &d, nil
		})

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(session)

	published := sessionsFrom(t, written)
	require.Len(published, 1)
	require.Equal(session.ID, published[0].SessionID)
	require.True(published[0].ExpiresAt.Equal(session.ExpiresAt),
		"the device should be told when the identifier stops being accepted")
	require.Equal([]string{"dev"}, notifier.notifications())

	_, err := registry.Claim(session.ID, org, "dev")
	require.NoError(err, "the session must already be registered when the identifier is published")
}

func TestStartSessionPropagatesTheDeviceLookupStatus(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()
	notFound := domain.StatusResourceNotFound(domain.DeviceKind, "dev")

	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").Return(nil, notFound)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Nil(session)
	require.Equal(notFound, status)
	require.Empty(notifier.notifications())
	require.Equal(0, registry.Len())
}

func TestStartSessionRefusesADeviceThatCannotAnswer(t *testing.T) {
	testCases := []struct {
		name   string
		device *domain.Device
	}{
		{
			name: "When the device is decommissioned it should be refused",
			device: &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev")},
				Spec:     &domain.DeviceSpec{Decommissioning: &domain.DeviceDecommission{}},
			},
		},
		{
			name:   "When the device is awaiting reconnection it should be refused",
			device: deviceWithAnnotations("dev", map[string]string{domain.DeviceAnnotationAwaitingReconnect: "true"}),
		},
		{
			name:   "When the device is paused by a conflict it should be refused",
			device: deviceWithAnnotations("dev", map[string]string{domain.DeviceAnnotationConflictPaused: "true"}),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			manager, devices, notifier, registry := newTestManager(t)
			org := uuid.New()
			devices.EXPECT().GetDevice(gomock.Any(), org, "dev").Return(tc.device, domain.StatusOK())
			// No annotation write and no wake-up: an ineligible device is
			// never triggered. A stray UpdateDevice fails the gomock controller.

			session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
			require.Nil(session)
			// A device the control plane knows cannot answer is reported as
			// the same unavailability as one whose agent never calls back,
			// not as a status of its own.
			require.Equal(int32(http.StatusServiceUnavailable), status.Code)
			require.Equal(devicelogs.ReasonDeviceUnreachable, status.Reason)
			require.Contains(status.Message, "cannot serve logs")
			require.Contains(status.Message, "dev")
			require.Equal(0, registry.Len())
			require.Empty(notifier.notifications(), "an ineligible device must not be triggered")
		})
	}
}

func TestStartSessionReportsADeviceAtItsSessionLimit(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	devices := deviceservice.NewMockService(ctrl)
	registry := NewRegistry(WithMaxSessionsPerDevice(1))
	manager, err := NewManager(devices, registry, &recordingNotifier{}, logrus.New())
	require.NoError(err)

	org := uuid.New()
	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").
		Return(deviceWithAnnotations("dev", map[string]string{}), domain.StatusOK()).AnyTimes()
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			return &d, nil
		}).AnyTimes()

	_, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)

	_, status = manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusTooManyRequests), status.Code)
	require.Equal("DeviceBusy", status.Reason)
}

func TestStartSessionRollsBackWhenTheIdentifierCannotBePublished(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()

	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").
		Return(deviceWithAnnotations("dev", map[string]string{}), domain.StatusOK()).AnyTimes()
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		Return(nil, flterrors.ErrResourceVersionConflict).Times(annotationRetries)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Nil(session)
	require.Equal(int32(http.StatusInternalServerError), status.Code)
	require.Equal(0, registry.Len(), "a session whose identifier never reached the device should not be left pending")
	require.Empty(notifier.notifications())
}

func TestStartSessionSurvivesAFailedWakeUp(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, _ := newTestManager(t)
	notifier.notifErr = context.DeadlineExceeded
	org := uuid.New()

	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").
		Return(deviceWithAnnotations("dev", map[string]string{}), domain.StatusOK()).AnyTimes()
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			return &d, nil
		})

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(session, "the agent still finds the session on its next poll")
}

func TestCloseSessionRemovesOnlyItsOwnIdentifier(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()

	stored := deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: `[{"sessionID":"other","expiresAt":"2026-11-17T09:00:00Z"},` +
			`{"sessionID":"mine","expiresAt":"2026-11-17T09:00:00Z"}]`,
	})
	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").Return(stored, domain.StatusOK()).AnyTimes()
	var written domain.Device
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			written = d
			return &d, nil
		})

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	session.ID = "mine"
	manager.CloseSession(session)

	remaining := sessionsFrom(t, written)
	require.Len(remaining, 1)
	require.Equal("other", remaining[0].SessionID, "a concurrent session must survive the cleanup")
	require.Equal([]string{"dev"}, notifier.cleared)
}

func TestCloseSessionClearsTheAnnotationWhenItWasTheLast(t *testing.T) {
	require := require.New(t)
	manager, devices, _, registry := newTestManager(t)
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	stored := deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: `[{"sessionID":"` + session.ID + `","expiresAt":"2026-11-17T09:00:00Z"}]`,
	})
	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").Return(stored, domain.StatusOK()).AnyTimes()
	var written domain.Device
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			written = d
			return &d, nil
		})

	manager.CloseSession(session)

	require.Empty(lo.FromPtr(written.Metadata.Annotations)[domain.DeviceAnnotationLogs])
	require.Equal(0, registry.Len())
}

func TestCloseSessionRunsEvenWhenTheCallerHasGone(t *testing.T) {
	require := require.New(t)
	manager, devices, _, registry := newTestManager(t)
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	devices.EXPECT().GetDevice(gomock.Any(), org, "dev").
		DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string) (*domain.Device, domain.Status) {
			require.NoError(ctx.Err(), "cleanup should not inherit the caller's cancellation")
			return deviceWithAnnotations("dev", map[string]string{}), domain.StatusOK()
		})
	devices.EXPECT().UpdateDevice(gomock.Any(), org, "dev", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			return &d, nil
		})

	manager.CloseSession(session)
	manager.CloseSession(nil)
}

func TestAnnotationUpdatersRejectAMalformedList(t *testing.T) {
	require := require.New(t)

	_, err := addSession("a", time.Now())(`not-json`)
	require.Error(err)

	_, err = removeSession("a")(`not-json`)
	require.Error(err)

	out, err := removeSession("a")("")
	require.NoError(err)
	require.Equal("", out)
}
