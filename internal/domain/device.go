package domain

import (
	"strconv"
	"strings"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
)

// ========== Resource Types ==========

type Device = PrivateDevice
type DeviceList = PrivateDeviceList
type DeviceSpec = PrivateDeviceSpec
type ConfigResource = PrivateConfigResource

type DeviceStatus = PrivateDeviceStatus

// ========== Status Subtypes ==========

type DeviceSummaryStatus = v1beta1.DeviceSummaryStatus
type DeviceApplicationStatus = v1beta1.DeviceApplicationStatus
type DeviceApplicationsSummaryStatus = v1beta1.DeviceApplicationsSummaryStatus
type DeviceConfigStatus = v1beta1.DeviceConfigStatus
type DeviceIntegrityStatus = v1beta1.DeviceIntegrityStatus
type DeviceIntegrityCheckStatus = v1beta1.DeviceIntegrityCheckStatus
type DeviceLifecycleStatus = v1beta1.DeviceLifecycleStatus
type DeviceUpdatedStatus = v1beta1.DeviceUpdatedStatus
type DeviceUpdateContext = v1beta1.DeviceUpdateContext
type DeviceResourceStatus = v1beta1.DeviceResourceStatus
type DeviceLastSeen = v1beta1.DeviceLastSeen
type DeviceOsStatus = v1beta1.DeviceOsStatus
type DeviceDeltaApplyStatus = v1beta1.DeviceDeltaApplyStatus
type DeviceSystemInfo = v1beta1.DeviceSystemInfo
type DeviceDeltaApplyOutcomeType = v1beta1.DeviceDeltaApplyOutcomeType
type DeviceGpu = v1beta1.DeviceGpu
type DeviceKvm = v1beta1.DeviceKvm
type CustomDeviceInfo = v1beta1.CustomDeviceInfo
type DeviceCapabilities = v1beta1.DeviceCapabilities
type DeviceEnrollmentHooksStatus = v1beta1.DeviceEnrollmentHooksStatus
type EnrollmentHookOutcome = v1beta1.EnrollmentHookOutcome
type EnrollmentHookOutcomeStatus = v1beta1.EnrollmentHookOutcomeStatus
type DeviceEnrollmentCredentialStatus = v1beta1.DeviceEnrollmentCredentialStatus
type DeviceEnrollmentCredentialOverride = v1beta1.DeviceEnrollmentCredentialOverride
type DeviceEnrollmentCredentialOverrideRequest = v1beta1.DeviceEnrollmentCredentialOverrideRequest
type EnrollmentHookSnapshot = v1beta1.EnrollmentHookSnapshot
type EnrollmentHookSnapshotAction = v1beta1.EnrollmentHookSnapshotAction

const (
	DeviceDeltaApplyOutcomeApplied     = v1beta1.DeviceDeltaApplyOutcomeApplied
	DeviceDeltaApplyOutcomeFallback    = v1beta1.DeviceDeltaApplyOutcomeFallback
	DeviceDeltaApplyOutcomeNotRequired = v1beta1.DeviceDeltaApplyOutcomeNotRequired
	DeviceDeltaApplyOutcomeNotUsed     = v1beta1.DeviceDeltaApplyOutcomeNotUsed
	DeviceDeltaApplyOutcomePartial     = v1beta1.DeviceDeltaApplyOutcomePartial

	EnrollmentHookOutcomeStatusSucceeded = v1beta1.EnrollmentHookOutcomeStatusSucceeded
	EnrollmentHookOutcomeStatusContinued = v1beta1.EnrollmentHookOutcomeStatusContinued
	EnrollmentHookOutcomeStatusFailed    = v1beta1.EnrollmentHookOutcomeStatusFailed
)

// ========== Spec Subtypes ==========

type DeviceOsSpec = v1beta1.DeviceOsSpec
type DeviceUpdatePolicySpec = v1beta1.DeviceUpdatePolicySpec

// ========== Firmware Types ==========

type FirmwareSpec = PrivateFirmwareSpec

type FirmwareUpdaterSpec = PrivateFirmwareUpdaterSpec
type FirmwareStatus = PrivateFirmwareStatus
type FirmwareAttemptStatus = PrivateFirmwareAttemptStatus
type FirmwareAttemptPhase = PrivateFirmwareAttemptPhase
type FirmwareError = PrivateFirmwareError
type FirmwareObservationBackend = PrivateFirmwareObservationBackend
type FirmwareComponentStatus = PrivateFirmwareComponentStatus
type FirmwareSupportStatus = PrivateFirmwareSupportStatus
type FirmwareSupportedUpdater = PrivateFirmwareSupportedUpdater
type FirmwareRecoveryAction = PrivateFirmwareRecoveryAction

