package firmware

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/flightctl/flightctl/pkg/log"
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
	readHost        func(context.Context) (systeminfo.FirmwareHostInfo, error)
	profiles        []qualificationProfile
	arch            string
	evidence        func(context.Context) qualificationEvidence
	rw              fileio.ReadWriter
	sequencePath    string
	recoverSequence func(context.Context, Readiness) (int64, error)
	statusMu        sync.Mutex
	acquisition     *acquisitionHostCheck
	log             *log.PrefixLogger
}

// NewReadinessManager starts with no production-qualified platform profiles.
func NewReadinessManager(readHost func(context.Context) (systeminfo.FirmwareHostInfo, error), rw fileio.ReadWriter, dataDir string) *ReadinessManager {
	return &ReadinessManager{readHost: readHost, arch: runtime.GOARCH, rw: rw,
		sequencePath: filepath.Join(dataDir, "firmware", "report-sequence")}
}

// ConfigureLogging connects readiness fail-closed diagnostics to the agent log.
func (m *ReadinessManager) ConfigureLogging(logger *log.PrefixLogger) {
	m.log = logger
}

func (m *ReadinessManager) warnf(format string, args ...any) {
	if m.log != nil {
		m.log.Warnf(format, args...)
	}
}

// ConfigureReportRecovery connects the exporter to the enrolled device's status endpoint.
func (m *ReadinessManager) ConfigureReportRecovery(deviceName string, client firmwareStatusPatcher) {
	m.recoverSequence = func(ctx context.Context, readiness Readiness) (int64, error) {
		return recoverFirmwareReportSequence(ctx, deviceName, client, readiness, m.persistReportSequence)
	}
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
	if acquisition := m.assessAcquisition(ctx, host); acquisition != nil {
		result.State, result.Reason = ReadinessUnsupported, "FirmwareLifecycleUnavailable"
		result.Support = acquisition.support()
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
func (m *ReadinessManager) Status(ctx context.Context, deviceStatus *api.DeviceStatus, options ...status.CollectorOpt) error {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	var opts status.CollectorOpts
	for _, option := range options {
		option(&opts)
	}
	readiness := m.Assess(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if readiness.BootID == "" {
		return nil
	}
	// Keep status deduplication effective when the readiness observation repeats.
	previous := deviceStatus.Firmware
	if !opts.RecoverFirmwareSequence && previous != nil && previous.BootID == readiness.BootID && !previous.ObservedAt.IsZero() &&
		previous.Components != nil &&
		previous.ReportSequence != nil && reflect.DeepEqual(previous.Support, readiness.Support) {
		return nil
	}
	firmwareStatus := api.FirmwareStatus{Components: []api.FirmwareComponentStatus{}}
	if deviceStatus.Firmware != nil {
		firmwareStatus = *deviceStatus.Firmware
		if firmwareStatus.Components == nil {
			firmwareStatus.Components = []api.FirmwareComponentStatus{}
		}
	}
	sequence, recovered, err := m.nextReportSequence(ctx, readiness, opts.RecoverFirmwareSequence)
	if err != nil {
		return fmt.Errorf("%w: %w", status.ErrFirmwareReportUnavailable, err)
	}
	if recovered {
		readiness = m.Assess(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if readiness.BootID == "" {
			return fmt.Errorf("%w: missing boot identity after sequence recovery", status.ErrFirmwareReportUnavailable)
		}
	}
	firmwareStatus.BootID = readiness.BootID
	firmwareStatus.ObservedAt = readiness.ObservedAt
	firmwareStatus.ObservedBootTimeNs = nil
	firmwareStatus.Support = readiness.Support
	firmwareStatus.ReportSequence = &sequence
	deviceStatus.Firmware = &firmwareStatus
	return nil
}

// nextReportSequence reserves the number before the report can be sent.
func (m *ReadinessManager) nextReportSequence(ctx context.Context, readiness Readiness, forceRecovery bool) (int64, bool, error) {
	var previous int64
	data, err := m.rw.ReadFileLimited(m.sequencePath, 19)
	switch {
	case err == nil:
		previous, err = strconv.ParseInt(string(data), 10, 64)
		if err != nil || previous < -maxFirmwareReportSequence || previous > maxFirmwareReportSequence {
			return 0, false, fmt.Errorf("invalid firmware report sequence")
		}
	case !errors.Is(err, fs.ErrNotExist):
		return 0, false, fmt.Errorf("read firmware report sequence: %w", err)
	}
	recoverRange := forceRecovery || previous <= 0 || previous%firmwareReportSequenceRange == firmwareReportSequenceRange-1
	if recoverRange {
		if m.recoverSequence == nil {
			return 0, false, fmt.Errorf("firmware report recovery unavailable")
		}
		previous, err = m.recoverSequence(ctx, readiness)
		if err != nil {
			return 0, false, err
		}
	}
	next := previous + 1
	return next, recoverRange, m.persistReportSequence(next)
}

func (m *ReadinessManager) persistReportSequence(sequence int64) error {
	if err := m.rw.WriteFileDurable(m.sequencePath, strconv.AppendInt(nil, sequence, 10), 0o700, 0o600); err != nil {
		return fmt.Errorf("persist firmware report sequence: %w", err)
	}
	return nil
}

// CheckAdmission holds firmware work until the current host and workflow can admit the target.
func (m *ReadinessManager) CheckAdmission(ctx context.Context, target *api.FirmwareSpec) error {
	readiness := m.Assess(ctx)
	reason := readiness.Reason
	if readiness.State == ReadinessSupported {
		reason = "FirmwareLifecycleUnavailable"
		if target != nil && !slices.ContainsFunc(readiness.Support.Updaters, func(updater api.FirmwareSupportedUpdater) bool {
			return updater.Name == target.Updater.Name && updater.Version == target.Updater.Version
		}) {
			reason = "UnqualifiedFirmwareTarget"
		}
	}
	return fmt.Errorf("%w: %s", deviceerrors.ErrFirmwareAdmissionHeld, reason)
}
