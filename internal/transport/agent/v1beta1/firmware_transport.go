package agenttransportv1beta1

import (
	"net/http"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/transport"
)

func (s *AgentTransportHandler) GetFirmwareTransport(w http.ResponseWriter, r *http.Request, name string, params agentapi.GetFirmwareTransportParams) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authorizePolicyDevice(w, r, name) {
		return
	}
	ctx := r.Context()
	binding, status := s.device.GetFirmwareTransport(ctx, transport.OrgIDFromContext(ctx), name, device.FirmwareTransportParams{
		RenderedVersion: params.RenderedVersion, FirmwareBootID: params.FirmwareBootID,
		FirmwareReportSequence: params.FirmwareReportSequence, Repositories: params.Repository,
	})
	s.SetResponse(w, binding, status)
}
