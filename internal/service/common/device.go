package common

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/flightctl/flightctl/internal/domain"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

const (
	ApplicationStatusInfoHealthy      = "Device's application workloads are healthy."
	ApplicationStatusInfoUndefined    = "Device has not reported any application workloads yet."
	DeviceStatusInfoHealthy           = "Device's system resources are healthy."
	DeviceStatusInfoRebooting         = "Device is rebooting."
	DeviceStatusInfoAwaitingReconnect = "Device has not reconnected since restore to confirm its current state."
	DeviceStatusInfoConflictPaused    = "Device reconciliation is paused due to a state conflict between the service and the device's agent; manual intervention is required."
	CPUIsCritical                     = "CPU utilization has reached a critical level."
	CPUIsWarning                      = "CPU utilization has reached a warning level."
	CPUIsNormal                       = "CPU utilization has returned to normal."
	MemoryIsCritical                  = "Memory utilization has reached a critical level."
	MemoryIsWarning                   = "Memory utilization has reached a warning level."
	MemoryIsNormal                    = "Memory utilization has returned to normal."
	DiskIsCritical                    = "Disk utilization has reached a critical level."
	DiskIsWarning                     = "Disk utilization has reached a warning level."
	DiskIsNormal                      = "Disk utilization has returned to normal."

	// deviceDisconnectedInfoPrefix is the stable prefix of the service-owned
	// disconnect message. It lets the reconnect path recognize the synthetic
	// summary the service wrote while the device was offline.
	deviceDisconnectedInfoPrefix = "Device is disconnected (last seen more than "
)

func deviceDisconnectedInfo() *string {
	return lo.ToPtr(fmt.Sprintf("%s%s).", deviceDisconnectedInfoPrefix, humanize.Time(time.Now().Add(-domain.DeviceDisconnectedTimeout))))
}

func isDeviceDisconnectedSummary(summary domain.DeviceApplicationsSummaryStatus) bool {
	return summary.Status == domain.ApplicationsSummaryStatusUnknown &&
		summary.Info != nil && strings.HasPrefix(*summary.Info, deviceDisconnectedInfoPrefix)
}

func agentStatusVersionsEqual(a, b *int64) bool {
	return lo.FromPtr(a) == lo.FromPtr(b)
}

type DeviceSuccessEvent func(ctx context.Context, created bool, resourceKind domain.ResourceKind, resourceName string, updateDetails *domain.ResourceUpdatedDetailsUpdatedFields, log logrus.FieldLogger) *domain.Event
type DeviceFailureEvent func(ctx context.Context, created bool, resourceKind domain.ResourceKind, resourceName string, status domain.Status) *domain.Event

type ResourceUpdate struct {
	Reason  domain.EventReason
	Details string
}
type ResourceUpdates []ResourceUpdate

type GetResourceEventFromUpdateDetailsFunc func(ctx context.Context, update ResourceUpdate) *domain.Event

type statusType map[domain.DeviceResourceStatusType]ResourceUpdate

var (
	cpuStatus = statusType{
		domain.DeviceResourceStatusCritical: ResourceUpdate{Reason: domain.EventReasonDeviceCPUCritical, Details: CPUIsCritical},
		domain.DeviceResourceStatusWarning:  ResourceUpdate{Reason: domain.EventReasonDeviceCPUWarning, Details: CPUIsWarning},
		domain.DeviceResourceStatusHealthy:  ResourceUpdate{Reason: domain.EventReasonDeviceCPUNormal, Details: CPUIsNormal},
	}

	memoryStatus = statusType{
		domain.DeviceResourceStatusCritical: ResourceUpdate{Reason: domain.EventReasonDeviceMemoryCritical, Details: MemoryIsCritical},
		domain.DeviceResourceStatusWarning:  ResourceUpdate{Reason: domain.EventReasonDeviceMemoryWarning, Details: MemoryIsWarning},
		domain.DeviceResourceStatusHealthy:  ResourceUpdate{Reason: domain.EventReasonDeviceMemoryNormal, Details: MemoryIsNormal},
	}

	diskStatus = statusType{
		domain.DeviceResourceStatusCritical: ResourceUpdate{Reason: domain.EventReasonDeviceDiskCritical, Details: DiskIsCritical},
		domain.DeviceResourceStatusWarning:  ResourceUpdate{Reason: domain.EventReasonDeviceDiskWarning, Details: DiskIsWarning},
		domain.DeviceResourceStatusHealthy:  ResourceUpdate{Reason: domain.EventReasonDeviceDiskNormal, Details: DiskIsNormal},
	}
)

func UpdateServiceSideStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device, fleetStore fleetstore.Store, log logrus.FieldLogger, stash ...*domain.ApplicationSummaryStash) bool {
	if device == nil {
		return false
	}
	if device.Status == nil {
		device.Status = lo.ToPtr(domain.NewDeviceStatus())
	}

	deviceStatusChanged := updateServerSideDeviceStatus(device)
	updatedStatusChanged := updateServerSideDeviceUpdatedStatus(device, ctx, fleetStore, log, orgId)
	applicationStatusChanged := UpdateServerSideApplicationStatus(device, stash...)
	lifecycleStatusChanged := updateServerSideLifecycleStatus(device)

	return deviceStatusChanged || updatedStatusChanged || applicationStatusChanged || lifecycleStatusChanged
}

