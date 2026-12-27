package instance

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
)

// Service exposes the child instance's connection to its parent.
type Service interface {
	GetParentConnection(ctx context.Context) (*domain.ParentConnection, domain.Status)
}
