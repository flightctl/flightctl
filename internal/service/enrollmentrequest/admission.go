package enrollmentrequest

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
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

var (
	errEnrollmentSigning         = errors.New("enrollment request signing failed")
	errEnrollmentAlreadyApproved = errors.New("Enrollment request is already approved")
)

func pendingAdmission(request *domain.EnrollmentRequest, reason, message string) (*enrollmentstore.AdmissionDecision, error) {
	addStatusIfNeeded(request)
	if message == "" {
		message = "Automatic approval is pending: " + reason
	}
	if !domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
		Type: domain.ConditionTypeEnrollmentRequestAutoApprovalPending, Status: domain.ConditionStatusTrue,
		Reason: reason, Message: message,
	}) {
		return nil, store.ErrMutateSkipWrite
	}
	return nil, nil
}

func enrollmentCredential(credential *domain.CertificateSigningRequest, signerName string) (*x509.Certificate, string) {
	if credential == nil || signerName == "" || credential.Spec.SignerName != signerName {
		return nil, "EnrollmentCredentialUnavailable"
	}
	if credential.Status == nil || credential.Status.Certificate == nil || credential.Status.Revocation != nil ||
		!domain.IsStatusConditionTrue(credential.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		return nil, "EnrollmentCredentialInvalid"
	}
	certificate, err := crypto.ParseCertificatePEM(*credential.Status.Certificate)
	if err != nil {
		return nil, "EnrollmentCredentialInvalid"
	}
	csr, err := crypto.ParseCSR(credential.Spec.Request)
	if err != nil || csr.CheckSignature() != nil || !bytes.Equal(csr.RawSubjectPublicKeyInfo, certificate.RawSubjectPublicKeyInfo) {
		return nil, "EnrollmentCredentialInvalid"
	}
	return certificate, ""
}

