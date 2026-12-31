package console

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestConsoleSessionManager_CloseSession_AnnotationFailure_ReleasesRegistration(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockService := deviceservice.NewMockService(ctrl)
	mockRegistration := &MockSessionRegistration{}
	mockNotifier := &MockConsoleEventNotifier{}
	manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

	ctx := context.Background()
	orgID := uuid.New()
	deviceName := "device"
	sessionID := uuid.New().String()

	device := makeHealthyDevice(deviceName)
	(*device.Metadata.Annotations)[domain.DeviceAnnotationConsole] = `[{"sessionID":"` + sessionID + `","sessionMetadata":"{}"}]`

	// Annotation cleanup fails (for example because the websocket request
	// context was canceled when the browser disconnected).
	mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).
		Return(nil, domain.StatusInternalServerError("context canceled")).Times(1)
	mockRegistration.On("CloseSession", mock.AnythingOfType("*console.ConsoleSession")).Return(nil).Once()

	session := &ConsoleSession{UUID: sessionID, OrgId: orgID, DeviceName: deviceName}
	status := manager.CloseSession(ctx, session)

	assert.NotEqual(t, http.StatusOK, int(status.Code))
	// Registration is released even when annotation cleanup fails, so the
	// server does not retain the ended session indefinitely.
	mockRegistration.AssertCalled(t, "CloseSession", session)
	// No notification is emitted because the annotation still advertises the session.
	mockNotifier.AssertNotCalled(t, "NotifyConsole", mock.Anything, mock.Anything, mock.Anything)
}

func TestConsoleSessionManager_CloseSession_CanceledContextStillCleansUp(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockService := deviceservice.NewMockService(ctrl)
	mockRegistration := &MockSessionRegistration{}
	mockNotifier := &MockConsoleEventNotifier{}
	manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

	orgID := uuid.New()
	deviceName := "device"
	sessionID := uuid.New().String()

	device := makeHealthyDevice(deviceName)
	(*device.Metadata.Annotations)[domain.DeviceAnnotationConsole] = `[{"sessionID":"` + sessionID + `","sessionMetadata":"{}"}]`

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).
		DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string) (*domain.Device, domain.Status) {
			if ctx.Err() != nil {
				return nil, domain.StatusInternalServerError("context canceled")
			}
			return device, domain.StatusOK()
		}).Times(1)

	var updated domain.Device
	mockService.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			updated = d
			return &d, nil
		}).Times(1)
	mockRegistration.On("CloseSession", mock.AnythingOfType("*console.ConsoleSession")).Return(nil).Once()
	mockNotifier.On("NotifyConsole", mock.Anything, orgID, deviceName).Return(nil).Once()

	session := &ConsoleSession{UUID: sessionID, OrgId: orgID, DeviceName: deviceName}
	status := manager.CloseSession(ctx, session)

	require.Equal(t, http.StatusOK, int(status.Code))
	mockRegistration.AssertCalled(t, "CloseSession", session)
	assert.JSONEq(t, "[]", (*updated.Metadata.Annotations)[domain.DeviceAnnotationConsole])
}

func TestConsoleSessionManager_CloseSession_GuardedDeviceStates(t *testing.T) {
	testCases := []struct {
		name      string
		configure func(*domain.Device)
	}{
		{
			name: "When the device is paused it should still clean up the session",
			configure: func(device *domain.Device) {
				(*device.Metadata.Annotations)[domain.DeviceAnnotationConflictPaused] = "true"
			},
		},
		{
			name: "When the device is awaiting reconnect it should still clean up the session",
			configure: func(device *domain.Device) {
				(*device.Metadata.Annotations)[domain.DeviceAnnotationAwaitingReconnect] = "true"
			},
		},
		{
			name: "When the device is decommissioning it should still clean up the session",
			configure: func(device *domain.Device) {
				device.Spec.Decommissioning = &domain.DeviceDecommission{}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockService := deviceservice.NewMockService(ctrl)
			mockRegistration := &MockSessionRegistration{}
			mockNotifier := &MockConsoleEventNotifier{}
			manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

			ctx := context.Background()
			orgID := uuid.New()
			deviceName := "device"
			sessionID := uuid.New().String()

			device := makeHealthyDevice(deviceName)
			tc.configure(device)
			(*device.Metadata.Annotations)[domain.DeviceAnnotationConsole] = `[{"sessionID":"` + sessionID + `","sessionMetadata":"{}"}]`

			mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(device, domain.StatusOK()).Times(1)
			var updated domain.Device
			mockService.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
					updated = d
					return &d, nil
				}).Times(1)
			mockRegistration.On("CloseSession", mock.AnythingOfType("*console.ConsoleSession")).Return(nil).Once()
			mockNotifier.On("NotifyConsole", mock.Anything, orgID, deviceName).Return(nil).Once()

			session := &ConsoleSession{UUID: sessionID, OrgId: orgID, DeviceName: deviceName}
			status := manager.CloseSession(ctx, session)

			require.Equal(t, http.StatusOK, int(status.Code))
			mockRegistration.AssertCalled(t, "CloseSession", session)
			mockNotifier.AssertCalled(t, "NotifyConsole", mock.Anything, orgID, deviceName)
			assert.JSONEq(t, "[]", (*updated.Metadata.Annotations)[domain.DeviceAnnotationConsole])
		})
	}
}

