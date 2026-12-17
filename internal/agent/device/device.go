package device

import (
	"context"
	stderrors "errors"
	"fmt"
	stdos "os"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	agent_config "github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/applications"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/console"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	firmwarepolicy "github.com/flightctl/flightctl/internal/agent/device/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/agent/device/hook"
	imagepruning "github.com/flightctl/flightctl/internal/agent/device/image_pruning"
	"github.com/flightctl/flightctl/internal/agent/device/lifecycle"
	"github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/resource"
	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systemd"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

// Agent is responsible for managing the applications, configuration and status of the device.
type Agent struct {
	firmwarePolicy         *firmwarepolicy.Manager
	firmwarePolicyUpdates  spec.Watcher
	firmwarePolicyChecked  bool
	firmwareReadiness      firmwareAdmission
	firmwareAcquisition    firmwareAcquisitionCoordinator
	name                   string
	systemdClient          *client.Systemd
	deviceWriter           fileio.Writer
	statusManager          status.Manager
	specManager            spec.Manager
	hookManager            hook.Manager
	appManager             applications.Manager
	systemdManager         systemd.Manager
	osManager              os.Manager
	policyManager          policy.Manager
	lifecycleManager       lifecycle.Manager
	resourceManager        resource.Manager
	applicationsController *applications.Controller
	configController       *config.Controller
	consoleManager         *console.Manager
	osClient               os.Client
	podmanClient           *client.Podman
	prefetchManager        dependency.PrefetchManager
	pullConfigResolver     dependency.PullConfigResolver
	registryConfig         registryconfig.Manager
	pruningManager         imagepruning.Manager
	caps                   os.Capabilities

	criticalCh           <-chan struct{}
	statusUpdateInterval util.Duration
	statusUpdateJitter   util.Duration

	backoff               wait.Backoff
	log                   *log.PrefixLogger
	readyToUpdateVersion  string
	policyBlockedVersion  string
	pendingRollbackResult *spec.RollbackInfo
}

type AgentOption func(*Agent)

func WithFirmwarePolicyReceiver(receiver *firmwarepolicy.Manager, updates spec.Watcher) AgentOption {
	return func(a *Agent) {
		a.firmwarePolicy = receiver
		a.firmwarePolicyUpdates = updates
	}
}

func WithPendingRollbackResult(result *spec.RollbackInfo) AgentOption {
	return func(a *Agent) {
		a.pendingRollbackResult = result
	}
}

type firmwareAdmission interface {
	CheckAdmission(context.Context, *v1beta1.FirmwareSpec) error
}

type firmwareAcquisitionCoordinator interface {
	Reconcile(context.Context, *v1beta1.Device, bool) (bool, string)
}

// WithFirmwareReadiness supplies the firmware admission check.
func WithFirmwareReadiness(readiness firmwareAdmission) AgentOption {
	return func(a *Agent) { a.firmwareReadiness = readiness }
}

// WithFirmwareAcquisition supplies the firmware-only prepare coordinator.
func WithFirmwareAcquisition(acquisition firmwareAcquisitionCoordinator) AgentOption {
	return func(a *Agent) { a.firmwareAcquisition = acquisition }
}

// NewAgent creates a new device agent.
func NewAgent(
	name string,
	systemdClient *client.Systemd,
	deviceWriter fileio.Writer,
	statusManager status.Manager,
	specManager spec.Manager,
	appManager applications.Manager,
	systemdManager systemd.Manager,
	statusUpdateInterval util.Duration,
	statusUpdateJitter util.Duration,
	hookManager hook.Manager,
	osManager os.Manager,
	policyManager policy.Manager,
	lifecycleManager lifecycle.Manager,
	applicationsController *applications.Controller,
	configController *config.Controller,
	resourceManager resource.Manager,
	consoleManager *console.Manager,
	osClient os.Client,
	podmanClient *client.Podman,
	prefetchManager dependency.PrefetchManager,
	pullConfigResolver dependency.PullConfigResolver,
	registryConfig registryconfig.Manager,
	pruningManager imagepruning.Manager,
	caps os.Capabilities,
	criticalCh <-chan struct{},
	backoff wait.Backoff,
	log *log.PrefixLogger,
	opts ...AgentOption,
) *Agent {
	agent := &Agent{
		name:                   name,
		systemdClient:          systemdClient,
		deviceWriter:           deviceWriter,
		statusManager:          statusManager,
		specManager:            specManager,
		hookManager:            hookManager,
		osManager:              osManager,
		policyManager:          policyManager,
		lifecycleManager:       lifecycleManager,
		appManager:             appManager,
		systemdManager:         systemdManager,
		statusUpdateInterval:   statusUpdateInterval,
		statusUpdateJitter:     statusUpdateJitter,
		applicationsController: applicationsController,
		configController:       configController,
		resourceManager:        resourceManager,
		consoleManager:         consoleManager,
		osClient:               osClient,
		podmanClient:           podmanClient,
		prefetchManager:        prefetchManager,
		pullConfigResolver:     pullConfigResolver,
		registryConfig:         registryConfig,
		pruningManager:         pruningManager,
		caps:                   caps,
		criticalCh:             criticalCh,
		backoff:                backoff,
		log:                    log,
	}
	for _, opt := range opts {
		opt(agent)
	}
	return agent
}

// Run starts the device agent reconciliation loop.
func (a *Agent) Run(ctx context.Context) error {
	criticalPushFn := func(ctx context.Context) {
		if err := a.statusManager.UpdateCritical(ctx); err != nil {
			a.log.Errorf("Critical status push: %v", err)
		}
	}

	engine := NewEngine(
		a.syncDeviceSpec,
		a.statusUpdateInterval,
		a.statusUpdate,
		time.Duration(a.statusUpdateJitter),
		a.criticalCh,
		criticalPushFn,
	)

	return engine.Run(ctx)
}

func (a *Agent) sync(ctx context.Context, current, desired *v1beta1.Device) error {
	if spec.IsRollback(current, desired) {
		// Registry sync needs the restored endpoint before probing the live runtime.
		if err := a.configController.Sync(ctx, current.Spec, desired.Spec, config.WithOnlyFile(client.DefaultCRIConfigPath)); err != nil {
			return fmt.Errorf("%w: %w: restore CRI configuration: %w", errors.ErrPhaseApplyingUpdate, errors.ErrComponentConfig, err)
		}
	} else {
		if err := a.beforeUpdate(ctx, current, desired); err != nil {
			return fmt.Errorf("%w: %w", errors.ErrPhasePreparing, err)
		}
	}

	if err := a.syncDevice(ctx, current, desired); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrPhaseApplyingUpdate, err)
	}

	if err := a.afterUpdate(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrPhaseActivatingConfig, err)
	}

	return nil
}