// FirmwareErrorReasonResourceLimitExceeded is the reason of a firmware error
// that reports an exceeded resource budget.
const FirmwareErrorReasonResourceLimitExceeded = PrivateFirmwareErrorReasonResourceLimitExceeded

const (
	FirmwareAttemptPhasePreparing        = PrivateFirmwareAttemptPhasePreparing
	FirmwareAttemptPhaseWaitingForPolicy = PrivateFirmwareAttemptPhaseWaitingForPolicy
	FirmwareAttemptPhaseStaging          = PrivateFirmwareAttemptPhaseStaging
	FirmwareAttemptPhaseAwaitingReboot   = PrivateFirmwareAttemptPhaseAwaitingReboot
	FirmwareAttemptPhaseVerifying        = PrivateFirmwareAttemptPhaseVerifying
	FirmwareAttemptPhaseSucceeded        = PrivateFirmwareAttemptPhaseSucceeded
	FirmwareAttemptPhaseFailed           = PrivateFirmwareAttemptPhaseFailed
	FirmwareAttemptPhaseCanceled         = PrivateFirmwareAttemptPhaseCanceled

	FirmwareComponentTypeFirmware = PrivateFirmwareComponentTypeFirmware
	FirmwareComponentStateActive  = PrivateFirmwareComponentStateActive
)

// ========== Operations ==========

type DeviceRemoteSession = v1beta1.DeviceRemoteSession
type DeviceConsole = v1beta1.DeviceConsole
type DeviceLogSession = v1beta1.DeviceLogSession
type DeviceDecommission = v1beta1.DeviceDecommission
type DeviceResumeRequest = v1beta1.DeviceResumeRequest
type DeviceResumeResponse = v1beta1.DeviceResumeResponse

// ========== Aggregation ==========

type DevicesSummary = v1beta1.DevicesSummary
type DevicesSummaryCapabilities = v1beta1.DevicesSummaryCapabilities
type DeviceCompletionCount = v1beta1.DeviceCompletionCount

// ========== Enum Types ==========

type DeviceLifecycleStatusType = v1beta1.DeviceLifecycleStatusType
type DeviceSummaryStatusType = v1beta1.DeviceSummaryStatusType
type DeviceUpdatedStatusType = v1beta1.DeviceUpdatedStatusType
type DeviceResourceStatusType = v1beta1.DeviceResourceStatusType
type DeviceIntegrityStatusSummaryType = v1beta1.DeviceIntegrityStatusSummaryType
type DeviceIntegrityCheckStatusType = v1beta1.DeviceIntegrityCheckStatusType
type DeviceDecommissionTargetType = v1beta1.DeviceDecommissionTargetType
type DeviceLifecycleHookType = v1beta1.DeviceLifecycleHookType
type OsModeType = v1beta1.OsModeType

// ========== OS Mode Constants ==========

const (
	OsModeImage   = v1beta1.OsModeImage
	OsModePackage = v1beta1.OsModePackage
)

// DeviceLabelOsMode is the label key carrying a device's OS management mode.
const DeviceLabelOsMode = v1beta1.DeviceLabelOsMode

// ========== Device Lifecycle Status Constants ==========

const (
	DeviceLifecycleStatusEnrolled        = v1beta1.DeviceLifecycleStatusEnrolled
	DeviceLifecycleStatusDecommissioned  = v1beta1.DeviceLifecycleStatusDecommissioned
	DeviceLifecycleStatusDecommissioning = v1beta1.DeviceLifecycleStatusDecommissioning
	DeviceLifecycleStatusUnknown         = v1beta1.DeviceLifecycleStatusUnknown
)

// ========== Device Summary Status Constants ==========

const (
	DeviceSummaryStatusAwaitingReconnect = v1beta1.DeviceSummaryStatusAwaitingReconnect
	DeviceSummaryStatusConflictPaused    = v1beta1.DeviceSummaryStatusConflictPaused
	DeviceSummaryStatusDegraded          = v1beta1.DeviceSummaryStatusDegraded
	DeviceSummaryStatusError             = v1beta1.DeviceSummaryStatusError
	DeviceSummaryStatusOnline            = v1beta1.DeviceSummaryStatusOnline
	DeviceSummaryStatusPoweredOff        = v1beta1.DeviceSummaryStatusPoweredOff
	DeviceSummaryStatusRebooting         = v1beta1.DeviceSummaryStatusRebooting
	DeviceSummaryStatusUnknown           = v1beta1.DeviceSummaryStatusUnknown
)

