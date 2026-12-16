package firmware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
)

type phaseApproval interface {
	WithApprovedRelease(context.Context, string, string, string, func(policy.Receipt) error) error
}

type phaseJob interface {
	Start(context.Context) error
	Wait(context.Context) (executer.PhaseExecOutput, error)
	Close() error
}

type phaseExecutor interface {
	PreparePhase(context.Context, executer.PhaseExecSpec) (phaseJob, error)
}

type linuxPhaseExecutor struct{}

func (linuxPhaseExecutor) PreparePhase(ctx context.Context, spec executer.PhaseExecSpec) (phaseJob, error) {
	job, err := (&executer.LinuxPhaseExecutor{}).PreparePhase(ctx, spec)
	if err != nil {
		return nil, err
	}
	return job, nil
}

func executeRecordedPhase(ctx context.Context, store phaseRecordStore, approval phaseApproval, job phaseJob, validation phaseValidationContext, ceiling int64) (result phaseResult, err error) {
	closed := false
	defer func() {
		if !closed {
			err = errors.Join(err, job.Close())
		}
	}()
	id := validation.request.Identity
	if err := validatePhaseDispatch(store, id); err != nil {
		return phaseResult{}, err
	}
	record, err := prepareRecordedPhase(store, validation, ceiling)
	if err != nil {
		return phaseResult{}, err
	}
	if record.Selected != nil {
		validation.targets = record.Selected.Artifacts
	}
	if err := dispatchRecordedPhase(ctx, store, approval, job, &record, id, validation); err != nil {
		return phaseResult{}, err
	}
	out, runErr := job.Wait(ctx)
	closeErr := job.Close()
	closed = true
	if errors.Is(runErr, executer.ErrPhaseTerminal) && !errors.Is(runErr, executer.ErrPhaseCleanup) && closeErr == nil {
		return recordTerminalPhaseFailure(ctx, store, approval, record, id)
	}
	if err := errors.Join(runErr, closeErr); err != nil {
		return phaseResult{}, err
	}
	if out.ExitCode != 0 {
		return phaseResult{}, errors.New("firmware updater exited unsuccessfully")
	}
	accepted, err := decodePhaseResult(out.Result, validation)
	if err != nil {
		return phaseResult{}, err
	}
	if id.AuthenticatedOperation {
		if err := validateAuthAcceptedResult(accepted, record); err != nil {
			return phaseResult{}, err
		}
	}
	if err := commitRecordedPhase(ctx, store, approval, record, accepted, out.Result); err != nil {
		return phaseResult{}, err
	}
	return accepted, nil
}

// validatePhaseDispatch checks the cheap preconditions that do not require
// reading the durable runner record.
func validatePhaseDispatch(store phaseRecordStore, id phaseIdentity) error {
	if id.Action != phasePrepare && id.Action != phaseVerify {
		return errors.New("firmware phase is disabled")
	}
	if store.attemptID != id.AttemptID {
		return errors.New("firmware runner record is scoped to a different attempt")
	}
	return nil
}

// prepareRecordedPhase loads and validates the durable runner record, seeding
// the initial checkpoint and enforcing the auth or acquisition continuation
// rules for the current identity.
func prepareRecordedPhase(store phaseRecordStore, validation phaseValidationContext, ceiling int64) (phaseRecord, error) {
	id := validation.request.Identity
	record, err := store.load()
	if err != nil {
		return phaseRecord{}, err
	}
	if record.Retired {
		return phaseRecord{}, errPhaseRetired
	}
	if record.Pending != nil {
		return phaseRecord{}, errPhasePending
	}
	if record.AttemptID == "" {
		record.AttemptID = id.AttemptID
	}
	if len(record.Accepted) == 0 && len(record.CheckpointRaw) == 0 && validation.request.Checkpoint != nil {
		record.Checkpoint = validation.request.Checkpoint
		record.CheckpointRaw, err = json.Marshal(validation.request.Checkpoint)
		if err != nil {
			return phaseRecord{}, fmt.Errorf("encode initial firmware checkpoint: %w", err)
		}
	}
	if err := checkRecordedPhase(record, validation, ceiling); err != nil {
		return phaseRecord{}, err
	}
	if id.AuthenticatedOperation {
		if err := validateAuthDispatch(record, id); err != nil {
			return phaseRecord{}, err
		}
	} else if err := validation.authorizeAcquisitionContinuation(record); err != nil {
		return phaseRecord{}, err
	}
	return record, nil
}

// dispatchRecordedPhase persists the pending dispatch and starts the phase job.
func dispatchRecordedPhase(ctx context.Context, store phaseRecordStore, approval phaseApproval, job phaseJob, record *phaseRecord, id phaseIdentity, validation phaseValidationContext) error {
	return approval.WithApprovedRelease(ctx, id.Name, id.Version, id.DescriptorDigest, func(receipt policy.Receipt) error {
		record.Pending = &id
		record.Binding = phaseBinding(id)
		record.Dispatches++
		record.PendingReceipt = &receipt
		if id.AuthenticatedOperation {
			// Persist auth expectation before launch if not already set.
			// The coordinator must set AuthExpect with the derived expected
			// set before dispatching via executeRecordedPhase. If absent,
			// fail closed rather than creating an empty expectation.
			if record.AuthExpect == nil {
				return errors.New("authenticated operation requires a pre-set auth expectation")
			}
		} else if id.SourceIdentityDigest != "" {
			record.Acquisition.SourceIdentityDigest = id.SourceIdentityDigest
			record.Acquisition.GrantDigest = id.GrantDigest
		}
		if err := record.checkResultCapacity(validation.limits.MaxResultBytes); err != nil {
			return err
		}
		if err := store.save(*record); err != nil {
			return err
		}
		return job.Start(ctx)
	})
}

// commitRecordedPhase persists an accepted phase result under a fresh receipt.
func commitRecordedPhase(ctx context.Context, store phaseRecordStore, approval phaseApproval, record phaseRecord, accepted phaseResult, wire []byte) error {
	id := accepted.Identity
	return approval.WithApprovedRelease(ctx, id.Name, id.Version, id.DescriptorDigest, func(receipt policy.Receipt) error {
		return commitPhaseResult(store, record, accepted, wire, receipt)
	})
}

