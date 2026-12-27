package agenttransportv1beta1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRenderedDeviceOnlyCarriesFirmwareIntent(t *testing.T) {
	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
	svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
		Return(&domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")}, Spec: &domain.DeviceSpec{Firmware: &domain.FirmwareSpec{}}}, domain.StatusOK())
	ctx := context.WithValue(util.WithOrganizationID(t.Context(), org), consts.IdentityCtxKey,
		middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour)))
	res := httptest.NewRecorder()
	handler.GetRenderedDevice(res, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), "device", api.GetRenderedDeviceParams{})
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), `"firmware"`)
	require.NotContains(t, res.Body.String(), `"firmwareTransport"`)
}

func TestRenderedDeviceKeepsRegistryCredentialsForAgent(t *testing.T) {
	const (
		username = "agent-registry-user"
		password = "agent-registry-password"
	)

	var resources []api.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(`[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"`+username+`","password":"`+password+`"},"consumers":[{"type":"os"}]}]}]`), &resources))

	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
	svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
		Return(&domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
			Spec:     &domain.DeviceSpec{ConfigResources: &resources},
		}, domain.StatusOK())
	ctx := context.WithValue(util.WithOrganizationID(t.Context(), org), consts.IdentityCtxKey,
		middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour)))
	res := httptest.NewRecorder()
	handler.GetRenderedDevice(res, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), "device", api.GetRenderedDeviceParams{})
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), password)
	require.Equal(t, "no-store", res.Header().Get("Cache-Control"))

	var rendered api.Device
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &rendered))
	require.NotNil(t, rendered.Spec)
	require.NotNil(t, rendered.Spec.ConfigResources)
	resource, err := (*rendered.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	auth, err := resource.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, username, auth.Username)
	require.Equal(t, password, auth.Password)
}
