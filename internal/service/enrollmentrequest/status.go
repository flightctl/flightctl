package enrollmentrequest

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/google/uuid"
)

func tpmChallengeSucceeded(request *domain.EnrollmentRequest) bool {
	if request.Status == nil {
		return false
	}
	condition := domain.FindStatusCondition(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
	return condition != nil && condition.Status == domain.ConditionStatusTrue && condition.Reason == domain.TPMChallengeSucceededReason
}

func (h *ServiceHandler) updateStatus(ctx context.Context, orgId uuid.UUID, resource *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, error) {
	if resource == nil || resource.Metadata.Name == nil || resource.Status == nil {
		return nil, nil, flterrors.ErrResourceIsNil
	}
	updated, previous, _, err := h.store.Mutate(ctx, orgId, *resource.Metadata.Name, nil, func(mutation *enrollmentrequeststore.EnrollmentRequestMutation) error {
		if err := mutation.RequireExisting(); err != nil {
			return err
		}
		current := mutation.EnrollmentRequest
		verification := domain.FindStatusCondition(resource.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
		if verification != nil && (verification.Reason == domain.TPMChallengeSucceededReason || verification.Reason == domain.TPMChallengeFailedReason) {
			created, currentCreated := resource.Metadata.CreationTimestamp, current.Metadata.CreationTimestamp
			if resource.Spec.Csr != current.Spec.Csr || created == nil || currentCreated == nil || !created.Equal(*currentCreated) {
				return flterrors.ErrResourceVersionConflict
			}
		}
		status := *resource.Status
		status.EnrollmentCertificateName = nil
		if current.Status != nil {
			status.EnrollmentCertificateName = current.Status.EnrollmentCertificateName
			if !enrollmentrequeststore.Pending(current) {
				status.Certificate = current.Status.Certificate
				status.Approval = current.Status.Approval
				for _, conditionType := range []domain.ConditionType{domain.ConditionTypeEnrollmentRequestApproved, domain.ConditionTypeEnrollmentRequestDenied} {
					if condition := domain.FindStatusCondition(current.Status.Conditions, conditionType); condition != nil {
						domain.SetStatusCondition(&status.Conditions, *condition)
					}
				}
			}
			if denied := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied); denied != nil &&
				domain.FindStatusCondition(status.Conditions, domain.ConditionTypeEnrollmentRequestDenied) == nil {
				domain.SetStatusCondition(&status.Conditions, *denied)
			}
		}
		current.Status = &status
		return nil
	})
	return updated, previous, store.ErrorFromGormError(err)
}
