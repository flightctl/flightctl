package deviceendpoint

import (
	"context"

	"github.com/google/uuid"
)

type Service interface {
	ListOCIDeviceNames(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, limit int) ([]string, error)
}
