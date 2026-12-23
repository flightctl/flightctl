package transportv1beta1

import (
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
)

// AuthGetPermissions returns the list of available permissions for the authenticated user
// (GET /api/v1/auth/permissions)
func (h *TransportHandler) AuthGetPermissions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Get all available permissions for the user
	permissionList, err := h.authZ.GetUserPermissions(r.Context())
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(err.Error()))
		return
	}

	// Return response
	h.SetResponse(w, permissionList, domain.StatusOK())
}
