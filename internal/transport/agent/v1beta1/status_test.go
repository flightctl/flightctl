package agenttransportv1beta1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

func TestAgentDeviceStatusReadAuthentication(t *testing.T) {
	org := uuid.New()
	identity := middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name     string
		identity any
		device   string
		status   int
	}{
		{"When identity is missing it should deny the status read", nil, "device", http.StatusUnauthorized},
		{"When identity has the wrong type it should fail the status read", "user", "device", http.StatusInternalServerError},
		{"When the device differs it should deny the status read", identity, "other", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := device.NewMockService(gomock.NewController(t))
			handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
			ctx := util.WithOrganizationID(context.Background(), org)
			if tc.identity != nil {
				ctx = context.WithValue(ctx, consts.IdentityCtxKey, tc.identity)
			}
			w := httptest.NewRecorder()
			handler.GetDeviceStatus(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), tc.device)
			require.Equal(t, tc.status, w.Code)
			require.NotContains(t, w.Body.String(), "agentStatusVersion")
		})
	}
}

func TestAgentDeviceStatusReadReturnsStatusOnly(t *testing.T) {
	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
	version := int64(42)
	labels := map[string]string{"label": "value"}
	annotations := map[string]string{"annotation": "value"}
	svc.EXPECT().GetDeviceStatus(gomock.Any(), org, "device").Return(&domain.Device{
		Metadata: domain.ObjectMeta{
			Name:        lo.ToPtr("device"),
			Labels:      &labels,
			Annotations: &annotations,
		},
		Spec:   &domain.DeviceSpec{},
		Status: &domain.DeviceStatus{AgentStatusVersion: &version},
	}, domain.StatusOK())
	ctx := context.WithValue(util.WithOrganizationID(context.Background(), org), consts.IdentityCtxKey,
		middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour)))
	w := httptest.NewRecorder()
	handler.GetDeviceStatus(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), "device")
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	require.Contains(t, body, `"agentStatusVersion":42`)
	require.NotContains(t, body, `"spec"`)
	require.NotContains(t, body, `"labels"`)
	require.NotContains(t, body, `"annotations"`)
}

func TestAgentDeviceStatusReadPropagatesNotFound(t *testing.T) {
	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
	svc.EXPECT().GetDeviceStatus(gomock.Any(), org, "device").Return(nil, domain.NewFailureStatus(http.StatusNotFound, "", ""))
	ctx := context.WithValue(util.WithOrganizationID(context.Background(), org), consts.IdentityCtxKey,
		middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour)))
	w := httptest.NewRecorder()
	handler.GetDeviceStatus(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), "device")
	require.Equal(t, http.StatusNotFound, w.Code)
}
