package agentserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	agenttransportv1beta1 "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	"github.com/go-chi/chi/v5"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestPrivateRoutesFollowFirmwareGate(t *testing.T) {
	handler := agenttransportv1beta1.NewAgentTransportHandler(nil, nil, nil, convertv1beta1.NewConverter(), nil, logrus.New())

	for _, tc := range []struct {
		name       string
		enabled    bool
		wantStatus int
	}{
		{name: "When the firmware gate is off it should not register private routes", enabled: false, wantStatus: http.StatusNotFound},
		{name: "When the firmware gate is on it should register private routes", enabled: true, wantStatus: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &AgentServer{cfg: &config.Config{Firmware: config.FirmwareConfig{Enabled: tc.enabled}}}
			router := chi.NewRouter()
			server.registerPrivateRoutes(router, handler)

			req := httptest.NewRequest(http.MethodGet, "/internal/devices/device/rendered", nil)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)

			require.Equal(t, tc.wantStatus, res.Code)
		})
	}
}
