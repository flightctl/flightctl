package transportv1beta1

import (
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/pkg/version"
)

// (GET /api/version)
func (h *TransportHandler) GetVersion(w http.ResponseWriter, r *http.Request) {
	versionInfo := version.Get()
	v := api.Version{
		Version: versionInfo.String(),
	}
	h.SetResponse(w, v, domain.StatusOK())
}
