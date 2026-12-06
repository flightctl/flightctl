package certificatesigningrequest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/contextutil"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/crypto/signer"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/service/tpmcsr"
	"github.com/flightctl/flightctl/internal/store"
	certificatesigningrequeststore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/tpm"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

// nowFunc allows overriding for unit tests
var nowFunc = time.Now

var (
	errRevocationTargetNotEnrollment = errors.New("only enrollment credentials may be revoked")
	errRevocationTargetNotIssued     = errors.New("only issued enrollment credentials may be revoked")
)

type ServiceHandler struct {
	store         certificatesigningrequeststore.Store
	tpmVerifier   *tpmcsr.Verifier
	ca            *crypto.CAClient
	events        events.Service
	log           logrus.FieldLogger
	agentEndpoint string
	uiUrl         string
}

// NewServiceHandler creates a new certificatesigningrequest ServiceHandler instance.
// agentEndpoint/uiUrl are only used by GenerateEnrollmentCredential (they're embedded in the
// returned crypto.EnrollmentCredential); pass "" if a caller never needs enrollment credentials.
func NewServiceHandler(store certificatesigningrequeststore.Store, tpmVerifier *tpmcsr.Verifier, ca *crypto.CAClient, events events.Service, log logrus.FieldLogger, agentEndpoint string, uiUrl string) *ServiceHandler {
	return &ServiceHandler{store: store, tpmVerifier: tpmVerifier, ca: ca, events: events, log: log, agentEndpoint: agentEndpoint, uiUrl: uiUrl}
}

var _ Service = (*ServiceHandler)(nil)

// SanitizeCertificateSigningRequest clears status and managed metadata from an untrusted CSR
// document (HTTP body). Callers that must set Owner (e.g. the agent creating its own device CSR)
// must not use this.
func SanitizeCertificateSigningRequest(csr *domain.CertificateSigningRequest) {
	if csr == nil {
		return
	}
	csr.Status = nil
	common.NilOutManagedObjectMetaProperties(&csr.Metadata)
}

// CreateCertificateSigningRequestFromUntrusted sanitizes an untrusted CSR document, then creates it.
func CreateCertificateSigningRequestFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
	SanitizeCertificateSigningRequest(&csr)
	return svc.CreateCertificateSigningRequest(ctx, orgId, csr)
}

// ReplaceCertificateSigningRequestFromUntrusted sanitizes an untrusted CSR document, then replaces it.
func ReplaceCertificateSigningRequestFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, name string, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
	SanitizeCertificateSigningRequest(&csr)
	return svc.ReplaceCertificateSigningRequest(ctx, orgId, name, csr)
}

func (h *ServiceHandler) autoApprove(ctx context.Context, orgId uuid.UUID, csr *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, error) {
	if domain.IsStatusConditionTrue(csr.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) || domain.IsStatusConditionTrue(csr.Status.Conditions, domain.ConditionTypeCertificateSigningRequestDenied) {
		return csr, nil
	}

	candidate, err := store.CloneJSON(csr)
	if err != nil {
		return csr, err
	}
	domain.SetStatusCondition(&candidate.Status.Conditions, domain.Condition{
		Type:    domain.ConditionTypeCertificateSigningRequestApproved,
		Status:  domain.ConditionStatusTrue,
		Reason:  "Approved",
		Message: "Auto-approved by enrollment signer",
	})
	domain.RemoveStatusCondition(&candidate.Status.Conditions, domain.ConditionTypeCertificateSigningRequestFailed)

	updated, err := h.updateStatus(ctx, orgId, candidate, csr)
	if err != nil {
		h.log.WithError(err).Error("failed to set approval condition")
		return csr, err
	}
	return updated, nil
}

