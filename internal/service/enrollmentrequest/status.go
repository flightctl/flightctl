package enrollmentrequest

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

type tpmChallengeCredentialKey struct{}

// WithTPMChallengeCredential carries the digest of the authenticated enrollment
// leaf from the TPM gRPC handler. An API status payload cannot supply it.
func WithTPMChallengeCredential(ctx context.Context, digest string) context.Context {
	return context.WithValue(ctx, tpmChallengeCredentialKey{}, digest)
}

func tpmChallengeSucceeded(request *domain.EnrollmentRequest) bool {
	if request.Status == nil {
		return false
	}
	condition := domain.FindStatusCondition(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
	return condition != nil && condition.Status == domain.ConditionStatusTrue && condition.Reason == domain.TPMChallengeSucceededReason
}

func (h *ServiceHandler) completeTPMChallenge(ctx context.Context, orgID uuid.UUID, name string, expected domain.EnrollmentRequest, digest string) (*domain.EnrollmentRequest, error) {
	var updated *domain.EnrollmentRequest
	var event *domain.Event
	err := h.store.WithTransaction(ctx, func(txCtx context.Context) error {
		var changed bool
		var err error
		updated, _, _, err = h.store.Mutate(txCtx, orgID, name, nil, func(mutation *enrollmentrequeststore.EnrollmentRequestMutation) error {
			if err := mutation.RequireExisting(); err != nil {
				return err
			}
			current := mutation.EnrollmentRequest
			if !enrollmentrequeststore.Pending(current) {
				// A decision committed while the challenge ran; report the
				// conflict instead of acknowledging a proof that was discarded.
				return flterrors.ErrResourceVersionConflict
			}
			// An automatic policy may use this proof only for the CSR that
			// was challenged. Unrelated edits can leave the proof intact.
			if expected.Status == nil || current.Status == nil || current.Spec.Csr != expected.Spec.Csr ||
				lo.FromPtr(current.Metadata.Uid) != lo.FromPtr(expected.Metadata.Uid) ||
				lo.FromPtr(current.Status.EnrollmentCertificateUid) != lo.FromPtr(expected.Status.EnrollmentCertificateUid) {
				return flterrors.ErrResourceVersionConflict
			}
			if tpmChallengeSucceeded(current) {
				return store.ErrMutateSkipWrite
			}
			result := domain.FindStatusCondition(expected.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
			if result == nil || !domain.SetStatusCondition(&current.Status.Conditions, *result) {
				return store.ErrMutateSkipWrite
			}
			verifiedDigest := ""
			if tpmChallengeSucceeded(current) {
				verifiedDigest = digest
			}
			mutation.TPMCredentialDigest = &verifiedDigest
			changed = true
			return nil
		})
		if err != nil || !changed {
			return err
		}
		event = domain.GetBaseEvent(ctx, domain.ReferenceTo(domain.EnrollmentRequestKind, &updated.Metadata), domain.EventReasonResourceUpdated, "Enrollment request TPM verification completed.", nil)
		return h.events.PersistEvent(txCtx, orgID, event)
	})
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	if event != nil {
		if err := h.events.PublishEvent(ctx, orgID, event); err != nil {
			h.log.WithError(err).Errorf("Failed to publish TPM verification event for enrollment request %s", name)
		}
	}
	return updated, nil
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
		status := *resource.Status
		status.Certificate = nil
		status.Approval = nil
		status.EnrollmentCertificateName = nil
		status.EnrollmentCertificateUid = nil
		status.EnrollmentPolicyName = nil
		status.EnrollmentPolicyUid = nil
		status.EnrollmentPolicyResourceVersion = nil
		status.Rejection = nil
		domain.RemoveStatusCondition(&status.Conditions, domain.ConditionTypeEnrollmentRequestApproved)
		domain.RemoveStatusCondition(&status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)
		domain.RemoveStatusCondition(&status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
		if current.Status != nil {
			status.Certificate = current.Status.Certificate
			status.Approval = current.Status.Approval
			status.EnrollmentCertificateName = current.Status.EnrollmentCertificateName
			status.EnrollmentCertificateUid = current.Status.EnrollmentCertificateUid
			status.EnrollmentPolicyName = current.Status.EnrollmentPolicyName
			status.EnrollmentPolicyUid = current.Status.EnrollmentPolicyUid
			status.EnrollmentPolicyResourceVersion = current.Status.EnrollmentPolicyResourceVersion
			status.Rejection = current.Status.Rejection
			if approved := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved); approved != nil {
				domain.SetStatusCondition(&status.Conditions, *approved)
			}
			if current.Status.EnrollmentCertificateName != nil {
				domain.RemoveStatusCondition(&status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
				if proof := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified); proof != nil {
					domain.SetStatusCondition(&status.Conditions, *proof)
				}
			}
			pending := enrollmentrequeststore.Pending(current)
			if pending {
				if condition := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending); condition != nil {
					domain.SetStatusCondition(&status.Conditions, *condition)
				}
			}
			if denied := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied); denied != nil &&
				(!pending || domain.FindStatusCondition(status.Conditions, domain.ConditionTypeEnrollmentRequestDenied) == nil) {
				domain.SetStatusCondition(&status.Conditions, *denied)
			}
		}
		current.Status = &status
		return nil
	})
	return updated, previous, store.ErrorFromGormError(err)
}
