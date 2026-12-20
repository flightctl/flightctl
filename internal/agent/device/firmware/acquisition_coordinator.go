package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/google/uuid"
)

const acquisitionAttemptPrefix = "acquisition-"

// AcquisitionCoordinator reconciles the firmware-only prepare path. It returns
// a hold whenever there is an active acquisition target or retained attempt.
type AcquisitionCoordinator struct {
	readiness  *ReadinessManager
	report     func() *api.FirmwareStatus
	fetcher    *Fetcher
	extractor  *Extractor
	retention  *Retention
	pullConfig dependency.PullConfigResolver
	admission  func(context.Context) *acquisitionReadiness
	newRunner  func(*acquisitionReadiness) *phaseRunner
}

func NewAcquisitionCoordinator(readiness *ReadinessManager, report func() *api.FirmwareStatus,
	fetcher *Fetcher, extractor *Extractor, retention *Retention, pullConfig dependency.PullConfigResolver) *AcquisitionCoordinator {
	return &AcquisitionCoordinator{readiness: readiness, report: report,
		fetcher: fetcher, extractor: extractor, retention: retention, pullConfig: pullConfig}
}

func (c *AcquisitionCoordinator) warnf(format string, args ...any) {
	if c.retention != nil && c.retention.log != nil {
		c.retention.log.Warnf(format, args...)
	}
}

// Reconcile advances acquisition from the consumed desired spec while leaving
// the normal lifecycle gate closed. Only fixed diagnostic messages are returned
// to the device status publisher.
func (c *AcquisitionCoordinator) Reconcile(ctx context.Context, target *api.Device, downloadAdmitted bool) (hold bool, message string) {
	active, err := c.activePin()
	if err != nil {
		c.warnf("Firmware acquisition pins are unavailable: %v", err)
		return true, "AttemptStateUnavailable"
	}
	if active != nil {
		record, err := c.loadRecord(active.AttemptID)
		if err != nil {
			c.warnf("Firmware acquisition record %s is unavailable: %v", active.AttemptID, err)
			return true, "AttemptStateUnavailable"
		}
		if record.Pending != nil {
			return true, "AttemptStateUnavailable"
		}
		if record.Retired {
			if err := c.retention.Release(active.AttemptID); err != nil {
				c.warnf("Firmware acquisition retirement for %s is pending: %v", active.AttemptID, err)
				return c.reconcileWithoutAdmission(target, active)
			}
			active = nil
		}
	}
	// Nothing to acquire or retire means nothing to assess. Avoid the host
	// qualification checks on every spec-sync tick for non-firmware devices.
	if active == nil && (target == nil || target.Spec == nil || target.Spec.Firmware == nil) {
		return false, ""
	}
	if target != nil && target.Spec != nil && target.Spec.Firmware == nil {
		return c.retireCanceledTarget(active)
	}
	// Acquisition is download work. Do not assess the host or dispatch while
	// the download policy is closed. Cancellation and retirement above still
	// run, and an active attempt stays held so the queue does not consume its
	// retry budget.
	if !downloadAdmitted {
		if active == nil {
			return false, ""
		}
		return true, "FirmwareAcquisitionHeld"
	}
	ready := c.currentAdmission(ctx)
	if ready == nil {
		return c.reconcileWithoutAdmission(target, active)
	}
	if target == nil || target.Spec == nil {
		if active == nil {
			return false, ""
		}
		c.warnf("Firmware acquisition target is unavailable")
		return true, "FirmwareAcquisitionHeld"
	}
	input, err := identifyAcquisitionTarget(target, ready)
	if err != nil {
		c.warnf("Firmware acquisition target is unqualified: %v", err)
		return true, "UnqualifiedFirmwareTarget"
	}
	if active != nil && !input.matchesAttempt(active.AttemptID) {
		if err := c.retention.Release(active.AttemptID); err != nil {
			c.warnf("Firmware acquisition replacement for %s is pending: %v", active.AttemptID, err)
			return true, "AttemptStateUnavailable"
		}
		active = nil
	}
	if active != nil && active.WorkspaceDir != ready.qualification.WorkspaceRoot {
		return true, "AttemptStateUnavailable"
	}
	result, err := c.prepare(ctx, target, input, ready, active)
	switch {
	case errors.Is(err, errPhasePending), phaseOutcomeUncertain(err):
		return true, "AttemptStateUnavailable"
	case err != nil:
		attemptID := input.key
		if active != nil {
			attemptID = active.AttemptID
		}
		c.warnf("Firmware acquisition prepare for %s failed: %v", attemptID, err)
		return true, "FirmwareAcquisitionHeld"
	case result.Kind == phaseFailed:
		return true, acquisitionFailureReason(result)
	default:
		return true, "FirmwareLifecycleUnavailable"
	}
}