// recordTerminalPhaseFailure persists a failed result for a phase whose unit
// finished without a result payload. The caller must have confirmed cleanup;
// otherwise the record stays pending so the next pass treats it as uncertain.
func recordTerminalPhaseFailure(ctx context.Context, store phaseRecordStore, approval phaseApproval, record phaseRecord, id phaseIdentity) (phaseResult, error) {
	failed := phaseResult{Identity: id, Kind: phaseFailed, Evidence: json.RawMessage(`{"reason":"FirmwareNotSupported"}`)}
	wire, err := json.Marshal(failed)
	if err != nil {
		return phaseResult{}, fmt.Errorf("encode terminal firmware phase result: %w", err)
	}
	if err := approval.WithApprovedRelease(ctx, id.Name, id.Version, id.DescriptorDigest, func(receipt policy.Receipt) error {
		return commitPhaseResult(store, record, failed, wire, receipt)
	}); err != nil {
		return phaseResult{}, err
	}
	return failed, nil
}

// validateAuthAcceptedResult checks the auth receipt against the retained
// expectation BEFORE committing. A Failed result is accepted terminally
// without receipt.
func validateAuthAcceptedResult(accepted phaseResult, record phaseRecord) error {
	switch accepted.Kind {
	case phaseCheckpointResult:
		if accepted.Checkpoint == nil {
			return errors.New("auth checkpoint result has no checkpoint")
		}
		receipt, err := decodeAuthReceipt(accepted.Checkpoint.Bytes)
		if err != nil {
			return fmt.Errorf("invalid auth receipt: %w", err)
		}
		if err := validateAuthProof(receipt, record.AuthExpect, accepted.Identity, record.Binding); err != nil {
			return fmt.Errorf("auth proof validation failed: %w", err)
		}
	case phaseFailed:
		// Terminal: retain rev2, no checkpoint replacement — handled by commitPhaseResult.
	default:
		return fmt.Errorf("authenticated operation must not produce %s", accepted.Kind)
	}
	return nil
}

func commitPhaseResult(store phaseRecordStore, record phaseRecord, accepted phaseResult, wire []byte, receipt policy.Receipt) error {
	id := accepted.Identity
	var checkpointRaw, selectedRaw json.RawMessage
	var err error
	if accepted.Checkpoint != nil {
		checkpointRaw, err = phaseResultRawField(wire, "checkpoint")
		if err != nil || len(checkpointRaw) == 0 {
			return errors.New("accepted phase checkpoint is missing its wire value")
		}
	}
	if accepted.Prepared != nil {
		selectedRaw, err = phaseResultRawField(wire, "prepared")
		if err != nil || len(selectedRaw) == 0 {
			return errors.New("accepted phase selection is missing its wire value")
		}
	}
	record.Pending, record.PendingReceipt = nil, nil
	record.Accepted, record.AcceptedReceipt = bytes.Clone(wire), &receipt
	if id.SourceIdentityDigest != "" {
		record.Acquisition.LastResultAt = time.Now().UTC()
	}
	if accepted.Checkpoint != nil {
		record.Checkpoint, record.CheckpointRaw = accepted.Checkpoint, checkpointRaw
		if accepted.RequestedRepositories != nil {
			record.Acquisition = &phaseAcquisitionRecord{
				SelectionInputDigest: id.SelectionInputDigest, Repositories: accepted.RequestedRepositories,
				Complete: len(accepted.RequestedRepositories) == 0,
			}
		} else if id.SourceIdentityDigest != "" {
			record.Acquisition.Complete = true
		}
	}
	if accepted.Prepared != nil {
		record.Selected, record.SelectedRaw = accepted.Prepared, selectedRaw
	}
	return store.save(record)
}

func checkRecordedPhase(record phaseRecord, validation phaseValidationContext, ceiling int64) error {
	id := validation.request.Identity
	if record.Retired {
		return errPhaseRetired
	}
	if record.AttemptID != id.AttemptID || !samePhaseCheckpoint(record.Checkpoint, validation.request.Checkpoint) ||
		(record.Dispatches > 0 && record.Binding != phaseBinding(id)) {
		return errors.New("firmware phase differs from durable runner input")
	}
	if ceiling <= 0 || record.Dispatches >= ceiling || id.Cycle > validation.limits.MaxCycles {
		return errors.New("firmware phase exhausted its dispatch or cycle budget")
	}
	if id.CallID != phaseCallID(record.Dispatches+1) {
		return errors.New("firmware phase call identity is stale or out of order")
	}
	if record.Selected != nil {
		digest, err := phaseSelectionDigest(record.Selected.Artifacts)
		if err != nil || digest != record.Selected.SelectionDigest || id.PlanDigest != digest {
			return errors.New("firmware phase differs from the durably selected manifest")
		}
	}
	return nil
}

// validateAuthDispatch checks all prerequisites before an auth dispatch.
// It requires: rev2 complete, same attempt, no pending/failed, capability.
func validateAuthDispatch(record phaseRecord, id phaseIdentity) error {
	if !id.AuthenticatedOperation {
		return errors.New("not an authenticated operation")
	}
	if record.Acquisition == nil || !record.Acquisition.Complete {
		return errors.New("authenticated operation requires completed acquisition")
	}
	if record.Checkpoint == nil || record.Checkpoint.Revision < 2 {
		return errors.New("authenticated operation requires accepted rev2 checkpoint")
	}
	if id.SelectionInputDigest != record.Acquisition.SelectionInputDigest {
		return errors.New("authenticated operation selection digest differs from durable acquisition")
	}
	// Existing Pending check is already above in executeRecordedPhase.
	// Check for terminal auth failure via accepted result.
	if len(record.Accepted) != 0 {
		kind := classifyAcceptedKind(record.Accepted)
		if kind == phaseFailed && record.acceptedIdentity.AuthenticatedOperation {
			return errors.New("prior authenticated operation failed terminally")
		}
		if kind == phaseCheckpointResult && record.acceptedIdentity.CheckpointRevision >= 3 {
			return errors.New("authenticated operation already completed")
		}
	}
	// Reject if auth expectation already set and call doesn't match.
	if record.AuthExpect != nil && record.AuthExpect.CallID != id.CallID {
		return errors.New("authenticated operation call identity conflicts with retained expectation")
	}
	return nil
}

// decodeAuthReceipt parses a rev3 checkpoint's raw bytes as an AuthReceipt
// using strict decoding: unknown fields and trailing data are rejected.
func decodeAuthReceipt(raw []byte) (*AuthReceipt, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty auth receipt bytes")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var receipt AuthReceipt
	if err := dec.Decode(&receipt); err != nil {
		return nil, fmt.Errorf("decode auth receipt: %w", err)
	}
	if dec.More() {
		return nil, errors.New("trailing data in auth receipt")
	}
	return &receipt, nil
}

// A call ordinal is unique within its correlated attempt, including after restart.
func phaseCallID(dispatch int64) string {
	return strconv.FormatInt(dispatch, 10)
}