func (a *Agent) syncFirmwarePolicy() {
	if a.firmwarePolicy != nil {
		if !a.firmwarePolicyChecked {
			for _, kind := range []spec.Type{spec.Current, spec.Desired, spec.Rollback} {
				device, err := a.specManager.Read(kind)
				if err != nil && !stderrors.Is(err, stdos.ErrNotExist) {
					// An unreadable target cannot establish that firmware is unused.
					a.firmwarePolicy.RequirePolicy()
				}
				a.requireFirmwarePolicy(device)
			}
			a.firmwarePolicyChecked = true
		}
		// Observe published targets before the download/update policy queue.
		// A maintenance window must not delay authorization revocations.
		for a.firmwarePolicyUpdates != nil {
			device, ok, err := a.firmwarePolicyUpdates.TryPop()
			if err != nil {
				a.firmwarePolicy.RequirePolicy()
				break
			}
			if !ok {
				break
			}
			a.requireFirmwarePolicy(device)
		}
	}
}

func (a *Agent) requireFirmwarePolicy(device *v1beta1.Device) {
	if device != nil && ((device.Spec != nil && device.Spec.Firmware != nil) ||
		(device.Status != nil && device.Status.Firmware != nil && device.Status.Firmware.Attempt != nil)) {
		a.firmwarePolicy.RequirePolicy()
	}
}

func (a *Agent) syncDeviceSpec(ctx context.Context) {
	a.syncFirmwarePolicy()
	startTime := time.Now()
	a.log.Trace("Starting sync of device spec")
	defer func() {
		duration := time.Since(startTime)
		a.log.Tracef("Completed sync of device spec in %v", duration)
	}()
	a.reconcileDeviceSpec(ctx)
}

