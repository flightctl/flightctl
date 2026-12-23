package device

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/domain"
)

type fakePrivateSpecManager struct {
	*spec.MockManager
	devices map[spec.Type]*domain.Device
	errs    map[spec.Type]error
	watcher spec.PrivateWatcher
}

func (f *fakePrivateSpecManager) ReadPrivate(specType spec.Type) (*domain.Device, error) {
	if err := f.errs[specType]; err != nil {
		return nil, err
	}
	return f.devices[specType], nil
}

func (f *fakePrivateSpecManager) GetDesiredPrivate(context.Context) (*domain.Device, bool, error) {
	return nil, false, nil
}

func (f *fakePrivateSpecManager) WatchPrivate() spec.PrivateWatcher {
	return f.watcher
}

type fakePrivateWatcher struct {
	devices []*domain.Device
}

func (f *fakePrivateWatcher) Pop() (*domain.Device, error) {
	return nil, errors.New("not implemented")
}

func (f *fakePrivateWatcher) TryPop() (*domain.Device, bool, error) {
	if len(f.devices) == 0 {
		return nil, false, nil
	}
	device := f.devices[0]
	f.devices = f.devices[1:]
	return device, true, nil
}

type fakePrivateStatusManager struct {
	*status.MockManager
	status *domain.DeviceStatus
}

func (f *fakePrivateStatusManager) GetPrivate(context.Context) *domain.DeviceStatus {
	return f.status
}

func (f *fakePrivateStatusManager) UpdatePrivate(context.Context, ...status.PrivateUpdateStatusFn) (*domain.DeviceStatus, error) {
	return f.status, nil
}

func (f *fakePrivateStatusManager) RegisterFirmwareExporter(status.FirmwareExporter) {}

func (f *fakePrivateStatusManager) AcknowledgedFirmwareReport() *domain.FirmwareStatus {
	if f.status == nil {
		return nil
	}
	return f.status.Firmware
}