func admissionTimeGate(certificate *x509.Certificate, policy *domain.EnrollmentApprovalPolicy, credential *domain.CertificateSigningRequest, now time.Time) string {
	if certificate != nil && (now.Before(certificate.NotBefore) || !now.Before(certificate.NotAfter)) {
		return "EnrollmentCredentialInvalid"
	}
	if policy != nil && policy.Spec.AutoApprovalWindowDays != nil {
		if credential == nil || credential.Status == nil || credential.Status.IssuedAt == nil || credential.Status.IssuedAt.After(now) {
			return "CredentialIssuanceTimeUnavailable"
		}
		days := *policy.Spec.AutoApprovalWindowDays
		if days <= 0 || !now.Before(credential.Status.IssuedAt.AddDate(0, 0, int(days))) {
			return "PolicyApprovalWindowExpired"
		}
	}
	return ""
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

func (h *ServiceHandler) admitEnrollment(ctx context.Context, orgID uuid.UUID, name string, approval *domain.EnrollmentRequestApprovalStatus) (*domain.EnrollmentRequest, error) {
	source := enrollmentstore.AdmissionManual
	if approval == nil {
		source = enrollmentstore.AdmissionPolicy
	}
	return h.store.Admit(ctx, orgID, name, source, func(txCtx context.Context, snapshot *enrollmentstore.AdmissionSnapshot) (*enrollmentstore.AdmissionDecision, error) {
		return h.applyAdmission(txCtx, orgID, snapshot, approval)
	})
}

func (h *ServiceHandler) applyAdmission(ctx context.Context, orgID uuid.UUID, snapshot *enrollmentstore.AdmissionSnapshot, approval *domain.EnrollmentRequestApprovalStatus) (*enrollmentstore.AdmissionDecision, error) {
	request := snapshot.Request
	automatic := approval == nil
	if automatic && (!enrollmentstore.Pending(request) || tpmChallengePending(request)) {
		return nil, store.ErrMutateSkipWrite
	}
	addStatusIfNeeded(request)
	if !automatic && domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) {
		return nil, errEnrollmentAlreadyApproved
	}
	pending := func(reason string) (*enrollmentstore.AdmissionDecision, error) {
		if !automatic {
			return nil, store.ErrMutateSkipWrite
		}
		return pendingAdmission(request, reason, "")
	}
	if h.ca == nil || h.ca.Cfg == nil {
		return pending("EnrollmentSignerUnavailable")
	}
	if h.events == nil || h.deviceStore == nil {
		return pending("AdmissionPersistenceUnavailable")
	}
	var certificate *x509.Certificate
	if automatic {
		var reason string
		certificate, reason = enrollmentCredential(snapshot.Credential, h.ca.Cfg.DeviceEnrollmentSignerName)
		if reason != "" {
			return pending(reason)
		}
	}
	now := time.Now()
	if reason := admissionTimeGate(certificate, nil, snapshot.Credential, now); reason != "" {
		return pending(reason)
	}
	var policy *domain.EnrollmentApprovalPolicy
	decision := &enrollmentstore.AdmissionDecision{}
	if automatic {
		tpmVerified := snapshot.TPMCredentialDigest == icrypto.CertificateDigest(certificate.Raw) && tpmChallengeSucceeded(request)
		var reason, message string
		policy, reason, message = h.selectEnrollmentPolicy(ctx, snapshot, now, tpmVerified)
		if policy == nil {
			return pendingAdmission(request, reason, message)
		}
		decision.PolicyName = lo.FromPtr(policy.Metadata.Name)
		approval = approvalForPolicy(policy, request, now)
	}
	if approval.Labels == nil {
		approval.Labels = &map[string]string{}
	}
	if automatic {
		issuers := h.ca.GetCABundleX509()
		if len(issuers) == 0 || icrypto.ValidateSigningCA(issuers[0]) != nil {
			return pending("EnrollmentSignerUnavailable")
		}
	}
	if err := approveAndSignEnrollmentRequest(util.WithOrganizationID(ctx, orgID), h.ca, request, approval); err != nil {
		return nil, fmt.Errorf("%w: %w", errEnrollmentSigning, err)
	}
	if policy != nil {
		request.Status.EnrollmentPolicyName = policy.Metadata.Name
		request.Status.EnrollmentPolicyResourceVersion = policy.Metadata.ResourceVersion
		domain.SetStatusCondition(&request.Status.Conditions, domain.Condition{
			Type: domain.ConditionTypeEnrollmentRequestApproved, Status: domain.ConditionStatusTrue,
			Reason: "AutomaticallyApproved", Message: "Approved by " + request.Status.Approval.ApprovedBy,
		})
	}
	var deviceCredential *domain.DeviceEnrollmentCredentialStatus
	if snapshot.Credential != nil && snapshot.Credential.Status != nil && snapshot.Credential.Status.Certificate != nil {
		deviceCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: snapshot.Credential.Status.HasRevocation()}
	}
	if err := h.createDeviceFromEnrollmentRequest(ctx, orgID, request, deviceCredential); err != nil {
		return nil, err
	}
	if reason := admissionTimeGate(certificate, policy, snapshot.Credential, time.Now()); reason != "" {
		return nil, errors.New(reason)
	}
	name := lo.FromPtr(request.Metadata.Name)
	decision.Events = []domain.Event{
		*common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, true, domain.DeviceKind, name, nil, h.log, nil),
		*common.GetEnrollmentRequestApprovedEvent(ctx, name, h.log),
	}
	for index := range decision.Events {
		if err := h.events.PersistEvent(ctx, orgID, &decision.Events[index]); err != nil {
			return nil, err
		}
	}
	return decision, nil
}

func approvalForPolicy(policy *domain.EnrollmentApprovalPolicy, request *domain.EnrollmentRequest, now time.Time) *domain.EnrollmentRequestApprovalStatus {
	labels := make(map[string]string)
	for key, value := range policy.Spec.DeviceLabels {
		labels[key] = value
	}
	for _, key := range lo.FromPtr(policy.Spec.AllowedIncomingLabels) {
		if _, exists := labels[key]; !exists && request.Spec.Labels != nil {
			if value, exists := (*request.Spec.Labels)[key]; exists {
				labels[key] = value
			}
		}
	}
	return &domain.EnrollmentRequestApprovalStatus{Approved: true, ApprovedAt: now, ApprovedBy: "enrollmentapprovalpolicy/" + lo.FromPtr(policy.Metadata.Name), Labels: &labels, ReplaceLabels: lo.ToPtr(true)}
}