func resourcesCpu(cpu domain.DeviceResourceStatusType, resourceErrors *[]string, resourceDegradations *[]string) {
	switch cpu {
	case domain.DeviceResourceStatusCritical:
		*resourceErrors = append(*resourceErrors, CPUIsCritical) // TODO: add current threshold (>X% for more than Y minutes)
	case domain.DeviceResourceStatusWarning:
		*resourceDegradations = append(*resourceDegradations, CPUIsWarning) // TODO: add current threshold (>X% for more than Y minutes)
	}
}

func resourcesMemory(memory domain.DeviceResourceStatusType, resourceErrors *[]string, resourceDegradations *[]string) {
	switch memory {
	case domain.DeviceResourceStatusCritical:
		*resourceErrors = append(*resourceErrors, MemoryIsCritical) // TODO: add current threshold (>X% for more than Y minutes)
	case domain.DeviceResourceStatusWarning:
		*resourceDegradations = append(*resourceDegradations, MemoryIsWarning) // TODO: add current threshold (>X% for more than Y minutes)
	}
}

func resourcesDisk(disk domain.DeviceResourceStatusType, resourceErrors *[]string, resourceDegradations *[]string) {
	switch disk {
	case domain.DeviceResourceStatusCritical:
		*resourceErrors = append(*resourceErrors, DiskIsCritical) // TODO: add current threshold (>X% for more than Y minutes)
	case domain.DeviceResourceStatusWarning:
		*resourceDegradations = append(*resourceDegradations, DiskIsWarning) // TODO: add current threshold (>X% for more than Y minutes)
	}
}

func updateServerSideDeviceStatus(device *domain.Device) bool {
	lastDeviceStatus := device.Status.Summary.Status

	// Check for special annotations first - these take precedence over ALL other status checks
	annotations := lo.FromPtr(device.Metadata.Annotations)

	// AwaitingReconnect annotation takes highest precedence - overrides everything
	if annotations[domain.DeviceAnnotationAwaitingReconnect] == "true" {
		device.Status.Summary.Status = domain.DeviceSummaryStatusAwaitingReconnect
		device.Status.Summary.Info = lo.ToPtr(DeviceStatusInfoAwaitingReconnect)
		return device.Status.Summary.Status != lastDeviceStatus
	}

	// ConflictPaused annotation takes second highest precedence
	if annotations[domain.DeviceAnnotationConflictPaused] == "true" {
		device.Status.Summary.Status = domain.DeviceSummaryStatusConflictPaused
		device.Status.Summary.Info = lo.ToPtr(DeviceStatusInfoConflictPaused)
		return device.Status.Summary.Status != lastDeviceStatus
	}

	// Standard status checks follow normal priority order
	if device.IsDisconnected(domain.DeviceDisconnectedTimeout) {
		device.Status.Summary.Status = domain.DeviceSummaryStatusUnknown
		device.Status.Summary.Info = deviceDisconnectedInfo()
		return device.Status.Summary.Status != lastDeviceStatus
	}
	if device.IsRebooting() {
		device.Status.Summary.Status = domain.DeviceSummaryStatusRebooting
		device.Status.Summary.Info = lo.ToPtr(DeviceStatusInfoRebooting)
		return device.Status.Summary.Status != lastDeviceStatus
	}

	resourceErrors := []string{}
	resourceDegradations := []string{}
	resourcesCpu(device.Status.Resources.Cpu, &resourceErrors, &resourceDegradations)
	resourcesMemory(device.Status.Resources.Memory, &resourceErrors, &resourceDegradations)
	resourcesDisk(device.Status.Resources.Disk, &resourceErrors, &resourceDegradations)

	switch {
	case len(resourceErrors) > 0:
		device.Status.Summary.Status = domain.DeviceSummaryStatusError
		device.Status.Summary.Info = lo.ToPtr(strings.Join(resourceErrors, ", "))
	case len(resourceDegradations) > 0:
		device.Status.Summary.Status = domain.DeviceSummaryStatusDegraded
		device.Status.Summary.Info = lo.ToPtr(strings.Join(resourceDegradations, ", "))
	default:
		device.Status.Summary.Status = domain.DeviceSummaryStatusOnline
		device.Status.Summary.Info = lo.ToPtr(DeviceStatusInfoHealthy)
	}
	return device.Status.Summary.Status != lastDeviceStatus
}

