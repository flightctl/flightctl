package transportv1beta1

import (
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// AuthConfig returns the authentication configuration
// (GET /api/v1/auth/config)
func (h *TransportHandler) AuthConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	authConfig, err := h.authN.GetAuthConfig()
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(err.Error()))
		return
	}
	body, status := h.authprovider.GetAuthConfig(r.Context(), authConfig)
	h.SetResponse(w, body, status)
}

// AuthValidate validates an authentication token
// (GET /api/v1/auth/validate)
func (h *TransportHandler) AuthValidate(w http.ResponseWriter, r *http.Request, params api.AuthValidateParams) {
	// auth middleware already checked the token validity
	h.SetResponse(w, nil, domain.StatusOK())
}
