package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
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
		d := ready.descriptor
		authState := ClassifyAuthState(&record, d.AuthenticationContinuation)
		switch authState {
		case AuthDispatchNotReady:
			// Selection-only rev1 or acquisition incomplete — return hold.
			return phaseResult{Kind: phaseCheckpointResult}, nil
		case AuthDispatchEligible:
			// Load authentication qualification from root-owned local record.
			// The coordinator reads current host identity independently.
			host, err := c.readiness.readHost(ctx)
			if err != nil {
				return phaseResult{}, trustError("cannot read host identity for authentication")
			}
			qualInput, err := buildAuthQualificationInput(c.readiness.rw, ready, host, record, d)
			if err != nil {
				return phaseResult{}, err
			}
			qualResult, err := LoadAuthQualification(c.readiness.rw, qualInput)
			if err != nil {
				// Typed trust hold — no dispatch with incomplete evidence.
				return phaseResult{}, err
			}
			// Auth dispatch requires an existing active pin.
			if active == nil {
				return phaseResult{}, errors.New("auth dispatch requires an active attempt")
			}
			authPin, err := c.pinPayload(ctx, target, ready, attemptID, active)
			if err != nil {
				return phaseResult{}, err
			}
			return c.dispatchAuthentication(ctx, ready, record, authPin, input, qualResult, qualInput)
		case AuthDispatchPending:
			return phaseResult{}, errPhasePending
		case AuthDispatchComplete:
			// Rev3 accepted — not Prepared; return hold for downstream.
			return phaseResult{Kind: phaseCheckpointResult}, nil
		case AuthDispatchFailed:
			// Terminal auth failure — surface the accepted failure.
			var accepted phaseResult
			if json.Unmarshal(record.Accepted, &accepted) == nil && accepted.Kind == phaseFailed {
				return accepted, nil
			}
			return phaseResult{}, errors.New("authentication failed terminally")
		}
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
	// Legacy acquisition ceiling: 1 selection + MaxAttempts acquisitions.
	// The auth-reserved slot (2+MaxAttempts) is checked separately at the
	// actual auth invocation point, not here.
	ceiling := 1 + int(d.Limits.MaxAttempts)
	return phaseInvocation{pin: pin, binding: binding, attempts: max(1, record.Dispatches), dispatchCeiling: int64(ceiling), request: phaseRequest{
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

// buildAuthQualificationInput assembles the independently observed platform
// state and selected target context from the coordinator's available sources.
// FMP role comes from the qualification record (provisioned by the
// administrator). Verifier identity requires runner observation at launcher
// time — not available at the coordinator layer. The coordinator holds
// fail-closed until a qualified verifier identity is available.
func buildAuthQualificationInput(rw fileio.ReadWriter, ready *acquisitionReadiness, host systeminfo.FirmwareHostInfo, record phaseRecord, d *policy.ReleaseDescriptor) (AuthQualificationInput, error) {
	profile := ready.qualification.Profile
	if profile == "" {
		return AuthQualificationInput{}, trustError("no qualification profile for authentication")
	}

	selected := deriveSelectedArtifacts(record)
	if len(selected) == 0 {
		return AuthQualificationInput{}, trustError("no selected artifacts for authentication")
	}

	// Pre-read the qualification record to extract target mappings and FMP
	// role. This lightweight read uses the same provenance checks as the
	// full LoadAuthQualification, but only extracts the mapping and role.
	targets, fmpRole, err := PreReadQualifiedTargets(rw, host.BootID, DefaultMaxQualificationRecordBytes, selected)
	if err != nil {
		return AuthQualificationInput{}, err
	}

	// Observe verifier identity from trusted host runtime members.
	verifierID, err := ObserveVerifierIdentity(rw, VerifierModeEDK2FmpPKCS7V1)
	if err != nil {
		return AuthQualificationInput{}, err
	}

	return AuthQualificationInput{
		Profile:          profile,
		CurrentBootID:    host.BootID,
		Observed:         ObserveInstalledIdentity(host),
		VerifierIdentity: verifierID,
		ExpectedRole:     fmpRole,
		SelectedTargets:  targets,
		RecordLimit:      DefaultMaxQualificationRecordBytes,
	}, nil
}

// dispatchAuthentication builds the auth expectation, saves it durably, and
// dispatches the authenticated offline operation through the phase runner.
// Called when ClassifyAuthState returns AuthDispatchEligible with a valid
// qualification result.
func (c *AcquisitionCoordinator) dispatchAuthentication(
	ctx context.Context,
	ready *acquisitionReadiness,
	record phaseRecord,
	pin Pin,
	input acquisitionTarget,
	qualResult *AuthQualificationResult,
	qualInput AuthQualificationInput,
) (phaseResult, error) {
	d := ready.descriptor

	// Derive expected payload set from selected artifacts and qualification targets.
	selected := deriveSelectedArtifacts(record)
	if len(selected) == 0 {
		return phaseResult{}, trustError("no selected artifacts for auth dispatch")
	}

	expectedDigests, err := buildExpectedDigests(selected, qualInput.SelectedTargets)
	if err != nil {
		return phaseResult{}, err
	}

	// Derive selection and checkpoint digests from the durable record.
	selectionDigest := ""
	if record.Selected != nil {
		selectionDigest = record.Selected.SelectionDigest
	}
	if selectionDigest == "" {
		return phaseResult{}, trustError("no selection digest for auth dispatch")
	}
	if record.Checkpoint == nil || record.Checkpoint.Digest == "" {
		return phaseResult{}, trustError("no rev2 checkpoint digest for auth dispatch")
	}

	// Compute auth ceiling.
	ceiling, err := AuthDispatchCeiling(int(d.Limits.MaxAttempts), true)
	if err != nil {
		return phaseResult{}, err
	}

	callID := phaseCallID(record.Dispatches + 1)

	// Build auth input manifest for the native verifier.
	manifest, err := buildAuthInputManifest(qualResult, qualInput, selected, record, pin.AttemptID, selectionDigest)
	if err != nil {
		return phaseResult{}, err
	}

	// Fail closed if any capsule-contained overlay lacks a complete qualified
	// binding. Format, MemberPath and ExpectedDigest must all be non-empty
	// from the independently provisioned qualification record. No production
	// qualified NVIDIA overlay parser exists yet, so any requirement with
	// incomplete binding holds with TrustPrerequisiteMissing.
	for _, ov := range manifest.OverlayRequirements {
		if ov.Format == "" || ov.MemberPath == "" || ov.ExpectedDigest == "" {
			return phaseResult{}, trustError("capsule-contained overlay " + ov.Name + " has incomplete qualified locator binding")
		}
	}

	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return phaseResult{}, fmt.Errorf("marshal auth input manifest: %w", err)
	}
	authInputDigest := policy.Hash(manifestBytes)

	// Build auth expectation.
	exp := &AuthExpectation{
		Version:         authExpectationVersion,
		Format:          record.Checkpoint.Format,
		Rev2Digest:      record.Checkpoint.Digest,
		SelectionDigest: selectionDigest,
		AttemptBinding:  pin.AttemptID,
		CallID:          callID,
		AuthInputDigest: authInputDigest,
		ExpectedDigests: expectedDigests,
		AdmittedPlatform: &admittedPlatform{
			InstalledBuild:      manifest.InstalledBuild,
			BoardEvidence:       manifest.BoardEvidence,
			BoardCompatible:     append([]string{}, manifest.BoardCompatible...),
			Carrier:             manifest.Carrier,
			SKU:                 manifest.SKU,
			VerifierIdentity:    manifest.VerifierIdentity,
			Mode:                manifest.Mode,
			QualificationDigest: manifest.QualificationDigest,
			TrustFingerprint:    manifest.TrustFingerprint,
		},
	}
	// Persist independently approved overlay bindings from the qualified manifest.
	if len(manifest.OverlayRequirements) > 0 {
		overlays := make([]ExpectedOverlayBinding, len(manifest.OverlayRequirements))
		for i, ov := range manifest.OverlayRequirements {
			overlays[i] = ExpectedOverlayBinding{
				Name: ov.Name, Component: ov.Component,
				CapsuleDigest: ov.CapsuleDigest, TargetGUID: ov.TargetGUID,
				UpdateImageIndex:       ov.UpdateImageIndex,
				UpdateHardwareInstance: copyHardwareInstance(ov.UpdateHardwareInstance),
				PayloadRevision:        ov.PayloadRevision, MemberPath: ov.MemberPath,
				Format: ov.Format, ExpectedDigest: ov.ExpectedDigest,
			}
		}
		exp.ExpectedOverlays = overlays
	}
	if err := ValidateAuthExpectation(exp); err != nil {
		return phaseResult{}, err
	}

	// Save auth expectation durably before dispatch.
	if err := c.saveAuthExpectation(pin.AttemptID, exp); err != nil {
		return phaseResult{}, err
	}

	// Prepare admitted trust inputs for staging.
	authPrepared, err := prepareAuthStagingInputs(c.readiness.rw, qualResult, qualInput, record, ready.qualification.WorkspaceRoot)
	if err != nil {
		return phaseResult{}, fmt.Errorf("prepare auth staging inputs: %w", err)
	}
	authPrepared.ManifestBytes = manifestBytes

	// Build auth invocation — no source, no acquisition grant, no network.
	invocation := phaseInvocation{
		pin: pin, binding: ready.binding,
		attempts:        max(1, record.Dispatches),
		dispatchCeiling: int64(ceiling),
		authInput:       authPrepared,
		request: phaseRequest{
			Config:     input.config,
			Checkpoint: record.Checkpoint,
			Identity: phaseIdentity{
				Protocol: d.Protocol, Action: phasePrepare,
				AttemptID: pin.AttemptID, CallID: callID, Cycle: 1,
				Name: d.Name, Version: d.Version,
				DescriptorDigest:       ready.binding.DescriptorDigest,
				PackageDigest:          pin.PackageDigest,
				ManifestDigest:         pin.ManifestDigest,
				ConfigDigest:           policy.Hash(input.config),
				IntentDigest:           input.intentDigest,
				SelectionInputDigest:   record.Acquisition.SelectionInputDigest,
				Schemas:                ManifestSchemas{Config: d.Schemas.Config.Digest, Request: d.Schemas.Request.Digest, Result: d.Schemas.Result.Digest, Observation: d.Schemas.Observation.Digest, Checkpoint: d.Schemas.Checkpoint.Digest},
				AuthenticatedOperation: true,
				AuthInputDigest:        authInputDigest,
				CheckpointDigest:       record.Checkpoint.Digest,
				CheckpointFormat:       record.Checkpoint.Format,
				CheckpointRevision:     record.Checkpoint.Revision,
			},
		},
	}

	runner := &phaseRunner{
		retention: c.retention, approval: c.fetcher.receiver,
		executor:                 linuxPhaseExecutor{},
		selfContainedCheckpoints: true,
	}

	// Set the grant digest for the auth invocation.
	if err := pinEffectiveGrant(runner, d, &invocation); err != nil {
		return phaseResult{}, err
	}

	return runner.runPhase(ctx, invocation)
}

// saveAuthExpectation saves the auth expectation durably to the phase record
// before dispatching the auth operation. The expectation must be retained
// across restart to validate the eventual receipt.
func (c *AcquisitionCoordinator) saveAuthExpectation(attemptID string, exp *AuthExpectation) error {
	cache, err := c.retention.openCache(false)
	if err != nil {
		return err
	}
	defer cache.Close()
	if cache.firmware == nil {
		return errors.New("firmware cache unavailable for auth expectation")
	}
	store := phaseRecordStore{dir: cache.firmware, attemptID: attemptID}
	record, err := store.load()
	if err != nil {
		return err
	}
	if record.AuthExpect != nil {
		// A dispatched authentication must keep its original expectation.
		if record.Pending != nil || record.acceptedIdentity.AuthenticatedOperation {
			return errors.New("auth expectation already set for a dispatched authentication")
		}
		// An earlier attempt failed before dispatch (for example during trust
		// staging). The expectation is re-derived deterministically from the
		// same durable rev2 record, so replacing the undispatched copy is safe
		// as long as the call identity still matches.
		if record.AuthExpect.CallID != exp.CallID {
			return errors.New("auth expectation call identity conflicts with retained expectation")
		}
	}
	record.AuthExpect = exp
	return store.save(record)
}

// LoadAcceptedAuthorization reads the durable phase record for the given
// attempt and returns the owner-created authorization context. Returns nil
// if the record has no accepted rev3 auth, no admitted platform pin, or the
// data is inconsistent. The returned context has private fields only.
func (c *AcquisitionCoordinator) LoadAcceptedAuthorization(attemptID string) *ExpectedAuthContext {
	cache, err := c.retention.openCache(false)
	if err != nil {
		return nil
	}
	defer cache.Close()
	if cache.firmware == nil {
		return nil
	}
	store := phaseRecordStore{dir: cache.firmware, attemptID: attemptID}
	return store.LoadAcceptedAuthContext(attemptID)
}

func copyHardwareInstance(hw *uint64) *uint64 {
	if hw == nil {
		return nil
	}
	v := *hw
	return &v
}

// buildExpectedDigests maps selected capsule file digests to their qualified
// expected payload sets. Each selected artifact's file digest becomes a key;
// the corresponding qualified target mappings (from the pre-read) supply the
// UEFI-specific fields.
func buildExpectedDigests(selected []selectedArtifactSummary, targets []SelectedTarget) (map[string]ExpectedPayloadSet, error) {
	if len(selected) == 0 {
		return nil, trustError("no selected artifacts")
	}

	// Build a lookup from target GUID to its qualified targets.
	guidTargets := make(map[string][]SelectedTarget, len(targets))
	for _, t := range targets {
		guidTargets[t.TargetGUID] = append(guidTargets[t.TargetGUID], t)
	}

	result := make(map[string]ExpectedPayloadSet, len(selected))
	for _, sel := range selected {
		if sel.Digest == "" || sel.Component == "" || sel.ResourceGUID == "" {
			return nil, trustError("incomplete selected artifact")
		}
		if _, exists := result[sel.Digest]; exists {
			return nil, trustError("duplicate selected artifact digest " + sel.Digest)
		}
		matched := guidTargets[sel.ResourceGUID]
		if len(matched) == 0 {
			return nil, trustError("no qualified target for selected GUID " + sel.ResourceGUID)
		}
		payloads := make([]ExpectedPayload, len(matched))
		for i, t := range matched {
			payloads[i] = ExpectedPayload{
				Component:              sel.Component,
				TargetGUID:             t.TargetGUID,
				UpdateImageIndex:       t.UpdateImageIndex,
				UpdateHardwareInstance: t.UpdateHardwareInstance,
				BSPVersion:             sel.Version,
			}
		}
		result[sel.Digest] = ExpectedPayloadSet{Payloads: payloads}
	}
	return result, nil
}

// deriveSelectedArtifacts extracts lightweight selected artifact summaries
// from the accepted rev2 checkpoint bytes in the durable phase record.
// Only capsule-bearing component artifacts (with ResourceGUID) are included;
// sidecar transport entries and overlays without GUIDs are excluded.
func deriveSelectedArtifacts(record phaseRecord) []selectedArtifactSummary {
	if record.Checkpoint == nil || record.Checkpoint.Revision < 2 {
		return nil
	}
	// Decode the checkpoint to extract the selection artifacts.
	// The checkpoint format is nvidia-orin-selection/v1 with an embedded
	// Selection containing Artifacts.
	var checkpoint struct {
		Artifacts []struct {
			Kind         string `json:"kind"`
			Name         string `json:"name"`
			Version      string `json:"version"`
			Digest       string `json:"digest"`
			ResourceGUID string `json:"resourceGUID"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(record.Checkpoint.Bytes, &checkpoint); err != nil || len(checkpoint.Artifacts) == 0 {
		return nil
	}

	var selected []selectedArtifactSummary
	for _, a := range checkpoint.Artifacts {
		// Only include capsule-bearing components (kind "component" with
		// a ResourceGUID). Overlays and sidecars don't have FMP GUIDs.
		if a.Kind != "component" || a.ResourceGUID == "" {
			continue
		}
		selected = append(selected, selectedArtifactSummary{
			Component:    a.Name,
			ResourceGUID: a.ResourceGUID,
			Digest:       a.Digest,
			Version:      a.Version,
		})
	}
	return selected
}

// prepareAuthStagingInputs assembles the admitted trust data, artifact
// entries and verifier member metadata for auth staging. Each source
// is independently validated; the function fails closed if any input
// is missing or invalid. The returned AuthPreparedInput has everything
// except ManifestBytes (set by the caller after manifest construction).
func prepareAuthStagingInputs(
	rw fileio.ReadWriter,
	qualResult *AuthQualificationResult,
	qualInput AuthQualificationInput,
	record phaseRecord,
	workspaceRoot string,
) (*AuthPreparedInput, error) {
	if qualResult == nil || qualResult.Policy == nil {
		return nil, trustError("missing qualification result for auth staging")
	}
	if len(qualResult.QualificationBytes) == 0 || qualResult.QualificationDigest == "" {
		return nil, trustError("missing qualification bytes or digest for auth staging")
	}
	pol := qualResult.Policy

	// Build anchor entries from validated policy.
	if len(pol.FmpAnchors) == 0 {
		return nil, trustError("no trust anchors in policy for auth staging")
	}
	anchors := make([]AuthStagedAnchor, len(pol.FmpAnchors))
	for i, a := range pol.FmpAnchors {
		if len(a.derBytes) == 0 || a.Fingerprint == "" {
			return nil, trustError(fmt.Sprintf("anchor %d has empty DER or fingerprint", i))
		}
		anchors[i] = AuthStagedAnchor{
			Fingerprint: a.Fingerprint,
			DERBytes:    a.derBytes,
		}
	}

	// Build artifact entries from rev2 checkpoint objects.
	selected := deriveSelectedArtifacts(record)
	if len(selected) == 0 {
		return nil, trustError("no selected artifacts for auth staging")
	}
	artifacts := make([]AuthStagedArtifact, 0, len(selected))
	for _, sel := range selected {
		path, size := deriveArtifactLocation(record, sel.Digest)
		if path == "" || size <= 0 {
			return nil, trustError(fmt.Sprintf("artifact %s has no rev2 location (path=%q size=%d)", sel.Digest, path, size))
		}
		artifacts = append(artifacts, AuthStagedArtifact{
			Digest: sel.Digest,
			Path:   path,
			Size:   size,
		})
	}

	// Open the acquisition workspace as the artifact source.
	if workspaceRoot == "" {
		return nil, trustError("missing acquisition workspace for auth staging")
	}
	artifactSource, err := rw.OpenAnchor(workspaceRoot, fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		return nil, trustError(fmt.Sprintf("cannot open acquisition workspace for auth staging: %v", err))
	}

	// Observe verifier members for staging.
	verifierMode := pol.VerifierMode
	if verifierMode == "" {
		artifactSource.Close()
		return nil, trustError("no verifier mode in policy for auth staging")
	}
	verifierMembers, err := ObserveVerifierMembers(rw, verifierMode)
	if err != nil {
		artifactSource.Close()
		return nil, err
	}

	// Open host root as verifier source.
	verifierSource, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		artifactSource.Close()
		return nil, trustError("cannot open host root for verifier staging")
	}

	return &AuthPreparedInput{
		QualificationBytes:  qualResult.QualificationBytes,
		QualificationDigest: qualResult.QualificationDigest,
		Anchors:             anchors,
		Artifacts:           artifacts,
		ArtifactSource:      artifactSource,
		VerifierMembers:     verifierMembers,
		VerifierSource:      verifierSource,
	}, nil
}