// ========== Device Updated Status Constants ==========

const (
	DeviceUpdatedStatusOutOfDate = v1beta1.DeviceUpdatedStatusOutOfDate
	DeviceUpdatedStatusUnknown   = v1beta1.DeviceUpdatedStatusUnknown
	DeviceUpdatedStatusUpToDate  = v1beta1.DeviceUpdatedStatusUpToDate
	DeviceUpdatedStatusUpdating  = v1beta1.DeviceUpdatedStatusUpdating
)

// ========== Device Resource Status Constants ==========

const (
	DeviceResourceStatusCritical = v1beta1.DeviceResourceStatusCritical
	DeviceResourceStatusError    = v1beta1.DeviceResourceStatusError
	DeviceResourceStatusHealthy  = v1beta1.DeviceResourceStatusHealthy
	DeviceResourceStatusUnknown  = v1beta1.DeviceResourceStatusUnknown
	DeviceResourceStatusWarning  = v1beta1.DeviceResourceStatusWarning
)

// ========== Device Integrity Status Constants ==========

const (
	DeviceIntegrityStatusFailed      = v1beta1.DeviceIntegrityStatusFailed
	DeviceIntegrityStatusUnknown     = v1beta1.DeviceIntegrityStatusUnknown
	DeviceIntegrityStatusUnsupported = v1beta1.DeviceIntegrityStatusUnsupported
	DeviceIntegrityStatusVerified    = v1beta1.DeviceIntegrityStatusVerified
)

const (
	DeviceIntegrityCheckStatusFailed      = v1beta1.DeviceIntegrityCheckStatusFailed
	DeviceIntegrityCheckStatusUnknown     = v1beta1.DeviceIntegrityCheckStatusUnknown
	DeviceIntegrityCheckStatusUnsupported = v1beta1.DeviceIntegrityCheckStatusUnsupported
	DeviceIntegrityCheckStatusVerified    = v1beta1.DeviceIntegrityCheckStatusVerified
)

// ========== Device Decommission Target Constants ==========

const (
	DeviceDecommissionTargetTypeFactoryReset = v1beta1.DeviceDecommissionTargetTypeFactoryReset
	DeviceDecommissionTargetTypeUnenroll     = v1beta1.DeviceDecommissionTargetTypeUnenroll
)

// ========== Device Lifecycle Hook Constants ==========

const (
	DeviceLifecycleHookAfterRebooting  = v1beta1.DeviceLifecycleHookAfterRebooting
	DeviceLifecycleHookAfterUpdating   = v1beta1.DeviceLifecycleHookAfterUpdating
	DeviceLifecycleHookBeforeRebooting = v1beta1.DeviceLifecycleHookBeforeRebooting
	DeviceLifecycleHookBeforeUpdating  = v1beta1.DeviceLifecycleHookBeforeUpdating
)

// ========== Event Details Types ==========

type DeviceMultipleOwnersDetectedDetails = v1beta1.DeviceMultipleOwnersDetectedDetails
type DeviceMultipleOwnersDetectedDetailsDetailType = v1beta1.DeviceMultipleOwnersDetectedDetailsDetailType
type DeviceMultipleOwnersResolvedDetails = v1beta1.DeviceMultipleOwnersResolvedDetails
type DeviceMultipleOwnersResolvedDetailsDetailType = v1beta1.DeviceMultipleOwnersResolvedDetailsDetailType
type DeviceMultipleOwnersResolvedDetailsResolutionType = v1beta1.DeviceMultipleOwnersResolvedDetailsResolutionType
type DeviceOwnershipChangedDetails = v1beta1.DeviceOwnershipChangedDetails
type DeviceOwnershipChangedDetailsDetailType = v1beta1.DeviceOwnershipChangedDetailsDetailType

const (
	DeviceMultipleOwnersDetected = v1beta1.DeviceMultipleOwnersDetected
	DeviceMultipleOwnersResolved = v1beta1.DeviceMultipleOwnersResolved
	DeviceOwnershipChanged       = v1beta1.DeviceOwnershipChanged
	FleetDeleted                 = v1beta1.FleetDeleted
	NoMatch                      = v1beta1.NoMatch
	SingleMatch                  = v1beta1.SingleMatch
)

