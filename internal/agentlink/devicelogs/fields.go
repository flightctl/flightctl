package devicelogs

import "fmt"

// The accepted spellings of the enumerated journal filters, and the charset a
// unit pattern is held to.
//
// They live in the wire-schema package because both ends depend on them being
// the same strings and neither end owns them: the REST service rejects a
// request before dispatch so the caller is told which parameter is at fault,
// and the agent rejects one that reaches it anyway. Two copies of this
// vocabulary would not fail loudly if they drifted -- a priority the service
// accepted and the agent did not would surface as an opaque device-side
// failure, and a unit charset that differed by one character would change
// which patterns match with nothing to catch it.

// Priorities are the syslog severities, most severe first. Filtering on one
// selects that severity and every more severe one.
const (
	PriorityEmergency = "emergency"
	PriorityAlert     = "alert"
	PriorityCritical  = "critical"
	PriorityError     = "error"
	PriorityWarning   = "warning"
	PriorityNotice    = "notice"
	PriorityInfo      = "info"
	PriorityDebug     = "debug"
)

// Boot selectors.
const (
	BootCurrent = "current"
	// BootPrevious reads the boot before the current one. It returns data only
	// on a device whose journal persists across reboots; where journald is
	// volatile the ordinary outcome is BootUnavailable, which is not a fault.
	BootPrevious = "previous"
)

// MaxUnitLength is the longest unit name or pattern accepted. A systemd unit
// name cannot exceed 256 bytes, so a longer value is a malformed request
// rather than a pattern that merely matches nothing.
const MaxUnitLength = 256

// MaxPathLength is the longest file path accepted, matching PATH_MAX on the
// devices this reaches. A longer path cannot name a file that exists, so it
// is a malformed request rather than a read that will fail.
const MaxPathLength = 4096

var (
	priorities = map[string]bool{
		PriorityEmergency: true, PriorityAlert: true, PriorityCritical: true,
		PriorityError: true, PriorityWarning: true, PriorityNotice: true,
		PriorityInfo: true, PriorityDebug: true,
	}
	boots = map[string]bool{BootCurrent: true, BootPrevious: true}
)

// Priorities returns the accepted priority spellings, most severe first.
func Priorities() []string {
	return []string{
		PriorityEmergency, PriorityAlert, PriorityCritical, PriorityError,
		PriorityWarning, PriorityNotice, PriorityInfo, PriorityDebug,
	}
}

// Boots returns the accepted boot selectors.
func Boots() []string { return []string{BootCurrent, BootPrevious} }

// ValidPriority reports whether priority is one this API defines.
func ValidPriority(priority string) bool { return priorities[priority] }

// ValidBoot reports whether boot is a selector this API defines.
func ValidBoot(boot string) bool { return boots[boot] }

// ValidateUnit reports whether unit is a unit name or pattern this API accepts.
//
// The charset is [0-9a-zA-Z:@._\-!*?]. '*' and '?' are the wildcards
// journalctl -u honours and the only ones supported; '[' and ']' are
// deliberately absent, so a character-class pattern is rejected rather than
// passed through to be matched literally and silently return nothing. Every
// shell metacharacter is outside the charset too, which is defence in depth
// only: journalctl is invoked with an argv array and never through a shell.
func ValidateUnit(unit string) error {
	if unit == "" {
		return fmt.Errorf("unit pattern is empty")
	}
	if len(unit) > MaxUnitLength {
		return fmt.Errorf("unit pattern is %d bytes, the maximum is %d", len(unit), MaxUnitLength)
	}
	for _, r := range unit {
		if !isUnitRune(r) {
			return fmt.Errorf("unit pattern %q contains unsupported character %q", trim(unit), r)
		}
	}
	return nil
}

func isUnitRune(r rune) bool {
	switch {
	case r >= '0' && r <= '9':
		return true
	case r >= 'a' && r <= 'z':
		return true
	case r >= 'A' && r <= 'Z':
		return true
	}
	switch r {
	case ':', '@', '.', '_', '-', '!', '*', '?':
		return true
	}
	return false
}