func (h *ServiceHandler) signApprovedCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, csr *domain.CertificateSigningRequest) {
	if csr.Status.Certificate != nil && len(*csr.Status.Certificate) > 0 {
		return
	}

	request, _, err := newSignRequestFromCertificateSigningRequest(csr)
	if err != nil {
		h.setCSRFailedCondition(ctx, orgId, csr, "SigningFailed", fmt.Sprintf("Failed to sign certificate: %v", err))
		return
	}

	enrollment := h.isEnrollmentIssuanceEligible(csr)
	certPEM, err := signer.SignAsPEM(ctx, h.ca, request)
	if err != nil {
		h.setCSRFailedCondition(ctx, orgId, csr, "SigningFailed", fmt.Sprintf("Failed to sign certificate: %v", err))
		return
	}

	observed, cloneErr := store.CloneJSON(csr)
	if cloneErr != nil {
		h.log.WithError(cloneErr).Error("failed to snapshot CSR before issuing certificate")
		return
	}
	var issuedAt *time.Time
	if enrollment {
		issuedAt = lo.ToPtr(nowFunc().UTC())
	}
	published, err := h.publishCertificate(ctx, orgId, observed, certPEM, issuedAt)
	if err != nil {
		h.log.WithError(err).Error("failed to set signed certificate")
		csr.Status.Certificate = nil
		csr.Status.IssuedAt = nil
		return
	}
	*csr = *published
}

const maxCertificatePublishAttempts = 5

// publishCertificate retries only the internal issuance continuation. It refuses
// to follow a recreated CSR or a CSR whose approval/spec changed, and preserves
// the first committed certificate when another issuer wins the race.
func (h *ServiceHandler) publishCertificate(ctx context.Context, orgId uuid.UUID, observed *domain.CertificateSigningRequest, certificatePEM []byte, issuedAt *time.Time) (*domain.CertificateSigningRequest, error) {
	if observed == nil || observed.Metadata.Name == nil || observed.Status == nil {
		return nil, flterrors.ErrResourceIsNil
	}
	current := observed
	var lastErr error
	for attempt := 0; attempt < maxCertificatePublishAttempts; attempt++ {
		if !sameCSRIdentity(observed, current) || !reflect.DeepEqual(observed.Spec, current.Spec) || !certificateIssuanceAllowed(current) {
			return nil, flterrors.ErrResourceVersionConflict
		}
		updated, _, _, err := h.store.Mutate(ctx, orgId, *current.Metadata.Name, current, func(mutation *certificatesigningrequeststore.CertificateSigningRequestMutation) error {
			if err := mutation.RequireExisting(); err != nil {
				return err
			}
			existing := mutation.Resource()
			if existing.Status == nil {
				existing.Status = &domain.CertificateSigningRequestStatus{}
			}
			if existing.Status.Certificate != nil && len(*existing.Status.Certificate) > 0 {
				return store.ErrMutateSkipWrite
			}
			if !certificateIssuanceAllowed(existing) {
				return flterrors.ErrResourceVersionConflict
			}
			existing.Status.Certificate = &certificatePEM
			existing.Status.IssuedAt = issuedAt
			return nil
		})
		if err == nil {
			return updated, nil
		}
		lastErr = err
		if !errors.Is(err, flterrors.ErrResourceVersionConflict) && !errors.Is(err, flterrors.ErrNoRowsUpdated) {
			return nil, err
		}
		refreshed, getErr := h.store.Get(ctx, orgId, *observed.Metadata.Name)
		if getErr != nil {
			return nil, getErr
		}
		if !sameCSRIdentity(observed, refreshed) || !reflect.DeepEqual(observed.Spec, refreshed.Spec) || !certificateIssuanceAllowed(refreshed) {
			return nil, err
		}
		if refreshed.Status != nil && refreshed.Status.Certificate != nil && len(*refreshed.Status.Certificate) > 0 {
			return refreshed, nil
		}
		current = refreshed
	}
	return nil, lastErr
}

func certificateIssuanceAllowed(csr *domain.CertificateSigningRequest) bool {
	if csr == nil || csr.Status == nil {
		return false
	}
	return domain.IsStatusConditionTrue(csr.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) &&
		!domain.IsStatusConditionTrue(csr.Status.Conditions, domain.ConditionTypeCertificateSigningRequestDenied)
}