func phaseOutcomeUncertain(err error) bool {
	return errors.Is(err, executer.ErrPhaseCleanup) || errors.Is(err, errPhaseDurabilityUncertain)
}

func samePhaseCheckpoint(a, b *phaseCheckpoint) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Format == b.Format && a.Revision == b.Revision && a.Digest == b.Digest && bytes.Equal(a.Bytes, b.Bytes)
}

// AuthPreparedInput carries the coordinator-prepared authenticated
// operation inputs. The runner stages the manifest bytes and all
// admitted trust data into the execution root at fixed relative paths
// before activation; StagedRoot is set by the runner after staging,
// not by the coordinator. Every byte staged is independently verified
// against its admitted digest before activation.
type AuthPreparedInput struct {
	// StagedRoot is set by the runner after staging to the execution
	// root path containing the auth input at fixed relative paths.
	StagedRoot string
	// ManifestBytes is the JSON-encoded AuthInputManifest carrying
	// the trust context, platform identity, artifact references and
	// budget limits for the native verifier.
	ManifestBytes []byte
	// QualificationBytes is the raw qualification record, admitted
	// and digest-bound by LoadAuthQualification. Written at the
	// fixed path input/trust/qualification.json.
	QualificationBytes []byte
	// QualificationDigest is the digest of QualificationBytes in
	// "sha256:<hex>" format, computed during qualification loading.
	QualificationDigest string
	// Anchors carries the DER-encoded trust anchor certificates
	// parsed and validated by the trust policy loader. Each entry's
	// fingerprint is the SHA-256 hex of its DER bytes. Written under
	// input/trust/anchors/<fingerprint>.der.
	Anchors []AuthStagedAnchor
	// Artifacts lists the capsule files from the accepted rev2
	// acquisition. Each entry carries the expected size and digest
	// for bounded copy verification. ArtifactSource is the anchor
	// for the acquisition workspace containing the acquired files.
	Artifacts      []AuthStagedArtifact
	ArtifactSource fileio.Anchor
	// VerifierMembers carries the qualified verifier runtime members
	// (e.g. the openssl binary) for staging into the execution root.
	// VerifierSource is the anchor for the host root from which
	// members are copied with bounded, digest-verified reads.
	VerifierMembers []AuthStagedMember
	VerifierSource  fileio.Anchor
}

// AuthStagedAnchor is one DER-encoded X.509 trust anchor certificate
// for staging into the execution root. DERBytes are the parsed bytes
// from the validated trust policy; Fingerprint is sha256(DERBytes).
type AuthStagedAnchor struct {
	Fingerprint string
	DERBytes    []byte
}

// AuthStagedArtifact describes one selected capsule file from the
// accepted rev2 acquisition for bounded copy into the execution root.
// Path is relative to the ArtifactSource anchor; Digest is in
// "sha256:<hex>" format matching the rev2 checkpoint.
type AuthStagedArtifact struct {
	Digest string // "sha256:<hex>"
	Path   string // relative path in ArtifactSource
	Size   int64  // expected bytes from rev2
}

// AuthStagedMember describes one qualified verifier runtime member
// for bounded copy into the execution root. RelPath is the member's
// path relative to the VerifierSource anchor (e.g. "usr/bin/openssl");
// Digest is the SHA-256 hex of the member's content bytes.
type AuthStagedMember struct {
	RelPath string // e.g. "usr/bin/openssl"
	Size    int64  // expected size from observation
	Digest  string // sha256 hex of content
}

type phaseInvocation struct {
	binding         policy.Binding
	pin             Pin
	request         phaseRequest
	targets         []phaseTarget
	source          *phaseSource
	authInput       *AuthPreparedInput
	dispatchCeiling int64
	attempts        int64
	reboots         int64
}

type phaseSource struct {
	repository string
	file       *os.File
	binding    *firmwaretransport.Binding
}

type phaseRunner struct {
	approval                 phaseApproval
	retention                *Retention
	executor                 phaseExecutor
	launcherPath             string
	qualifiedLauncherDigest  string
	rw                       fileio.ReadWriter
	selfContainedCheckpoints bool
	acquisitionWorkspace     string
	access                   config.UpdaterAccessPolicy
	workspaceCheck           func(string) error
	namespaces               func() (executer.PhaseNamespaceIdentity, executer.PhaseNamespaceIdentity, error)
}

func livePhaseNamespaces() (executer.PhaseNamespaceIdentity, executer.PhaseNamespaceIdentity, error) {
	self, err := executer.CurrentPhaseNamespaceIdentity()
	if err != nil {
		return executer.PhaseNamespaceIdentity{}, executer.PhaseNamespaceIdentity{}, err
	}
	host, err := executer.CurrentHostPhaseNamespaceIdentity()
	if err != nil {
		return executer.PhaseNamespaceIdentity{}, executer.PhaseNamespaceIdentity{}, err
	}
	return self, host, nil
}

