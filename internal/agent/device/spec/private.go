package spec

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
)

// PrivateWatcher provides the private device model to firmware-aware
// consumers. It is intentionally separate from Watcher so existing public
// consumers and mocks keep their current contract.
type PrivateWatcher interface {
	// Pop blocks until a private device is available or returns an error if closed.
	Pop() (*domain.Device, error)
	// TryPop attempts to get a private device without blocking.
	TryPop() (*domain.Device, bool, error)
}

// PrivateManager exposes the firmware-bearing device model at the agent
// boundary. Implementations must keep public Manager results sanitized.
type PrivateManager interface {
	// ReadPrivate returns the private rendered device of the specified type.
	ReadPrivate(specType Type) (*domain.Device, error)
	// GetDesiredPrivate returns the private desired rendered device.
	GetDesiredPrivate(ctx context.Context) (*domain.Device, bool, error)
	// WatchPrivate returns a watcher for private rendered devices.
	WatchPrivate() PrivateWatcher
}