func sameCSRIdentity(a, b *domain.CertificateSigningRequest) bool {
	if a == nil || b == nil || a.Metadata.CreationTimestamp == nil || b.Metadata.CreationTimestamp == nil {
		return false
	}
	return lo.FromPtr(a.Metadata.Name) == lo.FromPtr(b.Metadata.Name) &&
		a.Metadata.CreationTimestamp.Equal(*b.Metadata.CreationTimestamp)
}

func (h *ServiceHandler) ListCertificateSigningRequests(ctx context.Context, orgId uuid.UUID, params domain.ListCertificateSigningRequestsParams, opts ...selector.FieldSelectorOption) (*domain.CertificateSigningRequestList, domain.Status) {
	listParams, status := common.PrepareListParams(params.Continue, params.LabelSelector, params.FieldSelector, params.Limit, opts...)
	if status != domain.StatusOK() {
		return nil, status
	}

	var result *domain.CertificateSigningRequestList
	var err error
	if params.EnrollmentCredential != nil && *params.EnrollmentCredential {
		result, err = h.store.ListEnrollmentCredentials(ctx, orgId, *listParams)
	} else {
		result, err = h.store.List(ctx, orgId, *listParams)
	}
	if err == nil {
		return result, domain.StatusOK()
	}

	var se *selector.SelectorError

	switch {
	case selector.AsSelectorError(err, &se):
		return nil, domain.StatusBadRequest(se.Error())
	default:
		return nil, domain.StatusInternalServerError(err.Error())
	}
}

func (h *ServiceHandler) verifyTPMCSRRequest(ctx context.Context, orgId uuid.UUID, csr *domain.CertificateSigningRequest) error {
	return h.tpmVerifier.VerifyTPMCSRRequest(ctx, orgId, csr)
}

func (h *ServiceHandler) CreateCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
	// Support legacy shorthand "enrollment" by replacing it with the configured signer name
	if csr.Spec.SignerName == "enrollment" {
		csr.Spec.SignerName = h.ca.Cfg.DeviceEnrollmentSignerName
	}

	if errs := csr.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if err := h.validateAllowedSignersForCSRService(&csr); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	request, isTPM, err := newSignRequestFromCertificateSigningRequest(&csr)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if isTPM {
		if err = h.verifyTPMCSRRequest(ctx, orgId, &csr); err != nil {
			return nil, domain.StatusBadRequest(err.Error())
		}
	}

	result, err := h.store.Create(ctx, orgId, &csr)
	h.callbackCertificateSigningRequestUpdated(ctx, domain.CertificateSigningRequestKind, orgId, lo.FromPtr(csr.Metadata.Name), nil, result, true, err)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, true, domain.CertificateSigningRequestKind, csr.Metadata.Name)
	}

	if result.Status == nil {
		result.Status = &domain.CertificateSigningRequestStatus{}
	}

	if h.isEnrollmentIssuanceEligible(result) {
		if updated, err := h.autoApprove(ctx, orgId, result); err == nil {
			result = updated
		}
	}

	if domain.IsStatusConditionTrue(result.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		h.signApprovedCertificateSigningRequest(ctx, orgId, result)
	}

	return result, domain.StatusCreated()
}

func (h *ServiceHandler) DeleteCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string) domain.Status {
	deleted, err := h.store.Delete(ctx, orgId, name)
	if errors.Is(err, flterrors.ErrRevocationConsequencesPending) {
		return domain.StatusConflict(fmt.Sprintf("cannot delete certificate signing request %q: enrollment credential revocation consequences are still pending", name))
	}
	if store.IsEnrollmentPolicyCredentialFKViolation(err) {
		return domain.StatusConflict(flterrors.ErrEnrollmentCredentialRetained.Error())
	}
	if err == nil && deleted {
		h.callbackCertificateSigningRequestDeleted(ctx, domain.CertificateSigningRequestKind, orgId, name, nil, nil, false, nil)
	}
	status := common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	if status.Code == 500 {
		return domain.StatusInternalServerError("An internal error occurred")
	}
	return status
}