func updateServerSideLifecycleStatus(device *domain.Device) bool {
	lastLifecycleStatus := device.Status.Lifecycle.Status
	lastLifecycleInfo := device.Status.Lifecycle.Info

	// Decommissioned is a terminal state — no transitions allowed
	if lastLifecycleStatus == domain.DeviceLifecycleStatusDecommissioned {
		return false
	}

	condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceDecommissioning)
	if condition == nil {
		return false
	}

	if condition.IsDecomError() {
		device.Status.Lifecycle = domain.DeviceLifecycleStatus{
			Info:   lo.ToPtr("Device has errored while decommissioning"),
			Status: domain.DeviceLifecycleStatusDecommissioned,
		}
	} else if condition.IsDecomComplete() {
		device.Status.Lifecycle = domain.DeviceLifecycleStatus{
			Info:   lo.ToPtr("Device has completed decommissioning"),
			Status: domain.DeviceLifecycleStatusDecommissioned,
		}
	} else if condition.IsDecomStarted() {
		// Only allow transition to Decommissioning from a non-Decommissioning state
		if lastLifecycleStatus != domain.DeviceLifecycleStatusDecommissioning {
			device.Status.Lifecycle = domain.DeviceLifecycleStatus{
				Info:   lo.ToPtr("Device has acknowledged decommissioning request"),
				Status: domain.DeviceLifecycleStatusDecommissioning,
			}
		}
	}
	return device.Status.Lifecycle.Status != lastLifecycleStatus || lo.FromPtr(device.Status.Lifecycle.Info) != lo.FromPtr(lastLifecycleInfo)
}

func updateServerSideDeviceUpdatedStatus(device *domain.Device, ctx context.Context, fleetStore fleetstore.Store, log logrus.FieldLogger, orgId uuid.UUID) bool {
	lastUpdated := device.Status.Updated
	if device.IsAgentCapabilityBlocked() {
		condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceAgentCompatible)
		device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
		device.Status.Updated.Info = lo.ToPtr(util.DefaultString(condition.Message, domain.DeviceOutOfDateText+"."))
		return !reflect.DeepEqual(device.Status.Updated, lastUpdated)
	}
	if device.IsDisconnected(domain.DeviceDisconnectedTimeout) && device.Status != nil && device.Status.LastSeen != nil && !device.Status.LastSeen.IsZero() {
		device.Status.Updated.Status = domain.DeviceUpdatedStatusUnknown
		device.Status.Updated.Info = deviceDisconnectedInfo()
		return !reflect.DeepEqual(device.Status.Updated, lastUpdated)
	}
	if device.IsUpdating() {
		var agentInfoMessage string
		if updateCondition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating); updateCondition != nil {
			agentInfoMessage = updateCondition.Message
		}
		device.Status.Updated.Status = domain.DeviceUpdatedStatusUpdating
		device.Status.Updated.Info = lo.ToPtr(util.DefaultString(agentInfoMessage, "Device is updating to the latest device spec."))
		return !reflect.DeepEqual(device.Status.Updated, lastUpdated)
	}
	managed := device.IsManaged()
	var f *domain.Fleet
	if managed {
		_, fleetName, err := util.GetResourceOwner(device.Metadata.Owner)
		if err != nil {
			log.Errorf("Failed to determine owner for device %q: %v", *device.Metadata.Name, err)
			return false
		}
		f, err = fleetStore.Get(ctx, orgId, fleetName, fleetstore.GetWithDeviceSummary(false))
		if err != nil {
			log.Errorf("Failed to get fleet for device %q: %v", *device.Metadata.Name, err)
			return false
		}
		managed = device.IsManagedBy(f)
	}
	if !managed {
		if !device.IsUpdatedToDeviceSpec() {
			device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
			baseMessage := domain.DeviceOutOfDateText
			var errorMessage string

			if updateCondition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating); updateCondition != nil {
				if updateCondition.Reason == string(domain.UpdateStateError) && updateCondition.Message != "" {
					errorMessage = fmt.Sprintf("%s: %s", baseMessage, updateCondition.Message)
				}
			}

			if errorMessage == "" {
				errorMessage = baseMessage + "."
			}

			device.Status.Updated.Info = lo.ToPtr(errorMessage)
			return !reflect.DeepEqual(device.Status.Updated, lastUpdated)
		}
		device.Status.Updated.Status = domain.DeviceUpdatedStatusUpToDate
		device.Status.Updated.Info = lo.ToPtr("Device was updated to the latest device spec.")
	} else if device.IsUpdatedToFleetSpec(f) {
		device.Status.Updated.Status = domain.DeviceUpdatedStatusUpToDate
		device.Status.Updated.Info = lo.ToPtr("Device was updated to the fleet's latest device spec.")
	} else {
		device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
		device.Status.Updated.Info = lo.ToPtr(managedDeviceOutOfDateMessage(device, f))
	}

	// Override UpToDate if the device has an OS target it cannot satisfy.
	// Requires the OS mode to be reported; legacy devices without it skip this check.
	// Prefer status.systemInfo.osMode, falling back to the deprecated
	// status.capabilities.osMode for devices reported by older agents.
	osMode := domain.DeviceStatusOsMode(device.Status)
	if device.Status.Updated.Status == domain.DeviceUpdatedStatusUpToDate &&
		device.Spec != nil && device.Spec.Os != nil && osMode != nil {
		hasOsTarget := device.Spec.Os.Image != "" || device.Spec.Os.CatalogItemRef != nil
		if hasOsTarget {
			if device.Spec.Os.Image != "" && device.Status.Os.Image != device.Spec.Os.Image {
				device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
				device.Status.Updated.Info = lo.ToPtr(fmt.Sprintf("Device OS image mismatch: running %q, expected %q.", device.Status.Os.Image, device.Spec.Os.Image))
			} else if *osMode == domain.OsModePackage &&
				device.Spec.Os.CatalogItemRef != nil && device.Spec.Os.Image == "" {
				device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
				device.Status.Updated.Info = lo.ToPtr("Device has a catalog OS target that cannot be satisfied.")
			}
		}
	}

	return !reflect.DeepEqual(device.Status.Updated, lastUpdated)
}

