package transportv1beta1

import (
	"net/http"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
)

// GetDeviceLogs satisfies the server.Transport interface for the devices/logs
// subresource. The route exists so that the x-resource/x-rbac annotations on it
// reach the generated metadata registry and the authorization middleware; the
// retrieval itself is not wired up yet, so the handler reports 501.
//
// (GET /api/v1/devices/{name}/logs)
func (h *TransportHandler) GetDeviceLogs(w http.ResponseWriter, r *http.Request, _ string) {
	status := apiv1beta1.StatusNotImplemented("not yet implemented")
	h.SetResponse(w, nil, status)
}
