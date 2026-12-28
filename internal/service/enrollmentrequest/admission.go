package enrollmentrequest

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/flightctl/flightctl/internal/contextutil"
	icrypto "github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/store"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/tpm"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

var (
	errEnrollmentSigning           = errors.New("enrollment request signing failed")
	errEnrollmentCredentialInvalid = errors.New("the bound enrollment credential is unavailable or no longer valid")
)

const (
	manualRejectionReason           = "Manually rejected"
	conditionReasonManuallyApproved = "ManuallyApproved"
	conditionReasonManuallyRejected = "ManuallyRejected"
)

var pendingApprovalMessages = map[string]string{
	"EnrollmentCredentialUnavailable":   "Automatic approval is pending: enrollment credential not available",
	"EnrollmentCredentialInvalid":       "Automatic approval is pending: enrollment credential not valid",
	"NoMatchingPolicy":                  "Automatic approval is pending: no matching policy",
	"PolicyEvaluationFailed":            "Automatic approval is pending: policy could not be evaluated",
	"TPMVerificationRequired":           "Automatic approval is pending: TPM verification required",
	"CredentialIssuanceTimeUnavailable": "Automatic approval is pending: enrollment credential issuance time unavailable",
	"PolicyApprovalWindowExpired":       "Automatic approval is pending: approval window closed",
	"PolicyApprovalLimitReached":        "Automatic approval is pending: approval limit reached",
	"PolicyAccountingUnavailable":       "Automatic approval is pending: approval count unavailable",
}

// pendingApprovalMessage resolves the user-facing message for a pending automatic approval:
// an explicitly supplied message wins, then the mapped text for a known reason, then a fallback.
func pendingApprovalMessage(pending pendingAdmission) string {
	if pending.message != "" {
		return pending.message
	}
	if message, ok := pendingApprovalMessages[pending.reason]; ok {
		return message
	}
	return "Automatic approval is pending: " + pending.reason
}

func manuallyRejected(request *domain.EnrollmentRequest) bool {
	return request != nil && request.Status != nil && request.Status.Rejection != nil &&
		(request.Status.Approval == nil || !request.Status.Approval.Approved) &&
		!domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved)
}

func normalizedRejectionReason(reason *string) (string, error) {
	if reason == nil {
		return "", nil
	}
	return validation.NormalizeEnrollmentRequestRejectionReason(*reason)
}

const autoApprovalActor = "service:enrollment-approval-policy"

// TryAutoApproveEnrollmentRequest evaluates pending requests against the current policies.
func (h *ServiceHandler) TryAutoApproveEnrollmentRequest(ctx context.Context, orgID uuid.UUID, name string) error {
	if store.InTransaction(ctx) {
		return errors.New("admission requires ownership of the commit boundary")
	}
	var approvalErr error
	for range 3 {
		snapshot, err := h.store.GetAdmissionSnapshot(ctx, orgID, name)
		if errors.Is(err, flterrors.ErrResourceNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		approvalErr = h.tryAutoApprove(ctx, orgID, snapshot)
		if !errors.Is(approvalErr, flterrors.ErrResourceVersionConflict) {
			return approvalErr
		}
	}
	return approvalErr
}

func (h *ServiceHandler) ListPendingEnrollmentRequests(ctx context.Context, orgID uuid.UUID, after string, limit int) ([]string, error) {
	return h.store.PendingNames(ctx, orgID, after, limit)
}

func (h *ServiceHandler) tryAutoApprove(ctx context.Context, orgID uuid.UUID, snapshot *enrollmentstore.AdmissionSnapshot) error {
	request := snapshot.Request
	if !enrollmentstore.Pending(request) || tpmChallengePending(request) {
		return nil
	}
	addStatusIfNeeded(request)
	now := time.Now()
	certificate, reason := enrollmentCredential(snapshot.Credential, h.ca.Cfg.DeviceEnrollmentSignerName, now)
	if reason != "" {
		return h.savePendingAdmission(ctx, orgID, request, pendingAdmission{reason: reason})
	}
	policies, err := h.store.ListEnabledPolicies(ctx, orgID, domain.UIDOf(&snapshot.Credential.Metadata))
	if err != nil {
		return err
	}
	policy, windowEnd, pending := h.selectEnrollmentPolicy(ctx, snapshot, policies, now, icrypto.CertificateDigest(certificate.Raw))
	if policy == nil {
		return h.savePendingAdmission(ctx, orgID, request, pending)
	}
	if err := h.signApproval(ctx, orgID, request, approvalForPolicy(policy, request, now)); err != nil {
		return err
	}
	request.Status.EnrollmentPolicyName = policy.Metadata.Name
	request.Status.EnrollmentPolicyUid = policy.Metadata.Uid
	request.Status.EnrollmentPolicyResourceVersion = policy.Metadata.ResourceVersion
	domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue,
		Reason: "AutomaticallyApproved", Message: "Approved by " + request.Status.Approval.ApprovedBy,
	})
	validUntil := certificate.NotAfter
	if !windowEnd.IsZero() && windowEnd.Before(validUntil) {
		validUntil = windowEnd
	}
	_, err = h.saveApproval(ctx, orgID, request, snapshot.Credential, policy, validUntil)
	return err
}