func managedDeviceOutOfDateMessage(device *domain.Device, fleet *domain.Fleet) string {
	baseMessage := "Device could not be updated to the fleet's latest device spec"
	if HasNewerRolloutError(device, fleet) {
		return fmt.Sprintf("%s: %s", baseMessage, (*device.Metadata.Annotations)[domain.DeviceAnnotationLastRolloutError])
	}
	if message := TerminalRollbackMessage(device); message != "" {
		return fmt.Sprintf("%s: %s", baseMessage, message)
	}
	if device.Metadata.Annotations != nil {
		if lastRolloutError, ok := (*device.Metadata.Annotations)[domain.DeviceAnnotationLastRolloutError]; ok && lastRolloutError != "" {
			return fmt.Sprintf("%s: %s", baseMessage, lastRolloutError)
		}
	}
	if updateCondition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating); updateCondition != nil {
		if updateCondition.Reason == string(domain.UpdateStateError) && updateCondition.Message != "" {
			return fmt.Sprintf("%s: %s", baseMessage, updateCondition.Message)
		}
	}
	return domain.DeviceOutOfSyncWithFleetText
}

// HasNewerRolloutError reports a fleet render error for a template newer than the device's target.
func HasNewerRolloutError(device *domain.Device, fleet *domain.Fleet) bool {
	if device == nil || fleet == nil || device.Metadata.Annotations == nil || fleet.Metadata.Annotations == nil {
		return false
	}
	deviceAnnotations := *device.Metadata.Annotations
	fleetAnnotations := *fleet.Metadata.Annotations
	return deviceAnnotations[domain.DeviceAnnotationLastRolloutError] != "" &&
		deviceAnnotations[domain.DeviceAnnotationLastRolloutErrorTemplateVersion] != "" &&
		deviceAnnotations[domain.DeviceAnnotationLastRolloutErrorTemplateVersion] == fleetAnnotations[domain.FleetAnnotationTemplateVersion] &&
		deviceAnnotations[domain.DeviceAnnotationTemplateVersion] != fleetAnnotations[domain.FleetAnnotationTemplateVersion]
}

// TerminalRollbackMessage returns the agent's explanation only for a confirmed terminal rollback.
func TerminalRollbackMessage(device *domain.Device) string {
	if device == nil || device.Status == nil || device.Status.UpdateContext == nil {
		return ""
	}
	switch *device.Status.UpdateContext {
	case domain.DeviceUpdateContextRollbackCompleted, domain.DeviceUpdateContextRollbackFailed, domain.DeviceUpdateContextRollbackTimedOut:
	default:
		return ""
	}
	condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	if condition == nil || condition.Status != domain.ConditionStatusFalse || condition.Reason != string(domain.UpdateStateError) {
		return ""
	}
	return condition.Message
}

// UpdateServerSideApplicationStatus updates the service-owned application
// summary. While the device is disconnected it preserves the last
// agent-reported summary and replaces the active summary with the disconnect
// marker; on reconnect it restores the preserved summary. The caller persists
// both changes in the same status write.
func UpdateServerSideApplicationStatus(device *domain.Device, stash ...*domain.ApplicationSummaryStash) bool {
	lastApplicationSummaryStatus := device.Status.ApplicationsSummary.Status
	var applicationStash *domain.ApplicationSummaryStash
	if len(stash) > 0 {
		applicationStash = stash[0]
	}
	// Backup/restore flows own these summaries and rely on the agent re-push
	// to refresh them. Keep their application-summary behavior identical to
	// the pre-stash logic, including dropping any stash left by a restore.
	preserveStash := applicationStash != nil &&
		device.Status.Summary.Status != domain.DeviceSummaryStatusAwaitingReconnect &&
		device.Status.Summary.Status != domain.DeviceSummaryStatusConflictPaused

	stashChanged := false
	if applicationStash != nil && !preserveStash {
		stashChanged = clearApplicationSummaryStash(applicationStash)
	}

	if device.IsDisconnected(domain.DeviceDisconnectedTimeout) {
		if preserveStash {
			stashChanged = stashApplicationsSummary(device, applicationStash) || stashChanged
		}
		device.Status.ApplicationsSummary.Status = domain.ApplicationsSummaryStatusUnknown
		device.Status.ApplicationsSummary.Info = deviceDisconnectedInfo()
		return stashChanged || device.Status.ApplicationsSummary.Status != lastApplicationSummaryStatus
	}

	if preserveStash {
		stashChanged = restoreApplicationsSummary(device, applicationStash) || stashChanged
	}

	if device.IsRebooting() && len(device.Status.Applications) > 0 {
		device.Status.ApplicationsSummary.Status = domain.ApplicationsSummaryStatusDegraded
		device.Status.ApplicationsSummary.Info = lo.ToPtr(DeviceStatusInfoRebooting)
		return stashChanged || device.Status.ApplicationsSummary.Status != lastApplicationSummaryStatus
	}
	if len(device.Status.Applications) == 0 {
		device.Status.ApplicationsSummary.Status = domain.ApplicationsSummaryStatusNoApplications
		device.Status.ApplicationsSummary.Info = lo.ToPtr(ApplicationStatusInfoUndefined)
		return stashChanged || device.Status.ApplicationsSummary.Status != lastApplicationSummaryStatus
	}
	if device.Status.ApplicationsSummary.Status == domain.ApplicationsSummaryStatusHealthy &&
		device.Status.ApplicationsSummary.Info == nil {
		device.Status.ApplicationsSummary.Info = lo.ToPtr(ApplicationStatusInfoHealthy)
	}

	return stashChanged || device.Status.ApplicationsSummary.Status != lastApplicationSummaryStatus
}

