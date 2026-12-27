package deviceendpoint

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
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

func (h *ServiceHandler) ListOCIDevices(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, limit int) ([]domain.ObjectReference, error) {
	return h.store.ListDevices(ctx, orgID, deviceendpoint.OCI, endpoints, after, limit)
}
