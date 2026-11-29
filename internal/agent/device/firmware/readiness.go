package firmware

import (
	"context"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
)

type ReadinessState uint8

const (
	ReadinessUnknown ReadinessState = iota
	ReadinessUnsupported
	ReadinessSupported
)

// Readiness records eligibility for a host observation.
type Readiness struct {
	State      ReadinessState
	Reason     string
	BootID     string
	ObservedAt time.Time
	Support    *api.FirmwareSupportStatus
}

// ReadinessManager evaluates host facts against qualified platform profiles.
type ReadinessManager struct {
	readHost func(context.Context) (systeminfo.FirmwareHostInfo, error)
	profiles []qualificationProfile
	evidence func(context.Context) qualificationEvidence
}

// NewReadinessManager starts with no production-qualified platform profiles.
func NewReadinessManager(readHost func(context.Context) (systeminfo.FirmwareHostInfo, error)) *ReadinessManager {
	return &ReadinessManager{readHost: readHost}
}

// Assess reports readiness without consulting desired state or fetching code.
func (m *ReadinessManager) Assess(ctx context.Context) Readiness {
	host, err := m.readHost(ctx)
	result := Readiness{BootID: host.BootID, ObservedAt: time.Now().UTC(), Reason: "EvidenceUnavailable"}
	if err != nil || host.BootID == "" || host.Carrier == "" || host.SKU == "" ||
		host.OSID == "" || host.OSVersion == "" || host.KernelRelease == "" || host.FirmwareBuild == "" {
		return result
	}
	var evidence qualificationEvidence
	if len(m.profiles) != 0 && m.evidence != nil {
		evidence = m.evidence(ctx)
	}
	var boardSeen, boardMatched bool
	for _, profile := range m.profiles {
		if !profile.matchesBoard(host) {
			continue
		}
		boardSeen = true
		if profile.host.Carrier != host.Carrier || profile.host.SKU != host.SKU {
			continue
		}
		boardMatched = true
		updater, approved := profile.approvedUpdater(evidence)
		if !approved || !profile.qualified(host, evidence) {
			continue
		}
		if result.Support != nil {
			return Readiness{BootID: host.BootID, ObservedAt: result.ObservedAt, Reason: "EvidenceUnavailable"}
		}
		result.Support = &api.FirmwareSupportStatus{
			ApiVersion: 1, Supported: true, Profile: &profile.name, ProfileRevision: &profile.revision,
			Updaters: []api.FirmwareSupportedUpdater{updater},
		}
	}
	if result.Support != nil {
		result.State, result.Reason = ReadinessSupported, ""
		return result
	}
	if (boardMatched && evidence.bootID != host.BootID) ||
		(!boardMatched && (boardSeen || len(host.BoardCompatible) == 0)) {
		return result
	}
	result.State, result.Reason = ReadinessUnsupported, "QualificationIncomplete"
	result.Support = &api.FirmwareSupportStatus{ApiVersion: 1, Reason: &result.Reason, Updaters: []api.FirmwareSupportedUpdater{}}
	return result
}