func (h *ServiceHandler) signApproval(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, approval *domain.EnrollmentRequestApprovalStatus) error {
	if err := approveAndSignEnrollmentRequest(util.WithOrganizationID(ctx, orgID), h.ca, request, approval); err != nil {
		return fmt.Errorf("%w: %w", errEnrollmentSigning, err)
	}
	return nil
}

func (h *ServiceHandler) saveApproval(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, credential *domain.CertificateSigningRequest, policy *domain.EnrollmentApprovalPolicy, validUntil time.Time) (*domain.EnrollmentRequest, error) {
	name := lo.FromPtr(request.Metadata.Name)
	approvedEvent := common.GetEnrollmentRequestApprovedEvent(ctx, domain.ReferenceTo(domain.EnrollmentRequestKind, &request.Metadata), h.log)
	if policy != nil {
		approvedEvent.Actor = request.Status.Approval.ApprovedBy
		annotations := util.EnsureMap(lo.FromPtr(approvedEvent.Metadata.Annotations))
		annotations[domain.EventAnnotationEnrollmentCertificateName] = lo.FromPtr(request.Status.EnrollmentCertificateName)
		annotations[domain.EventAnnotationEnrollmentPolicyName] = lo.FromPtr(policy.Metadata.Name)
		annotations[domain.EventAnnotationEnrollmentPolicyResourceVersion] = lo.FromPtr(policy.Metadata.ResourceVersion)
		approvedEvent.Metadata.Annotations = &annotations
	}
	var events []domain.Event
	var deviceCredential *domain.DeviceEnrollmentCredentialStatus
	if credential != nil && credential.Status != nil && credential.Status.Certificate != nil {
		deviceCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: credential.Status.HasRevocation()}
	}
	var result *domain.EnrollmentRequest
	var device *domain.Device
	err := h.store.WithTransaction(ctx, func(txCtx context.Context) error {
		var err error
		result, err = h.store.SaveAdmission(txCtx, orgID, request, credential, policy)
		if err != nil {
			return err
		}
		device, err = h.createDeviceFromEnrollmentRequest(txCtx, orgID, result, deviceCredential)
		if err != nil {
			return err
		}
		createdEvent := common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, true, domain.ReferenceTo(domain.DeviceKind, &device.Metadata), nil, h.log, nil)
		events = []domain.Event{*createdEvent, *approvedEvent}
		for i := range events {
			if err := h.events.PersistEvent(txCtx, orgID, &events[i]); err != nil {
				return err
			}
		}
		// Signing and persistence can run past the deadline found during evaluation.
		if !validUntil.IsZero() && !time.Now().Before(validUntil) {
			return errors.New("enrollment approval expired before commit")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if h.kvStore != nil && device.Status.Summary.Status == domain.DeviceSummaryStatusAwaitingReconnect {
		key := kvstore.AwaitingReconnectionKey{OrgID: orgID, DeviceName: name}
		if _, err := h.kvStore.SetNX(ctx, key.ComposeKey(), []byte("true")); err != nil {
			h.log.WithError(err).Errorf("Failed to add awaiting reconnection key for device %s in org %s", name, orgID)
		}
	}
	for i := range events {
		if err := h.events.PublishEvent(ctx, orgID, &events[i]); err != nil {
			h.log.WithError(err).Errorf("Failed to publish %s event for %s", events[i].Reason, name)
		}
	}
	return result, nil
}

func approvalForPolicy(policy *domain.EnrollmentApprovalPolicy, request *domain.EnrollmentRequest, now time.Time) *domain.EnrollmentRequestApprovalStatus {
	labels := util.EnsureMap(maps.Clone(policy.Spec.DeviceLabels))
	incoming := lo.FromPtr(request.Spec.Labels)
	for _, key := range lo.FromPtr(policy.Spec.AllowedIncomingLabels) {
		if _, exists := labels[key]; exists {
			continue
		}
		if value, exists := incoming[key]; exists {
			labels[key] = value
		}
	}
	return &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedAt: now, ApprovedBy: autoApprovalActor, Labels: &labels, ReplaceLabels: lo.ToPtr(true)}
}

