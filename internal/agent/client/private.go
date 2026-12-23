package client

import (
	"context"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/domain"
)

// FirmwareManagement is the private extension used by firmware-aware agent
// code. Management remains unchanged for all existing consumers and mocks.
type FirmwareManagement interface {
	UpdateDeviceStatusPrivate(ctx context.Context, name string, device domain.Device, rcb ...agentclient.RequestEditorFn) error
	GetRenderedDevicePrivate(ctx context.Context, name string, params *v1beta1.GetRenderedDeviceParams, rcb ...agentclient.RequestEditorFn) (*domain.Device, int, bool, error)
}

// FirmwareEnrollment is the private extension used when enrollment status
// must carry firmware state.
type FirmwareEnrollment interface {
	CreateEnrollmentRequestPrivate(ctx context.Context, req domain.EnrollmentRequest, cb ...agentclient.RequestEditorFn) (*domain.EnrollmentRequest, error)
	GetEnrollmentRequestPrivate(ctx context.Context, id string, cb ...agentclient.RequestEditorFn) (*domain.EnrollmentRequest, error)
}