func TestConsoleSessionManager_CloseSession_RegistrationFailureStillCleansUp(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockService := deviceservice.NewMockService(ctrl)
	mockRegistration := &MockSessionRegistration{}
	mockNotifier := &MockConsoleEventNotifier{}
	manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

	ctx := context.Background()
	orgID := uuid.New()
	deviceName := "device"
	sessionID := uuid.New().String()

	device := makeHealthyDevice(deviceName)
	(*device.Metadata.Annotations)[domain.DeviceAnnotationConsole] = `[{"sessionID":"` + sessionID + `","sessionMetadata":"{}"}]`

	mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(device, domain.StatusOK()).Times(1)
	var updated domain.Device
	mockService.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			updated = d
			return &d, nil
		}).Times(1)
	mockRegistration.On("CloseSession", mock.AnythingOfType("*console.ConsoleSession")).Return(assert.AnError).Once()
	mockNotifier.On("NotifyConsole", mock.Anything, orgID, deviceName).Return(nil).Once()

	session := &ConsoleSession{UUID: sessionID, OrgId: orgID, DeviceName: deviceName}
	status := manager.CloseSession(ctx, session)

	assert.Equal(t, http.StatusInternalServerError, int(status.Code))
	mockRegistration.AssertCalled(t, "CloseSession", session)
	mockNotifier.AssertCalled(t, "NotifyConsole", mock.Anything, orgID, deviceName)
	assert.JSONEq(t, "[]", (*updated.Metadata.Annotations)[domain.DeviceAnnotationConsole])
}

func TestConsoleSessionManager_StartSession_RollbackBypassesGuards(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockService := deviceservice.NewMockService(ctrl)
	mockRegistration := &MockSessionRegistration{}
	mockNotifier := &MockConsoleEventNotifier{}
	manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

	ctx := context.Background()
	orgID := uuid.New()
	deviceName := "device"

	device := makeHealthyDevice(deviceName)
	getCalls := 0
	mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string) (*domain.Device, domain.Status) {
			getCalls++
			if getCalls >= 3 {
				(*device.Metadata.Annotations)[domain.DeviceAnnotationConflictPaused] = "true"
			}
			return device, domain.StatusOK()
		}).Times(3)

	var updated []domain.Device
	mockService.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, d domain.Device, _ []string) (*domain.Device, error) {
			updated = append(updated, d)
			return &d, nil
		}).Times(2)
	mockRegistration.On("StartSession", mock.AnythingOfType("*console.ConsoleSession")).Return(assert.AnError).Once()

	session, status := manager.StartSession(ctx, orgID, deviceName, `{"tty":true}`)

	assert.Nil(t, session)
	assert.Equal(t, http.StatusInternalServerError, int(status.Code))
	require.Len(t, updated, 2)
	assert.JSONEq(t, "[]", (*updated[1].Metadata.Annotations)[domain.DeviceAnnotationConsole])
}

func TestConsoleSessionManager_CloseSession_NotifyFailureIsNonFatal(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockService := deviceservice.NewMockService(ctrl)
	mockRegistration := &MockSessionRegistration{}
	mockNotifier := &MockConsoleEventNotifier{}
	manager := NewConsoleSessionManager(mockService, logrus.NewEntry(logrus.New()), mockRegistration, mockNotifier)

	ctx := context.Background()
	orgID := uuid.New()
	deviceName := "device"
	sessionID := uuid.New().String()

	device := makeHealthyDevice(deviceName)
	(*device.Metadata.Annotations)[domain.DeviceAnnotationConsole] = `[{"sessionID":"` + sessionID + `","sessionMetadata":"{}"}]`

	mockService.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(device, domain.StatusOK()).Times(1)
	mockService.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).Return(device, nil).Times(1)
	mockRegistration.On("CloseSession", mock.AnythingOfType("*console.ConsoleSession")).Return(nil).Once()
	mockNotifier.On("NotifyConsole", mock.Anything, orgID, deviceName).Return(assert.AnError).Once()

	session := &ConsoleSession{UUID: sessionID, OrgId: orgID, DeviceName: deviceName}
	status := manager.CloseSession(ctx, session)

	assert.Equal(t, http.StatusOK, int(status.Code))
	mockRegistration.AssertCalled(t, "CloseSession", session)
	mockNotifier.AssertCalled(t, "NotifyConsole", mock.Anything, orgID, deviceName)
}

func TestConsoleSessions_MultipleSessionsCoexist(t *testing.T) {
	first, err := addSession("session-a", "{}")("")
	require.NoError(t, err)

	both, err := addSession("session-b", "{}")(first)
	require.NoError(t, err)

	var sessions []domain.DeviceConsole
	require.NoError(t, json.Unmarshal([]byte(both), &sessions))
	require.Len(t, sessions, 2, "the regular console must allow multiple concurrent sessions")

	remaining, err := removeSession("session-a")(both)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(remaining), &sessions))
	require.Len(t, sessions, 1)
	assert.Equal(t, "session-b", sessions[0].SessionID)
}