func (h *ServiceHandler) ApproveEnrollmentRequest(ctx context.Context, orgID uuid.UUID, name string, approval domain.EnrollmentRequestApproval) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	if errs := approval.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if store.InTransaction(ctx) {
		return nil, domain.StatusInternalServerError("admission requires ownership of the commit boundary")
	}
	snapshot, err := h.store.GetAdmissionSnapshot(ctx, orgID, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}
	request := snapshot.Request
	addStatusIfNeeded(request)
	rejectionReason, reasonErr := normalizedRejectionReason(approval.Reason)
	if reasonErr != nil {
		return nil, domain.StatusBadRequest(reasonErr.Error())
	}
	if !approval.Approved && (approval.Labels != nil || lo.FromPtr(approval.ReplaceLabels)) {
		return nil, domain.StatusBadRequest("labels and replaceLabels are not allowed when rejecting an enrollment request")
	}
	if approval.Approved && approval.Reason != nil {
		return nil, domain.StatusBadRequest("reason is only allowed when rejecting an enrollment request")
	}
	identity, ok := contextutil.GetMappedIdentityFromContext(ctx)
	if !ok {
		status := domain.StatusInternalServerError("approval identity is unavailable")
		h.emitApprovalFailure(ctx, orgID, request, status)
		return nil, status
	}
	actor := "unknown"
	if identity != nil && identity.GetUsername() != "" {
		actor = identity.GetUsername()
	}
	observedVersion := request.Metadata.ResourceVersion
	if !approval.Approved {
		if rejectionReason == "" {
			rejectionReason = manualRejectionReason
		}
		return h.rejectEnrollment(ctx, orgID, name, actor, approval, observedVersion, rejectionReason)
	}
	if request.Status.Rejection != nil && !domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) {
		return h.overrideRejection(ctx, orgID, name, actor, approval, snapshot)
	}
	if !enrollmentstore.Pending(request) {
		return committedApproval(request)
	}
	if approval.ResourceVersion != nil && *approval.ResourceVersion != lo.FromPtr(observedVersion) {
		return nil, domain.StatusResourceVersionConflict("enrollment request version conflict")
	}
	return h.commitManualApproval(ctx, orgID, name, snapshot, &domain.EnrollmentRequestApprovalStatus{
		Approved: true, ApprovedAt: time.Now(), ApprovedBy: actor, Labels: approval.Labels, ReplaceLabels: approval.ReplaceLabels,
	}, time.Time{})
}

func (h *ServiceHandler) overrideRejection(ctx context.Context, orgID uuid.UUID, name, actor string, approval domain.EnrollmentRequestApproval, snapshot *enrollmentstore.AdmissionSnapshot) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	request := snapshot.Request
	if approval.ResourceVersion == nil || lo.FromPtr(approval.ResourceVersion) == "" {
		return nil, domain.StatusBadRequest("resourceVersion is required to approve a manually rejected enrollment request")
	}
	if lo.FromPtr(approval.ResourceVersion) != lo.FromPtr(request.Metadata.ResourceVersion) {
		return nil, domain.StatusResourceVersionConflict("enrollment request version conflict")
	}
	if h.ca == nil || h.ca.Cfg == nil || h.events == nil || h.deviceStore == nil {
		return nil, domain.StatusConflict("enrollment admission is unavailable")
	}
	// Requests created without an enrollment credential (for example, by an
	// administrator) can still be approved; there is no bound credential to
	// validate in that case.
	validUntil := time.Time{}
	if lo.FromPtr(request.Status.EnrollmentCertificateName) != "" {
		certificate, reason := enrollmentCredential(snapshot.Credential, h.ca.Cfg.DeviceEnrollmentSignerName, time.Now())
		if reason != "" {
			return nil, domain.StatusConflict(errEnrollmentCredentialInvalid.Error())
		}
		validUntil = certificate.NotAfter
	}
	return h.commitManualApproval(ctx, orgID, name, snapshot, &domain.EnrollmentRequestApprovalStatus{
		Approved: true, ApprovedAt: time.Now(), ApprovedBy: actor, Labels: approval.Labels, ReplaceLabels: approval.ReplaceLabels,
	}, validUntil)
}

