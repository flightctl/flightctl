package device

import (
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
)

// mergeFirmwareReadiness preserves history omitted by a readiness-only report.
// Equal timestamps cannot restore affirmative support after an unknown report.
func mergeFirmwareReadiness(stored, reported *domain.FirmwareStatus, fullEnvelope bool) *domain.FirmwareStatus {
	if stored == nil || reported == nil {
		return reported
	}
	if reported.ObservedAt.Before(stored.ObservedAt) ||
		(reported.ObservedAt.Equal(stored.ObservedAt) && reported.Support != nil && reported.Support.Supported &&
			(stored.Support == nil || reported.BootID != stored.BootID)) {
		return stored
	}
	if fullEnvelope && reported.Attempt == nil && len(reported.Components) == 0 {
		merged := *reported
		merged.Attempt = stored.Attempt
		if stored.Components != nil {
			merged.Components = stored.Components
		}
		return &merged
	}
	return reported
}

func patchReplacesFirmwareEnvelope(patch domain.PatchRequest) bool {
	replaced := false
	for _, operation := range patch {
		if operation.Op == "test" {
			continue
		}
		switch operation.Path {
		case "/status/firmware", "/status", "":
			replaced = operation.Op == "replace" || operation.Op == "add"
		default:
			if operation.Path == "/status/firmware/attempt" || strings.HasPrefix(operation.Path, "/status/firmware/attempt/") ||
				operation.Path == "/status/firmware/components" || strings.HasPrefix(operation.Path, "/status/firmware/components/") {
				replaced = false
			}
		}
	}
	return replaced
}
