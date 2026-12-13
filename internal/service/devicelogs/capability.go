package devicelogs

import (
	"net/http"
	"strings"
	"unicode"

	"github.com/coreos/go-semver/semver"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
)

// MinimumAgentVersion is the first agent release that answers log sessions.
var MinimumAgentVersion = struct{ Major, Minor int64 }{Major: 1, Minor: 5}

type capability int

const (
	// capabilityUnknown means the device has not said. An absence of
	// information is never a capability verdict: the request proceeds and
	// whatever actually happens is reported.
	capabilityUnknown capability = iota
	capabilitySupported
	capabilityTooOld
)

// agentCapability judges only the version the device reported. Whether the
// device is currently reachable is deliberately not consulted: a device that
// is merely offline is unreachable, not incapable.
func agentCapability(device *domain.Device) capability {
	if device == nil || device.Status == nil {
		return capabilityUnknown
	}
	version, ok := parseAgentVersion(device.Status.SystemInfo.AgentVersion)
	if !ok {
		return capabilityUnknown
	}
	if version.Major != MinimumAgentVersion.Major {
		if version.Major > MinimumAgentVersion.Major {
			return capabilitySupported
		}
		return capabilityTooOld
	}
	if version.Minor < MinimumAgentVersion.Minor {
		return capabilityTooOld
	}
	return capabilitySupported
}

// parseAgentVersion reads the major and minor of a reported version. Only
// those two are compared: a full semantic comparison would order a release
// candidate below its own release and refuse an agent that does implement the
// feature.
func parseAgentVersion(reported string) (semver.Version, bool) {
	trimmed := strings.TrimSpace(reported)
	if trimmed == "" {
		return semver.Version{}, false
	}
	trimmed = strings.TrimLeftFunc(trimmed, func(r rune) bool { return !unicode.IsDigit(r) })
	if trimmed == "" {
		return semver.Version{}, false
	}
	if version, err := semver.NewVersion(trimmed); err == nil {
		return *version, true
	}
	// A tag spelled with major and minor alone is still a version.
	if version, err := semver.NewVersion(trimmed + ".0"); err == nil {
		return *version, true
	}
	return semver.Version{}, false
}

func statusCapabilityUnsupported(name, reported string) domain.Status {
	return domain.NewFailureStatus(http.StatusNotImplemented, devicelogs.ReasonCapabilityUnsupported,
		"device "+name+" reports agent version "+devicelogs.Trim(reported)+
			", and device log retrieval requires 1.5 or later")
}
