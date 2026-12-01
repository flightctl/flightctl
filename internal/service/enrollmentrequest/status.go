package enrollmentrequest

import (
	"context"
	"errors"
	"time"

	"github.com/flightctl/flightctl/internal/crypto"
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
	return h.store.CompleteTPMChallenge(ctx, orgID, name, func(txCtx context.Context, snapshot *enrollmentrequeststore.AdmissionSnapshot) (string, *domain.Event, error) {
		current := snapshot.Request
		if !enrollmentrequeststore.Pending(current) || current.Status == nil || expected.Status == nil ||
			current.Spec.Csr != expected.Spec.Csr || !lo.FromPtr(current.Metadata.CreationTimestamp).Equal(lo.FromPtr(expected.Metadata.CreationTimestamp)) ||
			lo.FromPtr(current.Metadata.ResourceVersion) != lo.FromPtr(expected.Metadata.ResourceVersion) ||
			lo.FromPtr(current.Status.EnrollmentCertificateName) != lo.FromPtr(expected.Status.EnrollmentCertificateName) {
			return "", nil, flterrors.ErrResourceVersionConflict
		}
		currentCondition := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
		result := domain.FindStatusCondition(expected.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
		if currentCondition == nil || currentCondition.Status != domain.ConditionStatusFalse ||
			(currentCondition.Reason != domain.TPMChallengeRequiredReason && currentCondition.Reason != domain.TPMChallengeFailedReason) ||
			result == nil {
			return "", nil, flterrors.ErrResourceVersionConflict
		}
		var verifiedDigest string
		switch {
		case result.Status == domain.ConditionStatusTrue && result.Reason == domain.TPMChallengeSucceededReason:
			verifiedDigest = digest
		case result.Status == domain.ConditionStatusFalse && result.Reason == domain.TPMChallengeFailedReason:
		default:
			return "", nil, flterrors.ErrResourceVersionConflict
		}
		certificate, reason := enrollmentCredential(snapshot.Credential, h.ca.Cfg.DeviceEnrollmentSignerName)
		if reason == "" {
			reason = admissionTimeGate(certificate, nil, snapshot.Credential, time.Now())
		}
		if reason != "" || digest != crypto.CertificateDigest(certificate.Raw) {
			return "", nil, errors.New("the bound enrollment credential is unavailable or no longer valid")
		}
		if !domain.SetStatusCondition(&current.Status.Conditions, *result) {
			return verifiedDigest, nil, nil
		}
		event := domain.GetBaseEvent(ctx, domain.EnrollmentRequestKind, name, domain.EventReasonResourceUpdated, "Enrollment request TPM verification completed.", nil)
		if err := h.events.PersistEvent(txCtx, orgID, event); err != nil {
			return "", nil, err
		}
		return verifiedDigest, event, nil
	})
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
		status.EnrollmentPolicyName = nil
		status.EnrollmentPolicyResourceVersion = nil
		if current.Status != nil {
			status.EnrollmentCertificateName = current.Status.EnrollmentCertificateName
			status.EnrollmentPolicyName = current.Status.EnrollmentPolicyName
			status.EnrollmentPolicyResourceVersion = current.Status.EnrollmentPolicyResourceVersion
			if current.Status.EnrollmentCertificateName != nil {
				domain.RemoveStatusCondition(&status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
				if proof := domain.FindStatusCondition(current.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified); proof != nil {
					domain.SetStatusCondition(&status.Conditions, *proof)
				}
			}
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