func (r *phaseRunner) runPhase(ctx context.Context, invocation phaseInvocation) (result phaseResult, err error) {
	if !r.selfContainedCheckpoints {
		return phaseResult{}, fmt.Errorf("%w: approved self-contained checkpoint contract required", executer.ErrPhaseUnsupported)
	}
	select {
	case r.retention.cache.phaseGate <- struct{}{}:
		defer func() { <-r.retention.cache.phaseGate }()
	case <-ctx.Done():
		return phaseResult{}, ctx.Err()
	}
	descriptor, err := policy.DecodeDescriptor(invocation.binding)
	if err != nil {
		return phaseResult{}, err
	}
	if invocation.pin.Reference != descriptor.PackageReference() {
		return phaseResult{}, ErrPinConflict
	}
	req := invocation.request
	grant, err := r.invocationGrant(descriptor, invocation)
	if err != nil {
		return phaseResult{}, err
	}
	if err := checkInvocation(invocation, grant, descriptor.Limits); err != nil {
		return phaseResult{}, err
	}
	payload, err := r.retention.acquireExecution(ctx, invocation.pin)
	if err != nil {
		return phaseResult{}, err
	}
	defer func() {
		cleanupErr := payload.close(phaseOutcomeUncertain(err))
		// Keep the projection on a durability failure. Only uncertain executor
		// cleanup needs the in-memory execution lease after the call returns.
		if errors.Is(err, errPhaseDurabilityUncertain) && !errors.Is(err, executer.ErrPhaseCleanup) {
			r.retention.ReleaseLease(&PublishedPayload{lease: payload.lease})
		}
		if cleanupErr != nil && err == nil && result.Kind != "" {
			r.retention.log.Warnf("Firmware phase %s committed but projection cleanup failed: %v", req.Identity.CallID, cleanupErr)
			return
		}
		err = errors.Join(err, cleanupErr)
	}()
	validation, err := newPhaseValidationContext(payload.manifest, descriptor, req, invocation.targets)
	if err != nil {
		return phaseResult{}, err
	}
	store := phaseRecordStore{dir: payload.state, attemptID: req.Identity.AttemptID}
	record, err := store.load()
	if err != nil {
		return phaseResult{}, err
	}
	if record.Retired {
		return phaseResult{}, errPhaseRetired
	}
	if record.Pending != nil {
		return phaseResult{}, errPhasePending
	}
	if err := validation.authorizeAcquisitionContinuation(record); err != nil {
		return phaseResult{}, err
	}
	requestBytes, err := validation.encodeRequest()
	if err != nil {
		return phaseResult{}, err
	}
	if err := payload.project(ctx, req.Identity.AttemptID, requestBytes, record.Dispatches); err != nil {
		return phaseResult{}, err
	}
	if err := stageAndVerifyAuth(ctx, payload, invocation, req); err != nil {
		return phaseResult{}, err
	}
	if err := payload.activateProjection(); err != nil {
		return phaseResult{}, err
	}
	namespaces := r.namespaces
	if namespaces == nil {
		namespaces = livePhaseNamespaces
	}
	spec, err := phaseExecutionSpec(payload.root.Path(), payload.manifest.Entrypoint, req.Identity.Action, grant, invocation.source, r.launcherPath, r.qualifiedLauncherDigest, descriptor.Limits, namespaces)
	if err != nil {
		return phaseResult{}, err
	}
	if req.Identity.AuthenticatedOperation {
		// Auth operations use read-only artifact/trust/verifier mounts
		// from the runner-staged execution root. After activation the root
		// is at the final "active" path.
		spec.Auth = &executer.PhaseAuthSpec{
			AuthInputRoot: payload.root.Path(),
		}
		spec.SourceFD = nil
	} else if req.Identity.SourceIdentityDigest != "" {
		if err := checkRecordedPhase(record, validation, invocation.dispatchCeiling); err != nil {
			return phaseResult{}, err
		}
		input, acquisition, err := prepareAcquisitionInput(ctx, *invocation.source.binding, grant, req.Identity, record, r.acquisitionWorkspace, descriptor.Limits.MaxScratchBytes, r.qualifiedLauncherDigest, r.rw, r.workspaceCheck)
		if err != nil {
			return phaseResult{}, err
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			return phaseResult{}, err
		}
		// The pipe ends are read-only and write-only; a close error cannot
		// change the request already handed to the child.
		defer func() { _ = reader.Close() }()
		defer func() { _ = writer.Close() }()
		spec.SourceFD, spec.Acquisition = reader, acquisition
		go func() {
			// The updater rejects a short or malformed request; a close error
			// cannot be returned from this best-effort writer.
			defer func() { _ = writer.Close() }()
			// The updater only accepts a complete, bounded input document, so a
			// write error is reported by the child's protocol result.
			_, _ = writer.Write(input)
		}()
	}
	job, err := r.executor.PreparePhase(ctx, spec)
	if err != nil {
		return phaseResult{}, err
	}
	return executeRecordedPhase(ctx, store, r.approval, job, validation, invocation.dispatchCeiling)
}

func (r *phaseRunner) invocationGrant(descriptor *policy.ReleaseDescriptor, invocation phaseInvocation) (*policy.AccessGrant, error) {
	id, source := invocation.request.Identity, invocation.source
	privateSource := source != nil && source.binding != nil
	if privateSource != (id.SourceIdentityDigest != "") {
		return nil, errors.New("acquisition continuation and private Repository binding must be supplied together")
	}
	if descriptor.AcquisitionContinuation && id.Action == phasePrepare {
		return acquisitionGrant(descriptor, id.Action, source, r.access)
	}
	if privateSource {
		return nil, errors.New("release does not authorize an acquisition source")
	}
	return minimalPhaseGrant(descriptor, id.Action, source)
}

func minimalPhaseGrant(d *policy.ReleaseDescriptor, action phaseAction, source *phaseSource) (*policy.AccessGrant, error) {
	var grant *policy.AccessGrant
	switch action {
	case phasePrepare:
		grant = d.Access.Prepare
	case phaseVerify:
		grant = d.Access.Verify
	default:
		return nil, errors.New("firmware phase is disabled")
	}
	if grant == nil || len(grant.CredentialRepositories)+len(grant.ReadPaths)+len(grant.WritePaths)+len(grant.ReadDevices)+len(grant.WriteDevices) != 0 {
		return nil, fmt.Errorf("%w: firmware access grant exceeds the minimal Linux profile", executer.ErrPhaseUnsupported)
	}
	switch action {
	case phasePrepare:
		if len(grant.NetworkRepositories) > 1 ||
			(len(grant.NetworkRepositories) == 0 && source != nil) ||
			(len(grant.NetworkRepositories) == 1 && (source == nil || source.file == nil || source.repository != grant.NetworkRepositories[0])) {
			return nil, fmt.Errorf("%w: prepare source does not match its admitted repository grant", executer.ErrPhaseUnsupported)
		}
	case phaseVerify:
		if source != nil || len(grant.NetworkRepositories) != 0 || grant.WorkspaceWrite {
			return nil, fmt.Errorf("%w: verify cannot receive source access or workspace writes", executer.ErrPhaseUnsupported)
		}
	}
	return grant, nil
}

func checkInvocation(input phaseInvocation, grant *policy.AccessGrant, limits policy.ExecutionLimits) error {
	pin := input.pin
	id := input.request.Identity
	if pin.Role != PinRoleActive || id.AttemptID != pin.AttemptID || id.ManifestDigest != pin.ManifestDigest ||
		id.PackageDigest != pin.PackageDigest || id.DescriptorDigest != pin.DescriptorDigest ||
		input.binding.DescriptorDigest != pin.DescriptorDigest {
		return ErrPinConflict
	}
	if input.attempts < 1 || input.attempts > limits.MaxAttempts || input.reboots < 0 || input.reboots > limits.MaxReboots {
		return errors.New("firmware attempt or reboot budget is exhausted")
	}
	data, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	if policy.Hash(data) != id.GrantDigest {
		return errors.New("firmware phase access grant differs from the pinned authorization")
	}
	return nil
}