func (a *Agent) reconcileDeviceSpec(ctx context.Context) {
	desired, requeue, err := a.specManager.GetDesired(ctx)
	if err != nil {
		if a.handleMissingSpec(ctx, err) {
			return
		}
		a.log.Errorf("Failed to get desired spec: %v", err)
		return
	}
	if requeue {
		a.handleQueuedSpec(ctx, desired)
		return
	}
	a.policyBlockedVersion = ""

	a.log.Debugf("Reconciling spec version %s", desired.Version())

	current, err := a.specManager.Read(spec.Current)
	if err != nil {
		if a.handleMissingSpec(ctx, err) {
			return
		}
		a.log.Errorf("Failed to get current spec: %v", err)
		return
	}

	if a.holdFirmware(ctx, current, desired) {
		return
	}

	if err := a.checkPackageModeSpecCompat(desired); err != nil {
		a.log.Errorf("Spec rejected for package-mode device: %v", err)
		if a.specManager.IsUpgrading() {
			if setErr := a.specManager.SetUpgradeFailed(desired.Version(), desired.SpecHash()); setErr != nil {
				a.log.Errorf("Failed to set upgrade failed: %v", setErr)
			}
			a.handleFailedUpgrade(ctx, current, desired, err)
		}
		return
	}

	if syncErr := a.sync(ctx, current, desired); syncErr != nil {
		if !errors.Is(syncErr, errors.ErrUpdatePolicyNotReady) {
			a.readyToUpdateVersion = ""
		}
		// if context is canceled return to exit the sync loop
		if errors.Is(syncErr, context.Canceled) {
			return
		}

		if !a.specManager.IsUpgrading() {
			if a.failPendingRollback(ctx, syncErr) {
				return
			}
			// if the device is not upgrading, we should never see a sync error
			// because the device is in a steady state. this is a potential bug in
			// the reconciliation loop if the error is not retryable.
			if !errors.IsRetryable(syncErr) {
				a.log.Errorf("Steady state is no longer in sync: %v", syncErr)
			} else {
				a.log.Warnf("Retryable error observed during the steady state: %v", syncErr)
			}
			return
		}

		// non retryable error fails version
		if !errors.IsRetryable(syncErr) {
			a.log.Errorf("Marking template version %v as failed: %v", desired.Version(), syncErr)
			if err := a.specManager.SetUpgradeFailed(desired.Version(), desired.SpecHash()); err != nil {
				a.log.Errorf("Failed to set upgrade failed: %v", err)
			}
		}

		// handle prefetch not ready
		if errors.Is(syncErr, errors.ErrPrefetchNotReady) {
			a.handlePrefetchNotReady(ctx, syncErr)
			return
		}
		if errors.Is(syncErr, errors.ErrUpdatePolicyNotReady) || errors.Is(syncErr, errors.ErrDownloadPolicyNotReady) {
			a.log.Debugf("Waiting for update policy: %v", syncErr)
			return
		}

		// Critical resource alerts may defer update; in all cases, warn and roll back to the previous renderedVersion.
		if errors.Is(syncErr, errors.ErrCriticalResourceAlert) {
			a.log.Warnf("Requeuing version %s: %s", current.Version(), syncErr.Error())
		} else {
			a.log.Warnf("Attempting to rollback to previous renderedVersion: %s", current.Version())
		}

		a.handleFailedUpgrade(ctx, current, desired, syncErr)
		return
	}

	defer a.cleanupUpdate()

	// skip status update if the device is in a steady state and not upgrading.
	// also ensures previous failed status is not overwritten.
	if a.specManager.IsUpgrading() {
		// Wait for greenboot to mark the boot as successful before committing the spec.
		// This only applies to OS updates — greenboot validates the new OS image, not config changes.
		if a.specManager.ShouldApplyOSImageUpdate() && !a.isBootSuccessful(ctx) {
			a.log.Debug("Waiting for greenboot to mark boot as successful before upgrading spec")
			return
		}

		// reconciliation is a success, upgrade the current spec
		// This updates the spec files to reflect that all managers have successfully applied the changes
		if err := a.specManager.Upgrade(ctx); err != nil {
			if errors.IsContext(err) {
				a.log.Debugf("Sync is shutting down : %v", err)
				return
			}
			a.log.Errorf("Failed to upgrade spec: %v", err)
			return
		}
		if err := a.updatedStatus(ctx, desired); err != nil {
			a.log.Warnf("Failed updating status: %v", err)
		}
		a.pruningManager.RequestPrune()
	} else {
		a.confirmPendingRollback(ctx, desired)
		a.log.Debug("No upgrade in progress, skipping status update")
	}

	// execute pruning after successful spec application and update
	// All managers have read and applied the spec changes, and the spec files have been updated
	// Pruning errors are logged but don't block reconciliation
	if a.pruningManager.PrunePending() {
		if err := a.pruningManager.Prune(ctx); err != nil {
			a.log.Warnf("Pruning completed with errors: %v", err)
			// Don't return error - pruning failures must not block reconciliation
		}
	}
}

func (a *Agent) handleQueuedSpec(ctx context.Context, desired *v1beta1.Device) {
	if desired == nil {
		a.reconcileHeldFirmwareAcquisition(ctx)
	}
	a.reportQueuedPreparing(ctx, desired)
	a.log.Trace("Requeueing spec")
}

// reconcileHeldFirmwareAcquisition keeps an in-flight firmware phase moving
// when the queue cannot provide a spec, using the last persisted desired spec
// instead of asking the service for another render.
func (a *Agent) reconcileHeldFirmwareAcquisition(ctx context.Context) {
	if a.firmwareAcquisition == nil {
		return
	}
	desired, err := a.specManager.Read(spec.Desired)
	if err != nil {
		return
	}
	a.holdFirmwareAcquisition(ctx, desired)
}

func (a *Agent) holdFirmwareAcquisition(ctx context.Context, desired *v1beta1.Device) bool {
	if a.firmwareAcquisition == nil {
		return false
	}
	// Acquisition is download work. Let the coordinator retire or hold an
	// existing attempt, but do not dispatch or assess the host outside the
	// download window.
	downloadAdmitted := false
	if desired != nil {
		downloadAdmitted = a.specManager.CheckPolicy(ctx, policy.Download, desired.Version()) == nil
	}
	hold, message := a.firmwareAcquisition.Reconcile(ctx, desired, downloadAdmitted)
	if err := a.specManager.SetHeld(desired.Version(), hold); err != nil {
		a.log.Warnf("Failed to update firmware hold for spec version %s: %v", desired.Version(), err)
	}
	if hold {
		a.reportFirmwareHold(ctx, message)
	}
	return hold
}

// holdFirmware blocks the normal lifecycle while acquisition or admission still
// owns the desired firmware target. The consumed desired spec is the only
// target the coordinator evaluates, so it observes new versions, cancellation,
// and retries without asking the service for another render. A held version
// keeps the same desired spec available to the next sync instead of consuming
// queue retries.
func (a *Agent) holdFirmware(ctx context.Context, current, desired *v1beta1.Device) bool {
	return a.holdFirmwareAcquisition(ctx, desired) || a.holdFirmwareUpdate(ctx, current, desired)
}

func (a *Agent) holdFirmwareUpdate(ctx context.Context, current, desired *v1beta1.Device) bool {
	err := a.checkFirmwareAdmission(ctx, current, desired)
	if err == nil {
		return false
	}
	a.reportFirmwareHold(ctx, err.Error())
	return true
}

func (a *Agent) reportFirmwareHold(ctx context.Context, message string) {
	a.readyToUpdateVersion = ""
	if ctx.Err() == nil {
		if err := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
			Type: v1beta1.ConditionTypeDeviceUpdating, Status: v1beta1.ConditionStatusTrue,
			Reason: "FirmwareAdmissionHeld", Message: message,
		}); err != nil {
			a.log.Warnf("Failed setting firmware admission status: %v", err)
		}
	}
}

