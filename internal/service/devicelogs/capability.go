package devicelogs

import (
	"net/http"
	"strings"
	"unicode"

	semver "github.com/coreos/go-semver/semver"
	"github.com/flightctl/flightctl/internal/domain"
)

// MinimumAgentVersion is the first agent release that serves device.logs.get.
//
// It is a major.minor pair and is compared as one. An agent reporting any
// 1.5 build -- a release, a patch release, a release candidate or a developer
// build between tags -- is held to support log retrieval, because all of them
// are built from a tree that implements it. Comparing the full semantic
// version instead would order 1.5.0-rc1 *below* 1.5.0 and refuse the very
// builds that introduce the feature, which is a rule that is wrong on exactly
// the devices it would first be applied to.
var MinimumAgentVersion = struct{ Major, Minor int64 }{Major: 1, Minor: 5}

// capability is what the service has concluded about a device's ability to
// serve logs, before any request is sent to it.
type capability int

const (
	// capabilityUnknown means the device has not said, or has said something
	// this service cannot read. It is never resolved into a verdict: an
	// unknown version is not a refusal, and the request proceeds to find out.
	capabilityUnknown capability = iota
	// capabilitySupported means the reported version is at or above the
	// minimum.
	capabilitySupported
	// capabilityTooOld means the reported version is readable and below the
	// minimum. This is the only state that refuses a request outright.
	capabilityTooOld
)

// agentCapability reads a device's reported agent version and decides whether
// it can serve logs.
//
// The asymmetry here is the whole point and is required rather than
// defensive. A version that is present and readable and too old is a fact
// about the device, and refusing early saves a round trip to an agent that
// would refuse anyway. Everything else -- an absent version, the literal
// "unknown" an unstamped build reports, a string this service cannot parse,
// or a status that has not been reported yet -- is an absence of information
// about the device, and an absence of information is not evidence of
// incapability. Those requests go ahead: if the device is reachable it
// answers, and if it is not the caller is told it is unreachable, which is
// what is actually known.
//
// Registration presence is not consulted and must not be. A live link proves
// the agent speaks the link protocol and nothing about which methods it
// implements, and registration absence cannot separate a too-old agent from
// one that is merely offline.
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

// parseAgentVersion reads the version string an agent reports, which is the
// output of pkg/version's Info.String.
//
// That string is a git tag and carries whatever the tag carried: a leading
// "v", a release-candidate suffix, the commit distance and hash git describe
// appends between tags, and a "-dirty" marker on an unclean tree. Only the
// major and minor numbers are read, so every one of those forms of the same
// release line parses to the same answer.
//
// It reports false rather than guessing for anything it cannot read,
// including the literal "unknown" that an unstamped build reports. A guess
// here would become a capability verdict about a device nobody has heard
// from, which is the one outcome this must not produce.
func parseAgentVersion(reported string) (semver.Version, bool) {
	trimmed := strings.TrimSpace(reported)
	if trimmed == "" {
		return semver.Version{}, false
	}

	// Drop a leading "v" or any other non-digit prefix, matching how the
	// label-sync mapping helper reads the same kind of string.
	trimmed = strings.TrimLeftFunc(trimmed, func(r rune) bool { return !unicode.IsDigit(r) })
	if trimmed == "" {
		return semver.Version{}, false
	}

	if version, err := semver.NewVersion(trimmed); err == nil {
		return *version, true
	}

	// A major.minor tag with no patch component is not a semantic version but
	// is a perfectly ordinary tag, so it is read rather than refused. The
	// patch is supplied as zero, which cannot change a major.minor
	// comparison.
	if version, err := semver.NewVersion(trimmed + ".0"); err == nil {
		return *version, true
	}

	return semver.Version{}, false
}

// statusCapabilityUnsupported refuses a request to an agent known to be too
// old, before anything is dispatched to it.
//
// It carries the same reason a connected agent's MethodNotSupported maps to,
// because a caller can do nothing different about the two: in both cases this
// device cannot serve logs and the remedy is to upgrade its agent.
func statusCapabilityUnsupported(name, reported string) domain.Status {
	return domain.NewFailureStatus(http.StatusNotImplemented, ReasonCapabilityUnsupported,
		"device "+name+" reports agent version "+trim(reported)+
			", and device log retrieval requires 1.5 or later")
}