func phaseExecutionSpec(root, entrypoint string, action phaseAction, grant *policy.AccessGrant, source *phaseSource, launcher, qualifiedLauncherDigest string, limits policy.ExecutionLimits,
	namespaces func() (executer.PhaseNamespaceIdentity, executer.PhaseNamespaceIdentity, error)) (executer.PhaseExecSpec, error) {
	if launcher == "" {
		launcher = executer.DefaultPhaseLauncherPath
	}
	launcher, err := filepath.EvalSymlinks(launcher)
	if err != nil {
		return executer.PhaseExecSpec{}, fmt.Errorf("resolve phase launcher path: %w", err)
	}
	self, hostNamespaces, err := namespaces()
	if err != nil {
		return executer.PhaseExecSpec{}, err
	}
	if self != hostNamespaces {
		return executer.PhaseExecSpec{}, fmt.Errorf("%w: agent is not in the PID 1 system-manager namespace baseline", executer.ErrPhaseUnsupported)
	}
	spec := executer.PhaseExecSpec{
		RootDir: root, Entrypoint: "/" + entrypoint,
		Args:         []string{"--protocol", "1", "--action", string(action), "--request", "/request.json"},
		WritableWork: grant.WorkspaceWrite,
		LauncherPath: launcher, LauncherDigest: qualifiedLauncherDigest, HostNamespaces: hostNamespaces,
		Limits: executer.PhaseExecLimits{
			ResultBytes: limits.MaxResultBytes, StderrBytes: limits.MaxStderrBytes,
			ScratchBytes: limits.MaxScratchBytes, MemoryBytes: limits.MaxMemoryBytes, Processes: limits.MaxProcesses,
			Invocation: time.Duration(limits.MaxInvocationSeconds) * time.Second,
			Cleanup:    5 * time.Second,
		},
	}
	if source != nil {
		spec.SourceFD = source.file
	}
	return spec, nil
}

// stageAuthInput writes the auth input manifest, qualification record,
// trust anchors, capsule artifacts and verifier runtime members into
// the execution root at fixed relative paths before activation.
// Every staged file is independently verified against its admitted
// digest. No file reaches the execution root without exact size and
// digest match. After staging, authInput.StagedRoot is set to the
// execution root path for use in the PhaseAuthSpec.
func stageAuthInput(ctx context.Context, payload *verifiedExecution, authInput *AuthPreparedInput) error {
	if err := validateAuthStagingInputs(authInput); err != nil {
		return err
	}
	if payload == nil || payload.root == nil {
		return errors.New("no execution root for auth staging")
	}

	// Create the fixed directory hierarchy for auth inputs.
	inputDir, err := payload.root.OpenDir("input", fileio.DirOptions{Create: true, Exclusive: true, Trusted: true, Perm: 0o755})
	if err != nil {
		return fmt.Errorf("create auth input directory: %w", err)
	}
	defer inputDir.Close()

	trustDir, err := inputDir.OpenDir("trust", fileio.DirOptions{Create: true, Exclusive: true, Trusted: true, Perm: 0o755})
	if err != nil {
		return fmt.Errorf("create auth trust directory: %w", err)
	}
	defer trustDir.Close()

	// Write the auth input manifest at the fixed path.
	if err := trustDir.WriteFileExclusive("auth-input.json", authInput.ManifestBytes, 0o444); err != nil {
		return fmt.Errorf("write auth input manifest: %w", err)
	}

	// Write the qualification record with digest verification.
	if err := stageQualification(trustDir, authInput); err != nil {
		return err
	}

	// Stage trust anchors.
	if err := stageAnchors(trustDir, authInput.Anchors); err != nil {
		return err
	}

	// Stage capsule artifacts from the acquisition source.
	artifactsDir, err := inputDir.OpenDir("artifacts", fileio.DirOptions{Create: true, Exclusive: true, Trusted: true, Perm: 0o755})
	if err != nil {
		return fmt.Errorf("create auth artifacts directory: %w", err)
	}
	defer artifactsDir.Close()
	if err := stageArtifacts(ctx, artifactsDir, authInput); err != nil {
		return err
	}

	// Stage verifier runtime members.
	verifierDir, err := payload.root.OpenDir("verifier", fileio.DirOptions{Create: true, Exclusive: true, Trusted: true, Perm: 0o755})
	if err != nil {
		return fmt.Errorf("create auth verifier directory: %w", err)
	}
	defer verifierDir.Close()
	if err := stageVerifierMembers(ctx, verifierDir, authInput); err != nil {
		return err
	}

	return nil
}

// validateAuthStagingInputs performs fail-closed validation of all
// auth staging inputs before any filesystem I/O.
func validateAuthStagingInputs(authInput *AuthPreparedInput) error {
	if authInput == nil {
		return errors.New("nil auth input for staging")
	}
	if len(authInput.ManifestBytes) == 0 {
		return errors.New("empty auth input manifest")
	}
	if len(authInput.QualificationBytes) == 0 {
		return errors.New("empty qualification record for auth staging")
	}
	if authInput.QualificationDigest == "" {
		return errors.New("missing qualification digest for auth staging")
	}
	if len(authInput.Anchors) == 0 {
		return errors.New("no trust anchors for auth staging")
	}
	for i, a := range authInput.Anchors {
		if a.Fingerprint == "" || len(a.DERBytes) == 0 {
			return fmt.Errorf("anchor %d has empty fingerprint or DER bytes", i)
		}
	}
	if len(authInput.Artifacts) == 0 {
		return errors.New("no artifacts for auth staging")
	}
	if authInput.ArtifactSource == nil {
		return errors.New("nil artifact source for auth staging")
	}
	for i, a := range authInput.Artifacts {
		if a.Digest == "" || a.Path == "" || a.Size <= 0 {
			return fmt.Errorf("artifact %d has incomplete identity (digest=%q path=%q size=%d)", i, a.Digest, a.Path, a.Size)
		}
	}
	if len(authInput.VerifierMembers) == 0 {
		return errors.New("no verifier members for auth staging")
	}
	if authInput.VerifierSource == nil {
		return errors.New("nil verifier source for auth staging")
	}
	for i, m := range authInput.VerifierMembers {
		if m.RelPath == "" || m.Size <= 0 || m.Digest == "" {
			return fmt.Errorf("verifier member %d has incomplete identity (path=%q size=%d digest=%q)", i, m.RelPath, m.Size, m.Digest)
		}
	}
	return nil
}

// stageQualification writes the raw qualification record with digest
// verification. The admitted digest is compared before the write.
func stageQualification(trustDir fileio.Anchor, authInput *AuthPreparedInput) error {
	actual := computeSHA256Prefixed(authInput.QualificationBytes)
	if actual != authInput.QualificationDigest {
		return fmt.Errorf("qualification digest mismatch: admitted %s, computed %s", authInput.QualificationDigest, actual)
	}
	if err := trustDir.WriteFileExclusive("qualification.json", authInput.QualificationBytes, 0o444); err != nil {
		return fmt.Errorf("write qualification record: %w", err)
	}
	return nil
}

