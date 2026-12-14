package logsession

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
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

// annotationStore is the stored device an annotation write lands on. It stands
// in for the row the device service loads inside its own transaction: a merge
// is resolved against stored state, and only the keys the merge names are
// touched, so everything else survives the write.
type annotationStore struct {
	mu     sync.Mutex
	device *domain.Device
	// beforeMerge runs with the stored device just before the merge resolves,
	// which is where a test puts an ordinary concurrent writer.
	beforeMerge func(stored *domain.Device)
	writes      int
}

func newAnnotationStore(device *domain.Device) *annotationStore {
	return &annotationStore{device: device}
}

// snapshotLocked is what the write hands to the merge: the stored device, with
// its annotations copied so the merge cannot reach back into storage.
func (s *annotationStore) snapshotLocked() *domain.Device {
	copied := *s.device
	annotations := maps.Clone(util.EnsureMap(lo.FromPtr(s.device.Metadata.Annotations)))
	copied.Metadata.Annotations = &annotations
	return &copied
}

func (s *annotationStore) get(context.Context, uuid.UUID, string) (*domain.Device, domain.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(), domain.StatusOK()
}

func (s *annotationStore) update(_ context.Context, _ uuid.UUID, _ string, annotations map[string]string,
	deleteKeys []string, options ...deviceservice.AnnotationUpdateOptions) domain.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforeMerge != nil {
		s.beforeMerge(s.device)
	}
	for _, option := range options {
		if option.Merge == nil {
			continue
		}
		var err error
		if annotations, deleteKeys, err = option.Merge(s.snapshotLocked()); err != nil {
			return domain.StatusInternalServerError(err.Error())
		}
	}
	s.writes++
	stored := util.EnsureMap(lo.FromPtr(s.device.Metadata.Annotations))
	maps.Copy(stored, annotations)
	for _, key := range deleteKeys {
		delete(stored, key)
	}
	s.device.Metadata.Annotations = &stored
	return domain.StatusOK()
}

func (s *annotationStore) annotation(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return util.EnsureMap(lo.FromPtr(s.device.Metadata.Annotations))[key]
}

func (s *annotationStore) sessions(t *testing.T) []domain.DeviceLogSession {
	t.Helper()
	return decodeStoredSessions(t, s.annotation(domain.DeviceAnnotationLogs))
}

func decodeStoredSessions(t *testing.T, raw string) []domain.DeviceLogSession {
	t.Helper()
	if raw == "" {
		return nil
	}
	var sessions []domain.DeviceLogSession
	require.NoError(t, json.Unmarshal([]byte(raw), &sessions))
	return sessions
}

func sessionIDs(sessions []domain.DeviceLogSession) []string {
	ids := make([]string, 0, len(sessions))
	for _, session := range sessions {
		ids = append(ids, session.SessionID)
	}
	return ids
}

// storedSessions renders a log session annotation the way the manager writes it.
func storedSessions(t *testing.T, ids ...string) string {
	t.Helper()
	sessions := make([]domain.DeviceLogSession, 0, len(ids))
	for _, id := range ids {
		sessions = append(sessions, domain.DeviceLogSession{
			SessionID: id,
			ExpiresAt: time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC),
		})
	}
	encoded, err := json.Marshal(sessions)
	require.NoError(t, err)
	return string(encoded)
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

// expectStore routes the service mock at a stored device, so a test exercises
// the write contract the manager relies on instead of a canned reply.
func expectStore(devices *deviceservice.MockService, org uuid.UUID, name string, store *annotationStore) {
	devices.EXPECT().GetDevice(gomock.Any(), org, name).DoAndReturn(store.get).AnyTimes()
	devices.EXPECT().UpdateDeviceAnnotations(gomock.Any(), org, name, gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(store.update).AnyTimes()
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
	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{}))
	expectStore(devices, org, "dev", store)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(session)

	published := store.sessions(t)
	require.Len(published, 1)
	require.Equal(session.ID, published[0].SessionID)
	require.True(published[0].ExpiresAt.Equal(session.ExpiresAt),
		"the device should be told when the identifier stops being accepted")
	require.Equal(1, store.writes, "publishing an identifier should take one write, not a read-modify-write loop")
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
			// never triggered. A stray write fails the gomock controller.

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

func TestStartSessionRefusesADeviceThatBecameIneligibleBeforeTheWrite(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()
	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{}))
	// The device is paused after the caller looked at it and before the write
	// resolves, which is the window the guard has to close.
	store.beforeMerge = func(stored *domain.Device) {
		(*stored.Metadata.Annotations)[domain.DeviceAnnotationConflictPaused] = "true"
	}
	expectStore(devices, org, "dev", store)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Nil(session)
	require.Equal(int32(http.StatusServiceUnavailable), status.Code)
	require.Equal(devicelogs.ReasonDeviceUnreachable, status.Reason)
	require.Empty(store.annotation(domain.DeviceAnnotationLogs),
		"an identifier must not be published to a device the write found ineligible")
	require.Equal(0, registry.Len(), "the session should not be left pending")
	require.Empty(notifier.notifications())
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
	expectStore(devices, org, "dev", newAnnotationStore(deviceWithAnnotations("dev", map[string]string{})))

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
	devices.EXPECT().UpdateDeviceAnnotations(gomock.Any(), org, "dev", gomock.Any(), gomock.Any(), gomock.Any()).
		Return(domain.StatusInternalServerError("the annotation could not be written"))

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
	expectStore(devices, org, "dev", newAnnotationStore(deviceWithAnnotations("dev", map[string]string{})))

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(session, "the agent still finds the session on its next poll")
}