// ========== Console Types ==========

type TerminalSize = v1beta1.TerminalSize
type DeviceConsoleSessionMetadata = v1beta1.DeviceConsoleSessionMetadata
type DeviceCommand = v1beta1.DeviceCommand

// NewDeviceStatus creates a new DeviceStatus with default values
func NewDeviceStatus() DeviceStatus {
	return DeviceStatus{
		Conditions: []Condition{
			{
				Type:   ConditionTypeDeviceUpdating,
				Status: ConditionStatusUnknown,
			},
		},
		Applications: []DeviceApplicationStatus{},
		ApplicationsSummary: DeviceApplicationsSummaryStatus{
			Status: ApplicationsSummaryStatusUnknown,
		},
		Integrity: DeviceIntegrityStatus{
			Status: DeviceIntegrityStatusUnknown,
		},
		Resources: DeviceResourceStatus{
			Cpu:    DeviceResourceStatusUnknown,
			Disk:   DeviceResourceStatusUnknown,
			Memory: DeviceResourceStatusUnknown,
		},
		Updated: DeviceUpdatedStatus{
			Status: DeviceUpdatedStatusUnknown,
		},
		Summary: DeviceSummaryStatus{
			Status: DeviceSummaryStatusUnknown,
		},
		Lifecycle: DeviceLifecycleStatus{
			Status: DeviceLifecycleStatusUnknown,
		},
	}
}

// IsDeviceEnrollmentHooksGated returns true when the device has an
// EnrollmentHooks condition with status False, meaning enrollment hooks
// have not reached a terminal success state and the device should be
// excluded from fleet matching and rendered spec delivery.
// Devices with no EnrollmentHooks condition (no policy at approve time)
// are not gated and return false.
func IsDeviceEnrollmentHooksGated(device *Device) bool {
	if device == nil || device.Status == nil {
		return false
	}
	cond := FindStatusCondition(device.Status.Conditions, ConditionTypeDeviceEnrollmentHooks)
	return cond != nil && cond.Status == ConditionStatusFalse
}

// DeviceHasPendingFleetRenderHold reports whether a fleet template version has
// been staged on a device but has not yet been rendered for that version.
func DeviceHasPendingFleetRenderHold(device *Device) bool {
	if device == nil || device.Metadata.Annotations == nil {
		return false
	}
	annotations := *device.Metadata.Annotations
	heldTemplateVersion, hasRenderHold := annotations[DeviceAnnotationFleetRolloutRenderHold]
	templateVersion, hasTemplateVersion := annotations[DeviceAnnotationTemplateVersion]
	if !hasRenderHold || !hasTemplateVersion || heldTemplateVersion != templateVersion {
		return false
	}
	renderedTemplateVersion, hasRenderedTemplateVersion := annotations[DeviceAnnotationRenderedTemplateVersion]
	return !hasRenderedTemplateVersion || renderedTemplateVersion != heldTemplateVersion
}

// DeviceHasPendingOneTimeWindowsRenderHold reports whether a capability-blocked
// device is held because it requires one-time-window support. The rendered
// device is already sanitized by the store before this predicate runs, so the
// capability-block condition is the durable signal that the desired spec is
// waiting for a compatible agent.
func DeviceHasPendingOneTimeWindowsRenderHold(device *Device) bool {
	if device == nil || !device.IsAgentCapabilityBlocked() || device.Status == nil {
		return false
	}
	condition := FindStatusCondition(device.Status.Conditions, ConditionTypeDeviceAgentCompatible)
	return condition != nil && strings.Contains(condition.Message, AgentCapabilityOneTimeWindowsDescription)
}

// DeviceStatusOsMode returns the effective OS management mode reported for a
// device. It prefers the value under status.systemInfo.osMode and falls back to
// the deprecated status.capabilities.osMode for devices reported by older agents
// that do not yet populate systemInfo. It returns nil when neither source
// reports a mode.
func DeviceStatusOsMode(status *DeviceStatus) *OsModeType {
	if status == nil {
		return nil
	}
	if status.SystemInfo.OsMode != nil && *status.SystemInfo.OsMode != "" {
		return status.SystemInfo.OsMode
	}
	if status.Capabilities != nil {
		return status.Capabilities.OsMode
	}
	return nil
}

