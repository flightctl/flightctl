package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
)

const (
	enrollmentAdmissionPageSize                                = 100
	eventReasonEnrollmentAdmissionRequested domain.EventReason = "EnrollmentAdmissionRequested"
)

func (d TaskConsumer) reconcileEnrollmentAdmission(ctx context.Context, message worker_client.EventWithOrgId) error {
	if message.Event.InvolvedObject.Kind == domain.EnrollmentRequestKind {
		return d.EnrollmentRequestSvc.TryAutoApproveEnrollmentRequest(ctx, message.OrgId, message.Event.InvolvedObject.Name)
	}
	if d.QueuePublisher == nil {
		return errors.New("enrollment admission queue publisher is not configured")
	}
	// A policy event schedules one page. Each request is then evaluated in a
	// separate delivery with its own processing deadline and retry budget.
	names, err := d.EnrollmentRequestSvc.ListPendingEnrollmentRequests(ctx, message.OrgId, message.EnrollmentAdmissionAfter, enrollmentAdmissionPageSize)
	if err != nil {
		return err
	}
	for _, name := range names {
		requestTask := worker_client.EventWithOrgId{OrgId: message.OrgId, Event: domain.Event{
			Metadata:       domain.ObjectMeta{CreationTimestamp: message.Event.Metadata.CreationTimestamp},
			InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: name},
			Reason:         eventReasonEnrollmentAdmissionRequested,
		}}
		if err := enqueueEnrollmentAdmission(ctx, d.QueuePublisher, requestTask); err != nil {
			return fmt.Errorf("schedule enrollment request %q: %w", name, err)
		}
	}
	if len(names) < enrollmentAdmissionPageSize {
		return nil
	}
	message.Event.Reason = eventReasonEnrollmentAdmissionRequested
	message.EnrollmentAdmissionAfter = names[len(names)-1]
	return enqueueEnrollmentAdmission(ctx, d.QueuePublisher, message)
}

func enqueueEnrollmentAdmission(ctx context.Context, publisher queues.QueueProducer, message worker_client.EventWithOrgId) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("marshal enrollment admission task: %w", err)
	}
	timestamp := time.Now()
	if created := message.Event.Metadata.CreationTimestamp; created != nil {
		timestamp = *created
	}
	if err := publisher.Enqueue(ctx, payload, timestamp.UnixMicro()); err != nil {
		return fmt.Errorf("enqueue enrollment admission task: %w", err)
	}
	return nil
}

func shouldReevaluateEnrollment(event domain.Event) bool {
	switch event.InvolvedObject.Kind {
	case domain.EnrollmentRequestKind:
		return event.Reason == domain.EventReasonResourceCreated || event.Reason == domain.EventReasonResourceUpdated || event.Reason == eventReasonEnrollmentAdmissionRequested
	case domain.EnrollmentApprovalPolicyKind:
		return event.Reason == domain.EventReasonResourceCreated || event.Reason == domain.EventReasonResourceUpdated || event.Reason == domain.EventReasonResourceDeleted || event.Reason == eventReasonEnrollmentAdmissionRequested
	default:
		return false
	}
}