// stashApplicationsSummary preserves the agent-reported application summary
// before the service replaces it with the disconnect marker. It reports
// whether the stash changed so the caller can persist it in the same write.
func stashApplicationsSummary(device *domain.Device, stash *domain.ApplicationSummaryStash) bool {
	if isDeviceDisconnectedSummary(device.Status.ApplicationsSummary) {
		return false
	}
	if stash.Summary != nil && agentStatusVersionsEqual(stash.Version, device.Status.AgentStatusVersion) {
		return false
	}
	stash.Summary = &domain.DeviceApplicationsSummaryStatus{
		Status: device.Status.ApplicationsSummary.Status,
		Info:   device.Status.ApplicationsSummary.Info,
	}
	if device.Status.AgentStatusVersion != nil {
		stash.Version = lo.ToPtr(*device.Status.AgentStatusVersion)
	} else {
		stash.Version = nil
	}
	return true
}

// restoreApplicationsSummary restores the stashed agent-reported summary after
// the device reconnects. It clears the stash on every connected pass so it
// cannot leak into a later disconnect cycle. It reports whether the stash was
// cleared or restored so the caller persists the change.
func restoreApplicationsSummary(device *domain.Device, stash *domain.ApplicationSummaryStash) bool {
	if stash.Summary == nil {
		return false
	}
	stashed := stash.Summary
	stash.Summary = nil
	stash.Version = nil

	// The synthetic marker is service-owned, so restoring the stashed
	// agent-reported summary cannot overwrite a newer agent report.
	if !isDeviceDisconnectedSummary(device.Status.ApplicationsSummary) {
		return true
	}
	device.Status.ApplicationsSummary = *stashed
	return true
}

// clearApplicationSummaryStash drops any preserved summary. It reports
// whether the stash changed so the caller persists the removal.
func clearApplicationSummaryStash(stash *domain.ApplicationSummaryStash) bool {
	if stash.Summary == nil && stash.Version == nil {
		return false
	}
	stash.Summary = nil
	stash.Version = nil
	return true
}

// do not overwrite valid service-side statuses with placeholder device-side status
func KeepDBDeviceStatus(device, dbDevice *domain.Device) {
	if device.Status.Summary.Status == domain.DeviceSummaryStatusUnknown {
		device.Status.Summary.Status = dbDevice.Status.Summary.Status
	}
	if device.Status.Lifecycle.Status == domain.DeviceLifecycleStatusUnknown {
		device.Status.Lifecycle.Status = dbDevice.Status.Lifecycle.Status
	}
	if device.Status.Updated.Status == domain.DeviceUpdatedStatusUnknown {
		device.Status.Updated.Status = dbDevice.Status.Updated.Status
	}
	if device.Status.ApplicationsSummary.Status == domain.ApplicationsSummaryStatusUnknown {
		device.Status.ApplicationsSummary.Status = dbDevice.Status.ApplicationsSummary.Status
	}
	if device.Status.Integrity.Status == domain.DeviceIntegrityStatusUnknown {
		device.Status.Integrity = dbDevice.Status.Integrity
	}
	// Preserve service-side statuses that should take precedence over agent-reported status
	// These statuses are set by the service based on annotations and should not be overwritten
	if dbDevice.Status.Summary.Status == domain.DeviceSummaryStatusAwaitingReconnect ||
		dbDevice.Status.Summary.Status == domain.DeviceSummaryStatusConflictPaused {
		device.Status.Summary.Status = dbDevice.Status.Summary.Status
		device.Status.Summary.Info = dbDevice.Status.Summary.Info
	}

	KeepDBEnrollmentStatus(device.Status, dbDevice.Status)
}

// KeepDBEnrollmentStatus merges enrollment status with the latest stored projections.
func KeepDBEnrollmentStatus(status, stored *domain.DeviceStatus) {

	// Keep the server-owned enrollment hook snapshot and merge the agent-owned
	// outcome, so a write that omits the hooks status retains the stored one.
	status.EnrollmentHooks = mergeEnrollmentHooksStatus(status.EnrollmentHooks, stored.EnrollmentHooks)

	// Preserve the server-owned enrollment credential projection, including its
	// absence for devices that predate the projection; the agent never reports it.
	status.EnrollmentCredential = stored.EnrollmentCredential
}