// DeviceStatusSupportsOneTimeWindows reports whether the device explicitly
// advertised support for schedules containing one-time maintenance windows.
// An omitted capability is intentionally treated as unsupported so older
// agents are protected by the capability gate.
func DeviceStatusSupportsOneTimeWindows(status *DeviceStatus) bool {
	return status != nil &&
		status.SystemInfo.OneTimeWindowsEligible != nil &&
		*status.SystemInfo.OneTimeWindowsEligible
}

// DeviceSpecHasOneTimeWindows reports whether either update schedule contains
// one-time maintenance windows.
func DeviceSpecHasOneTimeWindows(spec *DeviceSpec) bool {
	if spec == nil || spec.UpdatePolicy == nil {
		return false
	}
	return updateScheduleHasOneTimeWindows(spec.UpdatePolicy.DownloadSchedule) ||
		updateScheduleHasOneTimeWindows(spec.UpdatePolicy.UpdateSchedule)
}

func updateScheduleHasOneTimeWindows(schedule *UpdateSchedule) bool {
	return schedule != nil && schedule.OneTimeWindows != nil && len(*schedule.OneTimeWindows) > 0
}

// StripOneTimeWindows removes one-time windows from a rendered copy while
// preserving recurring schedules, their time zones, and the desired spec.
func StripOneTimeWindows(spec *DeviceSpec) {
	if spec == nil || spec.UpdatePolicy == nil {
		return
	}

	policy := *spec.UpdatePolicy
	policy.DownloadSchedule = stripOneTimeWindowsFromSchedule(policy.DownloadSchedule)
	policy.UpdateSchedule = stripOneTimeWindowsFromSchedule(policy.UpdateSchedule)
	spec.UpdatePolicy = &policy
}

func stripOneTimeWindowsFromSchedule(schedule *UpdateSchedule) *UpdateSchedule {
	if schedule == nil || schedule.OneTimeWindows == nil {
		return schedule
	}

	scheduleCopy := *schedule
	scheduleCopy.OneTimeWindows = nil
	if scheduleCopy.At == "" && scheduleCopy.StartGraceDuration == "" {
		return nil
	}
	return &scheduleCopy
}

// FirmwareAttemptOutstanding reports whether a firmware attempt has not
// reached a terminal phase (Succeeded, Failed or Canceled). An unrecognized
// phase counts as outstanding, so an attempt is never treated as finished
// unless it says so.
func FirmwareAttemptOutstanding(attempt *FirmwareAttemptStatus) bool {
	if attempt == nil {
		return false
	}
	switch attempt.Phase {
	case FirmwareAttemptPhaseSucceeded, FirmwareAttemptPhaseFailed, FirmwareAttemptPhaseCanceled:
		return false
	default:
		return true
	}
}

// DeviceRequiresFirmwareHold reports whether a device has firmware state that
// reconciliation must not discard: desired firmware, or an outstanding
// firmware attempt, including one that remains after desired firmware was
// withdrawn. Terminal attempt history alone does not count.
func DeviceRequiresFirmwareHold(device *Device) bool {
	if device == nil {
		return false
	}
	if device.Spec != nil && device.Spec.Firmware != nil {
		return true
	}
	return device.Status != nil && device.Status.Firmware != nil && FirmwareAttemptOutstanding(device.Status.Firmware.Attempt)
}

// GetNextDeviceRenderedVersion calculates the next rendered version for a device.
// It takes the maximum of the service-side rendered version (from annotations)
// and the device-reported version (from status), then increments by 1.
func GetNextDeviceRenderedVersion(annotations map[string]string, deviceStatus *DeviceStatus) (string, error) {
	// Get service-side renderedVersion version from annotations
	var renderedVersion int64 = 0
	renderedVersionString, ok := annotations[DeviceAnnotationRenderedVersion]
	if ok {
		var err error
		renderedVersion, err = strconv.ParseInt(renderedVersionString, 10, 64)
		if err != nil {
			return "", err
		}
	}

	// Get device-reported version from status (if available)
	var deviceRenderedVersion int64 = 0
	if deviceStatus != nil && deviceStatus.Config.RenderedVersion != "" {
		var err error
		deviceRenderedVersion, err = strconv.ParseInt(deviceStatus.Config.RenderedVersion, 10, 64)
		if err != nil {
			return "", err
		}
	}

	// max(rendered, device_reported) + 1
	nextVersion := max(renderedVersion, deviceRenderedVersion) + 1
	return strconv.FormatInt(nextVersion, 10), nil
}