func (h *ServiceHandler) commitManualApproval(ctx context.Context, orgID uuid.UUID, name string, snapshot *enrollmentstore.AdmissionSnapshot, approval *domain.EnrollmentRequestApprovalStatus, validUntil time.Time) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	if h.ca == nil || h.ca.Cfg == nil || h.events == nil || h.deviceStore == nil {
		return nil, domain.StatusConflict("enrollment admission is unavailable")
	}
	err := h.signApproval(ctx, orgID, snapshot.Request, approval)
	var result *domain.EnrollmentRequest
	if err == nil {
		result, err = h.saveApproval(ctx, orgID, snapshot.Request, snapshot.Credential, nil, validUntil)
	}
	if err != nil {
		status := common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
		if errors.Is(err, errEnrollmentSigning) {
			status = domain.StatusBadRequest(err.Error())
		}
		if !errors.Is(err, flterrors.ErrResourceNotFound) {
			h.emitApprovalFailure(ctx, orgID, snapshot.Request, status)
		}
		return nil, status
	}
	return result.Status.Approval, domain.StatusOK()
}

// rejectEnrollment saves the manual decision against the request version it observed.
func (h *ServiceHandler) rejectEnrollment(ctx context.Context, orgID uuid.UUID, name, actor string, approval domain.EnrollmentRequestApproval, observedVersion *string, reason string) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	snapshot, err := h.store.GetAdmissionSnapshot(ctx, orgID, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}
	request := snapshot.Request
	addStatusIfNeeded(request)
	if domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) ||
		(request.Status.Approval != nil && request.Status.Approval.Approved) {
		return nil, domain.StatusConflict("Enrollment request is already approved")
	}
	if domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied) {
		if request.Status.Rejection != nil {
			return rejectionDecision(request), domain.StatusOK()
		}
		return nil, domain.StatusConflict("Enrollment request is already denied")
	}
	if request.Status.Rejection != nil {
		return rejectionDecision(request), domain.StatusOK()
	}
	if approval.ResourceVersion != nil && lo.FromPtr(approval.ResourceVersion) != lo.FromPtr(request.Metadata.ResourceVersion) {
		return nil, domain.StatusResourceVersionConflict("enrollment request version conflict")
	}
	if expected := lo.FromPtr(observedVersion); expected != "" && expected != lo.FromPtr(request.Metadata.ResourceVersion) {
		return nil, domain.StatusResourceVersionConflict("enrollment request version conflict")
	}
	now := time.Now().UTC()
	decision := &domain.EnrollmentRequestApprovalStatus{Approved: false, ApprovedAt: now, ApprovedBy: actor}
	request.Status.Approval = decision
	request.Status.Rejection = &domain.EnrollmentRequestRejectionStatus{RejectedAt: now, RejectedBy: actor, Reason: reason}
	domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusFalse,
		Reason: conditionReasonManuallyRejected, Message: reason + " by " + actor,
	})
	domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestDenied, Status: domain.ConditionStatusTrue,
		Reason: conditionReasonManuallyRejected, Message: reason + " by " + actor,
	})
	if _, err := h.store.SaveAdmission(ctx, orgID, request, nil, nil); err != nil {
		if errors.Is(err, flterrors.ErrResourceVersionConflict) {
			if current, getErr := h.store.Get(ctx, orgID, name); getErr == nil && current.Status != nil &&
				current.Status.Rejection != nil && (current.Status.Approval == nil || !current.Status.Approval.Approved) {
				return rejectionDecision(current), domain.StatusOK()
			}
			return nil, domain.StatusResourceVersionConflict("enrollment request version conflict")
		}
		return nil, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}
	return decision, domain.StatusOK()
}

func rejectionDecision(request *domain.EnrollmentRequest) *domain.EnrollmentRequestApprovalStatus {
	if request.Status.Approval != nil {
		return request.Status.Approval
	}
	return &domain.EnrollmentRequestApprovalStatus{
		Approved:   false,
		ApprovedAt: request.Status.Rejection.RejectedAt,
		ApprovedBy: request.Status.Rejection.RejectedBy,
	}
}

