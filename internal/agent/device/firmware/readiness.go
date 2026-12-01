package firmware

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"golang.org/x/sys/unix"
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
	arch     string
	evidence func(context.Context) qualificationEvidence
}

// NewReadinessManager starts with no production-qualified platform profiles.
func NewReadinessManager(readHost func(context.Context) (systeminfo.FirmwareHostInfo, error)) *ReadinessManager {
	return &ReadinessManager{readHost: readHost, arch: runtime.GOARCH}
}

// Assess reports readiness without consulting desired state or fetching code.
func (m *ReadinessManager) Assess(ctx context.Context) Readiness {
	host, err := m.readHost(ctx)
	result := Readiness{BootID: host.BootID, ObservedAt: time.Now().UTC(), Reason: "EvidenceUnavailable"}
	if host.BootID != "" && (m.arch == "amd64" || m.arch == "386") {
		result.State, result.Reason = ReadinessUnsupported, "UnsupportedArchitecture"
		result.Support = &api.FirmwareSupportStatus{ApiVersion: 1, Reason: &result.Reason, Updaters: []api.FirmwareSupportedUpdater{}}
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

// Status projects the current readiness without replacing attempt or component observations.
func (m *ReadinessManager) Status(ctx context.Context, deviceStatus *api.DeviceStatus, _ ...status.CollectorOpt) error {
	readiness := m.Assess(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if readiness.BootID == "" {
		return nil
	}
	// Keep status deduplication effective when the readiness observation repeats.
	previous := deviceStatus.Firmware
	readinessOnly := previous == nil || (previous.Attempt == nil && len(previous.Components) == 0)
	if previous != nil && previous.BootID == readiness.BootID && !previous.ObservedAt.IsZero() &&
		previous.Components != nil && previous.ReadinessOnly != nil && *previous.ReadinessOnly == readinessOnly &&
		previous.ObservedBootTimeNs != nil && reflect.DeepEqual(previous.Support, readiness.Support) {
		return nil
	}
	firmwareStatus := api.FirmwareStatus{Components: []api.FirmwareComponentStatus{}}
	if deviceStatus.Firmware != nil {
		firmwareStatus = *deviceStatus.Firmware
		if firmwareStatus.Components == nil {
			firmwareStatus.Components = []api.FirmwareComponentStatus{}
		}
	}
	firmwareStatus.BootID = readiness.BootID
	firmwareStatus.ObservedAt = readiness.ObservedAt
	firmwareStatus.Support = readiness.Support
	firmwareStatus.ReadinessOnly = &readinessOnly
	var bootTime unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &bootTime); err != nil {
		return fmt.Errorf("read firmware observation boot time: %w", err)
	}
	bootTimeNs := bootTime.Nano()
	firmwareStatus.ObservedBootTimeNs = &bootTimeNs
	deviceStatus.Firmware = &firmwareStatus
	return nil
}

// CheckAdmission holds firmware work until the current host and workflow can admit the target.
func (m *ReadinessManager) CheckAdmission(ctx context.Context, target *api.FirmwareSpec) error {
	readiness := m.Assess(ctx)
	reason := readiness.Reason
	if readiness.State == ReadinessSupported {
		reason = "FirmwareLifecycleUnavailable"
		if target != nil && (target.Profile != *readiness.Support.Profile ||
			!slices.ContainsFunc(readiness.Support.Updaters, func(updater api.FirmwareSupportedUpdater) bool {
				return updater.Name == target.Updater.Name && updater.Version == target.Updater.Version
			})) {
			reason = "UnqualifiedFirmwareTarget"
		}
	}
	return fmt.Errorf("%w: %s", deviceerrors.ErrFirmwareAdmissionHeld, reason)
}
