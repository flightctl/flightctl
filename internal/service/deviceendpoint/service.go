package deviceendpoint

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

type Service interface {
	ListOCIDevices(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, limit int) ([]domain.ObjectReference, error)
}
