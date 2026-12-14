package devicelogs

import (
	"fmt"
	"strings"
)

// Syslog severity names accepted by the priority filter, most severe first.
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

// Boot selectors accepted by the boot filter.
const (
	BootCurrent  = "current"
	BootPrevious = "previous"
)

const (
	// MaxUnitLength bounds one systemd unit name or pattern.
	MaxUnitLength = 256
	// MaxPathLength bounds an absolute log file path.
	MaxPathLength = 4096
)

// unitCharset lists every byte a unit pattern may contain. '[' and ']' are
// absent so a character-class pattern is refused rather than passed to
// journalctl, which would match it literally and silently return nothing.
const unitCharset = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ:@._-!*?"

var priorities = []string{
	PriorityEmergency,
	PriorityAlert,
	PriorityCritical,
	PriorityError,
	PriorityWarning,
	PriorityNotice,
	PriorityInfo,
	PriorityDebug,
}

var boots = []string{BootCurrent, BootPrevious}

// Priorities returns the accepted severity names ordered from most to least
// severe, so an index into the result is the syslog level it denotes.
func Priorities() []string {
	out := make([]string, len(priorities))
	copy(out, priorities)
	return out
}

// Boots returns the accepted boot selectors.
func Boots() []string {
	out := make([]string, len(boots))
	copy(out, boots)
	return out
}

// ValidPriority reports whether name is an accepted severity name.
func ValidPriority(name string) bool {
	for _, p := range priorities {
		if p == name {
			return true
		}
	}
	return false
}

// ValidBoot reports whether name is an accepted boot selector.
func ValidBoot(name string) bool {
	for _, b := range boots {
		if b == name {
			return true
		}
	}
	return false
}

// ValidateUnit reports why unit is not an acceptable systemd unit name or
// wildcard pattern. '*' and '?' are the only wildcards.
func ValidateUnit(unit string) error {
	if unit == "" {
		return fmt.Errorf("unit pattern is empty")
	}
	if len(unit) > MaxUnitLength {
		return fmt.Errorf("unit pattern is %d bytes, the maximum is %d", len(unit), MaxUnitLength)
	}
	for _, r := range unit {
		if !strings.ContainsRune(unitCharset, r) {
			return fmt.Errorf("unit pattern %q contains unsupported character %q", Trim(unit), string(r))
		}
	}
	return nil
}
