package transportv1beta1

import "net/http"

// (GET /api/v1/parentconnection)
func (h *TransportHandler) GetParentConnection(w http.ResponseWriter, r *http.Request) {
	body, status := h.parentconnection.GetParentConnection(r.Context())
	apiResult := h.converter.Instance().ParentConnectionFromDomain(body)
	h.SetResponse(w, apiResult, status)
}