func (c *AcquisitionCoordinator) reconcileWithoutAdmission(target *api.Device, active *Pin) (bool, string) {
	if active == nil {
		return false, ""
	}
	// The consumed desired spec can confirm cancellation on this boot.
	if target == nil || target.Spec == nil {
		c.warnf("Firmware acquisition cancellation target is unavailable")
		return true, "FirmwareAcquisitionHeld"
	}
	if target.Spec.Firmware != nil {
		return true, "FirmwareAcquisitionHeld"
	}
	return c.retireCanceledTarget(active)
}

func (c *AcquisitionCoordinator) retireCanceledTarget(active *Pin) (bool, string) {
	if active == nil {
		return false, ""
	}
	releaseErr := c.retention.Release(active.AttemptID)
	if releaseErr == nil {
		return false, ""
	}
	c.warnf("Firmware acquisition retirement for %s is pending: %v", active.AttemptID, releaseErr)
	// A durable retirement marker makes the old pin non-executable even if
	// the workspace cleanup must wait for the quota volume to return.
	record, err := c.loadRecord(active.AttemptID)
	if err == nil && record.Retired {
		return false, ""
	}
	if err != nil {
		c.warnf("Firmware acquisition retirement record %s is unavailable: %v", active.AttemptID, err)
	}
	return true, "AttemptStateUnavailable"
}

func (c *AcquisitionCoordinator) currentAdmission(ctx context.Context) *acquisitionReadiness {
	if c.admission != nil {
		return c.admission(ctx)
	}
	if c.readiness.acquisition == nil {
		return nil
	}
	host, err := c.readiness.readHost(ctx)
	if err != nil {
		c.warnf("Firmware acquisition host observation failed: %v", err)
		return nil
	}
	ready, report := c.readiness.assessAcquisition(ctx, host), c.report()
	if ready == nil || !ready.matchesReport(report) {
		return nil
	}
	return ready
}

func (c *AcquisitionCoordinator) activePin() (*Pin, error) {
	pins, err := c.retention.Pins()
	if err != nil {
		return nil, err
	}
	var active *Pin
	for _, pin := range pins {
		if pin.Role == PinRoleActive && strings.HasPrefix(pin.AttemptID, acquisitionAttemptPrefix) {
			if active != nil {
				return nil, errors.New("multiple firmware acquisition attempts")
			}
			value := pin
			active = &value
		}
	}
	return active, nil
}

type acquisitionTarget struct {
	key          string
	config       []byte
	intentDigest string
}

func (target acquisitionTarget) matchesAttempt(attemptID string) bool {
	return strings.HasPrefix(attemptID, target.key+"-")
}

func identifyAcquisitionTarget(target *api.Device, ready *acquisitionReadiness) (acquisitionTarget, error) {
	if target == nil || target.Spec == nil {
		return acquisitionTarget{}, errors.New("firmware acquisition target is unavailable")
	}
	firmware := target.Spec.Firmware
	if firmware == nil || firmware.Updater.Name != ready.descriptor.Name ||
		firmware.Updater.Version != ready.descriptor.Version || len(firmware.Validate(false)) != 0 {
		return acquisitionTarget{}, errors.New("firmware acquisition target does not match qualification")
	}
	cfg, err := json.Marshal(firmware.Updater.Config)
	if err != nil || int64(len(cfg)) > ready.descriptor.Limits.MaxRequestBytes {
		return acquisitionTarget{}, errors.New("firmware acquisition config is unavailable")
	}
	intent, err := orinSelectionIntent(*firmware)
	if err != nil || int64(len(intent)) > ready.descriptor.Limits.MaxRequestBytes {
		return acquisitionTarget{}, errors.New("firmware acquisition intent is unavailable")
	}
	intentDigest := policy.Hash(intent)
	retry := int64(0)
	if firmware.RetryGeneration != nil {
		retry = *firmware.RetryGeneration
	}
	digest := policy.Hash([]byte(ready.binding.DescriptorDigest + policy.Hash(cfg) + intentDigest + strconv.FormatInt(retry, 10)))
	return acquisitionTarget{key: acquisitionAttemptPrefix + strings.TrimPrefix(digest, "sha256:"), config: cfg, intentDigest: intentDigest}, nil
}