// stageAnchors writes each DER-encoded anchor certificate with
// fingerprint verification. Each file is named <fingerprint>.der
// directly in the trust directory (flat layout, no subdirectory).
func stageAnchors(trustDir fileio.Anchor, anchors []AuthStagedAnchor) error {
	seen := make(map[string]bool, len(anchors))
	for _, a := range anchors {
		if seen[a.Fingerprint] {
			return fmt.Errorf("duplicate anchor fingerprint %s during staging", a.Fingerprint)
		}
		seen[a.Fingerprint] = true
		actual := computeSHA256Hex(a.DERBytes)
		if actual != a.Fingerprint {
			return fmt.Errorf("anchor fingerprint mismatch: declared %s, computed %s", a.Fingerprint, actual)
		}
		name := a.Fingerprint + ".der"
		if err := trustDir.WriteFileExclusive(name, a.DERBytes, 0o444); err != nil {
			return fmt.Errorf("write trust anchor %s: %w", a.Fingerprint, err)
		}
	}
	return nil
}

// stageArtifacts copies each capsule artifact from the acquisition
// source with bounded, digest-verified reads.
func stageArtifacts(ctx context.Context, artifactsDir fileio.Anchor, authInput *AuthPreparedInput) error {
	seen := make(map[string]bool, len(authInput.Artifacts))
	for _, a := range authInput.Artifacts {
		hexDigest := strings.TrimPrefix(a.Digest, "sha256:")
		if seen[hexDigest] {
			return fmt.Errorf("duplicate artifact digest %s during staging", a.Digest)
		}
		seen[hexDigest] = true
		name := hexDigest + ".cap"
		result, err := artifactsDir.CopyFrom(ctx, authInput.ArtifactSource, a.Path, name, 0o444, fileio.CopyBounds{MaxBytes: a.Size})
		if err != nil {
			return fmt.Errorf("copy artifact %s: %w", a.Digest, err)
		}
		if result.Size != a.Size {
			return fmt.Errorf("artifact %s size mismatch: expected %d, got %d", a.Digest, a.Size, result.Size)
		}
		if result.SHA256 != hexDigest {
			return fmt.Errorf("artifact %s digest mismatch: expected %s, got sha256:%s", a.Digest, a.Digest, result.SHA256)
		}
	}
	return nil
}

// stageVerifierMembers copies each qualified verifier runtime member
// from the verifier source into the execution root with bounded,
// digest-verified reads. Members are written as read-only executables.
func stageVerifierMembers(ctx context.Context, verifierDir fileio.Anchor, authInput *AuthPreparedInput) error {
	seen := make(map[string]bool, len(authInput.VerifierMembers))
	for _, m := range authInput.VerifierMembers {
		if seen[m.RelPath] {
			return fmt.Errorf("duplicate verifier member path %q during staging", m.RelPath)
		}
		seen[m.RelPath] = true
		// Create intermediate directories for the member's path.
		dir, name, err := openMemberParent(verifierDir, m.RelPath)
		if err != nil {
			return fmt.Errorf("create verifier member parent for %q: %w", m.RelPath, err)
		}
		result, copyErr := dir.CopyFrom(ctx, authInput.VerifierSource, m.RelPath, name, 0o555, fileio.CopyBounds{MaxBytes: m.Size})
		if dir != verifierDir {
			_ = dir.Close()
		}
		if copyErr != nil {
			return fmt.Errorf("copy verifier member %q: %w", m.RelPath, copyErr)
		}
		if result.Size != m.Size {
			return fmt.Errorf("verifier member %q size mismatch: expected %d, got %d", m.RelPath, m.Size, result.Size)
		}
		if result.SHA256 != m.Digest {
			return fmt.Errorf("verifier member %q digest mismatch: expected %s, got %s", m.RelPath, m.Digest, result.SHA256)
		}
	}
	return nil
}

// openMemberParent creates any intermediate directories for a relative
// path and returns the innermost directory anchor and leaf name. If the
// path has no directory components, the base directory and leaf name
// are returned directly.
func openMemberParent(base fileio.Anchor, relPath string) (fileio.Anchor, string, error) {
	parts := strings.Split(relPath, "/")
	if len(parts) == 0 {
		return nil, "", errors.New("empty member path")
	}
	dir := base
	for _, component := range parts[:len(parts)-1] {
		if component == "" || component == "." || component == ".." {
			return nil, "", fmt.Errorf("invalid path component %q in member %q", component, relPath)
		}
		child, err := dir.OpenDir(component, fileio.DirOptions{Create: true, Trusted: true, Perm: 0o755})
		if err != nil {
			if dir != base {
				_ = dir.Close()
			}
			return nil, "", err
		}
		if dir != base {
			_ = dir.Close()
		}
		dir = child
	}
	name := parts[len(parts)-1]
	if name == "" || name == "." || name == ".." {
		if dir != base {
			_ = dir.Close()
		}
		return nil, "", fmt.Errorf("invalid leaf name in member %q", relPath)
	}
	return dir, name, nil
}