func (h *ServiceHandler) GetCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string) (*domain.CertificateSigningRequest, domain.Status) {
	result, err := h.store.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
}

func (h *ServiceHandler) PatchCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest) (*domain.CertificateSigningRequest, domain.Status) {
	currentObj, err := h.store.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	}

	newObj := &domain.CertificateSigningRequest{}
	err = common.ApplyJSONPatch(ctx, currentObj, newObj, patch, "/certificatesigningrequests/"+name)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if errs := currentObj.ValidateUpdate(newObj); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if certificateSigningRequestOwnershipConflict(currentObj, newObj) {
		return nil, common.StoreErrorToApiStatus(flterrors.ErrUpdatingResourceWithOwnerNotAllowed, false, domain.CertificateSigningRequestKind, &name)
	}

	common.NilOutManagedObjectMetaProperties(&newObj.Metadata)
	newObj.Metadata.ResourceVersion = nil

	// Support legacy shorthand "enrollment" by replacing it with the configured signer name
	if newObj.Spec.SignerName == "enrollment" {
		newObj.Spec.SignerName = h.ca.Cfg.DeviceEnrollmentSignerName
	}

	if errs := newObj.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if err := h.validateAllowedSignersForCSRService(newObj); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	request, isTPM, err := newSignRequestFromCertificateSigningRequest(newObj)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if isTPM {
		if err = h.verifyTPMCSRRequest(ctx, orgId, newObj); err != nil {
			return nil, domain.StatusBadRequest(err.Error())
		}
	}

	result, oldCSR, err := h.store.Update(ctx, orgId, newObj)
	h.callbackCertificateSigningRequestUpdated(ctx, domain.CertificateSigningRequestKind, orgId, name, oldCSR, result, false, err)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	}

	if h.isEnrollmentIssuanceEligible(result) {
		if updated, err := h.autoApprove(ctx, orgId, result); err == nil {
			result = updated
		}
	}
	if domain.IsStatusConditionTrue(result.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		h.signApprovedCertificateSigningRequest(ctx, orgId, result)
	}

	return result, domain.StatusOK()
}

// certificateSigningRequestOwnershipConflict reports whether replacing/patching an owned
// CSR's spec would let a caller other than its owner (e.g. the enrolling device) swap in a
// different certificate request under the same name.
func certificateSigningRequestOwnershipConflict(existing, incoming *domain.CertificateSigningRequest) bool {
	if len(lo.FromPtr(existing.Metadata.Owner)) == 0 {
		return false
	}
	return !domain.CertificateSigningRequestSpecsAreEqual(existing.Spec, incoming.Spec)
}

func (h *ServiceHandler) ReplaceCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
	if name != *csr.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}

	existing, getErr := h.store.Get(ctx, orgId, name)
	if getErr != nil {
		if !errors.Is(getErr, flterrors.ErrResourceNotFound) {
			return nil, common.StoreErrorToApiStatus(getErr, false, domain.CertificateSigningRequestKind, &name)
		}
	} else if certificateSigningRequestOwnershipConflict(existing, &csr) {
		return nil, common.StoreErrorToApiStatus(flterrors.ErrUpdatingResourceWithOwnerNotAllowed, false, domain.CertificateSigningRequestKind, &name)
	}

	// Enrollment issuance evidence is server-owned. Preserve the persisted status
	// so replacement cannot re-sign an issued credential or supply forged evidence.
	if existing != nil && h.isProtectedEnrollmentCredential(existing) {
		csr.Status = existing.Status
	}

	// Support legacy shorthand "enrollment" by replacing it with the configured signer name
	if csr.Spec.SignerName == "enrollment" {
		csr.Spec.SignerName = h.ca.Cfg.DeviceEnrollmentSignerName
	}

	if errs := csr.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if err := h.validateAllowedSignersForCSRService(&csr); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	request, isTPM, err := newSignRequestFromCertificateSigningRequest(&csr)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if isTPM {
		if err = h.verifyTPMCSRRequest(ctx, orgId, &csr); err != nil {
			return nil, domain.StatusBadRequest(err.Error())
		}
	}

	result, oldCSR, created, err := h.store.CreateOrUpdate(ctx, orgId, &csr)
	h.callbackCertificateSigningRequestUpdated(ctx, domain.CertificateSigningRequestKind, orgId, name, oldCSR, result, created, err)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, created, domain.CertificateSigningRequestKind, &name)
	}

	if h.isEnrollmentIssuanceEligible(result) {
		if updated, err := h.autoApprove(ctx, orgId, result); err == nil {
			result = updated
		}
	}
	if domain.IsStatusConditionTrue(result.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		h.signApprovedCertificateSigningRequest(ctx, orgId, result)
	}

	return result, common.StoreErrorToApiStatus(nil, created, domain.CertificateSigningRequestKind, &name)
}

