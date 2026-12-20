package status

import (
	"context"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// clearEligibilityWithoutAttempt records an unknown eligibility observation on
// the in-memory status without changing the attempt stored on the server. The
// device has no record of that attempt, so the stored attempt and its component
// observations are carried into the next regular status sync, which re-observes
// support for it.
func (m *StatusManager) clearEligibilityWithoutAttempt(ctx context.Context, report *v1beta1.FirmwareStatus) {
	if report.Support != nil || m.versionState == nil {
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
	if stored.Support == nil || !domain.FirmwareAttemptOutstanding(stored.Attempt) {
		return
	}
	components := stored.Components
	if components == nil {
		components = []v1beta1.FirmwareComponentStatus{}
	}
	m.device.Status.Firmware = &v1beta1.FirmwareStatus{
		BootID:             report.BootID,
		ObservedAt:         report.ObservedAt,
		ObservedBootTimeNs: stored.ObservedBootTimeNs,
		Components:         components,
		Attempt:            stored.Attempt,
	}
}