func mergeEnrollmentHooksStatus(incoming, stored *domain.DeviceEnrollmentHooksStatus) *domain.DeviceEnrollmentHooksStatus {
	if incoming == nil && stored == nil {
		return nil
	}
	merged := &domain.DeviceEnrollmentHooksStatus{}
	if stored != nil {
		merged.Snapshot = stored.Snapshot
		merged.Outcome = stored.Outcome
	}
	if incoming != nil && incoming.Outcome != nil {
		merged.Outcome = incoming.Outcome
	}
	if merged.Snapshot == nil && merged.Outcome == nil {
		return nil
	}
	return merged
}

func ComputeDeviceStatusChanges(ctx context.Context, oldDevice, newDevice *domain.Device, orgId uuid.UUID) ResourceUpdates {
	resourceUpdates := make(ResourceUpdates, 0, 7)

	// Don't generate status change events during device creation (when oldDevice is nil)
	if oldDevice == nil {
		return resourceUpdates
	}

	if !deviceStatusesEqual(oldDevice.Status, newDevice.Status) {
		resourceUpdates = append(resourceUpdates, ResourceUpdate{
			Reason:  domain.EventReasonDeviceLabelReconciliationRequested,
			Details: "Device label reconciliation was requested.",
		})
	}
	if newDevice.Status == nil {
		return resourceUpdates
	}

	// Check if OS image digest changed (used for CVE lifecycle event processing)
	oldDigest := getOSImageDigest(oldDevice)
	newDigest := getOSImageDigest(newDevice)
	if oldDigest != newDigest && newDigest != "" {
		var details string
		if oldDigest == "" {
			details = fmt.Sprintf("Initial OS image detected: %s", newDigest)
		} else {
			details = fmt.Sprintf("OS image changed from %s to %s", oldDigest, newDigest)
		}
		resourceUpdates = append(resourceUpdates, ResourceUpdate{
			Reason:  domain.EventReasonDeviceOSImageChanged,
			Details: details,
		})
	}

	if hasStatusChanged(oldDevice, newDevice, domain.DeviceSummaryStatusUnknown, func(d *domain.Device) domain.DeviceSummaryStatusType { return d.Status.Summary.Status }) {
		if newDevice.Status.Summary.Status == domain.DeviceSummaryStatusUnknown {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: domain.EventReasonDeviceDisconnected, Details: lo.FromPtr(newDevice.Status.Summary.Info)})
		} else if newDevice.Status.Summary.Status == domain.DeviceSummaryStatusRebooting {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: domain.EventReasonDeviceIsRebooting, Details: lo.FromPtr(newDevice.Status.Summary.Info)})
		} else if newDevice.Status.Summary.Status == domain.DeviceSummaryStatusOnline {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: domain.EventReasonDeviceConnected, Details: lo.FromPtr(newDevice.Status.Summary.Info)})
		} else if newDevice.Status.Summary.Status == domain.DeviceSummaryStatusConflictPaused {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: domain.EventReasonDeviceConflictPaused, Details: lo.FromPtr(newDevice.Status.Summary.Info)})
		}
	}

	if hasStatusChanged(oldDevice, newDevice, domain.DeviceUpdatedStatusUnknown, func(d *domain.Device) domain.DeviceUpdatedStatusType { return d.Status.Updated.Status }) {
		var status domain.EventReason
		oldStatus := domain.DeviceUpdatedStatusUnknown
		if oldDevice.Status != nil {
			oldStatus = oldDevice.Status.Updated.Status
		}
		switch {
		case newDevice.Status.Updated.Status == domain.DeviceUpdatedStatusUnknown:
			status = domain.EventReasonDeviceDisconnected
		case newDevice.Status.Updated.Status == domain.DeviceUpdatedStatusUpdating:
			status = domain.EventReasonDeviceContentUpdating
		case newDevice.Status.Updated.Status == domain.DeviceUpdatedStatusOutOfDate:
			// Check if there's an update error condition
			if updateCondition := domain.FindStatusCondition(newDevice.Status.Conditions, domain.ConditionTypeDeviceUpdating); updateCondition != nil {
				if updateCondition.Reason == string(domain.UpdateStateError) && updateCondition.Message != "" {
					status = domain.EventReasonDeviceUpdateFailed
				} else {
					status = domain.EventReasonDeviceContentOutOfDate
				}
			} else {
				status = domain.EventReasonDeviceContentOutOfDate
			}
		case newDevice.Status.Updated.Status == domain.DeviceUpdatedStatusUpToDate && oldStatus != domain.DeviceUpdatedStatusUnknown:
			status = domain.EventReasonDeviceContentUpToDate
		}
		if !lo.IsEmpty(status) {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: status, Details: lo.FromPtr(newDevice.Status.Updated.Info)})
		}
	}

	if hasStatusChanged(oldDevice, newDevice, domain.ApplicationsSummaryStatusUnknown, func(d *domain.Device) domain.ApplicationsSummaryStatusType {
		return d.Status.ApplicationsSummary.Status
	}) {
		var status domain.EventReason
		switch newDevice.Status.ApplicationsSummary.Status {
		case domain.ApplicationsSummaryStatusUnknown:
			status = domain.EventReasonDeviceDisconnected
		case domain.ApplicationsSummaryStatusError:
			status = domain.EventReasonDeviceApplicationError
		case domain.ApplicationsSummaryStatusDegraded:
			status = domain.EventReasonDeviceApplicationDegraded
		case domain.ApplicationsSummaryStatusHealthy, domain.ApplicationsSummaryStatusNoApplications:
			status = domain.EventReasonDeviceApplicationHealthy
		}
		if !lo.IsEmpty(status) {
			resourceUpdates = append(resourceUpdates, ResourceUpdate{Reason: status, Details: lo.FromPtr(newDevice.Status.ApplicationsSummary.Info)})
		}
	}

	resourceChecks := []struct {
		statusMap statusType
		getter    func(*domain.Device) domain.DeviceResourceStatusType
	}{
		{cpuStatus, func(d *domain.Device) domain.DeviceResourceStatusType { return d.Status.Resources.Cpu }},
		{memoryStatus, func(d *domain.Device) domain.DeviceResourceStatusType { return d.Status.Resources.Memory }},
		{diskStatus, func(d *domain.Device) domain.DeviceResourceStatusType { return d.Status.Resources.Disk }},
	}
	for _, check := range resourceChecks {
		checkResourceStatus(oldDevice, newDevice, check.statusMap, check.getter, &resourceUpdates)
	}

	return resourceUpdates
}

