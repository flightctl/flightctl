package deviceendpoint

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	"github.com/google/uuid"
)

type ServiceHandler struct {
	store *deviceendpoint.Store
}

var _ Service = (*ServiceHandler)(nil)

func NewServiceHandler(store *deviceendpoint.Store) (*ServiceHandler, error) {
	if store == nil {
		return nil, fmt.Errorf("device endpoint store is required")
	}
	return &ServiceHandler{store: store}, nil
}

func (h *ServiceHandler) ListOCIDeviceNames(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, limit int) ([]string, error) {
	return h.store.ListDeviceNames(ctx, orgID, deviceendpoint.OCI, endpoints, after, limit)
}