func (h *ServiceHandler) approveAdmission(ctx context.Context, orgID uuid.UUID, name string, approval domain.EnrollmentRequestApproval) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
	if errs := approval.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if store.InTransaction(ctx) {
		return nil, domain.StatusInternalServerError("admission requires ownership of the commit boundary")
	}
	request, err := h.store.Get(ctx, orgID, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}
	addStatusIfNeeded(request)
	if !approval.Approved {
		return request.Status.Approval, domain.StatusOK()
	}
	if domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) {
		return nil, domain.StatusBadRequest(errEnrollmentAlreadyApproved.Error())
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
	result, err := h.admitEnrollment(ctx, orgID, name, &domain.EnrollmentRequestApprovalStatus{
		Approved: true, ApprovedAt: time.Now(), ApprovedBy: actor, Labels: approval.Labels, ReplaceLabels: approval.ReplaceLabels,
	})
	if err != nil {
		if errors.Is(err, errEnrollmentAlreadyApproved) {
			return nil, domain.StatusBadRequest(errEnrollmentAlreadyApproved.Error())
		}
		status := common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
		if errors.Is(err, errEnrollmentSigning) {
			status = domain.StatusBadRequest(err.Error())
		}
		if !errors.Is(err, flterrors.ErrResourceNotFound) {
			h.emitApprovalFailure(ctx, orgID, name, status)
		}
		return nil, status
	}
	if result == nil || result.Status == nil || result.Status.Approval == nil || !result.Status.Approval.Approved {
		return nil, domain.StatusConflict("enrollment admission is unavailable or conflicts with a committed decision")
	}
	if err := h.RecoverAdmissions(ctx, orgID); err != nil {
		h.log.WithError(err).Warn("Enrollment admission publication will be retried")
	}
	return result.Status.Approval, domain.StatusOK()
}

func (h *ServiceHandler) emitApprovalFailure(ctx context.Context, orgID uuid.UUID, name string, status domain.Status) {
	common.SafeEventCallback(h.log, func() {
		h.events.CreateEvent(ctx, orgID, common.GetEnrollmentRequestApprovalFailedEvent(ctx, name, status, h.log))
	})
}

func (h *ServiceHandler) ReevaluateEnrollment(ctx context.Context, orgID uuid.UUID, event domain.Event) error {
	var err error
	switch event.InvolvedObject.Kind {
	case domain.EnrollmentRequestKind:
		err = h.admitPendingEnrollment(ctx, orgID, event.InvolvedObject.Name)
	case domain.EnrollmentApprovalPolicyKind:
		err = h.reevaluatePolicyEnrollments(ctx, orgID, event.InvolvedObject.Name)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return h.RecoverAdmissions(ctx, orgID)
}

func (h *ServiceHandler) admitPendingEnrollment(ctx context.Context, orgID uuid.UUID, name string) error {
	_, err := h.admitEnrollment(ctx, orgID, name, nil)
	if errors.Is(err, flterrors.ErrResourceNotFound) {
		return nil
	}
	return err
}

func (h *ServiceHandler) reevaluatePolicyEnrollments(ctx context.Context, orgID uuid.UUID, policyName string) error {
	certificate, err := h.store.PolicyCertificate(ctx, orgID, policyName)
	if errors.Is(err, flterrors.ErrResourceNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var firstErr error
	for after := ""; ; {
		names, err := h.store.PendingNames(ctx, orgID, certificate, after, 100)
		if err != nil || len(names) == 0 {
			return errors.Join(firstErr, err)
		}
		for _, name := range names {
			if err := h.admitPendingEnrollment(ctx, orgID, name); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		after = names[len(names)-1]
	}
}

func (h *ServiceHandler) RecoverAdmissions(ctx context.Context, orgID uuid.UUID) error {
	return h.store.PublishAdmissions(ctx, orgID, func(ctx context.Context, orgID uuid.UUID, event *domain.Event) error {
		if event.InvolvedObject.Kind == domain.DeviceKind && h.kvStore != nil {
			device, err := h.deviceStore.Get(ctx, orgID, event.InvolvedObject.Name)
			if err != nil && !errors.Is(err, flterrors.ErrResourceNotFound) {
				return err
			}
			if device != nil && lo.FromPtr(device.Metadata.Annotations)[domain.DeviceAnnotationAwaitingReconnect] == "true" {
				key := kvstore.AwaitingReconnectionKey{OrgID: orgID, DeviceName: event.InvolvedObject.Name}
				if _, err := h.kvStore.SetNX(ctx, key.ComposeKey(), []byte("true")); err != nil {
					return err
				}
			}
		}
		return h.events.PublishEvent(ctx, orgID, event)
	})
}