func firmwareAttemptOutstanding(status *v1beta1.DeviceStatus) bool {
	if status == nil || status.Firmware == nil || status.Firmware.Attempt == nil {
		return false
	}
	switch status.Firmware.Attempt.Phase {
	case v1beta1.FirmwareAttemptPhaseSucceeded, v1beta1.FirmwareAttemptPhaseFailed, v1beta1.FirmwareAttemptPhaseCanceled:
		return false
	default:
		return true
	}
}

func (a *Agent) checkFirmwareAdmission(ctx context.Context, current, desired *v1beta1.Device) error {
	var target *v1beta1.FirmwareSpec
	if desired.Spec != nil {
		target = desired.Spec.Firmware
	}
	mayMutate := target != nil || (current.Spec != nil && current.Spec.Firmware != nil) ||
		firmwareAttemptOutstanding(current.Status) || firmwareAttemptOutstanding(desired.Status)
	if !mayMutate && a.firmwareReadiness != nil {
		mayMutate = firmwareAttemptOutstanding(a.statusManager.Get(ctx))
	}
	if !mayMutate {
		return nil
	}
	if a.firmwareReadiness == nil {
		return errors.ErrFirmwareAdmissionHeld
	}
	return a.firmwareReadiness.CheckAdmission(ctx, target)
}

// checkPackageModeSpecCompat validates that a package-mode device can satisfy
// the desired spec. Returns a non-retryable error if the spec contains an OS
// target (image or catalogItemRef) that package-mode devices cannot fulfill.
func (a *Agent) checkPackageModeSpecCompat(desired *v1beta1.Device) error {
	if a.caps.OsMode != v1beta1.OsModePackage {
		return nil
	}
	if desired.Spec == nil || desired.Spec.Os == nil {
		return nil
	}
	if desired.Spec.Os.Image != "" {
		return fmt.Errorf("package-mode device cannot satisfy spec with os.image %q: %w", desired.Spec.Os.Image, errors.ErrNoRetry)
	}
	if desired.Spec.Os.CatalogItemRef != nil {
		return fmt.Errorf("package-mode device cannot satisfy spec with OS catalog reference %s/%s: %w",
			desired.Spec.Os.CatalogItemRef.Catalog, desired.Spec.Os.CatalogItemRef.Item, errors.ErrNoRetry)
	}
	return nil
}

// handleMissingSpec checks if the error is due to a missing spec file. If so,
// it pushes an error status to the server and terminates the process so that
// systemd restarts the agent. On restart, Ensure() resets all specs to "0".
func (a *Agent) handleMissingSpec(ctx context.Context, err error) bool {
	if !errors.Is(err, errors.ErrMissingRenderedSpec) {
		return false
	}
	msg := fmt.Sprintf("Spec file missing at runtime: %v", err)
	a.log.Errorf("%s", msg)
	updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, updateErr := a.statusManager.Update(updateCtx, status.SetDeviceSummary(v1beta1.DeviceSummaryStatus{
		Status: v1beta1.DeviceSummaryStatusError,
		Info:   lo.ToPtr(msg),
	}))
	if updateErr != nil {
		a.log.Warnf("Failed to push error status before exit: %v", updateErr)
	}
	a.log.Fatalf("Exiting due to missing spec file")
	return true
}

func (a *Agent) handleFailedUpgrade(ctx context.Context, current, desired *v1beta1.Device, syncErr error) {
	rebootPending, rollbackErr := a.rollbackDevice(ctx, current, desired, syncErr, a.sync)
	if rollbackErr != nil {
		a.log.Errorf("Rollback did not complete cleanly: %v", rollbackErr)
	}
	if rebootPending {
		return
	}
	if rollbackErr == nil && errors.IsRetryable(syncErr) {
		a.handleSyncError(ctx, desired, syncErr)
		return
	}

	outcome := v1beta1.DeviceUpdateContextRollbackCompleted
	cause := ""
	if rollbackErr != nil {
		outcome = v1beta1.DeviceUpdateContextRollbackFailed
		cause = rollbackErr.Error()
	}
	a.cleanupUpdate()
	originalError := formatSyncErrorMessage(desired, syncErr)
	a.log.Error(fmt.Sprintf("Failed to update to renderedVersion: %s: %v", desired.Version(), syncErr), errors.FormatError(syncErr).Timestamp)
	result := spec.RollbackInfo{
		ErrorMessage: originalError,
		Cause:        cause,
		Outcome:      outcome,
	}
	if err := a.specManager.RecordRollbackResult(ctx, outcome, cause, originalError); err != nil {
		a.log.Errorf("Failed to persist rollback result: %v", err)
		a.pendingRollbackResult = &result
		return
	}
	if err := reportTerminalRollback(ctx, a.statusManager, result); err != nil {
		a.log.Warnf("Failed to report rollback result: %v", err)
	}
}

func reportTerminalRollback(ctx context.Context, manager status.Manager, info spec.RollbackInfo) error {
	_, err := manager.Update(ctx, status.SetCondition(v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusFalse,
		Reason:  string(v1beta1.UpdateStateError),
		Message: rollbackResultMessage(info),
	}), func(deviceStatus *v1beta1.DeviceStatus) error {
		deviceStatus.UpdateContext = &info.Outcome
		return nil
	})
	return err
}

