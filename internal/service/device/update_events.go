package device

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/google/uuid"
)

type updateEventPersistedKey struct{}

// writeStatusWithUpdateEvent commits a status write and its operator-facing
// stage event together. The before/after pair comes from the successful store
// attempt, rather than the snapshot read before a possible CAS retry.
func (h *DeviceServiceHandler) writeStatusWithUpdateEvent(ctx context.Context, orgID uuid.UUID, name string, write func(context.Context) (*domain.Device, *domain.Device, error)) (*domain.Device, *domain.Device, bool, error) {
	var result, before *domain.Device
	var eventPersisted bool
	err := h.deviceStore.WithTransaction(ctx, func(txCtx context.Context) error {
		var writeErr error
		result, before, writeErr = write(txCtx)
		if writeErr != nil {
			return writeErr
		}
		update := acceptedUpdateEvent(before, result)
		if update == nil {
			return nil
		}
		event := common.GetDeviceEventFromUpdateDetails(txCtx, name, *update)
		if err := h.events.PersistEvent(txCtx, orgID, event); err != nil {
			return fmt.Errorf("persist update stage event: %w", err)
		}
		eventPersisted = true
		return nil
	})
	if err != nil {
		return nil, before, false, err
	}
	return result, before, eventPersisted, nil
}

func acceptedUpdateEvent(before, after *domain.Device) *common.ResourceUpdate {
	if after == nil || after.Status == nil {
		return nil
	}
	if after.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating {
		return acceptedUpdateOutcome(before, after)
	}
	stage, previousStage := activeUpdateStage(after), activeUpdateStage(before)
	if stage == previousStage {
		return nil
	}
	message := fmt.Sprintf("Update stage: %s", stage)
	if stage == "" {
		message = "Update stage: Stage unavailable"
	} else if previousStage != "" {
		message = fmt.Sprintf("Update stage: %s -> %s", previousStage, stage)
	}
	return &common.ResourceUpdate{Reason: domain.EventReasonDeviceContentUpdating, Details: message}
}

func acceptedUpdateOutcome(before, after *domain.Device) *common.ResourceUpdate {
	newOutcome, explanation := reportedTerminalOutcome(after)
	if newOutcome == "" {
		return nil
	}
	previousOutcome, _ := reportedTerminalOutcome(before)
	if newOutcome == previousOutcome {
		return nil
	}
	message := newOutcome
	if explanation != "" {
		message += ": " + explanation
	}
	return &common.ResourceUpdate{Reason: domain.EventReasonDeviceUpdateFailed, Details: message}
}

func reportedTerminalOutcome(device *domain.Device) (string, string) {
	if device == nil || device.Status == nil || device.Status.Updated.Status != domain.DeviceUpdatedStatusOutOfDate {
		return "", ""
	}
	condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	if condition == nil || condition.Status != domain.ConditionStatusFalse || condition.Reason != string(domain.UpdateStateError) {
		return "", ""
	}
	if device.Status.UpdateContext != nil {
		switch *device.Status.UpdateContext {
		case domain.DeviceUpdateContextRollbackCompleted:
			return "Requested update failed; rollback completed", condition.Message
		case domain.DeviceUpdateContextRollbackFailed:
			return "Requested update failed; rollback failed", condition.Message
		case domain.DeviceUpdateContextRollbackTimedOut:
			return "Requested update failed; rollback timed out", condition.Message
		}
	}
	return "Device update failed", condition.Message
}

func activeUpdateStage(device *domain.Device) string {
	if device == nil || device.Status == nil || device.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating {
		return ""
	}
	condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	if condition == nil || condition.Status != domain.ConditionStatusTrue {
		return ""
	}
	switch condition.Reason {
	case string(domain.UpdateStatePreparing):
		return "Downloading"
	case string(domain.UpdateStateReadyToUpdate):
		return "Staged"
	case string(domain.UpdateStateApplyingUpdate):
		return "Applying"
	case string(domain.UpdateStateRebooting):
		if device.IsConfirmedUpdateReboot() {
			return "Rebooting"
		}
	case string(domain.UpdateStateRollingBack):
		return "Rolling back"
	}
	return ""
}