func TestStartSessionKeepsWhatAConcurrentWriteStored(t *testing.T) {
	require := require.New(t)
	manager, devices, _, _ := newTestManager(t)
	org := uuid.New()
	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{}))

	// Another request registers its own session, and an unrelated writer sets
	// an unrelated annotation, after this caller read the device and before
	// its write resolves. Both are ordinary concurrency, not a race to win.
	var once sync.Once
	store.beforeMerge = func(stored *domain.Device) {
		once.Do(func() {
			annotations := *stored.Metadata.Annotations
			annotations[domain.DeviceAnnotationLogs] = storedSessions(t, "concurrent")
			annotations[domain.DeviceAnnotationRenderedVersion] = "7"
		})
	}
	expectStore(devices, org, "dev", store)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)

	require.ElementsMatch([]string{"concurrent", session.ID}, sessionIDs(store.sessions(t)),
		"a session registered while the write was in flight must survive it")
	require.Equal("7", store.annotation(domain.DeviceAnnotationRenderedVersion),
		"an unrelated annotation must not be rolled back by a log session write")
}

func TestCloseSessionRemovesOnlyItsOwnIdentifier(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()

	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: storedSessions(t, "other", "mine"),
	}))
	expectStore(devices, org, "dev", store)

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	session.ID = "mine"
	manager.CloseSession(session)

	require.Equal([]string{"other"}, sessionIDs(store.sessions(t)),
		"a concurrent session must survive the cleanup")
	require.Equal([]string{"dev"}, notifier.cleared)
}

func TestCloseSessionRemovesTheIdentifierAfterTheDeviceBecomesIneligible(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()

	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{}))
	expectStore(devices, org, "dev", store)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Equal(int32(http.StatusOK), status.Code)
	require.NotNil(session)

	// Another request publishes its own identifier, and the device then stops
	// being able to serve logs. Cleanup still has to take this session's own
	// identifier down: a device that cannot answer is exactly the one that
	// must not be left advertising a session.
	store.mu.Lock()
	annotations := util.EnsureMap(lo.FromPtr(store.device.Metadata.Annotations))
	annotations[domain.DeviceAnnotationLogs] = storedSessions(t, session.ID, "other")
	annotations[domain.DeviceAnnotationConflictPaused] = "true"
	store.device.Metadata.Annotations = &annotations
	store.mu.Unlock()

	manager.CloseSession(session)

	require.Equal([]string{"other"}, sessionIDs(store.sessions(t)),
		"the session's own identifier must come down and the other must stay")
	require.Equal("true", store.annotation(domain.DeviceAnnotationConflictPaused),
		"cleanup must not disturb an unrelated annotation")
	require.Equal(0, registry.Len())
	require.Equal([]string{"dev"}, notifier.cleared)
}

func TestStartSessionKeepsRefusingADeviceThatBecameIneligible(t *testing.T) {
	require := require.New(t)
	manager, devices, notifier, registry := newTestManager(t)
	org := uuid.New()

	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: storedSessions(t, "other"),
	}))
	store.beforeMerge = func(stored *domain.Device) {
		(*stored.Metadata.Annotations)[domain.DeviceAnnotationAwaitingReconnect] = "true"
	}
	expectStore(devices, org, "dev", store)

	session, status := manager.StartSession(context.Background(), org, "dev", journalRequest())
	require.Nil(session)
	require.Equal(int32(http.StatusServiceUnavailable), status.Code)
	require.Equal([]string{"other"}, sessionIDs(store.sessions(t)),
		"a refused start must publish nothing and leave what is stored alone")
	require.Equal(0, registry.Len())
	require.Empty(notifier.notifications())
}

func TestCloseSessionKeepsASessionRegisteredWhileItWasRunning(t *testing.T) {
	require := require.New(t)
	manager, devices, _, registry := newTestManager(t)
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: storedSessions(t, session.ID),
	}))
	// A second session is published after this cleanup read the device.
	var once sync.Once
	store.beforeMerge = func(stored *domain.Device) {
		once.Do(func() {
			(*stored.Metadata.Annotations)[domain.DeviceAnnotationLogs] = storedSessions(t, session.ID, "later")
		})
	}
	expectStore(devices, org, "dev", store)

	manager.CloseSession(session)

	require.Equal([]string{"later"}, sessionIDs(store.sessions(t)),
		"cleanup must remove its own identifier and leave the other one published")
}

func TestCloseSessionClearsTheAnnotationWhenItWasTheLast(t *testing.T) {
	require := require.New(t)
	manager, devices, _, registry := newTestManager(t)
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	store := newAnnotationStore(deviceWithAnnotations("dev", map[string]string{
		domain.DeviceAnnotationLogs: storedSessions(t, session.ID),
	}))
	expectStore(devices, org, "dev", store)

	manager.CloseSession(session)

	require.Empty(store.annotation(domain.DeviceAnnotationLogs))
	require.Equal(0, registry.Len())
}

func TestCloseSessionRunsEvenWhenTheCallerHasGone(t *testing.T) {
	require := require.New(t)
	manager, devices, _, registry := newTestManager(t)
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	devices.EXPECT().UpdateDeviceAnnotations(gomock.Any(), org, "dev", gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string, _ map[string]string, _ []string,
			_ ...deviceservice.AnnotationUpdateOptions) domain.Status {
			require.NoError(ctx.Err(), "cleanup should not inherit the caller's cancellation")
			return domain.StatusOK()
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
