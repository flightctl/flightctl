package agenttransportv1beta1

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestPrivateDeviceRoutesRequireMatchingIdentity(t *testing.T) {
	org := uuid.New()
	otherIdentity := middleware.NewAgentIdentity("other", org.String(), "other", time.Now().Add(time.Hour))

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "rendered device", method: http.MethodGet, path: "/internal/devices/device/rendered"},
		{name: "device status", method: http.MethodPut, path: "/internal/devices/device/status", body: `{}`},
		{name: "firmware policy poll", method: http.MethodGet, path: "/internal/devices/device/firmwarepolicy"},
		{name: "firmware policy acknowledgement", method: http.MethodPut, path: "/internal/devices/device/firmwarepolicy", body: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, request := range []struct {
				name     string
				identity any
			}{
				{name: "When identity is missing it should reject", identity: nil},
				{name: "When identity names another device it should reject", identity: otherIdentity},
			} {
				t.Run(request.name, func(t *testing.T) {
					handler, _, _ := newPrivateTestHandler(t)
					res := servePrivateRoute(handler, tc.method, tc.path, tc.body, org, request.identity)
					require.Equal(t, http.StatusUnauthorized, res.Code)
				})
			}
		})
	}
}

func TestPrivateDeviceRoutesRequireMatchingOrganization(t *testing.T) {
	identityOrg := uuid.New()
	requestOrg := uuid.New()
	identity := middleware.NewAgentIdentity("device", identityOrg.String(), "device", time.Now().Add(time.Hour))

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "rendered device", method: http.MethodGet, path: "/internal/devices/device/rendered"},
		{name: "firmware policy poll", method: http.MethodGet, path: "/internal/devices/device/firmwarepolicy"},
		{name: "firmware policy acknowledgement", method: http.MethodPut, path: "/internal/devices/device/firmwarepolicy", body: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, _, _ := newPrivateTestHandler(t)
			res := servePrivateRoute(handler, tc.method, tc.path, tc.body, requestOrg, identity)
			require.Equal(t, http.StatusForbidden, res.Code)
		})
	}
}

func TestPrivateEnrollmentRoutesRequireEnrollmentIdentity(t *testing.T) {
	org := uuid.New()
	agentIdentity := middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour))
	enrollmentIdentity := &middleware.EnrollmentIdentity{}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "create enrollment request", method: http.MethodPost, path: "/internal/enrollmentrequests", body: `{"metadata":{"name":"request"},"spec":{"csr":"csr"}}`},
		{name: "get enrollment request", method: http.MethodGet, path: "/internal/enrollmentrequests/request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, request := range []struct {
				name     string
				identity any
			}{
				{name: "When identity is missing it should reject", identity: nil},
				{name: "When an agent identity is used it should reject", identity: agentIdentity},
			} {
				t.Run(request.name, func(t *testing.T) {
					handler, _, _ := newPrivateTestHandler(t)
					res := servePrivateRoute(handler, tc.method, tc.path, tc.body, org, request.identity)
					require.Equal(t, http.StatusUnauthorized, res.Code)
				})
			}
		})
	}

	t.Run("When enrollment identity is present it should reach the private service", func(t *testing.T) {
		handler, _, enrollment := newPrivateTestHandler(t)
		enrollment.EXPECT().CreateEnrollmentRequest(gomock.Any(), org, gomock.Any()).Return(&domain.EnrollmentRequest{}, domain.StatusCreated())
		res := servePrivateRoute(handler, http.MethodPost, "/internal/enrollmentrequests", `{"metadata":{"name":"request"},"spec":{"csr":"csr"}}`, org, enrollmentIdentity)
		require.Equal(t, http.StatusCreated, res.Code)
	})
}

func TestPrivateRenderedDeviceReturnsFirmwareAndPolicySignal(t *testing.T) {
	handler, deviceService, _ := newPrivateTestHandler(t)
	org := uuid.New()
	identity := middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour))
	firmware := &domain.FirmwareSpec{
		RetryGeneration: lo.ToPtr(int64(2)),
		Updater: domain.FirmwareUpdaterSpec{
			Name:    "vendor-updater",
			Version: "1.2.3",
			Config:  map[string]any{"target": "system"},
		},
	}
	rendered := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Spec:     &domain.DeviceSpec{Firmware: firmware},
	}
	params := domain.GetRenderedDeviceParams{KnownRenderedVersion: lo.ToPtr("7")}
	deviceService.EXPECT().GetRenderedDeviceWithFirmwarePolicyCheck(gomock.Any(), org, "device", params).
		Return(rendered, true, domain.StatusOK())

	res := servePrivateRoute(handler, http.MethodGet, "/internal/devices/device/rendered?knownRenderedVersion=7", "", org, identity)

	require.Equal(t, http.StatusOK, res.Code)
	require.Equal(t, "true", res.Header().Get(firmwarepolicy.PolicyRequiredHeader))
	require.Contains(t, res.Body.String(), `"firmware"`)
	require.Contains(t, res.Body.String(), `"retryGeneration":2`)
	require.Contains(t, res.Body.String(), `"name":"vendor-updater"`)
}