// NOTE: Approval currently also issues a certificate - this will change in the future based on policy
func (h *ServiceHandler) UpdateCertificateSigningRequestApproval(ctx context.Context, orgId uuid.UUID, name string, csr domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, domain.Status) {
	newCSR := &csr
	common.NilOutManagedObjectMetaProperties(&newCSR.Metadata)
	if errs := newCSR.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if name != *newCSR.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}
	if newCSR.Status == nil {
		return nil, domain.StatusBadRequest("status is required")
	}
	allowedConditionTypes := []domain.ConditionType{
		domain.ConditionTypeCertificateSigningRequestApproved,
		domain.ConditionTypeCertificateSigningRequestDenied,
		domain.ConditionTypeCertificateSigningRequestFailed,
		domain.ConditionTypeCertificateSigningRequestTPMVerified,
	}
	// manual approving of TPMVerified false is allowed
	trueConditions := []domain.ConditionType{
		domain.ConditionTypeCertificateSigningRequestApproved,
		domain.ConditionTypeCertificateSigningRequestDenied,
		domain.ConditionTypeCertificateSigningRequestFailed,
	}
	exclusiveConditions := []domain.ConditionType{domain.ConditionTypeCertificateSigningRequestApproved, domain.ConditionTypeCertificateSigningRequestDenied}
	errs := domain.ValidateConditions(newCSR.Status.Conditions, allowedConditionTypes, trueConditions, exclusiveConditions)
	if len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	oldCSR, err := h.store.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	}

	if err := checkServerSvcApprovalPrivilege(ctx, oldCSR.Spec.SignerName, h.ca.Cfg.ServerSvcSignerName); err != nil {
		return nil, domain.StatusForbidden(err.Error())
	}

	// do not approve a denied request, or recreate a cert for an already-approved request
	if domain.IsStatusConditionTrue(oldCSR.Status.Conditions, domain.ConditionTypeCertificateSigningRequestDenied) {
		return nil, domain.StatusConflict("The request has already been denied")
	}
	if domain.IsStatusConditionTrue(oldCSR.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) && oldCSR.Status.Certificate != nil && len(*oldCSR.Status.Certificate) > 0 {
		return nil, domain.StatusConflict("The request has already been approved and the certificate issued")
	}

	populateConditionTimestamps(newCSR, oldCSR)
	newConditions := newCSR.Status.Conditions

	// Updating the approval should only update the conditions.
	newCSR.Metadata.CreationTimestamp = oldCSR.Metadata.CreationTimestamp
	newCSR.Spec = oldCSR.Spec
	newCSR.Status = oldCSR.Status
	newCSR.Status.Conditions = newConditions

	result, err := h.updateStatus(ctx, orgId, newCSR, oldCSR)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	}

	if domain.IsStatusConditionTrue(result.Status.Conditions, domain.ConditionTypeCertificateSigningRequestApproved) {
		h.signApprovedCertificateSigningRequest(ctx, orgId, result)
	}

	return result, domain.StatusOK()
}

