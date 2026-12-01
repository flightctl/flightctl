package tasks

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/internal/domain"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/google/uuid"
)

// ReconcileEnrollmentAdmission retries automatic approval for the request, or
// for all pending requests in the organization after a policy lifecycle event.
func ReconcileEnrollmentAdmission(ctx context.Context, orgID uuid.UUID, event domain.Event, service enrollmentrequestservice.Service) error {
	switch event.InvolvedObject.Kind {
	case domain.EnrollmentRequestKind:
		return service.TryAutoApproveEnrollmentRequest(ctx, orgID, event.InvolvedObject.Name)
	case domain.EnrollmentApprovalPolicyKind:
		return reconcilePendingEnrollments(ctx, orgID, service)
	default:
		return nil
	}
}

func reconcilePendingEnrollments(ctx context.Context, orgID uuid.UUID, service enrollmentrequestservice.Service) error {
	const pageSize = 100
	var firstErr error
	for after := ""; ; {
		names, err := service.ListPendingEnrollmentRequests(ctx, orgID, after, pageSize)
		if err != nil {
			return errors.Join(firstErr, err)
		}
		for _, name := range names {
			if err := service.TryAutoApproveEnrollmentRequest(ctx, orgID, name); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if len(names) < pageSize {
			return firstErr
		}
		after = names[len(names)-1]
	}
}

func shouldReevaluateEnrollment(event domain.Event) bool {
	switch event.InvolvedObject.Kind {
	case domain.EnrollmentRequestKind:
		return event.Reason == domain.EventReasonResourceCreated || event.Reason == domain.EventReasonResourceUpdated
	case domain.EnrollmentApprovalPolicyKind:
		return event.Reason == domain.EventReasonResourceCreated || event.Reason == domain.EventReasonResourceUpdated || event.Reason == domain.EventReasonResourceDeleted
	default:
		return false
	}
}
