package status

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
)

// FirmwareExporter collects private firmware status. It is deliberately
// separate from Exporter so existing status exporters keep their public
// contract and mocks.
type FirmwareExporter interface {
	Status(context.Context, *domain.DeviceStatus, ...CollectorOpt) error
}

// PrivateUpdateStatusFn mutates the private status before a private write.
type PrivateUpdateStatusFn func(status *domain.DeviceStatus) error

// PrivateManager exposes the firmware-bearing status at the agent boundary.
// Implementations must keep the existing public Manager results sanitized.
type PrivateManager interface {
	GetPrivate(context.Context) *domain.DeviceStatus
	UpdatePrivate(context.Context, ...PrivateUpdateStatusFn) (*domain.DeviceStatus, error)
	RegisterFirmwareExporter(FirmwareExporter)
	AcknowledgedFirmwareReport() *domain.FirmwareStatus
}