func (c *AcquisitionCoordinator) prepare(ctx context.Context, target *api.Device, input acquisitionTarget, ready *acquisitionReadiness, active *Pin) (phaseResult, error) {
	var record phaseRecord
	var attemptID string
	if active == nil {
		attemptID = input.key + "-" + uuid.NewString()
	} else {
		attemptID = active.AttemptID
		var err error
		record, err = c.loadRecord(attemptID)
		if err != nil {
			c.warnf("Firmware acquisition record %s is unavailable: %v", attemptID, err)
			return phaseResult{}, errPhaseDurabilityUncertain
		}
		if record.Retired {
			return phaseResult{}, errPhaseDurabilityUncertain
		}
		if record.Pending != nil {
			return phaseResult{}, errPhasePending
		}
	}
	if record.Acquisition != nil && record.Acquisition.Complete {
		return phaseResult{Kind: phaseCheckpointResult}, nil
	}
	if record.Dispatches > 0 {
		var accepted phaseResult
		if err := json.Unmarshal(record.Accepted, &accepted); err != nil {
			c.warnf("Firmware acquisition accepted result for %s cannot be decoded: %v", attemptID, err)
			return phaseResult{}, errPhaseDurabilityUncertain
		}
		if record.Acquisition == nil || (accepted.Kind == phaseFailed && !canRetryAcquisition(record, accepted, time.Now())) {
			return accepted, nil
		}
	}
	pin, err := c.pinPayload(ctx, target, ready, attemptID, active)
	if err != nil {
		return phaseResult{}, err
	}
	d := ready.descriptor
	invocation := newAcquisitionInvocation(pin, input, ready.binding, d, record)
	runner := c.phaseRunner(ready)
	if record.Acquisition == nil {
		result, err := selectAcquisition(ctx, runner, invocation, *target.Spec.Firmware, ready.qualification, d)
		if err != nil || result.Kind != phaseCheckpointResult || len(result.RequestedRepositories) == 0 {
			return result, err
		}
		record, err = c.loadRecord(attemptID)
		if err != nil {
			return phaseResult{}, err
		}
		invocation = newAcquisitionInvocation(pin, input, ready.binding, d, record)
	}
	return c.acquire(ctx, runner, invocation, record, target)
}

func (c *AcquisitionCoordinator) phaseRunner(ready *acquisitionReadiness) *phaseRunner {
	if c.newRunner != nil {
		return c.newRunner(ready)
	}
	return &phaseRunner{retention: c.retention, approval: c.fetcher.receiver, executor: linuxPhaseExecutor{},
		rw: c.retention.rw, qualifiedLauncherDigest: ready.qualification.LauncherDigest,
		selfContainedCheckpoints: true, acquisitionWorkspace: ready.qualification.WorkspaceRoot, access: c.fetcher.settings.Load().access}
}

func canRetryAcquisition(record phaseRecord, accepted phaseResult, now time.Time) bool {
	if acquisitionFailureReason(accepted) != "ArtifactUnavailable" {
		return false
	}
	delay := min(time.Minute, 5*time.Second<<min(4, max(0, record.Dispatches-2)))
	return !now.Before(record.Acquisition.LastResultAt.Add(delay))
}

func (c *AcquisitionCoordinator) pinPayload(ctx context.Context, target *api.Device, ready *acquisitionReadiness, attemptID string, active *Pin) (Pin, error) {
	if active != nil {
		return *active, nil
	}
	c.pullConfig.BeforeUpdate(target.Spec)
	defer c.pullConfig.Cleanup()
	pkg, err := c.fetcher.Fetch(ctx, ready.descriptor.Name, ready.descriptor.Version)
	if err != nil {
		return Pin{}, err
	}
	if pkg.DescriptorDigest != ready.binding.DescriptorDigest {
		return Pin{}, ErrPinConflict
	}
	payload, err := c.extractor.Extract(ctx, pkg)
	if err != nil {
		return Pin{}, err
	}
	defer c.retention.ReleaseLease(payload)
	pin := payload.Pin(attemptID, PinRoleActive)
	pin.WorkspaceDir = ready.qualification.WorkspaceRoot
	return pin.identity(), c.retention.Pin(pin)
}

func (c *AcquisitionCoordinator) loadRecord(attemptID string) (phaseRecord, error) {
	cache, err := c.retention.openCache(false)
	if err != nil {
		return phaseRecord{}, err
	}
	// Read-only cache anchor; the record bytes are already read, so a close
	// error cannot change the outcome.
	defer cache.Close()
	if cache.firmware == nil {
		return phaseRecord{}, nil
	}
	return (phaseRecordStore{dir: cache.firmware, attemptID: attemptID}).load()
}

