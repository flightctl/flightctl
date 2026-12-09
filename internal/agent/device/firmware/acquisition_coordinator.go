package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/google/uuid"
)

const acquisitionAttemptPrefix = "acquisition-"

type acquisitionRenderClient interface {
	GetAcquisitionRender(context.Context, string, string, int64) (*api.Device, firmwaretransport.Binding, error)
}

// AcquisitionCoordinator reconciles the firmware-only prepare path. It returns
// a hold whenever there is an active acquisition target or retained attempt.
type AcquisitionCoordinator struct {
	name       string
	readiness  *ReadinessManager
	client     acquisitionRenderClient
	report     func() *api.FirmwareStatus
	fetcher    *Fetcher
	extractor  *Extractor
	retention  *Retention
	pullConfig dependency.PullConfigResolver
}

func NewAcquisitionCoordinator(name string, readiness *ReadinessManager, client acquisitionRenderClient, report func() *api.FirmwareStatus,
	fetcher *Fetcher, extractor *Extractor, retention *Retention, pullConfig dependency.PullConfigResolver) *AcquisitionCoordinator {
	return &AcquisitionCoordinator{name: name, readiness: readiness, client: client, report: report,
		fetcher: fetcher, extractor: extractor, retention: retention, pullConfig: pullConfig}
}

// Reconcile advances acquisition while leaving the normal lifecycle gate closed.
// Only fixed diagnostic messages are returned to the device status publisher.
func (c *AcquisitionCoordinator) Reconcile(ctx context.Context) (hold bool, message string) {
	active, err := c.activePin()
	if err != nil {
		return true, "AttemptStateUnavailable"
	}
	if active != nil {
		record, err := c.loadRecord(active.AttemptID)
		if err != nil || record.Pending != nil {
			return true, "AttemptStateUnavailable"
		}
		if record.Retired {
			if err := c.retention.Release(active.AttemptID); err != nil {
				return c.reconcileWithoutAdmission(ctx, active)
			}
			active = nil
		}
	}
	ready, report := c.currentAdmission(ctx)
	if ready == nil {
		return c.reconcileWithoutAdmission(ctx, active)
	}
	target, _, err := c.freshRender(ctx, report)
	if err != nil {
		return active != nil, "FirmwareAcquisitionHeld"
	}
	if target.Spec.Firmware == nil {
		return c.retireCanceledTarget(active)
	}
	input, err := identifyAcquisitionTarget(target, ready)
	if err != nil {
		return true, "UnqualifiedFirmwareTarget"
	}
	if active != nil && !input.matchesAttempt(active.AttemptID) {
		if err := c.retention.Release(active.AttemptID); err != nil {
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
		return true, "FirmwareAcquisitionHeld"
	case result.Kind == phaseFailed:
		return true, acquisitionFailureReason(result)
	default:
		return true, "FirmwareLifecycleUnavailable"
	}
}

func (c *AcquisitionCoordinator) reconcileWithoutAdmission(ctx context.Context, active *Pin) (bool, string) {
	if active == nil {
		return false, ""
	}
	// A read without readiness cannot deliver credentials. An explicit full
	// firmware-free render can still confirm cancellation on this boot.
	target, _, err := c.freshRender(ctx, nil)
	if err != nil {
		return true, "FirmwareAcquisitionHeld"
	}
	if target == nil || target.Spec == nil || target.Spec.Firmware != nil {
		return true, "FirmwareAcquisitionHeld"
	}
	return c.retireCanceledTarget(active)
}

func (c *AcquisitionCoordinator) retireCanceledTarget(active *Pin) (bool, string) {
	if active == nil || c.retention.Release(active.AttemptID) == nil {
		return false, ""
	}
	// A durable retirement marker makes the old pin non-executable even if
	// the workspace cleanup must wait for the quota volume to return.
	record, err := c.loadRecord(active.AttemptID)
	if err == nil && record.Retired {
		return false, ""
	}
	return true, "AttemptStateUnavailable"
}

func (c *AcquisitionCoordinator) currentAdmission(ctx context.Context) (*acquisitionReadiness, *api.FirmwareStatus) {
	if c.readiness.acquisition == nil {
		return nil, nil
	}
	host, err := c.readiness.readHost(ctx)
	if err != nil {
		return nil, nil
	}
	ready, report := c.readiness.assessAcquisition(ctx, host), c.report()
	if ready == nil || !ready.matchesReport(report) {
		return nil, nil
	}
	return ready, report
}

func (c *AcquisitionCoordinator) freshRender(ctx context.Context, report *api.FirmwareStatus) (*api.Device, firmwaretransport.Binding, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if report == nil {
		return c.client.GetAcquisitionRender(ctx, c.name, "", 0)
	}
	return c.client.GetAcquisitionRender(ctx, c.name, report.BootID, *report.ReportSequence)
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
		if err != nil || record.Retired {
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
		if json.Unmarshal(record.Accepted, &accepted) != nil {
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
	runner := &phaseRunner{retention: c.retention, approval: c.fetcher.receiver, executor: &executer.LinuxPhaseExecutor{},
		selfContainedCheckpoints: true, acquisitionWorkspace: ready.qualification.WorkspaceRoot, access: c.fetcher.settings.Load().access}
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
	return c.acquire(ctx, runner, invocation, record)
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

func (c *AcquisitionCoordinator) acquire(ctx context.Context, runner *phaseRunner, call phaseInvocation, record phaseRecord) (phaseResult, error) {
	ready, report := c.currentAdmission(ctx)
	if ready == nil || ready.binding.DescriptorDigest != call.binding.DescriptorDigest ||
		ready.qualification.WorkspaceRoot != runner.acquisitionWorkspace ||
		record.Dispatches >= call.dispatchCeiling || record.Checkpoint == nil || record.Acquisition == nil {
		return phaseResult{}, errors.New("firmware acquisition is held")
	}
	fresh, binding, err := c.freshRender(ctx, report)
	if err != nil {
		return phaseResult{}, err
	}
	target, err := identifyAcquisitionTarget(fresh, ready)
	if err != nil || !target.matchesAttempt(call.pin.AttemptID) {
		return phaseResult{}, ErrPinConflict
	}
	selected, err := selectedSourceBinding(binding, record.Acquisition.Repositories)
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

func selectedSourceBinding(candidates firmwaretransport.Binding, names []string) (firmwaretransport.Binding, error) {
	selected := firmwaretransport.Binding{APIVersion: firmwaretransport.Version}
	for _, candidate := range candidates.Sources {
		if _, ok := slices.BinarySearch(names, candidate.Repository); ok {
			selected.Sources = append(selected.Sources, candidate)
		}
	}
	if len(selected.Sources) != len(names) {
		return firmwaretransport.Binding{}, errors.New("selected firmware Repository is unavailable")
	}
	return selected, nil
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
