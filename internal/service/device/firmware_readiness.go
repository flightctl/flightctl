package device

import "github.com/flightctl/flightctl/internal/domain"

// mergeFirmwareReadiness preserves history omitted by a readiness-only report.
func mergeFirmwareReadiness(stored, reported *domain.FirmwareStatus) *domain.FirmwareStatus {
	if reported == nil {
		return nil
	}
	if stored != nil && firmwareReportPrecedes(stored, reported) {
		return stored
	}
	if reported.ReadinessOnly == nil || !*reported.ReadinessOnly {
		return reported
	}
	merged := *reported
	merged.ReadinessOnly = nil
	if stored != nil {
		merged.Attempt = stored.Attempt
		if stored.Components != nil {
			merged.Components = stored.Components
		}
	}
	return &merged
}

func firmwareReportPrecedes(stored, reported *domain.FirmwareStatus) bool {
	return reported.ReportSequence == nil ||
		(stored.ReportSequence != nil && *reported.ReportSequence <= *stored.ReportSequence)
}
