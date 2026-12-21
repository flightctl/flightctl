package status

import (
	"context"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// retainStoredFirmwareAttempt carries an outstanding attempt and its component
// observations into the next regular status sync after the server rejects a
// report that omitted them. The fresh report supplies the current boot and
// support observation; an absent support field still clears eligibility.
func (m *StatusManager) retainStoredFirmwareAttempt(ctx context.Context, report *v1beta1.FirmwareStatus) {
	if m.versionState == nil {
		return
	}
	device, _, err := m.managementClient.GetDeviceStatus(ctx, m.deviceName)
	if err != nil {
		m.log.Warnf("Read firmware status for eligibility update: %v", err)
		return
	}
	if device == nil || device.Status == nil || device.Status.Firmware == nil {
		return
	}
	stored := device.Status.Firmware
	if !domain.FirmwareAttemptOutstanding(stored.Attempt) {
		return
	}
	components := stored.Components
	if components == nil {
		components = []v1beta1.FirmwareComponentStatus{}
	}
	merged := *report
	if report.Support == nil {
		merged.ObservedBootTimeNs = stored.ObservedBootTimeNs
	}
	merged.Components = components
	merged.Attempt = stored.Attempt
	m.device.Status.Firmware = &merged
}
