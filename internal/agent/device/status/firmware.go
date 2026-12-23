package status

import (
	"github.com/flightctl/flightctl/api/core/v1beta1"
)

// retainStoredFirmwareAttempt carries an outstanding attempt and its component
// observations into the next regular status sync after the server rejects a
// report that omitted them. The fresh report supplies the current boot and
// support observation; an absent support field still clears eligibility.
func (m *StatusManager) retainStoredFirmwareAttempt(report, stored *v1beta1.FirmwareStatus) {
	if m.versionState == nil || stored == nil {
		return
	}
	if stored.Attempt == nil {
		return
	}
	switch stored.Attempt.Phase {
	case v1beta1.FirmwareAttemptPhaseSucceeded, v1beta1.FirmwareAttemptPhaseFailed, v1beta1.FirmwareAttemptPhaseCanceled:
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
