package agenttransportv1beta1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func malformedStoredConfigResource(t *testing.T) domain.ConfigResource {
	t.Helper()
	var resource domain.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(`{"type":"unknown","name":"bad"}`), &resource))
	return resource
}

func agentDeviceContext(org uuid.UUID) context.Context {
	identity := middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour))
	return context.WithValue(util.WithOrganizationID(context.Background(), org), consts.IdentityCtxKey, identity)
}

func storedDeviceWithMalformedConfigResource(t *testing.T) *domain.Device {
	t.Helper()
	name := "device"
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: &name},
		Spec: &domain.DeviceSpec{
			ConfigResources: &[]domain.ConfigResource{malformedStoredConfigResource(t)},
		},
	}
}

func TestAgentDeviceResponsesSurfaceConversionErrors(t *testing.T) {
	org := uuid.New()

	t.Run("When the rendered device has an unrepresentable config resource it should return an error", func(t *testing.T) {
		svc := device.NewMockService(gomock.NewController(t))
		handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
		svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
			Return(storedDeviceWithMalformedConfigResource(t), domain.StatusOK())

		res := httptest.NewRecorder()
		handler.GetRenderedDevice(res, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(agentDeviceContext(org)), "device", api.GetRenderedDeviceParams{})

		require.Equal(t, http.StatusInternalServerError, res.Code)
		require.NotEqual(t, "null", strings.TrimSpace(res.Body.String()))
		require.Contains(t, res.Body.String(), "converting rendered device response")
	})

	t.Run("When a status replacement returns an unrepresentable config resource it should return an error", func(t *testing.T) {
		svc := device.NewMockService(gomock.NewController(t))
		handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
		svc.EXPECT().ReplaceDeviceStatus(gomock.Any(), org, "device", gomock.Any(), true).
			Return(storedDeviceWithMalformedConfigResource(t), domain.StatusOK())

		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"metadata":{"name":"device"}}`)).WithContext(agentDeviceContext(org))
		handler.ReplaceDeviceStatus(res, req, "device")

		require.Equal(t, http.StatusInternalServerError, res.Code)
		require.NotEqual(t, "null", strings.TrimSpace(res.Body.String()))
		require.Contains(t, res.Body.String(), "converting device response")
	})

	t.Run("When a status patch returns an unrepresentable config resource it should return an error", func(t *testing.T) {
		svc := device.NewMockService(gomock.NewController(t))
		handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
		svc.EXPECT().PatchDeviceStatus(gomock.Any(), org, "device", gomock.Any(), true).
			Return(storedDeviceWithMalformedConfigResource(t), domain.StatusOK())

		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`[]`)).WithContext(agentDeviceContext(org))
		handler.PatchDeviceStatus(res, req, "device")

		require.Equal(t, http.StatusInternalServerError, res.Code)
		require.NotEqual(t, "null", strings.TrimSpace(res.Body.String()))
		require.Contains(t, res.Body.String(), "converting device response")
	})
}

func TestReplaceDeviceStatusRejectsUnconvertibleRequest(t *testing.T) {
	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())

	res := httptest.NewRecorder()
	body := `{"metadata":{"name":"device"},"spec":{"configResources":[{"type":"unknown","name":"bad"}]}}`
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)).WithContext(agentDeviceContext(org))
	handler.ReplaceDeviceStatus(res, req, "device")

	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), "configResources[0]")
}
