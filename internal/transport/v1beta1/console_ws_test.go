package transportv1beta1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flightctl/flightctl/internal/console"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type recordingSessionRegistration struct {
	started  *console.ConsoleSession
	closed   *console.ConsoleSession
	protocol string
}

func (r *recordingSessionRegistration) StartSession(session *console.ConsoleSession) error {
	r.started = session
	if r.protocol != "" {
		go func() { session.ProtocolCh <- r.protocol }()
	} else {
		// Force the protocol-selection failure path after StartSession succeeds.
		close(session.ProtocolCh)
	}
	return nil
}

func (r *recordingSessionRegistration) CloseSession(session *console.ConsoleSession) error {
	r.closed = session
	return nil
}

type countingNotifier struct {
	count int
}

func (n *countingNotifier) NotifyConsole(_ context.Context, _ uuid.UUID, _ string) error {
	n.count++
	return nil
}

func (n *countingNotifier) ClearConsoleNotification(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}

func TestHandleDeviceConsole_WhenProtocolSelectionFails_ItShouldCloseSession(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	orgID := uuid.New()
	deviceName := "device"
	annotations := map[string]string{}
	device := &domain.Device{
		Metadata: domain.ObjectMeta{Name: &deviceName, Annotations: &annotations},
		Spec:     &domain.DeviceSpec{},
	}

	deviceSvc := deviceservice.NewMockService(ctrl)
	deviceSvc.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(device, domain.StatusOK()).AnyTimes()
	deviceSvc.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).Return(device, nil).AnyTimes()

	registration := &recordingSessionRegistration{}
	notifier := &countingNotifier{}
	manager := console.NewConsoleSessionManager(deviceSvc, logrus.NewEntry(logrus.New()), registration, notifier)
	handler := NewWebsocketHandler(nil, logrus.NewEntry(logrus.New()), manager)

	req := httptest.NewRequest(http.MethodGet, "/ws/v1/devices/"+deviceName+"/console?metadata=%7B%7D", nil)
	ctx := util.WithOrganizationID(req.Context(), orgID)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("name", deviceName)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, routeCtx)
	req = req.WithContext(ctx)

	recorder := httptest.NewRecorder()
	handler.HandleDeviceConsole(recorder, req)

	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.NotNil(t, registration.started, "StartSession should have registered the session")
	require.NotNil(t, registration.closed, "the session must be closed when the handler returns early")
	require.Equal(t, 2, notifier.count, "both StartSession and CloseSession should notify the console watcher")
}

func TestHandleDeviceConsole_WhenUpgradeFails_ItShouldCloseSession(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	orgID := uuid.New()
	deviceName := "device"
	annotations := map[string]string{}
	device := &domain.Device{
		Metadata: domain.ObjectMeta{Name: &deviceName, Annotations: &annotations},
		Spec:     &domain.DeviceSpec{},
	}

	deviceSvc := deviceservice.NewMockService(ctrl)
	deviceSvc.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(device, domain.StatusOK()).AnyTimes()
	deviceSvc.EXPECT().UpdateDevice(gomock.Any(), orgID, deviceName, gomock.Any(), gomock.Any()).Return(device, nil).AnyTimes()

	registration := &recordingSessionRegistration{protocol: "v5.channel.k8s.io"}
	notifier := &countingNotifier{}
	manager := console.NewConsoleSessionManager(deviceSvc, logrus.NewEntry(logrus.New()), registration, notifier)
	handler := NewWebsocketHandler(nil, logrus.NewEntry(logrus.New()), manager)

	req := httptest.NewRequest(http.MethodGet, "/ws/v1/devices/"+deviceName+"/console?metadata=%7B%7D", nil)
	ctx := util.WithOrganizationID(req.Context(), orgID)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("name", deviceName)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, routeCtx)
	req = req.WithContext(ctx)

	recorder := httptest.NewRecorder()
	handler.HandleDeviceConsole(recorder, req)

	require.NotNil(t, registration.started, "StartSession should have registered the session")
	require.NotNil(t, registration.closed, "the session must be closed when the websocket upgrade fails")
	require.Equal(t, 2, notifier.count, "both StartSession and CloseSession should notify the console watcher")
}