func (h *ServiceHandler) RevokeCertificateSigningRequest(ctx context.Context, orgId uuid.UUID, name string, request domain.EnrollmentCertificateRevocationRequest) (*domain.CertificateSigningRequest, domain.Status) {
	reason, validationErr := validation.NormalizeEnrollmentCredentialAuditReason(request.Reason)
	if validationErr != nil {
		return nil, domain.StatusBadRequest(validationErr.Error())
	}

	identity, ok := contextutil.GetMappedIdentityFromContext(ctx)
	if !ok {
		return nil, domain.StatusForbidden("an authenticated identity is required to revoke an enrollment credential")
	}
	actor := identity.GetUsername()
	if strings.TrimSpace(actor) == "" {
		return nil, domain.StatusForbidden("an authenticated identity with a username is required to revoke an enrollment credential")
	}

	revocation := domain.EnrollmentCertificateRevocation{
		Reason:    reason,
		RevokedBy: actor,
		RevokedAt: nowFunc().UTC(),
	}
	var revoked *domain.CertificateSigningRequest
	var revocationEvent *domain.Event
	err := h.store.WithTransaction(ctx, func(txCtx context.Context) error {
		var changed bool
		var mutateErr error
		revoked, changed, mutateErr = h.store.Revoke(txCtx, orgId, name, revocation, func(current *domain.CertificateSigningRequest) error {
			if !h.isProtectedEnrollmentCredential(current) {
				return errRevocationTargetNotEnrollment
			}
			if current.Status == nil || current.Status.Certificate == nil || len(*current.Status.Certificate) == 0 {
				return errRevocationTargetNotIssued
			}
			return nil
		})
		if mutateErr != nil {
			return mutateErr
		}
		if !changed {
			return nil
		}
		event := domain.GetBaseEvent(txCtx, domain.CertificateSigningRequestKind, name,
			domain.EventReasonEnrollmentCredentialRevoked, "Enrollment credential revoked.", nil)
		event.Actor = "user:" + actor
		revocationEvent = event
		return h.events.PersistEvent(txCtx, orgId, event)
	})
	if err != nil {
		switch {
		case errors.Is(err, errRevocationTargetNotEnrollment):
			return nil, domain.StatusBadRequest(errRevocationTargetNotEnrollment.Error())
		case errors.Is(err, errRevocationTargetNotIssued):
			return nil, domain.StatusConflict(errRevocationTargetNotIssued.Error())
		}
		return nil, common.StoreErrorToApiStatus(err, false, domain.CertificateSigningRequestKind, &name)
	}
	if revocationEvent != nil {
		if publishErr := h.events.PublishEvent(ctx, orgId, revocationEvent); publishErr != nil {
			h.log.WithError(publishErr).Errorf("Failed to publish revocation event for certificate signing request %q", name)
		}
	}

	return revoked, domain.StatusOK()
}

func newSignRequestFromCertificateSigningRequest(csr *domain.CertificateSigningRequest) (signer.SignRequest, bool, error) {
	var opts []signer.SignRequestOption
	csrData, isTPM, err := tpm.NormalizeEnrollmentCSR(string(csr.Spec.Request))
	if err != nil {
		return nil, isTPM, fmt.Errorf("normalizing CSR: %w", err)
	}

	if csr.Status != nil && csr.Status.Certificate != nil {
		opts = append(opts, signer.WithIssuedCertificateBytes(*csr.Status.Certificate))
	}

	if csr.Spec.ExpirationSeconds != nil {
		opts = append(opts, signer.WithExpirationSeconds(*csr.Spec.ExpirationSeconds))
	}

	if csr.Metadata.Name != nil {
		opts = append(opts, signer.WithResourceName(*csr.Metadata.Name))
	}

	signReq, err := signer.NewSignRequestFromBytes(csr.Spec.SignerName, csrData, opts...)
	return signReq, isTPM, err
}

