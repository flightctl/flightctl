package firmware

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"

	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/flightctl/flightctl/internal/domain"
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
	Support    *domain.FirmwareSupportStatus
}

// ReadinessManager evaluates host facts against qualified platform profiles.
type ReadinessManager struct {
	readHost func(context.Context) (systeminfo.FirmwareHostInfo, error)
	profiles []qualificationProfile
	arch     string
	evidence func(context.Context) qualificationEvidence
	rw       fileio.ReadWriter
	statusMu sync.Mutex
}

// NewReadinessManager starts with no production-qualified platform profiles.
func NewReadinessManager(readHost func(context.Context) (systeminfo.FirmwareHostInfo, error), rw fileio.ReadWriter, _ string) *ReadinessManager {
	return &ReadinessManager{readHost: readHost, arch: runtime.GOARCH, rw: rw}
}

// Assess reports readiness without consulting desired state or fetching code.
func (m *ReadinessManager) Assess(ctx context.Context) Readiness {
	host, err := m.readHost(ctx)
	result := Readiness{BootID: host.BootID, ObservedAt: time.Now().UTC(), Reason: "EvidenceUnavailable"}
	if host.BootID != "" && (m.arch == "amd64" || m.arch == "386") {
		result.State, result.Reason = ReadinessUnsupported, "UnsupportedArchitecture"
		result.Support = &domain.FirmwareSupportStatus{ApiVersion: 1, Reason: &result.Reason, Updaters: []domain.FirmwareSupportedUpdater{}}
		return result
	}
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
		result.Support = &domain.FirmwareSupportStatus{
			ApiVersion: 1, Supported: true, Profile: &profile.name, ProfileRevision: &profile.revision,
			Updaters: []domain.FirmwareSupportedUpdater{updater},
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
	result.Support = &domain.FirmwareSupportStatus{ApiVersion: 1, Reason: &result.Reason, Updaters: []domain.FirmwareSupportedUpdater{}}
	return result
}

// Status projects the current readiness without replacing attempt or component observations.
func (m *ReadinessManager) Status(ctx context.Context, deviceStatus *domain.DeviceStatus, _ ...status.CollectorOpt) error {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	readiness := m.Assess(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if readiness.BootID == "" {
		return nil
	}
	// Keep status deduplication effective when the readiness observation repeats.
	previous := deviceStatus.Firmware
	if previous != nil && previous.BootID == readiness.BootID && !previous.ObservedAt.IsZero() &&
		previous.Components != nil && reflect.DeepEqual(previous.Support, readiness.Support) {
		return nil
	}
	firmwareStatus := domain.FirmwareStatus{Components: []domain.FirmwareComponentStatus{}}
	if deviceStatus.Firmware != nil {
		firmwareStatus = *deviceStatus.Firmware
		if firmwareStatus.Components == nil {
			firmwareStatus.Components = []domain.FirmwareComponentStatus{}
		}
	}
	firmwareStatus.BootID = readiness.BootID
	firmwareStatus.ObservedAt = readiness.ObservedAt
	firmwareStatus.ObservedBootTimeNs = nil
	firmwareStatus.Support = readiness.Support
	deviceStatus.Firmware = &firmwareStatus
	return nil
}

// CheckAdmission holds firmware work until the current host and workflow can admit the target.
func (m *ReadinessManager) CheckAdmission(ctx context.Context, target *domain.FirmwareSpec) error {
	readiness := m.Assess(ctx)
	reason := readiness.Reason
	if readiness.State == ReadinessSupported {
		reason = "FirmwareLifecycleUnavailable"
		if target != nil && !slices.ContainsFunc(readiness.Support.Updaters, func(updater domain.FirmwareSupportedUpdater) bool {
			return updater.Name == target.Updater.Name && updater.Version == target.Updater.Version
		}) {
			reason = "UnqualifiedFirmwareTarget"
		}
	}
	return fmt.Errorf("%w: %s", deviceerrors.ErrFirmwareAdmissionHeld, reason)
}