func newAcquisitionInvocation(pin Pin, target acquisitionTarget, binding policy.Binding, d *policy.ReleaseDescriptor, record phaseRecord) phaseInvocation {
	return phaseInvocation{pin: pin, binding: binding, attempts: max(1, record.Dispatches), dispatchCeiling: 1 + d.Limits.MaxAttempts, request: phaseRequest{
		Config: target.config,
		Identity: phaseIdentity{Protocol: d.Protocol, Action: phasePrepare, AttemptID: pin.AttemptID,
			CallID: phaseCallID(record.Dispatches + 1), Cycle: 1, Name: d.Name, Version: d.Version,
			DescriptorDigest: binding.DescriptorDigest, PackageDigest: pin.PackageDigest, ManifestDigest: pin.ManifestDigest,
			ConfigDigest: policy.Hash(target.config), IntentDigest: target.intentDigest,
			Schemas: ManifestSchemas{Config: d.Schemas.Config.Digest, Request: d.Schemas.Request.Digest, Result: d.Schemas.Result.Digest,
				Observation: d.Schemas.Observation.Digest, Checkpoint: d.Schemas.Checkpoint.Digest}},
	}}
}

func (q acquisitionQualification) ReadFirmwareEvidence(context.Context, int64) (json.RawMessage, error) {
	return q.Evidence, nil
}

func selectAcquisition(ctx context.Context, runner *phaseRunner, call phaseInvocation, target api.FirmwareSpec, probe orinEvidenceProbe, d *policy.ReleaseDescriptor) (phaseResult, error) {
	call.request.Identity.AcquisitionSelection = true
	if err := pinEffectiveGrant(runner, d, &call); err != nil {
		return phaseResult{}, err
	}
	call, err := attachOrinSelectionInput(ctx, call, target, probe, d.Limits.MaxRequestBytes)
	if err != nil {
		return phaseResult{}, err
	}
	return runner.runPhase(ctx, call)
}

func (c *AcquisitionCoordinator) acquire(ctx context.Context, runner *phaseRunner, call phaseInvocation, record phaseRecord, target *api.Device) (phaseResult, error) {
	ready := c.currentAdmission(ctx)
	if ready == nil || ready.binding.DescriptorDigest != call.binding.DescriptorDigest ||
		ready.qualification.WorkspaceRoot != runner.acquisitionWorkspace ||
		record.Dispatches >= call.dispatchCeiling || record.Checkpoint == nil || record.Acquisition == nil {
		return phaseResult{}, errors.New("firmware acquisition is held")
	}
	selected, err := firmwaretransport.SelectedBinding(target, record.Acquisition.Repositories, ready.binding.DescriptorDigest)
	if err != nil {
		return phaseResult{}, err
	}
	digest, err := firmwaretransport.IdentityDigest(selected)
	if err != nil {
		return phaseResult{}, err
	}
	call.source = &phaseSource{binding: &selected}
	call.request.Checkpoint = record.Checkpoint
	id := &call.request.Identity
	id.CheckpointFormat, id.CheckpointDigest, id.CheckpointRevision = record.Checkpoint.Format, record.Checkpoint.Digest, record.Checkpoint.Revision
	id.SelectionInputDigest, id.SourceIdentityDigest = record.Acquisition.SelectionInputDigest, digest
	runner.access = c.fetcher.settings.Load().access
	if err := pinEffectiveGrant(runner, ready.descriptor, &call); err != nil {
		return phaseResult{}, err
	}
	return runner.runPhase(ctx, call)
}

func pinEffectiveGrant(runner *phaseRunner, d *policy.ReleaseDescriptor, call *phaseInvocation) error {
	grant, err := runner.invocationGrant(d, *call)
	if err != nil {
		return err
	}
	wire, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	call.request.Identity.GrantDigest = policy.Hash(wire)
	return nil
}

func acquisitionFailureReason(result phaseResult) string {
	var evidence struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(result.Evidence, &evidence) == nil {
		switch evidence.Reason {
		case "ArtifactUnavailable", "SourceRejected", "ResourceLimitExceeded", "ArtifactDigestMismatch",
			"InvalidVersionConstraints", "NoCompatibleArtifact", "AmbiguousArtifact", "EvidenceUnavailable", "AttemptStateUnavailable":
			return evidence.Reason
		}
	}
	return "FirmwareNotSupported"
}
