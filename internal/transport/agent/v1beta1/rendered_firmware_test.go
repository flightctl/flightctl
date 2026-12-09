package agenttransportv1beta1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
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

func TestRenderedFirmwareRequiresTheMatchingAgent(t *testing.T) {
	org := uuid.New()
	for _, test := range []struct {
		name   string
		org    uuid.UUID
		device string
		status int
	}{
		{"When the matching Device requests it should deliver the private binding", org, "device", http.StatusOK},
		{"When a different Device requests it should deny the read", org, "other", http.StatusUnauthorized},
		{"When the organization differs it should deny the read", uuid.New(), "device", http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc := device.NewMockService(gomock.NewController(t))
			handler := NewAgentTransportHandler(svc, nil, nil, convert.NewConverter(), nil, logrus.New())
			if test.status == http.StatusOK {
				svc.EXPECT().GetAgentRenderedDevice(gomock.Any(), org, "device", device.AgentRenderedDeviceParams{}).Return(&device.AgentRenderedDevice{
					Device:            &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")}},
					FirmwareTransport: json.RawMessage(`{"apiVersion":"firmware-transport/v1","sources":[{"repository":"payload","url":"https://example.test/","auth":{"modes":["bearer"],"token":"rendered-agent-canary"}}]}`),
				}, domain.StatusOK())
			}
			ctx := context.WithValue(util.WithOrganizationID(t.Context(), test.org), consts.IdentityCtxKey,
				middleware.NewAgentIdentity("device", org.String(), "device", time.Now().Add(time.Hour)))
			res := httptest.NewRecorder()
			handler.GetRenderedDevice(res, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), test.device, agentapi.GetRenderedDeviceParams{})
			require.Equal(t, test.status, res.Code)
			if test.status == http.StatusOK {
				require.Contains(t, res.Body.String(), "rendered-agent-canary")
				require.Equal(t, "no-store", res.Header().Get("Cache-Control"))
			} else {
				require.NotContains(t, res.Body.String(), "rendered-agent-canary")
			}
		})
	}
}
