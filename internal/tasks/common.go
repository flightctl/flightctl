package tasks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
)

const (
	ItemsPerPage           = 1000
	EventProcessingTimeout = 10 * time.Second
	AckTimeout             = 5 * time.Second

	// EnrollmentHookNotifyProcessingTimeout is the time budget and queue-lease
	// allowance for enrollment hook webhook delivery. It matches
	// webhookdelivery.DefaultDeadline so delivery is not canceled or reclaimed
	// by the shared EventProcessingTimeout.
	EnrollmentHookNotifyProcessingTimeout = 10 * time.Minute

	// EnrollmentCredentialRevocationProcessingTimeout bounds the revocation
	// consequence task. It is longer than EventProcessingTimeout because the
	// dispatcher excludes that limit for this task.
	EnrollmentCredentialRevocationProcessingTimeout = 5 * time.Minute
)

var (
	ErrUnknownConfigName      = errors.New("failed to find configuration item name")
	ErrUnknownApplicationType = errors.New("unknown application type")
)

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

// hasFleetOwner reports whether the device has a fleet owner reference with a
// UID. A name left by a deleted fleet is not ownership of a re-created fleet.
func hasFleetOwner(device *domain.Device) bool {
	if device.Metadata.Owner == nil || device.Metadata.OwnerUid == nil {
		return false
	}
	ownerType, _, err := util.GetResourceOwner(device.Metadata.Owner)
	return err == nil && ownerType == domain.FleetKind
}

func EmitInternalTaskFailedEvent(ctx context.Context, orgID uuid.UUID, errorMessage string, originalEvent domain.Event, eventSvc event.Service) {
	reason := originalEvent.Reason
	message := fmt.Sprintf("%s internal task failed: %s - %s.", originalEvent.InvolvedObject.Kind, reason, errorMessage)
	event := domain.GetBaseEvent(ctx,
		originalEvent.InvolvedObject,
		domain.EventReasonInternalTaskFailed,
		message,
		nil)

	details := domain.EventDetails{}
	if detailsErr := details.FromInternalTaskFailedDetails(domain.InternalTaskFailedDetails{
		ErrorMessage:  errorMessage,
		RetryCount:    nil,
		OriginalEvent: originalEvent,
	}); detailsErr == nil {
		event.Details = &details
	}

	// Emit the event
	eventSvc.CreateEvent(ctx, orgID, event)
}