func committedApproval(request *domain.EnrollmentRequest) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	if domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) ||
		(request.Status.Approval != nil && request.Status.Approval.Approved) {
		if request.Status.Approval == nil {
			return nil, domain.StatusConflict("enrollment decision is unavailable")
		}
		return request.Status.Approval, domain.StatusOK()
	}
	return nil, domain.StatusConflict("Enrollment request is already denied")
}

func (h *ServiceHandler) emitApprovalFailure(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, status domain.Status) {
	common.SafeEventCallback(h.log, func() {
		h.events.CreateEvent(ctx, orgID, common.GetEnrollmentRequestApprovalFailedEvent(ctx, domain.ReferenceTo(domain.EnrollmentRequestKind, &request.Metadata), status, h.log))
	})
}

func (h *ServiceHandler) savePendingAdmission(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, pending pendingAdmission) error {
	pending.message = pendingApprovalMessage(pending)
	changed := domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestAutoApprovalPending, Status: domain.ConditionStatusTrue,
		Reason: pending.reason, Message: pending.message,
	})
	if pending.retryTPMChallenge {
		// The previous proof does not authenticate the current credential.
		domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
			Type: domain.ConditionTypeEnrollmentRequestTPMVerified, Status: domain.ConditionStatusFalse,
			Reason: domain.TPMChallengeRequiredReason, Message: "TPM challenge required for the enrollment credential",
		})
		changed = true
	}
	if !changed {
		return nil
	}
	_, err := h.store.SaveAdmission(ctx, orgID, request, nil, nil)
	return err
}

func enrollmentCredential(credential *domain.CertificateSigningRequest, signerName string, now time.Time) (*x509.Certificate, string) {
	if credential == nil || signerName == "" || credential.Spec.SignerName != signerName {
		return nil, "EnrollmentCredentialUnavailable"
	}
	if credential.Status == nil || credential.Status.Certificate == nil || credential.Status.Revocation != nil ||
		!domain.IsStatusConditionTrue(credential.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		return nil, "EnrollmentCredentialInvalid"
	}
	certificate, err := crypto.ParseCertificatePEM(*credential.Status.Certificate)
	if err != nil || now.Before(certificate.NotBefore) || !now.Before(certificate.NotAfter) {
		return nil, "EnrollmentCredentialInvalid"
	}
	csr, err := crypto.ParseCSR(credential.Spec.Request)
	if err != nil || csr.CheckSignature() != nil || !bytes.Equal(csr.RawSubjectPublicKeyInfo, certificate.RawSubjectPublicKeyInfo) {
		return nil, "EnrollmentCredentialInvalid"
	}
	return certificate, ""
}

func policyApprovalWindow(policy *domain.EnrollmentApprovalPolicy, credential *domain.CertificateSigningRequest, now time.Time) (time.Time, string) {
	if policy.Spec.AutoApprovalWindowDays == nil {
		return time.Time{}, ""
	}
	if credential == nil || credential.Status == nil || credential.Status.IssuedAt == nil || credential.Status.IssuedAt.After(now) {
		return time.Time{}, "CredentialIssuanceTimeUnavailable"
	}
	days := *policy.Spec.AutoApprovalWindowDays
	end := credential.Status.IssuedAt.AddDate(0, 0, int(days))
	if days <= 0 || !now.Before(end) {
		return time.Time{}, "PolicyApprovalWindowExpired"
	}
	return end, ""
}

func policyQuotaGate(policy *domain.EnrollmentApprovalPolicy) string {
	if policy.Status == nil || policy.Status.EnrollmentCount < 0 || policy.Status.EnrollmentCount == math.MaxInt64 {
		return "PolicyAccountingUnavailable"
	}
	if policy.Spec.ApprovalLimit != nil && policy.Status.EnrollmentCount >= int64(*policy.Spec.ApprovalLimit) {
		return "PolicyApprovalLimitReached"
	}
	return ""
}

func tpmChallengePending(request *domain.EnrollmentRequest) bool {
	if _, isTPM := tpm.ParseTCGCSRBytes(request.Spec.Csr); !isTPM {
		return false
	}
	if request.Status == nil {
		return true
	}
	condition := domain.FindStatusCondition(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
	if condition == nil {
		return true
	}
	if condition.Status == domain.ConditionStatusFalse {
		return condition.Reason != domain.TPMVerificationFailedReason && condition.Reason != domain.TPMChallengeFailedReason
	}
	return condition.Status != domain.ConditionStatusTrue || condition.Reason != domain.TPMChallengeSucceededReason
}
