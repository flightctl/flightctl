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
	"github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

var errEnrollmentSigning = errors.New("enrollment request signing failed")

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
		return h.savePendingAdmission(ctx, orgID, snapshot, reason, "")
	}
	policies, err := h.store.ListEnabledPolicies(ctx, orgID, *request.Status.EnrollmentCertificateName)
	if err != nil {
		return err
	}
	tpmVerified := snapshot.TPMCredentialDigest == icrypto.CertificateDigest(certificate.Raw) && tpmChallengeSucceeded(request)
	policy, windowEnd, reason, message := h.selectEnrollmentPolicy(ctx, snapshot, policies, now, tpmVerified)
	if policy == nil {
		return h.savePendingAdmission(ctx, orgID, snapshot, reason, message)
	}
	if err := h.signApproval(ctx, orgID, request, approvalForPolicy(policy, request, now)); err != nil {
		return err
	}
	request.Status.EnrollmentPolicyName = policy.Metadata.Name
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
	approvedEvent := common.GetEnrollmentRequestApprovedEvent(ctx, name, h.log)
	if policy != nil {
		approvedEvent.Actor = request.Status.Approval.ApprovedBy
		annotations := util.EnsureMap(lo.FromPtr(approvedEvent.Metadata.Annotations))
		annotations[domain.EventAnnotationEnrollmentCertificateName] = lo.FromPtr(request.Status.EnrollmentCertificateName)
		annotations[domain.EventAnnotationEnrollmentPolicyName] = lo.FromPtr(policy.Metadata.Name)
		annotations[domain.EventAnnotationEnrollmentPolicyResourceVersion] = lo.FromPtr(policy.Metadata.ResourceVersion)
		approvedEvent.Metadata.Annotations = &annotations
	}
	events := []domain.Event{
		*common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, true, domain.DeviceKind, name, nil, h.log, nil),
		*approvedEvent,
	}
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
	return &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedAt: now, ApprovedBy: "enrollmentapprovalpolicy/" + lo.FromPtr(policy.Metadata.Name), Labels: &labels, ReplaceLabels: lo.ToPtr(true)}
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
	if !approval.Approved {
		return request.Status.Approval, domain.StatusOK()
	}
	if !enrollmentstore.Pending(request) {
		return committedApproval(request)
	}
	identity, ok := contextutil.GetMappedIdentityFromContext(ctx)
	if !ok {
		status := domain.StatusInternalServerError("approval identity is unavailable")
		h.emitApprovalFailure(ctx, orgID, name, status)
		return nil, status
	}
	actor := "unknown"
	if identity != nil && identity.GetUsername() != "" {
		actor = identity.GetUsername()
	}
	approvalStatus := &domain.EnrollmentRequestApprovalStatus{
		Approved: true, ApprovedAt: time.Now(), ApprovedBy: actor, Labels: approval.Labels, ReplaceLabels: approval.ReplaceLabels,
	}
	err = h.signApproval(ctx, orgID, request, approvalStatus)
	var result *domain.EnrollmentRequest
	if err == nil {
		result, err = h.saveApproval(ctx, orgID, request, snapshot.Credential, nil, time.Time{})
	}
	if err != nil {
		status := common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
		if errors.Is(err, errEnrollmentSigning) {
			status = domain.StatusBadRequest(err.Error())
		}
		if !errors.Is(err, flterrors.ErrResourceNotFound) {
			h.emitApprovalFailure(ctx, orgID, name, status)
		}
		return nil, status
	}
	return result.Status.Approval, domain.StatusOK()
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

func (h *ServiceHandler) emitApprovalFailure(ctx context.Context, orgID uuid.UUID, name string, status domain.Status) {
	common.SafeEventCallback(h.log, func() {
		h.events.CreateEvent(ctx, orgID, common.GetEnrollmentRequestApprovalFailedEvent(ctx, name, status, h.log))
	})
}

func (h *ServiceHandler) savePendingAdmission(ctx context.Context, orgID uuid.UUID, snapshot *enrollmentstore.AdmissionSnapshot, reason, message string) error {
	request := snapshot.Request
	if message == "" {
		message = "Automatic approval is pending: " + reason
	}
	changed := domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestAutoApprovalPending, Status: domain.ConditionStatusTrue,
		Reason: reason, Message: message,
	})
	if reason == "TPMVerificationRequired" && snapshot.TPMCredentialDigest == "" && tpmChallengeSucceeded(request) {
		// An older request can have a successful challenge without a recorded
		// credential binding. Ask the agent for a fresh proof.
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
