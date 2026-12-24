package status

import (
	"github.com/flightctl/flightctl/internal/domain"
)

// retainStoredFirmwareAttempt carries an outstanding attempt and its component
// observations into the next regular status sync after the server rejects a
// report that omitted them. The fresh report supplies the current boot and
// support observation; an absent support field still clears eligibility.
func (m *StatusManager) retainStoredFirmwareAttempt(report, stored *domain.FirmwareStatus) {
	if m.versionState == nil || stored == nil {
		return
	}
	if stored.Attempt == nil {
		return
	}
	switch stored.Attempt.Phase {
	case domain.FirmwareAttemptPhaseSucceeded, domain.FirmwareAttemptPhaseFailed, domain.FirmwareAttemptPhaseCanceled:
		return
	}
	components := stored.Components
	if components == nil {
		components = []domain.FirmwareComponentStatus{}
	}
	merged := *report
	if report.Support == nil {
		merged.ObservedBootTimeNs = stored.ObservedBootTimeNs
	}
	merged.Components = components
	merged.Attempt = stored.Attempt
	m.device.Status.Firmware = &merged
}