// computeSHA256Prefixed returns "sha256:<hex>" for the given bytes.
func computeSHA256Prefixed(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// computeSHA256Hex returns the bare hex SHA-256 of the given bytes.
func computeSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// verifyAuthProjection validates that the staged execution root contains
// exactly the files declared in the manifest, with matching sizes and
// digests. All opens are anchored through the execution root; no host
// paths or cached stats. Rejects before activation on any mismatch,
// missing entry, extra file, symlink, hard link or unsafe permissions.
// stageAndVerifyAuth handles the auth-only staging and projection
// verification inside runPhase. Called after project() and before
// activateProjection(). Preserves the one-open/one-stat manifest path
// and typed trustError wrapping.
func stageAndVerifyAuth(ctx context.Context, payload *verifiedExecution, invocation phaseInvocation, req phaseRequest) error {
	if req.Identity.AuthenticatedOperation {
		if invocation.source != nil {
			return errors.New("authenticated operation cannot carry a source")
		}
		if invocation.authInput == nil || len(invocation.authInput.ManifestBytes) == 0 {
			return errors.New("authenticated operation requires auth input manifest")
		}
		if err := stageAuthInput(ctx, payload, invocation.authInput); err != nil {
			return fmt.Errorf("stage auth input: %w", err)
		}
		if err := verifyAuthProjection(ctx, payload.root, invocation.authInput, req.Identity.AuthInputDigest); err != nil {
			return trustError(fmt.Sprintf("auth projection: %v", err))
		}
	} else if invocation.authInput != nil {
		return errors.New("auth input provided for non-authenticated operation")
	}
	return nil
}

func verifyAuthProjection(ctx context.Context, root fileio.Anchor, authInput *AuthPreparedInput, expectedManifestDigest string) error {
	// --- Trust directory ---
	trustDir, err := root.OpenDir("input", fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open input dir: %w", err)
	}
	defer trustDir.Close()

	trustSub, err := trustDir.OpenDir("trust", fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open trust dir: %w", err)
	}
	defer trustSub.Close()

	// Read and verify the staged manifest through one anchored no-follow
	// open: single fresh Stat, bounded read, SHA-256 check against the
	// request pin. No VerifyAdmittedFile, no second ReadAt, no post-read stat.
	// Mode/UID/GID/nlink are checked during the Walk using the saved stat.
	expectedManifestSize := int64(len(authInput.ManifestBytes))
	stagedManifestBytes, manifestStat, err := readStagedManifest(trustSub, expectedManifestSize, expectedManifestDigest)
	if err != nil {
		return fmt.Errorf("auth-input.json: %w", err)
	}

	// Decode from the verified staged bytes, not the in-memory copy.
	var manifest AuthInputManifest
	if err := json.Unmarshal(stagedManifestBytes, &manifest); err != nil {
		return fmt.Errorf("decode staged manifest: %w", err)
	}
	if err := verifyTrustInventory(ctx, trustSub, manifest.TrustInventory, expectedManifestSize, expectedManifestDigest, manifestStat); err != nil {
		return err
	}

	// --- Artifacts directory ---
	artifactsDir, err := trustDir.OpenDir("artifacts", fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open artifacts dir: %w", err)
	}
	defer artifactsDir.Close()

	expectedArtifacts := make(map[string]bool, len(manifest.Artifacts))
	for _, art := range manifest.Artifacts {
		expectedArtifacts[art.Path] = true
		if err := verifyProjectedFile(ctx, artifactsDir, art.Path, art.Bytes, art.Digest); err != nil {
			return fmt.Errorf("artifact %s: %w", art.Digest, err)
		}
	}
	if err := artifactsDir.Walk(ctx, ".", fileio.WalkBounds{
		MaxEntries: len(manifest.Artifacts) + 16, MaxDepth: 1, MaxNameBytes: 256,
	}, func(rel string, e fileio.EntryInfo) error {
		if rel == "." {
			return nil
		}
		if !expectedArtifacts[e.Name] {
			return fmt.Errorf("unexpected file in artifacts directory: %s", e.Name)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("artifacts enumeration: %w", err)
	}

	// --- Verifier members ---
	verifierDir, err := root.OpenDir("verifier", fileio.DirOptions{Trusted: true, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open verifier dir: %w", err)
	}
	defer verifierDir.Close()

	for _, m := range authInput.VerifierMembers {
		digest := "sha256:" + m.Digest
		if err := verifyProjectedFile(ctx, verifierDir, m.RelPath, m.Size, digest); err != nil {
			return fmt.Errorf("verifier member %s: %w", m.RelPath, err)
		}
	}

	// Walk verifier tree for unexpected entries. Build the set of expected
	// ancestor directories from member relative paths so only directories
	// that are part of admitted member paths are allowed.
	expectedVerifier := make(map[string]bool, len(authInput.VerifierMembers))
	expectedVerifierDirs := make(map[string]bool)
	for _, m := range authInput.VerifierMembers {
		expectedVerifier[m.RelPath] = true
		// Add every ancestor directory component.
		parts := strings.Split(m.RelPath, "/")
		for i := 1; i < len(parts); i++ {
			expectedVerifierDirs[strings.Join(parts[:i], "/")] = true
		}
	}
	if err := verifierDir.Walk(ctx, ".", fileio.WalkBounds{
		MaxEntries: len(authInput.VerifierMembers)*2 + 32, MaxDepth: 8, MaxNameBytes: 256,
	}, func(rel string, e fileio.EntryInfo) error {
		if rel == "." {
			return nil
		}
		if e.IsDir() {
			if !expectedVerifierDirs[rel] {
				return fmt.Errorf("unexpected directory in verifier tree: %s", rel)
			}
			// Verify directory metadata: no group/other write.
			if e.Perm&fs.FileMode(0o022) != 0 {
				return fmt.Errorf("verifier directory %s writable by group or other (mode %04o)", rel, e.Perm)
			}
			return nil
		}
		if !expectedVerifier[rel] {
			return fmt.Errorf("unexpected file in verifier directory: %s", rel)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("verifier enumeration: %w", err)
	}

	return nil
}

// readStagedManifest opens auth-input.json via anchored no-follow handle,
// does one fresh Stat() to validate regular type, fixed staging metadata
// (mode/UID/GID/nlink) and exact expected size BEFORE any allocation or
// content read. Then reads exactly expectedSize bytes through that
// descriptor, computes SHA-256 and checks against expectedDigest. Returns
// the verified bytes and the descriptor stat info. No second Stat, no
// VerifyAdmittedFile, no second content read.
// verifyTrustInventory builds the expected trust map from the manifest
// inventory, walks the flat trust root, and verifies every entry matches.
func verifyTrustInventory(ctx context.Context, trustSub fileio.Anchor, inventory []TrustInventoryEntry, expectedManifestSize int64, expectedManifestDigest string, manifestStat fileio.EntryInfo) error {
	if len(inventory) == 0 {
		return errors.New("manifest has no trust inventory")
	}
	remaining := make(map[string]TrustInventoryEntry, len(inventory))
	for _, entry := range inventory {
		if entry.Path == "" || strings.Contains(entry.Path, "/") || strings.Contains(entry.Path, "..") {
			return fmt.Errorf("invalid trust inventory path: %q (must be flat single-component)", entry.Path)
		}
		if _, dup := remaining[entry.Path]; dup {
			return fmt.Errorf("duplicate trust inventory path: %s", entry.Path)
		}
		if entry.Type != trustEntryTypeFile {
			return fmt.Errorf("trust inventory entry %s: only regular files allowed in flat trust root", entry.Path)
		}
		if entry.Path == "auth-input.json" {
			entry.Size = expectedManifestSize
			entry.Digest = expectedManifestDigest
		}
		if entry.Size <= 0 {
			return fmt.Errorf("trust inventory entry %s: non-positive size %d", entry.Path, entry.Size)
		}
		if entry.Digest == "" {
			return fmt.Errorf("trust inventory entry %s: empty digest", entry.Path)
		}
		remaining[entry.Path] = entry
	}
	if err := trustSub.Walk(ctx, ".", fileio.WalkBounds{
		MaxEntries: len(inventory) + 4, MaxDepth: 1, MaxNameBytes: 256,
	}, func(rel string, e fileio.EntryInfo) error {
		if rel == "." {
			return nil
		}
		if e.IsDir() {
			return fmt.Errorf("unexpected directory in flat trust root: %s", rel)
		}
		want, ok := remaining[rel]
		if !ok {
			return fmt.Errorf("unexpected entry in trust root: %s", rel)
		}
		if rel == "auth-input.json" {
			if e.Ino != manifestStat.Ino || e.Dev != manifestStat.Dev {
				return fmt.Errorf("auth-input.json: walk identity differs from verified handle")
			}
			if err := checkEntryMetadata(manifestStat, want); err != nil {
				return fmt.Errorf("auth-input.json: %w", err)
			}
			delete(remaining, rel)
			return nil
		}
		if err := verifyStagedTrustMember(trustSub, rel, want, e); err != nil {
			return fmt.Errorf("trust entry %s: %w", rel, err)
		}
		delete(remaining, rel)
		return nil
	}); err != nil {
		return fmt.Errorf("trust inventory walk: %w", err)
	}
	if len(remaining) > 0 {
		missing := make([]string, 0, len(remaining))
		for path := range remaining {
			missing = append(missing, path)
		}
		return fmt.Errorf("missing trust entries: %v", missing)
	}
	return nil
}

func readStagedManifest(trustDir fileio.Anchor, expectedSize int64, expectedDigest string) ([]byte, fileio.EntryInfo, error) {
	f, err := trustDir.OpenFile("auth-input.json")
	if err != nil {
		return nil, fileio.EntryInfo{}, fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fileio.EntryInfo{}, fmt.Errorf("stat: %w", err)
	}
	if !info.IsRegular() {
		return nil, fileio.EntryInfo{}, fmt.Errorf("not a regular file (type %v)", info.Type)
	}
	// Check fixed staging metadata BEFORE allocation/read using the same
	// runner-controlled identity as the AuthInputManifest builder.
	expectedUID := uint32(os.Getuid()) //nolint:unconvert // width differs by arch
	expectedGID := uint32(os.Getgid()) //nolint:unconvert // width differs by arch
	if uint32(info.Perm) != trustFileMode {
		return nil, fileio.EntryInfo{}, fmt.Errorf("mode %04o, expected %04o", info.Perm, trustFileMode)
	}
	if info.UID != expectedUID || info.GID != expectedGID {
		return nil, fileio.EntryInfo{}, fmt.Errorf("owner uid=%d gid=%d, expected uid=%d gid=%d", info.UID, info.GID, expectedUID, expectedGID)
	}
	if info.Nlink != 1 {
		return nil, fileio.EntryInfo{}, fmt.Errorf("nlink %d, expected 1", info.Nlink)
	}
	if info.Size != expectedSize {
		return nil, fileio.EntryInfo{}, fmt.Errorf("size %d, expected %d", info.Size, expectedSize)
	}

	buf := make([]byte, expectedSize)
	n, err := io.ReadFull(io.NewSectionReader(f, 0, expectedSize), buf)
	if err != nil || int64(n) != expectedSize {
		return nil, fileio.EntryInfo{}, fmt.Errorf("read %d/%d: %w", n, expectedSize, err)
	}

	sum := sha256.Sum256(buf)
	actual := "sha256:" + hex.EncodeToString(sum[:])
	if actual != expectedDigest {
		return nil, fileio.EntryInfo{}, fmt.Errorf("digest %s, expected %s", actual, expectedDigest)
	}
	return buf, info, nil
}

// checkEntryMetadata validates file descriptor stat against expected
// inventory entry metadata: regular type, exact mode, UID/GID, nlink.
func checkEntryMetadata(info fileio.EntryInfo, want TrustInventoryEntry) error {
	if !info.IsRegular() {
		return fmt.Errorf("not regular (type %v)", info.Type)
	}
	if uint32(info.Perm) != want.Mode {
		return fmt.Errorf("mode %04o, expected %04o", info.Perm, want.Mode)
	}
	if info.UID != want.UID || info.GID != want.GID {
		return fmt.Errorf("owner uid=%d gid=%d, expected uid=%d gid=%d", info.UID, info.GID, want.UID, want.GID)
	}
	if info.Nlink != want.Nlink {
		return fmt.Errorf("nlink %d, expected %d", info.Nlink, want.Nlink)
	}
	return nil
}

// verifyStagedTrustMember opens one trust file through the anchored dir,
// does one fresh Stat on the descriptor, validates metadata against the
// declared inventory entry, correlates walk dev+ino to the descriptor,
// and hashes exactly want.Size bounded bytes. No VerifyAdmittedFile,
// no second Stat.
func verifyStagedTrustMember(trustDir fileio.Anchor, rel string, want TrustInventoryEntry, walkEntry fileio.EntryInfo) error {
	f, err := trustDir.OpenFile(rel)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	fInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if err := checkEntryMetadata(fInfo, want); err != nil {
		return err
	}
	if fInfo.Size != want.Size {
		return fmt.Errorf("size %d, expected %d", fInfo.Size, want.Size)
	}
	// Correlate walk entry identity to opened descriptor.
	if fInfo.Dev != walkEntry.Dev || fInfo.Ino != walkEntry.Ino {
		return fmt.Errorf("identity differs between walk and open")
	}

	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, want.Size))
	if err != nil || n != want.Size {
		return fmt.Errorf("read %d/%d: %w", n, want.Size, err)
	}
	actualDigest := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if actualDigest != want.Digest {
		return fmt.Errorf("digest %s, expected %s", actualDigest, want.Digest)
	}
	return nil
}

// verifyProjectedFile checks that a staged file at the given relative
// path passes the same-handle VerifyAdmittedFile protocol: pre-read fstat,
// bounded ReadAt hash, and post-read fstat on a single open file descriptor.
// expectedSize is the independently admitted size (never observed); budget
// is set to expectedSize for simple per-file checks.
func verifyProjectedFile(_ context.Context, dir fileio.Anchor, rel string, expectedSize int64, expectedDigest string) error {
	f, err := dir.OpenFile(rel)
	if err != nil {
		return fmt.Errorf("open %s: %w", rel, err)
	}
	defer f.Close()
	if err := fileio.VerifyAdmittedFile(f, expectedSize, expectedDigest, expectedSize); err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	return nil
}