// borrowed from https://github.com/kubernetes/kubernetes/blob/master/pkg/registry/certificates/certificates/strategy.go
func populateConditionTimestamps(newCSR, oldCSR *domain.CertificateSigningRequest) {
	now := nowFunc()
	for i := range newCSR.Status.Conditions {
		// preserve existing lastTransitionTime if the condition with this type/status already exists,
		// otherwise set to now.
		if newCSR.Status.Conditions[i].LastTransitionTime.IsZero() {
			lastTransition := now
			for _, oldCondition := range oldCSR.Status.Conditions {
				if oldCondition.Type == newCSR.Status.Conditions[i].Type &&
					oldCondition.Status == newCSR.Status.Conditions[i].Status &&
					!oldCondition.LastTransitionTime.IsZero() {
					lastTransition = oldCondition.LastTransitionTime
					break
				}
			}
			newCSR.Status.Conditions[i].LastTransitionTime = lastTransition
		}
	}
}

func checkServerSvcApprovalPrivilege(ctx context.Context, signerName, serverSvcSignerName string) error {
	if signerName == serverSvcSignerName {
		mappedIdentity, ok := contextutil.GetMappedIdentityFromContext(ctx)
		if !ok || !mappedIdentity.IsSuperAdmin() {
			return fmt.Errorf("approving or denying CSRs with signer name %q requires super-admin privileges", signerName)
		}
	}
	return nil
}

func (h *ServiceHandler) validateAllowedSignersForCSRService(csr *domain.CertificateSigningRequest) error {
	if csr.Spec.SignerName == h.ca.Cfg.DeviceManagementSignerName {
		return fmt.Errorf("signer name %q is not allowed in CertificateSigningRequest service; use the EnrollmentRequest API instead", csr.Spec.SignerName)
	}
	if csr.Spec.SignerName == h.ca.Cfg.ServerSvcSignerName {
		return fmt.Errorf("signer name %q requires super-admin privileges", csr.Spec.SignerName)
	}
	return nil
}

// callbackCertificateSigningRequestUpdated is the certificate signing request-specific callback that handles CSR events
func (h *ServiceHandler) callbackCertificateSigningRequestUpdated(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	common.SafeEventCallback(h.log, func() {
		if err != nil {
			status := common.StoreErrorToApiStatus(err, created, string(resourceKind), &name)
			h.events.CreateEvent(ctx, orgId, common.GetResourceCreatedOrUpdatedFailureEvent(ctx, created, resourceKind, name, status, nil))
		} else {
			// Compute ResourceUpdatedDetails for updates
			var updateDetails *domain.ResourceUpdatedDetails
			if !created {
				var (
					oldCSR, newCSR *domain.CertificateSigningRequest
					ok             bool
				)
				if oldCSR, newCSR, ok = common.CastResources[domain.CertificateSigningRequest](oldResource, newResource); ok && oldCSR != nil && newCSR != nil {
					updateDetails = common.ComputeResourceUpdatedDetails(oldCSR.Metadata, newCSR.Metadata)
				}
			}
			h.events.CreateEvent(ctx, orgId, common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, created, resourceKind, name, updateDetails, h.log, nil))
		}
	})
}

// callbackCertificateSigningRequestDeleted is the certificate signing request-specific callback that handles CSR deletion events
func (h *ServiceHandler) callbackCertificateSigningRequestDeleted(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	common.SafeEventCallback(h.log, func() {
		h.events.HandleGenericResourceDeletedEvents(ctx, resourceKind, orgId, name, oldResource, newResource, created, err)
	})
}

// setCSRFailedCondition sets the Failed condition on the provided CSR, persists the change, and logs any error during persistence.
func (h *ServiceHandler) setCSRFailedCondition(ctx context.Context, orgId uuid.UUID, csr *domain.CertificateSigningRequest, reason, message string) {
	observed, err := store.CloneJSON(csr)
	if err != nil {
		h.log.WithError(err).Error("failed to snapshot CSR before setting failure condition")
		return
	}
	domain.SetStatusCondition(&csr.Status.Conditions, domain.Condition{
		Type:    domain.ConditionTypeCertificateSigningRequestFailed,
		Status:  domain.ConditionStatusTrue,
		Reason:  reason,
		Message: message,
	})

	if _, err := h.updateStatus(ctx, orgId, csr, observed); err != nil {
		h.log.WithError(err).Error("failed to set failure condition")
	}
}
