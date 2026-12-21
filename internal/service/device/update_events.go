package device

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/google/uuid"
)

type coarseUpdateEventHandledKey struct{}

// writeStatusWithUpdateEvent commits a status write and its operator-facing
// stage event together. The before/after pair comes from the successful store
// attempt, rather than the snapshot read before a possible CAS retry.
func (h *DeviceServiceHandler) writeStatusWithUpdateEvent(ctx context.Context, orgID uuid.UUID, name string, write func(context.Context) (*domain.Device, *domain.Device, error)) (*domain.Device, *domain.Device, bool, bool, error) {
	var result, before *domain.Device
	var eventPersisted, coarseEventHandled bool
	err := h.deviceStore.WithTransaction(ctx, func(txCtx context.Context) error {
		var writeErr error
		result, before, writeErr = write(txCtx)
		if writeErr != nil {
			return writeErr
		}
		update := acceptedUpdateEvent(before, result)
		if update == nil {
			// The derived status changes from Unknown on reconnect, but the
			// agent condition still describes the same accepted update attempt.
			coarseEventHandled = sameStageOnReconnect(before, result) || sameOutcomeOnReconnect(before, result)
			return nil
		}
		event := common.GetDeviceEventFromUpdateDetails(txCtx, name, *update)
		// Stage and outcome reasons are history only; worker_client does not
		// enqueue them. Persisting the row completes their delivery.
		if err := h.events.PersistEvent(txCtx, orgID, event); err != nil {
			return fmt.Errorf("persist update stage event: %w", err)
		}
		eventPersisted = true
		coarseEventHandled = true
		return nil
	})
	if err != nil {
		return nil, before, false, false, err
	}
	return result, before, eventPersisted, coarseEventHandled, nil
}

func acceptedUpdateEvent(before, after *domain.Device) *common.ResourceUpdate {
	if after == nil || after.Status == nil {
		return nil
	}
	if after.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating {
		return acceptedUpdateOutcome(before, after)
	}
	stage, previousStage := activeUpdateStage(after), activeUpdateStage(before)
	if stage == previousStage && before != nil && before.Status != nil && before.Status.Updated.Status == domain.DeviceUpdatedStatusUpdating {
		return nil
	}
	// A disconnected device keeps its Updating condition even though its derived
	// status is Unknown. Reconnecting with the same public stage is not a transition.
	if sameStageOnReconnect(before, after) {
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

func sameStageOnReconnect(before, after *domain.Device) bool {
	if before == nil || before.Status == nil || before.Status.Updated.Status != domain.DeviceUpdatedStatusUnknown {
		return false
	}
	previous := domain.FindStatusCondition(before.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	current := domain.FindStatusCondition(after.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	return previous != nil && current != nil &&
		previous.Status == domain.ConditionStatusTrue && current.Status == domain.ConditionStatusTrue &&
		previous.LastTransitionTime.Equal(current.LastTransitionTime) &&
		domain.DeviceStage(before.Status) == domain.DeviceStage(after.Status)
}

func acceptedUpdateOutcome(before, after *domain.Device) *common.ResourceUpdate {
	if after == nil || after.Status == nil || after.Status.Updated.Status != domain.DeviceUpdatedStatusOutOfDate {
		return nil
	}
	newOutcome, explanation, transitionTime := reportedTerminalOutcome(after)
	if newOutcome == "" {
		return nil
	}
	previousOutcome, _, previousTransitionTime := reportedTerminalOutcome(before)
	// The condition survives a derived Unknown status on disconnect. Its transition
	// time also distinguishes another failed attempt when no active stage was stored.
	// A still-Updating summary has not recorded the terminal transition yet.
	if newOutcome == previousOutcome && before.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating &&
		(transitionTime.IsZero() || transitionTime.Equal(previousTransitionTime)) {
		return nil
	}
	message := newOutcome
	if explanation != "" {
		message += ": " + explanation
	}
	return &common.ResourceUpdate{Reason: domain.EventReasonDeviceUpdateFailed, Details: message}
}

func sameOutcomeOnReconnect(before, after *domain.Device) bool {
	if before == nil || before.Status == nil || before.Status.Updated.Status != domain.DeviceUpdatedStatusUnknown ||
		after == nil || after.Status == nil || after.Status.Updated.Status != domain.DeviceUpdatedStatusOutOfDate {
		return false
	}
	previousOutcome, _, previousTransitionTime := reportedTerminalOutcome(before)
	newOutcome, _, transitionTime := reportedTerminalOutcome(after)
	return newOutcome != "" && newOutcome == previousOutcome &&
		(transitionTime.IsZero() || transitionTime.Equal(previousTransitionTime))
}

func reportedTerminalOutcome(device *domain.Device) (string, string, time.Time) {
	if device == nil || device.Status == nil {
		return "", "", time.Time{}
	}
	condition := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceUpdating)
	if condition == nil || condition.Status != domain.ConditionStatusFalse || condition.Reason != string(domain.UpdateStateError) {
		return "", "", time.Time{}
	}
	if device.Status.UpdateContext != nil {
		switch *device.Status.UpdateContext {
		case domain.DeviceUpdateContextRollbackCompleted:
			return "Requested update failed; rollback completed", condition.Message, condition.LastTransitionTime
		case domain.DeviceUpdateContextRollbackFailed:
			return "Requested update failed; rollback failed", condition.Message, condition.LastTransitionTime
		case domain.DeviceUpdateContextRollbackTimedOut:
			return "Requested update failed; rollback timed out", condition.Message, condition.LastTransitionTime
		}
	}
	return "Device update failed", condition.Message, condition.LastTransitionTime
}

func activeUpdateStage(device *domain.Device) string {
	if device == nil || device.Status == nil || device.Status.Updated.Status != domain.DeviceUpdatedStatusUpdating {
		return ""
	}
	stage := domain.DeviceStage(device.Status)
	if stage == domain.UpdateStageUnavailable {
		return ""
	}
	return stage.Label()
}