func rollbackResultMessage(info spec.RollbackInfo) string {
	result := "rollback completed"
	switch info.Outcome {
	case v1beta1.DeviceUpdateContextRollbackFailed:
		result = "rollback failed"
	case v1beta1.DeviceUpdateContextRollbackTimedOut:
		result = "rollback timed out"
	}
	if info.Cause != "" {
		result += ": " + log.Truncate(info.Cause, 80)
	}
	if info.ErrorMessage == "" {
		return result
	}
	return log.Truncate(info.ErrorMessage, status.MaxMessageLength-len(result)-5) + "; " + result
}

func (a *Agent) rollbackDevice(ctx context.Context, current, desired *v1beta1.Device, syncErr error, syncFn func(context.Context, *v1beta1.Device, *v1beta1.Device) error) (bool, error) {
	a.reportRollingBack(ctx, current)

	needsOSRollback := false
	if !errors.IsRetryable(syncErr) && a.specManager.ShouldApplyOSImageUpdate() {
		_, isReconciled, err := a.specManager.CheckOsReconciliation(ctx)
		if err != nil {
			a.log.Errorf("Failed to check OS reconciliation: %v", err)
		} else {
			needsOSRollback = isReconciled
		}
	}

	if needsOSRollback {
		rollbackSyncErr := syncFn(ctx, desired, current)
		if rollbackSyncErr != nil {
			a.log.Warnf("Rollback sync completed with errors, proceeding with OS rollback: %v", rollbackSyncErr)
		}
		a.reportRollingBack(ctx, current)
		syncMsg := formatSyncErrorMessage(desired, syncErr)
		// shortcut: a failed disk write can lose the original error after reboot;
		// keep rebooting to recover the OS and add a second durable store if needed.
		if rollbackSyncErr != nil {
			if err := a.specManager.RecordRollbackResult(ctx, v1beta1.DeviceUpdateContextRollbackFailed, rollbackSyncErr.Error(), syncMsg); err != nil {
				a.log.Errorf("Failed to persist rollback sync failure: %v", err)
			}
		} else if err := a.specManager.RecordRollbackError(ctx, syncMsg); err != nil {
			a.log.Errorf("Failed to persist rollback error: %v", err)
		}

		rollbackDevice, err := a.specManager.Read(spec.Rollback)
		if err != nil {
			return false, fmt.Errorf("reading rollback spec for OS rollback: %w", err)
		}
		if err := a.rebootIntoRollbackOS(ctx, rollbackDevice.Spec, syncMsg); err != nil {
			return false, err
		}
		return true, nil
	}

	if err := a.specManager.Rollback(ctx); err != nil {
		return false, err
	}

	return false, syncFn(ctx, desired, current)
}

func (a *Agent) reportRollingBack(ctx context.Context, current *v1beta1.Device) {
	_, err := a.statusManager.Update(ctx, func(deviceStatus *v1beta1.DeviceStatus) error {
		if deviceStatus.Summary.Status == v1beta1.DeviceSummaryStatusRebooting {
			// Unknown inherits the stored reboot summary; Online lets the server recalculate it.
			deviceStatus.Summary.Status = v1beta1.DeviceSummaryStatusOnline
			deviceStatus.Summary.Info = nil
		}
		return nil
	}, status.SetCondition(v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusTrue,
		Reason:  string(v1beta1.UpdateStateRollingBack),
		Message: "Device is rolling back to the previous renderedVersion: " + current.Version(),
	}))
	if err != nil {
		a.log.Warnf("Failed setting status: %v", err)
	}
}

func (a *Agent) rebootIntoRollbackOS(ctx context.Context, rollbackSpec *v1beta1.DeviceSpec, syncMsg string) error {
	if err := a.hookManager.OnBeforeRebooting(ctx); err != nil {
		a.log.Errorf("Error executing BeforeRebooting hook: %v", err)
		return err
	}

	infoMsg := fmt.Sprintf("Device is rebooting into rollback OS: %s", rollbackSpec.Os.Image)
	if syncMsg != "" {
		infoMsg = fmt.Sprintf("%s: %s", infoMsg, syncMsg)
	}
	infoMsg = log.Truncate(infoMsg, status.MaxMessageLength)
	_, updateErr := a.statusManager.Update(ctx, status.SetDeviceSummary(v1beta1.DeviceSummaryStatus{
		Status: v1beta1.DeviceSummaryStatusRebooting,
		Info:   lo.ToPtr(infoMsg),
	}), status.SetCondition(v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusTrue,
		Reason:  string(v1beta1.UpdateStateRollingBack),
		Message: infoMsg,
	}))
	if updateErr != nil {
		a.log.Warnf("Failed setting status: %v", updateErr)
	}

	return a.osManager.Rollback(ctx, rollbackSpec)
}

func (a *Agent) updatedStatus(ctx context.Context, desired *v1beta1.Device) error {
	updateErr := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusFalse,
		Reason:  string(v1beta1.UpdateStateUpdated),
		Message: fmt.Sprintf("Updated to desired renderedVersion: %s", desired.Version()),
	})
	if updateErr != nil {
		a.log.Warnf("Failed setting status: %v", updateErr)
	}

	updateFns := []status.UpdateStatusFn{
		status.SetConfig(v1beta1.DeviceConfigStatus{
			RenderedVersion: desired.Version(),
		}),
	}

	if desired.Spec.Os != nil {
		osStatus, err := a.osClient.Status(ctx)
		if err != nil {
			return err
		}

		updateFns = append(updateFns, status.SetOSImage(v1beta1.DeviceOsStatus{
			Image:       desired.Spec.Os.Image,
			ImageDigest: osStatus.GetBootedImageDigest(),
		}))
	}

	_, updateErr = a.statusManager.Update(ctx, updateFns...)
	if updateErr != nil {
		a.log.Warnf("Failed setting status: %v", updateErr)
	}

	return nil
}

