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
		if result == nil || result.Status == nil || result.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating {
			return nil
		}
		stage, previousStage := activeUpdateStage(result), activeUpdateStage(before)
		if stage == previousStage {
			return nil
		}
		message := fmt.Sprintf("Update stage: %s", stage)
		if stage == "" {
			message = "Update stage: Stage unavailable"
		} else if previousStage != "" {
			message = fmt.Sprintf("Update stage: %s -> %s", previousStage, stage)
		}
		event := common.GetDeviceEventFromUpdateDetails(txCtx, name, common.ResourceUpdate{
			Reason:  domain.EventReasonDeviceContentUpdating,
			Details: message,
		})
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
