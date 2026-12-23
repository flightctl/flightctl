package domain

import v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"

// UpdateStage is the operator-facing stage derived from the active Updating condition.
// It is a selector value, not a field persisted in device status.
type UpdateStage string

const (
	UpdateStageDownloading UpdateStage = "Downloading"
	UpdateStageStaged      UpdateStage = "Staged"
	UpdateStageApplying    UpdateStage = "Applying"
	UpdateStageRebooting   UpdateStage = "Rebooting"
	UpdateStageRollingBack UpdateStage = "RollingBack"
	UpdateStageUnavailable UpdateStage = "Unavailable"
)

var activeUpdateStages = []UpdateStage{
	UpdateStageDownloading,
	UpdateStageStaged,
	UpdateStageApplying,
	UpdateStageRebooting,
	UpdateStageRollingBack,
}

// ActiveUpdateStages returns the supported active stages in display order.
func ActiveUpdateStages() []UpdateStage {
	return append([]UpdateStage(nil), activeUpdateStages...)
}

// ParseUpdateStage validates a device-list stage selector value.
func ParseUpdateStage(value string) (UpdateStage, bool) {
	stage := UpdateStage(value)
	if stage == UpdateStageUnavailable {
		return stage, true
	}
	for _, candidate := range activeUpdateStages {
		if stage == candidate {
			return stage, true
		}
	}
	return "", false
}

// Reason returns the agent's existing Updating condition reason for an active stage.
func (stage UpdateStage) Reason() (UpdateState, bool) {
	switch stage {
	case UpdateStageDownloading:
		return UpdateStatePreparing, true
	case UpdateStageStaged:
		return UpdateStateReadyToUpdate, true
	case UpdateStageApplying:
		return UpdateStateApplyingUpdate, true
	case UpdateStageRebooting:
		return UpdateStateRebooting, true
	case UpdateStageRollingBack:
		return UpdateStateRollingBack, true
	default:
		return "", false
	}
}

// Label is the short operator-facing stage name.
func (stage UpdateStage) Label() string {
	switch stage {
	case UpdateStageRollingBack:
		return "Rolling back"
	case UpdateStageUnavailable:
		return "Stage unavailable"
	default:
		return string(stage)
	}
}

// DeviceStage derives the current stage from the reported Updating condition.
func DeviceStage(status *DeviceStatus) UpdateStage {
	if status == nil {
		return UpdateStageUnavailable
	}
	condition := FindStatusCondition(status.Conditions, ConditionTypeDeviceUpdating)
	if condition == nil || condition.Status != ConditionStatusTrue {
		return UpdateStageUnavailable
	}
	for _, stage := range activeUpdateStages {
		knownReason, _ := stage.Reason()
		if condition.Reason == string(knownReason) {
			if stage == UpdateStageRebooting &&
				(status.SystemInfo.RebootDirectionSupported == nil || !*status.SystemInfo.RebootDirectionSupported) {
				return UpdateStageUnavailable
			}
			return stage
		}
	}
	return UpdateStageUnavailable
}

// DeviceStageFromPublic reports the update stage for a public device status.
func DeviceStageFromPublic(status *v1beta1.DeviceStatus) UpdateStage {
	if status == nil {
		return UpdateStageUnavailable
	}
	return DeviceStage(&DeviceStatus{
		Conditions: status.Conditions,
		SystemInfo: status.SystemInfo,
	})
}