func (a *Agent) statusUpdate(ctx context.Context) {
	startTime := time.Now()
	a.log.Trace("Started collecting device status")
	defer func() {
		duration := time.Since(startTime)
		a.log.Tracef("Completed pushing device status in: %v", duration)
	}()

	a.retryPendingRollbackResult(ctx)
	if err := a.statusManager.Sync(ctx); err != nil {
		a.log.Errorf("Syncing status: %v", err)
	}
}

func (a *Agent) retryPendingRollbackResult(ctx context.Context) {
	if a.pendingRollbackResult == nil || a.pendingRollbackResult.Outcome == "" {
		return
	}
	result := *a.pendingRollbackResult
	if err := a.specManager.RecordRollbackResult(ctx, result.Outcome, result.Cause, result.ErrorMessage); err != nil {
		a.log.Warnf("Retrying rollback result persistence: %v", err)
		return
	}
	a.pendingRollbackResult = nil
	if err := reportTerminalRollback(ctx, a.statusManager, result); err != nil {
		a.log.Warnf("Failed to report persisted rollback result: %v", err)
	}
}

func (a *Agent) failPendingRollback(ctx context.Context, syncErr error) bool {
	if a.pendingRollbackResult == nil || a.pendingRollbackResult.Outcome != "" || errors.IsRetryable(syncErr) {
		return false
	}
	a.pendingRollbackResult.Outcome = v1beta1.DeviceUpdateContextRollbackFailed
	a.pendingRollbackResult.Cause = syncErr.Error()
	a.retryPendingRollbackResult(ctx)
	return true
}

func (a *Agent) confirmPendingRollback(ctx context.Context, desired *v1beta1.Device) {
	if a.pendingRollbackResult == nil || a.pendingRollbackResult.Outcome != "" || desired == nil || desired.Spec == nil {
		return
	}
	info := *a.pendingRollbackResult
	if desired.Spec.Os != nil && desired.Spec.Os.Image != "" {
		_, reconciled, err := a.specManager.CheckOsReconciliation(ctx)
		if err != nil {
			a.log.Warnf("Confirming OS rollback result: %v", err)
			return
		}
		if !reconciled {
			return
		}
	}
	info.Outcome = v1beta1.DeviceUpdateContextRollbackCompleted
	if err := a.specManager.RecordRollbackResult(ctx, info.Outcome, "", info.ErrorMessage); err != nil {
		a.pendingRollbackResult = &info
		a.log.Warnf("Persisting confirmed rollback result: %v", err)
		return
	}
	a.pendingRollbackResult = nil
	if err := reportTerminalRollback(ctx, a.statusManager, info); err != nil {
		a.log.Warnf("Reporting confirmed rollback result: %v", err)
	}
}

func (a *Agent) reportPreparing(ctx context.Context, desired *v1beta1.Device) bool {
	a.pendingRollbackResult = nil
	a.readyToUpdateVersion = ""
	if err := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusTrue,
		Reason:  string(v1beta1.UpdateStatePreparing),
		Message: fmt.Sprintf("Device is preparing an update to renderedVersion: %s", desired.Version()),
	}); err != nil {
		a.log.Warnf("Failed setting status: %v", err)
		return false
	}
	return true
}

func (a *Agent) reportQueuedPreparing(ctx context.Context, desired *v1beta1.Device) {
	if desired != nil && a.policyBlockedVersion != desired.Version() {
		if a.reportPreparing(ctx, desired) {
			a.policyBlockedVersion = desired.Version()
		}
	}
}

func (a *Agent) beforeUpdate(ctx context.Context, current, desired *v1beta1.Device) error {
	if err := a.resourceManager.BeforeUpdate(ctx, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentResources, err)
	}

	if a.resourceManager.IsCriticalAlert(resource.CPUMonitorType) {
		return fmt.Errorf("%w: %w", errors.ErrComponentResources,
			fmt.Errorf("%w: %w", errors.WithElement("CPU"), errors.ErrCriticalResourceAlert))
	}
	if a.resourceManager.IsCriticalAlert(resource.MemoryMonitorType) {
		return fmt.Errorf("%w: %w", errors.ErrComponentResources,
			fmt.Errorf("%w: %w", errors.WithElement("Memory"), errors.ErrCriticalResourceAlert))
	}

	// Keep readiness visible when only the update-policy gate is being retried.
	if a.specManager.IsUpgrading() && a.readyToUpdateVersion != desired.Version() {
		a.reportPreparing(ctx, desired)
	}

	if err := a.specManager.CheckPolicy(ctx, policy.Download, desired.Version()); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentDownloadPolicy, err)
	}

	a.pullConfigResolver.BeforeUpdate(desired.Spec)
	if err := a.registryConfig.BeforeUpdate(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentConfig, err)
	}

	a.prefetchManager.RegisterOCICollector(a.appManager)
	if a.specManager.ShouldApplyOSImageUpdate() {
		a.prefetchManager.RegisterOCICollector(a.osManager)
	}

	// Record image/artifact references before upgrade starts
	// This captures the "before" state so we can determine what to prune after upgrade
	// This has to run before prefetch manager since it may return retryable error if targets are not ready
	if a.specManager.IsUpgrading() {
		if err := a.pruningManager.RecordReferences(ctx, current, desired); err != nil {
			a.log.Warnf("Failed to record image/artifact references before upgrade: %v", err)
			// Don't return error - reference recording failures must not block reconciliation
		}
	}

	// Compute osUpdatePending once for both prefetch and app managers
	osUpdatePending, err := a.specManager.ShouldApplyOSImageUpdatePending(ctx)
	if err != nil {
		return fmt.Errorf("checking OS update pending: %w", err)
	}
	// Reconcile OS delta status even for app-only updates, where the OS manager
	// may not be registered as an OCI collector.
	if err := a.osManager.BeforeUpdate(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentOS, err)
	}

	if err := a.prefetchManager.BeforeUpdate(ctx, current.Spec, desired.Spec,
		dependency.WithOSUpdatePending(osUpdatePending)); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentPrefetch, err)
	}

	if err := a.appManager.BeforeUpdate(ctx, desired.Spec,
		applications.WithOSUpdatePending(osUpdatePending)); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentApplications, err)
	}

	if err := a.hookManager.OnBeforeUpdating(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentHooks, err)
	}

	// Report readiness before the update-policy gate so a wait remains Staged.
	if a.specManager.IsUpgrading() {
		updateErr := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
			Type:    v1beta1.ConditionTypeDeviceUpdating,
			Status:  v1beta1.ConditionStatusTrue,
			Reason:  string(v1beta1.UpdateStateReadyToUpdate),
			Message: fmt.Sprintf("Device is ready to apply update to renderedVersion: %s", desired.Version()),
		})
		if updateErr != nil {
			a.log.Warnf("Failed setting status: %v", updateErr)
		} else {
			a.readyToUpdateVersion = desired.Version()
		}
	}

	if err := a.specManager.CheckPolicy(ctx, policy.Update, desired.Version()); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentUpdatePolicy, err)
	}
	a.readyToUpdateVersion = ""

	return nil
}