func deviceStatusesEqual(oldStatus, newStatus *domain.DeviceStatus) bool {
	if oldStatus == nil || newStatus == nil {
		return oldStatus == newStatus
	}
	oldCopy, newCopy := *oldStatus, *newStatus
	// LastSeen is a liveness signal excluded from the JSON exposed to CEL.
	oldCopy.LastSeen, newCopy.LastSeen = nil, nil
	return reflect.DeepEqual(oldCopy, newCopy)
}

func hasStatusChanged[T comparable](oldDevice *domain.Device, newDevice *domain.Device, defaultValue T, getter func(*domain.Device) T) bool {
	newStatus := getter(newDevice)
	if oldDevice != nil && oldDevice.Status != nil {
		return getter(oldDevice) != newStatus
	}
	return defaultValue != newStatus
}

// Generate events for all transitions except Unknown -> Healthy (normal startup)
func checkResourceStatus(oldDevice, newDevice *domain.Device, statusMap statusType, getter func(*domain.Device) domain.DeviceResourceStatusType, resourceUpdates *ResourceUpdates) {
	oldStatus := domain.DeviceResourceStatusUnknown
	if oldDevice != nil && oldDevice.Status != nil {
		oldStatus = getter(oldDevice)
	}

	newStatus := getter(newDevice)
	if oldStatus == newStatus ||
		(oldStatus == domain.DeviceResourceStatusUnknown && newStatus == domain.DeviceResourceStatusHealthy) {
		return
	}
	if update, ok := statusMap[newStatus]; ok {
		*resourceUpdates = append(*resourceUpdates, update)
	} else if update, ok = statusMap[domain.DeviceResourceStatusHealthy]; ok {
		*resourceUpdates = append(*resourceUpdates, update)
	}
}

// EmitMultipleOwnersEvents emits events for MultipleOwners condition changes
func EmitMultipleOwnersEvents(ctx context.Context, device *domain.Device, oldCondition, newCondition *domain.Condition,
	createEvent func(context.Context, *domain.Event),
	getDeviceMultipleOwnersDetectedEvent func(context.Context, domain.ObjectReference, []string, logrus.FieldLogger) *domain.Event,
	getDeviceMultipleOwnersResolvedEvent func(context.Context, domain.ObjectReference, domain.DeviceMultipleOwnersResolvedDetailsResolutionType, *string, []string, logrus.FieldLogger) *domain.Event,
	log logrus.FieldLogger) {

	object := domain.ReferenceTo(domain.DeviceKind, &device.Metadata)
	deviceName := *device.Metadata.Name
	wasMultipleOwners := oldCondition != nil && oldCondition.Status == domain.ConditionStatusTrue
	isMultipleOwners := newCondition != nil && newCondition.Status == domain.ConditionStatusTrue

	log.Infof("Device %s: MultipleOwners transition: was=%v, is=%v", deviceName, wasMultipleOwners, isMultipleOwners)

	if !wasMultipleOwners && isMultipleOwners {
		// Multiple owners detected
		var matchingFleets []string
		if newCondition.Message != "" {
			matchingFleets = strings.Split(newCondition.Message, ",")
		}
		log.Infof("Device %s: Emitting DeviceMultipleOwnersDetectedEvent", deviceName)
		createEvent(ctx, getDeviceMultipleOwnersDetectedEvent(ctx, object, matchingFleets, log))
	} else if wasMultipleOwners && !isMultipleOwners {
		// Multiple owners resolved
		log.Infof("Device %s: Emitting DeviceMultipleOwnersResolvedEvent", deviceName)
		// Determine resolution type and assigned owner
		resolutionType := domain.NoMatch
		var assignedOwner *string

		if device.Metadata.Owner != nil && device.Metadata.OwnerUid != nil {
			ownerFleet, isOwnerAFleet, err := getOwnerFleet(device)
			if err == nil && isOwnerAFleet && ownerFleet != "" {
				resolutionType = domain.SingleMatch
				assignedOwner = device.Metadata.Owner
			}
		}

		// Parse previous matching fleets from old condition message
		var previousMatchingFleets []string
		if oldCondition.Message != "" {
			previousMatchingFleets = strings.Split(oldCondition.Message, ",")
		}

		createEvent(ctx, getDeviceMultipleOwnersResolvedEvent(ctx, object, resolutionType, assignedOwner, previousMatchingFleets, log))
	}
}

