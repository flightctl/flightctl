package status

import (
	"context"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// clearEligibilityWithoutAttempt publishes an unknown observation without
// changing the attempt that the device cannot currently report.
func (m *StatusManager) clearEligibilityWithoutAttempt(ctx context.Context, report *api.FirmwareStatus) {
	if report.Support != nil || report.ReportSequence == nil {
		return
	}
	device, err := m.managementClient.PatchDeviceStatusWithResult(ctx, m.deviceName, api.PatchRequest{
		{Op: api.Test, Path: "/metadata/name", Value: m.deviceName},
	})
	if err != nil {
		m.log.Warnf("Read firmware status for eligibility update: %v", err)
		return
	}
	if device == nil || device.Status == nil || device.Status.Firmware == nil {
		return
	}
	stored := device.Status.Firmware
	if stored.Support == nil || !domain.FirmwareAttemptOutstanding(stored.Attempt) ||
		(stored.ReportSequence != nil && *report.ReportSequence <= *stored.ReportSequence) {
		return
	}
	_, err = m.managementClient.PatchDeviceStatusWithResult(ctx, m.deviceName, api.PatchRequest{
		{Op: api.Test, Path: "/status/firmware", Value: stored},
		{Op: api.Remove, Path: "/status/firmware/support"},
		{Op: api.Replace, Path: "/status/firmware/bootID", Value: report.BootID},
		{Op: api.Replace, Path: "/status/firmware/observedAt", Value: report.ObservedAt},
		{Op: api.Add, Path: "/status/firmware/reportSequence", Value: *report.ReportSequence},
	})
	if err != nil {
		m.log.Warnf("Clear firmware eligibility while attempt is unavailable: %v", err)
	}
}