func (a *Agent) syncDevice(ctx context.Context, current, desired *v1beta1.Device) error {
	if a.specManager.IsUpgrading() {
		updateErr := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
			Type:    v1beta1.ConditionTypeDeviceUpdating,
			Status:  v1beta1.ConditionStatusTrue,
			Reason:  string(v1beta1.UpdateStateApplyingUpdate),
			Message: fmt.Sprintf("Device is applying renderedVersion: %s", desired.Version()),
		})
		if updateErr != nil {
			a.log.Warnf("Failed setting status: %v", updateErr)
		}
	}

	handlerOutputs, err := a.registryConfig.Sync(ctx, desired.Spec)
	if err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentConfig, err)
	}

	if err := a.applicationsController.Sync(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentApplications, err)
	}

	if err := a.hookManager.Sync(current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentHooks, err)
	}

	if err := a.configController.Sync(ctx, current.Spec, desired.Spec, config.WithHandlerOutputPaths(handlerOutputs)); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentConfig, err)
	}

	if err := a.systemdControllerSync(ctx, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentSystemd, err)
	}

	if err := a.lifecycleManager.Sync(ctx, current.Spec, desired.Spec); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentLifecycle, err)
	}

	// NOTE: policy manager is reconciled early in sync() so that the agent
	// can correct for an invalid policy.

	return nil
}

func (a *Agent) systemdControllerSync(_ context.Context, desired *v1beta1.DeviceSpec) error {
	var matchPatterns []string
	if desired.Systemd != nil {
		matchPatterns = lo.FromPtr(desired.Systemd.MatchPatterns)
	}

	if err := a.systemdManager.EnsurePatterns(matchPatterns); err != nil {
		return err
	}

	return nil
}

func (a *Agent) afterUpdate(ctx context.Context, current, desired *v1beta1.DeviceSpec) error {
	a.log.Debug("Executing after update actions")
	defer a.log.Debug("Finished executing after update actions")

	if err := a.registryConfig.AfterUpdate(ctx, desired); err != nil {
		return fmt.Errorf("%w: %w", errors.ErrComponentConfig, err)
	}

	// execute after update for lifecycle
	if err := a.lifecycleManager.AfterUpdate(ctx, current, desired); err != nil {
		a.log.Errorf("Error executing lifecycle: %v", err)
		return err
	}

	_, isOSReconciled, err := a.specManager.CheckOsReconciliation(ctx)
	if err != nil {
		a.log.Errorf("Error checking is os reconciled: %v", err)
		return err
	}

	// execute after update for os first so that the activation of the spec is
	// after the os is updated.This happens because the os update requires a
	// reboot so the lower blocks are not executed until after reboot.
	if !isOSReconciled && a.specManager.ShouldApplyOSImageUpdate() {
		if err = a.afterUpdateOS(ctx, desired); err != nil {
			a.log.Errorf("Error executing OS: %v", err)
			return err
		}
		return nil
	}

	// execute after update hooks. in the new OS image case, these will fire after the reboot
	// TODO: handle rebooted
	rebooted := false
	if err := a.hookManager.OnAfterUpdating(ctx, current, desired, rebooted); err != nil {
		a.log.Errorf("Error executing AfterUpdating hook: %v", err)
		return err
	}

	// execute after update for applications
	if err := a.appManager.AfterUpdate(ctx); err != nil {
		a.log.Errorf("Error executing actions: %v", err)
		return err
	}

	return nil
}

