package device

import "github.com/flightctl/flightctl/internal/domain"

// mergeFirmwareReadiness preserves history omitted by a readiness-only report.
// Equal timestamps cannot restore affirmative support after an unknown report.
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
	if stored.ReportSequence != nil {
		return reported.ReportSequence == nil || *reported.ReportSequence <= *stored.ReportSequence
	}
	if reported.ReportSequence != nil {
		return false
	}
	order := reported.ObservedAt.Compare(stored.ObservedAt)
	if reported.BootID == stored.BootID && stored.ObservedBootTimeNs != nil {
		if reported.ObservedBootTimeNs == nil {
			return true
		}
		old, next := *stored.ObservedBootTimeNs, *reported.ObservedBootTimeNs
		switch {
		case next < old:
			order = -1
		case next > old:
			order = 1
		default:
			order = 0
		}
	}
	return order < 0 || (order == 0 && reported.Support != nil && reported.Support.Supported &&
		(stored.Support == nil || reported.BootID != stored.BootID))
}
