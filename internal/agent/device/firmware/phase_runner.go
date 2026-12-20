package firmware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
	if id.Action != phasePrepare && id.Action != phaseVerify {
		return phaseResult{}, errors.New("firmware phase is disabled")
	}
	if store.attemptID != id.AttemptID {
		return phaseResult{}, errors.New("firmware runner record is scoped to a different attempt")
	}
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
	if record.AttemptID == "" {
		record.AttemptID = id.AttemptID
	}
	if len(record.Accepted) == 0 && len(record.CheckpointRaw) == 0 && validation.request.Checkpoint != nil {
		record.Checkpoint = validation.request.Checkpoint
		record.CheckpointRaw, err = json.Marshal(validation.request.Checkpoint)
		if err != nil {
			return phaseResult{}, fmt.Errorf("encode initial firmware checkpoint: %w", err)
		}
	}
	if err := checkRecordedPhase(record, validation, ceiling); err != nil {
		return phaseResult{}, err
	}
	if err := validation.authorizeAcquisitionContinuation(record); err != nil {
		return phaseResult{}, err
	}
	if record.Selected != nil {
		validation.targets = record.Selected.Artifacts
	}
	err = approval.WithApprovedRelease(ctx, id.Name, id.Version, id.DescriptorDigest, func(receipt policy.Receipt) error {
		record.Pending = &id
		record.Binding = phaseBinding(id)
		record.Dispatches++
		record.PendingReceipt = &receipt
		if id.SourceIdentityDigest != "" {
			record.Acquisition.SourceIdentityDigest = id.SourceIdentityDigest
			record.Acquisition.GrantDigest = id.GrantDigest
		}
		if err := record.checkResultCapacity(validation.limits.MaxResultBytes); err != nil {
			return err
		}
		if err := store.save(record); err != nil {
			return err
		}
		return job.Start(ctx)
	})
	if err != nil {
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
	err = approval.WithApprovedRelease(ctx, id.Name, id.Version, id.DescriptorDigest, func(receipt policy.Receipt) error {
		return commitPhaseResult(store, record, accepted, out.Result, receipt)
	})
	if err != nil {
		return phaseResult{}, err
	}
	return accepted, nil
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

type phaseInvocation struct {
	binding         policy.Binding
	pin             Pin
	request         phaseRequest
	targets         []phaseTarget
	source          *phaseSource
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
	if req.Identity.SourceIdentityDigest != "" {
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
