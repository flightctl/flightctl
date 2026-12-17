package status

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/mohae/deepcopy"
)

// clearEligibilityWithoutAttempt publishes an unknown eligibility observation
// without changing the attempt stored on the server. The device has no record
// of that attempt, so the stored attempt and its component observations are
// carried through a versioned full status write based on the status that was
// just pushed.
func (m *StatusManager) clearEligibilityWithoutAttempt(ctx context.Context, report *v1beta1.FirmwareStatus, base *v1beta1.DeviceStatus) {
	if report.Support != nil || base == nil || m.versionState == nil {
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
	status, ok := deepcopy.Copy(base).(*v1beta1.DeviceStatus)
	if !ok {
		m.log.Warn("Failed to deep copy device status for eligibility update")
		return
	}
	components := stored.Components
	if components == nil {
		components = []v1beta1.FirmwareComponentStatus{}
	}
	status.Firmware = &v1beta1.FirmwareStatus{
		BootID:             report.BootID,
		ObservedAt:         report.ObservedAt,
		ObservedBootTimeNs: stored.ObservedBootTimeNs,
		Components:         components,
		Attempt:            stored.Attempt,
	}
	attempts := 0
	cleanup := v1beta1.Device{Metadata: v1beta1.ObjectMeta{Name: &m.deviceName}, Status: status}
	if _, _, err := m.pushStatus(ctx, cleanup, &attempts, false); err != nil {
		if errors.Is(err, client.ErrStatusContractUnsupported) {
			m.log.Warn("Agent status contract is unsupported; leaving the stored firmware eligibility unchanged")
			return
		}
		m.log.Warnf("Clear firmware eligibility while attempt is unavailable: %v", err)
	}
}