// getOwnerFleet extracts the fleet name from a device's owner reference
func getOwnerFleet(device *domain.Device) (string, bool, error) {
	if device.Metadata.Owner == nil {
		return "", true, nil
	}

	ownerType, ownerName, err := util.GetResourceOwner(device.Metadata.Owner)
	if err != nil {
		return "", false, err
	}

	if ownerType != domain.FleetKind {
		return "", false, nil
	}

	return ownerName, true, nil
}

// getOSImageDigest extracts the OS image digest from a device's status.
// Returns empty string if the device or status is nil or digest is not set.
func getOSImageDigest(device *domain.Device) string {
	if device == nil || device.Status == nil {
		return ""
	}
	return device.Status.Os.ImageDigest
}

// EmitSpecValidEvents emits events for SpecValid condition changes
func EmitSpecValidEvents(ctx context.Context, device *domain.Device, oldCondition, newCondition *domain.Condition,
	createEvent func(context.Context, *domain.Event),
	getDeviceSpecValidEvent func(ctx context.Context, device domain.ObjectReference) *domain.Event,
	getDeviceSpecInvalidEvent func(ctx context.Context, device domain.ObjectReference, message string) *domain.Event,
	log logrus.FieldLogger,
) {

	object := domain.ReferenceTo(domain.DeviceKind, &device.Metadata)
	deviceName := *device.Metadata.Name
	wasSpecValid := oldCondition != nil && oldCondition.Status == domain.ConditionStatusTrue
	isSpecValid := newCondition != nil && newCondition.Status == domain.ConditionStatusTrue

	log.Infof("Device %s: SpecValid transition: was=%v, is=%v", deviceName, wasSpecValid, isSpecValid)

	if !wasSpecValid && isSpecValid {
		// Spec became valid (or was valid from the start)
		log.Infof("Device %s: Emitting DeviceSpecValidEvent", deviceName)
		createEvent(ctx, getDeviceSpecValidEvent(ctx, object))
	} else if wasSpecValid && !isSpecValid {
		// Spec became invalid (was valid before)
		log.Infof("Device %s: Emitting DeviceSpecInvalidEvent", deviceName)
		// Get the message from the new condition if available
		message := "Unknown"
		if newCondition != nil && newCondition.Message != "" {
			message = newCondition.Message
		}
		createEvent(ctx, getDeviceSpecInvalidEvent(ctx, object, message))
	} else if oldCondition == nil && newCondition != nil {
		// Special case: device created with invalid spec (no previous condition, but new condition is invalid)
		log.Infof("Device %s: Emitting DeviceSpecInvalidEvent for initial invalid spec", deviceName)
		// Get the message from the new condition if available
		message := "Unknown"
		if newCondition.Message != "" {
			message = newCondition.Message
		}
		createEvent(ctx, getDeviceSpecInvalidEvent(ctx, object, message))
	}
}

// EmitEnrollmentHookEvents emits events for EnrollmentHooks condition changes.
// Events are selected based on the new condition reason:
//   - Succeeded  → EnrollmentHookSucceeded
//   - Failed     → EnrollmentHookFailed
//   - ManualOverride → EnrollmentHookManualOverride
//
// NotifyFailed is emitted directly by the worker's notify path (not via condition diff).
func EmitEnrollmentHookEvents(ctx context.Context, device *domain.Device, oldCondition, newCondition *domain.Condition,
	createEvent func(context.Context, *domain.Event),
	log logrus.FieldLogger,
) {
	deviceName := *device.Metadata.Name
	object := domain.ReferenceTo(domain.DeviceKind, &device.Metadata)

	if newCondition == nil {
		return
	}

	log.Infof("Device %s: EnrollmentHooks transition: old=%v, new=%v/%s",
		deviceName,
		oldCondition != nil,
		newCondition.Status,
		newCondition.Reason,
	)

	switch newCondition.Reason {
	case domain.EnrollmentHooksReasonSucceeded:
		log.Infof("Device %s: Emitting EnrollmentHookSucceededEvent", deviceName)
		createEvent(ctx, GetEnrollmentHookSucceededEvent(ctx, object))
	case domain.EnrollmentHooksReasonFailed:
		log.Infof("Device %s: Emitting EnrollmentHookFailedEvent", deviceName)
		message := "Unknown"
		if newCondition.Message != "" {
			message = newCondition.Message
		}
		createEvent(ctx, GetEnrollmentHookFailedEvent(ctx, object, message))
	case domain.EnrollmentHooksReasonManualOverride:
		log.Infof("Device %s: Emitting EnrollmentHookManualOverrideEvent", deviceName)
		createEvent(ctx, GetEnrollmentHookManualOverrideEvent(ctx, object))
	}
}