func TestPrivateDeviceStatusPreservesFirmwareAndConflictDetails(t *testing.T) {
	org := uuid.New()
	identity := middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour))
	version := int64(7)
	firmware := &domain.FirmwareStatus{
		BootID:     "boot-1",
		ObservedAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		Components: []domain.FirmwareComponentStatus{},
		Attempt:    &domain.FirmwareAttemptStatus{Phase: domain.FirmwareAttemptPhaseStaging},
	}

	t.Run("When private status contains firmware it should round-trip it", func(t *testing.T) {
		handler, deviceService, _ := newPrivateTestHandler(t)
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
			Status: &domain.DeviceStatus{
				AgentStatusVersion: &version,
				Firmware:           firmware,
			},
		}
		body, err := json.Marshal(device)
		require.NoError(t, err)
		deviceService.EXPECT().ReplaceDeviceStatus(gomock.Any(), org, "device", gomock.Any(), true).
			DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, incoming domain.Device, _ bool) (*domain.Device, domain.Status) {
				require.Equal(t, version, *incoming.Status.AgentStatusVersion)
				require.Equal(t, "boot-1", incoming.Status.Firmware.BootID)
				return &incoming, domain.StatusOK()
			})

		res := servePrivateRoute(handler, http.MethodPut, "/internal/devices/device/status", string(body), org, identity)

		require.Equal(t, http.StatusOK, res.Code)
		require.Contains(t, res.Body.String(), `"firmware"`)
		require.Contains(t, res.Body.String(), `"bootID":"boot-1"`)
		require.Contains(t, res.Body.String(), `"agentStatusVersion":7`)
	})

	t.Run("When the status version is stale it should return private recovery details", func(t *testing.T) {
		handler, deviceService, _ := newPrivateTestHandler(t)
		conflict := domain.StatusConflict("stale status version")
		conflict.Reason = domain.StatusReasonStaleStatusVersion
		conflict.Details = &domain.StatusDetails{
			AgentStatusVersion: lo.ToPtr(int64(7)),
			Firmware:           firmware,
		}
		deviceService.EXPECT().ReplaceDeviceStatus(gomock.Any(), org, "device", gomock.Any(), true).
			Return(nil, conflict)

		res := servePrivateRoute(handler, http.MethodPut, "/internal/devices/device/status", `{"metadata":{"name":"device"},"status":{"agentStatusVersion":6}}`, org, identity)

		require.Equal(t, http.StatusConflict, res.Code)
		require.Contains(t, res.Body.String(), `"reason":"StaleStatusVersion"`)
		require.Contains(t, res.Body.String(), `"agentStatusVersion":7`)
		require.Contains(t, res.Body.String(), `"firmware"`)
		require.Contains(t, res.Body.String(), `"bootID":"boot-1"`)
	})
}

func newPrivateTestHandler(t *testing.T) (*AgentTransportHandler, *device.MockService, *enrollmentrequest.MockService) {
	t.Helper()
	ctrl := gomock.NewController(t)
	deviceService := device.NewMockService(ctrl)
	enrollmentService := enrollmentrequest.NewMockService(ctrl)
	handler := NewAgentTransportHandler(deviceService, enrollmentService, nil, convertv1beta1.NewConverter(), nil, logrus.New())
	return handler, deviceService, enrollmentService
}

func servePrivateRoute(handler *AgentTransportHandler, method, path, body string, org uuid.UUID, identity any) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	router.Route("/internal", handler.RegisterPrivateRoutes)
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	ctx := util.WithOrganizationID(req.Context(), org)
	if identity != nil {
		ctx = context.WithValue(ctx, consts.IdentityCtxKey, identity)
	}
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req.WithContext(ctx))
	return res
}