func (a *Agent) afterUpdateOS(ctx context.Context, desired *v1beta1.DeviceSpec) error {
	if desired.Os == nil {
		a.log.Debug("No OS image to update")
		return nil
	}

	osImage := desired.Os.Image

	if err := a.osManager.AfterUpdate(ctx, desired); err != nil {
		a.log.Errorf("Error staging OS: %v", err)
		return err
	}

	if err := a.hookManager.OnBeforeRebooting(ctx); err != nil {
		a.log.Errorf("Error executing BeforeRebooting hook: %v", err)
		return err
	}

	if err := a.specManager.CreateRollback(ctx); err != nil {
		return err
	}

	infoMsg := fmt.Sprintf("Device is rebooting into OS image: %s", osImage)

	_, updateErr := a.statusManager.Update(ctx, status.SetDeviceSummary(v1beta1.DeviceSummaryStatus{
		Status: v1beta1.DeviceSummaryStatusRebooting,
		Info:   lo.ToPtr(infoMsg),
	}))
	if updateErr != nil {
		a.log.Warnf("Failed setting status: %v", updateErr)
	}

	updateErr = a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusTrue,
		Reason:  string(v1beta1.UpdateStateRebooting),
		Message: infoMsg,
	})
	if updateErr != nil {
		a.log.Warnf("Failed setting status: %v", updateErr)
	}

	return a.osManager.Reboot(ctx, desired)
}

func (a *Agent) handleSyncError(ctx context.Context, desired *v1beta1.Device, syncErr error) {
	if syncErr == nil {
		return
	}

	version := desired.Version()
	conditionUpdate := v1beta1.Condition{
		Type: v1beta1.ConditionTypeDeviceUpdating,
	}

	se := errors.FormatError(syncErr)
	if !errors.IsRetryable(syncErr) {
		msg := fmt.Sprintf("Failed to update to renderedVersion: %s: %v", version, syncErr.Error())
		conditionUpdate.Reason = string(v1beta1.UpdateStateError)
		conditionUpdate.Message = formatSyncErrorMessage(desired, syncErr)
		conditionUpdate.Status = v1beta1.ConditionStatusFalse
		a.cleanupUpdate()
		a.log.Error(msg, se.Timestamp)
	} else {
		msg := fmt.Sprintf("Failed to update to renderedVersion: %s: retrying: %v", version, syncErr.Error())
		conditionUpdate.Reason = string(v1beta1.UpdateStateApplyingUpdate)
		conditionUpdate.Message = log.Truncate(msg, status.MaxMessageLength)
		conditionUpdate.Status = v1beta1.ConditionStatusTrue
		a.log.Warn(msg, se.Timestamp)
		if se.Phase != nil || se.Component != nil {
			conditionUpdate.Message = log.Truncate(se.Message(), status.MaxMessageLength)
		}
	}
	if err := a.statusManager.UpdateCondition(ctx, conditionUpdate); err != nil {
		a.log.Warnf("Failed to update device status condition: %v", err)
	}
}

func (a *Agent) cleanupUpdate() {
	a.prefetchManager.Cleanup()
	a.pullConfigResolver.Cleanup()
	if err := a.registryConfig.Cleanup(); err != nil {
		a.log.Warnf("Cleaning up staged registry configuration: %v", err)
	}
}

func formatSyncErrorMessage(desired *v1beta1.Device, syncErr error) string {
	se := errors.FormatError(syncErr)
	msg := fmt.Sprintf("Failed to update to renderedVersion: %s: %v", desired.Version(), syncErr.Error())
	if se.Phase != nil || se.Component != nil {
		msg = se.Message()
	}
	return log.Truncate(msg, status.MaxMessageLength)
}

func (a *Agent) handlePrefetchNotReady(ctx context.Context, syncErr error) {
	statusMsg := a.prefetchManager.StatusMessage(ctx)
	a.log.Debugf("Image prefetch in progress: %s", statusMsg)

	// rollback the spec to the previous version
	if err := a.specManager.Rollback(ctx); err != nil {
		a.log.Errorf("Failed to rollback spec: %v", err)
	}

	updateStatusErr := a.statusManager.UpdateCondition(ctx, v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusTrue,
		Reason:  string(v1beta1.UpdateStatePreparing),
		Message: statusMsg,
	})
	if updateStatusErr != nil {
		a.log.Warnf("Failed to update status for image prefetch progress: %v", updateStatusErr)
	}
}

// ReloadConfig reloads the device agent configuration.
// This is called when the device agent is reloaded.
func (a *Agent) ReloadConfig(ctx context.Context, config *agent_config.Config) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// reload the config for the device agent
	if config.LogLevel != "" {
		a.log.Infof("Updating log level to %s", config.LogLevel)
		a.log.Level(config.LogLevel)
	}
	return nil
}

// isBootSuccessful checks if greenboot has marked the current boot as successful
// by checking if boot-complete.target has been reached. This target is activated
// by greenboot after all required health checks in required.d/ pass.
// Returns true if boot-complete.target is active, or if greenboot is not installed.
func (a *Agent) isBootSuccessful(ctx context.Context) bool {
	// Defensive check: greenboot is a hard RPM dependency, but the agent binary
	// may be deployed without RPM (e.g., dev/test environments). If greenboot is
	// absent, boot-complete.target stays inactive forever — don't block on it.
	enabled, err := a.systemdClient.IsEnabled(ctx, "greenboot-healthcheck.service")
	if err != nil {
		a.log.Warnf("Failed to check greenboot-healthcheck.service: %v", err)
		return true
	}
	if !enabled {
		return true
	}

	active, err := a.systemdClient.IsActive(ctx, "boot-complete.target")
	if err != nil {
		a.log.Warnf("Failed to check boot-complete.target: %v", err)
		return true
	}
	return active
}
