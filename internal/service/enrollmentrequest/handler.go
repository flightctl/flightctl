package enrollmentrequest

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/crypto/signer"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/kvstore"
	csrservice "github.com/flightctl/flightctl/internal/service/certificatesigningrequest"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/enrollmentconfig"
	enrollmenthookpolicy "github.com/flightctl/flightctl/internal/service/enrollmenthookpolicy"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	enrollmenthooknotifysecrets "github.com/flightctl/flightctl/internal/store/enrollmenthooknotifysecrets"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/tpm"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
)

type ServiceHandler struct {
	*Reader
	deviceStore        devicestore.Store
	enrollmentConfig   *enrollmentconfig.ServiceHandler
	ca                 *crypto.CAClient
	kvStore            kvstore.KVStore
	events             events.Service
	log                logrus.FieldLogger
	tpmCAPaths         []string
	ehPolicySvc        enrollmenthookpolicy.Service
	notifySecretsStore enrollmenthooknotifysecrets.Store
	matcher            *enrollmentpolicy.Matcher
}

// Reader serves enrollment request lookups for callers such as the TPM CSR verifier.
type Reader struct {
	store     enrollmentrequeststore.Store
	agentGate *semaphore.Weighted
}

// NewReader creates an enrollment request reader.
func NewReader(store enrollmentrequeststore.Store) (*Reader, error) {
	if lo.IsNil(store) {
		return nil, errors.New("enrollment request store is required")
	}
	return &Reader{store: store, agentGate: semaphore.NewWeighted(common.MaxConcurrentAgents)}, nil
}

// NewServiceHandler creates a new enrollmentrequest ServiceHandler instance.
func NewServiceHandler(store enrollmentrequeststore.Store, deviceStore devicestore.Store, csrService csrservice.Service, ca *crypto.CAClient, kvStore kvstore.KVStore, events events.Service, log logrus.FieldLogger, tpmCAPaths []string, agentEndpoint string, uiUrl string, ehPolicySvc enrollmenthookpolicy.Service, notifySecretsStore enrollmenthooknotifysecrets.Store) (*ServiceHandler, error) {
	reader, err := NewReader(store)
	if err != nil {
		return nil, err
	}
	switch {
	case lo.IsNil(deviceStore):
		return nil, errors.New("device store is required")
	case lo.IsNil(events):
		return nil, errors.New("enrollment events service is required")
	case lo.IsNil(log):
		return nil, errors.New("enrollment logger is required")
	case ca == nil || ca.Cfg == nil:
		return nil, errors.New("enrollment signing configuration is required")
	}
	matcher, err := enrollmentpolicy.NewMatcher()
	if err != nil {
		return nil, fmt.Errorf("initialize enrollment policy matcher: %w", err)
	}
	return &ServiceHandler{
		Reader:             reader,
		deviceStore:        deviceStore,
		enrollmentConfig:   enrollmentconfig.NewServiceHandler(csrService, ca, agentEndpoint, uiUrl),
		ca:                 ca,
		kvStore:            kvStore,
		events:             events,
		log:                log,
		tpmCAPaths:         tpmCAPaths,
		ehPolicySvc:        ehPolicySvc,
		notifySecretsStore: notifySecretsStore,
		matcher:            matcher,
	}, nil
}

var _ Service = (*ServiceHandler)(nil)

// SanitizeEnrollmentRequest clears status and managed metadata from an untrusted enrollment
// request document (HTTP body).
func SanitizeEnrollmentRequest(er *domain.EnrollmentRequest) {
	if er == nil {
		return
	}
	er.Status = nil
	common.NilOutManagedObjectMetaProperties(&er.Metadata)
}

// CreateEnrollmentRequestFromUntrusted sanitizes an untrusted enrollment request document, then creates it.
func CreateEnrollmentRequestFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, er domain.EnrollmentRequest) (*domain.EnrollmentRequest, domain.Status) {
	SanitizeEnrollmentRequest(&er)
	return svc.CreateEnrollmentRequest(ctx, orgId, er)
}

// ReplaceEnrollmentRequestFromUntrusted sanitizes an untrusted enrollment request document, then replaces it.
func ReplaceEnrollmentRequestFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, name string, er domain.EnrollmentRequest) (*domain.EnrollmentRequest, domain.Status) {
	SanitizeEnrollmentRequest(&er)
	return svc.ReplaceEnrollmentRequest(ctx, orgId, name, er)
}

// getTPMCAPool loads the TPM CA certificates from configured paths
func (h *ServiceHandler) getTPMCAPool() *x509.CertPool {
	if len(h.tpmCAPaths) == 0 {
		return nil
	}

	roots, err := tpm.LoadCAsFromPaths(h.tpmCAPaths)
	if err != nil {
		h.log.Warnf("Failed to load TPM CA certificates from configured paths: %v", err)
		return nil
	}

	return roots
}

func (h *ServiceHandler) verifyTPMEnrollmentRequest(er *domain.EnrollmentRequest, name string) error {
	csrBytes, isTPM := tpm.ParseTCGCSRBytes(er.Spec.Csr)
	if !isTPM {
		return fmt.Errorf("failed to parse TCG CSR")
	}

	trustedRoots := h.getTPMCAPool()
	condition := domain.Condition{
		Type:   domain.ConditionTypeEnrollmentRequestTPMVerified,
		Status: domain.ConditionStatusFalse,
	}
	if err := tpm.VerifyTCGCSRChainOfTrustWithRoots(csrBytes, trustedRoots); err != nil {
		condition.Reason = domain.TPMVerificationFailedReason
		condition.Message = err.Error()
		h.log.Warnf("TPM verification failed for enrollment request %s: %v", name, err)
	} else {
		condition.Reason = domain.TPMChallengeRequiredReason
		condition.Message = "TPM chain of trust partially verified, activate credential challenge required"
		h.log.Debugf("TPM chain partially verified for enrollment request %s, challenge required", name)
	}
	domain.SetStatusCondition(&er.Status.Conditions, condition)
	return nil
}

func approveAndSignEnrollmentRequest(ctx context.Context, ca *crypto.CAClient, enrollmentRequest *domain.EnrollmentRequest, approval *domain.EnrollmentRequestApprovalStatus) error {
	if enrollmentRequest == nil {
		return errors.New("approveAndSignEnrollmentRequest: enrollmentRequest is nil")
	}

	request, _, err := newSignRequestFromEnrollment(ca.Cfg, enrollmentRequest)
	if err != nil {
		return fmt.Errorf("approveAndSignEnrollmentRequest: %w", err)
	}

	certData, err := signer.SignAsPEM(ctx, ca, request)
	if err != nil {
		return fmt.Errorf("approveAndSignEnrollmentRequest: %w", err)
	}

	labels := make(map[string]string)
	if !lo.FromPtr(approval.ReplaceLabels) {
		maps.Copy(labels, lo.FromPtr(enrollmentRequest.Spec.Labels))
	}
	maps.Copy(labels, lo.FromPtr(approval.Labels))
	approval.Labels = &labels

	// preserve existing conditions when approving
	existingConditions := []domain.Condition{}
	if enrollmentRequest.Status != nil && enrollmentRequest.Status.Conditions != nil {
		existingConditions = enrollmentRequest.Status.Conditions
		domain.RemoveStatusCondition(&existingConditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)
	}

	enrollmentCertificateName := enrollmentRequest.Status.EnrollmentCertificateName
	enrollmentCertificateUID := enrollmentRequest.Status.EnrollmentCertificateUid
	rejection := enrollmentRequest.Status.Rejection
	policyName := enrollmentRequest.Status.EnrollmentPolicyName
	policyUID := enrollmentRequest.Status.EnrollmentPolicyUid
	policyResourceVersion := enrollmentRequest.Status.EnrollmentPolicyResourceVersion
	enrollmentRequest.Status = &domain.EnrollmentRequestStatus{
		Certificate:                     lo.ToPtr(string(certData)),
		Conditions:                      existingConditions,
		Approval:                        approval,
		Rejection:                       rejection,
		EnrollmentCertificateName:       enrollmentCertificateName,
		EnrollmentCertificateUid:        enrollmentCertificateUID,
		EnrollmentPolicyName:            policyName,
		EnrollmentPolicyUid:             policyUID,
		EnrollmentPolicyResourceVersion: policyResourceVersion,
	}

	condition := domain.Condition{
		Type:    domain.ConditionTypeEnrollmentRequestApproved,
		Status:  domain.ConditionStatusTrue,
		Reason:  conditionReasonManuallyApproved,
		Message: "Approved by " + approval.ApprovedBy,
	}
	domain.SetStatusCondition(&enrollmentRequest.Status.Conditions, condition)
	// Agents treat the presence of a Denied condition as a denial regardless of
	// its status, so an override must remove it rather than set it to False.
	// Older agents cannot be changed, and status.rejection keeps the audit trail.
	domain.RemoveStatusCondition(&enrollmentRequest.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)
	return nil
}

func addStatusIfNeeded(enrollmentRequest *domain.EnrollmentRequest) {
	if enrollmentRequest.Status == nil {
		enrollmentRequest.Status = &domain.EnrollmentRequestStatus{
			Certificate: nil,
			Conditions:  []domain.Condition{},
		}
	}
}

func (h *ServiceHandler) createDeviceFromEnrollmentRequest(ctx context.Context, orgId uuid.UUID, enrollmentRequest *domain.EnrollmentRequest, enrollmentCredential *domain.DeviceEnrollmentCredentialStatus) (*domain.Device, error) {
	deviceStatus := domain.NewDeviceStatus()
	deviceStatus.Lifecycle = domain.DeviceLifecycleStatus{Status: "Enrolled"}
	if enrollmentRequest.Spec.DeviceStatus != nil {
		deviceStatus.SystemInfo = enrollmentRequest.Spec.DeviceStatus.SystemInfo
	}

	// Check if TPM was verified during enrollment request creation
	isTPMVerified := false
	var tpmVerificationError string
	if enrollmentRequest.Status != nil {
		if condition := domain.FindStatusCondition(enrollmentRequest.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified); condition != nil {
			isTPMVerified = condition.Status == domain.ConditionStatusTrue
			if !isTPMVerified {
				tpmVerificationError = condition.Message
			}
		}
	}

	// always set device integrity status based on TPM verification result
	now := time.Now()
	if isTPMVerified {
		deviceStatus.Integrity = domain.DeviceIntegrityStatus{
			Status:       domain.DeviceIntegrityStatusVerified,
			Info:         lo.ToPtr("All integrity checks completed successfully"),
			LastVerified: &now,
			DeviceIdentity: &domain.DeviceIntegrityCheckStatus{
				Status: domain.DeviceIntegrityCheckStatusVerified,
				Info:   lo.ToPtr("Device identity verified through certificate chain"),
			},
			Tpm: &domain.DeviceIntegrityCheckStatus{
				Status: domain.DeviceIntegrityCheckStatusVerified,
				Info:   lo.ToPtr("TPM chain of trust verified"),
			},
		}
	} else {
		// Check if this was a TCG CSR enrollment attempt that failed verification
		csrBytes := []byte(enrollmentRequest.Spec.Csr)

		if !tpm.IsTCGCSRFormat(csrBytes) {
			decodedBytes, err := base64.StdEncoding.DecodeString(enrollmentRequest.Spec.Csr)
			if err == nil && tpm.IsTCGCSRFormat(decodedBytes) {
				csrBytes = decodedBytes
			}
		}

		if tpm.IsTCGCSRFormat(csrBytes) {
			tpmErrorMsg := "TPM attestation verification failed"
			deviceIdentityMsg := "Device identity verification failed"

			if tpmVerificationError != "" {
				if strings.Contains(tpmVerificationError, "TPM CA certificates not configured") {
					tpmErrorMsg = "TPM CA certificates not configured - cannot verify chain"
					deviceIdentityMsg = "Cannot verify identity - TPM CA certificates not configured"
				} else {
					tpmErrorMsg = fmt.Sprintf("TPM verification failed: %s", tpmVerificationError)
					deviceIdentityMsg = fmt.Sprintf("Identity verification failed: %s", tpmVerificationError)
				}
			}

			deviceStatus.Integrity = domain.DeviceIntegrityStatus{
				Status:       domain.DeviceIntegrityStatusFailed,
				Info:         lo.ToPtr("Integrity verification failed"),
				LastVerified: &now,
				DeviceIdentity: &domain.DeviceIntegrityCheckStatus{
					Status: domain.DeviceIntegrityCheckStatusFailed,
					Info:   lo.ToPtr(deviceIdentityMsg),
				},
				Tpm: &domain.DeviceIntegrityCheckStatus{
					Status: domain.DeviceIntegrityCheckStatusFailed,
					Info:   lo.ToPtr(tpmErrorMsg),
				},
			}
		} else {
			// Device enrolled without TPM - integrity verification not supported
			deviceStatus.Integrity = domain.DeviceIntegrityStatus{
				Status: domain.DeviceIntegrityStatusUnsupported,
				Info:   lo.ToPtr("TPM not present or not enabled on this device"),
				DeviceIdentity: &domain.DeviceIntegrityCheckStatus{
					Status: domain.DeviceIntegrityCheckStatusUnsupported,
				},
				Tpm: &domain.DeviceIntegrityCheckStatus{
					Status: domain.DeviceIntegrityCheckStatusUnsupported,
				},
			}
		}
	}

	if enrollmentRequest.Spec.OsMode != nil {
		deviceStatus.Capabilities = &domain.DeviceCapabilities{
			OsMode: enrollmentRequest.Spec.OsMode,
		}
	}

	deviceStatus.EnrollmentCredential = enrollmentCredential
	if enrollmentCredential != nil && enrollmentCredential.Revoked {
		domain.SetStatusCondition(&deviceStatus.Conditions, domain.Condition{
			Type: domain.ConditionTypeDeviceEnrollmentCredentialRevoked, Status: domain.ConditionStatusTrue,
			Reason: domain.EnrollmentCredentialRevokedReason, Message: domain.EnrollmentCredentialRevokedMessage,
		})
	}

	// Snapshot enrollment hook policy if one exists
	name := lo.FromPtr(enrollmentRequest.Metadata.Name)
	ehStatus, secrets, err := snapshotEnrollmentHookPolicy(ctx, h.ehPolicySvc, orgId, name)
	if err != nil {
		return nil, fmt.Errorf("snapshot enrollment hook policy: %w", err)
	}
	if ehStatus != nil {
		deviceStatus.EnrollmentHooks = ehStatus
		reason := enrollmentHooksConditionReason(ehStatus.Snapshot)
		domain.SetStatusCondition(&deviceStatus.Conditions, domain.Condition{
			Type:   domain.ConditionTypeDeviceEnrollmentHooks,
			Status: domain.ConditionStatusFalse,
			Reason: reason,
		})
	}

	apiResource := &domain.Device{
		Metadata: domain.ObjectMeta{
			Name: &name,
		},
		Status: &deviceStatus,
	}
	if errs := apiResource.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("failed validating new device: %w", errors.Join(errs...))
	}
	if enrollmentRequest.Status != nil && enrollmentRequest.Status.Approval != nil {
		apiResource.Metadata.Labels = enrollmentRequest.Status.Approval.Labels
	}

	if lo.FromPtr(enrollmentRequest.Metadata.Annotations)[domain.DeviceAnnotationAwaitingReconnect] == "true" {
		apiResource.Metadata.Annotations = lo.ToPtr(map[string]string{domain.DeviceAnnotationAwaitingReconnect: "true"})
	}
	// fleetStore is nil: apiResource never has Metadata.Owner set above, so domain.Device.IsManaged()
	// is always false and the only branch of UpdateServiceSideStatus that dereferences fleetStore is
	// unreachable from this call site (see handler_test.go's regression test for the enforced
	// invariant, TestCreateDeviceFromEnrollmentRequestNeverManaged).
	_ = common.UpdateServiceSideStatus(ctx, orgId, apiResource, nil, h.log)

	var device *domain.Device
	writeDevice := func(txCtx context.Context) error {
		var err error
		device, err = h.deviceStore.Create(txCtx, orgId, apiResource, nil)
		if errors.Is(err, flterrors.ErrDuplicateName) {
			return fmt.Errorf("device %s already exists and cannot be overwritten during enrollment request approval: %w", name, err)
		}
		if err != nil {
			return err
		}

		if len(secrets) > 0 && h.notifySecretsStore != nil {
			if err := h.notifySecretsStore.CreateBatch(txCtx, orgId, secrets); err != nil {
				return fmt.Errorf("write enrollment hook notify secrets: %w", err)
			}
		}
		return nil
	}
	if store.InTransaction(ctx) {
		err = writeDevice(ctx)
	} else {
		err = h.deviceStore.WithTransaction(ctx, writeDevice)
	}
	if err != nil {
		return nil, err
	}
	return device, nil
}

func (h *ServiceHandler) CreateEnrollmentRequest(ctx context.Context, orgId uuid.UUID, er domain.EnrollmentRequest) (*domain.EnrollmentRequest, domain.Status) {
	addStatusIfNeeded(&er)
	er.Status.EnrollmentCertificateName, er.Status.EnrollmentCertificateUid = enrollmentCSRFromContext(ctx)

	// Check if knownRenderedVersion is provided and not "0", add awaitingReconnect annotation
	if er.Spec.KnownRenderedVersion != nil && *er.Spec.KnownRenderedVersion != "" && *er.Spec.KnownRenderedVersion != "0" {
		annotations := util.EnsureMap(lo.FromPtr(er.Metadata.Annotations))
		annotations[domain.DeviceAnnotationAwaitingReconnect] = "true"
		er.Metadata.Annotations = &annotations
		h.log.Infof("Adding awaitingReconnect annotation for knownRenderedVersion: %s", *er.Spec.KnownRenderedVersion)
	}

	if errs := er.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	request, isTPM, err := newSignRequestFromEnrollment(h.ca.Cfg, &er)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if isTPM {
		if err := h.verifyTPMEnrollmentRequest(&er, *er.Metadata.Name); err != nil {
			return nil, domain.StatusBadRequest(err.Error())
		}
	}
	if _, isAgent := ctx.Value(consts.AgentCtxKey).(string); isAgent {
		if h.agentGate.Acquire(ctx, 1) == nil {
			defer h.agentGate.Release(1)
		}
	}

	result, err := h.store.Create(ctx, orgId, &er)
	h.callbackEnrollmentRequestUpdated(ctx, domain.EnrollmentRequestKind, orgId, lo.FromPtr(er.Metadata.Name), nil, result, true, err)
	return result, common.StoreErrorToApiStatus(err, true, domain.EnrollmentRequestKind, er.Metadata.Name)
}

func (h *ServiceHandler) ListEnrollmentRequests(ctx context.Context, orgId uuid.UUID, params domain.ListEnrollmentRequestsParams) (*domain.EnrollmentRequestList, domain.Status) {
	listParams, status := common.PrepareListParams(params.Continue, params.LabelSelector, params.FieldSelector, params.Limit)
	if status != domain.StatusOK() {
		return nil, status
	}

	result, err := h.store.List(ctx, orgId, *listParams)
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

func (h *Reader) GetEnrollmentRequest(ctx context.Context, orgId uuid.UUID, name string) (*domain.EnrollmentRequest, domain.Status) {
	if _, isAgent := ctx.Value(consts.AgentCtxKey).(string); isAgent {
		if h.agentGate.Acquire(ctx, 1) == nil {
			defer h.agentGate.Release(1)
		}
	}
	result, err := h.store.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
}

func (h *ServiceHandler) ReplaceEnrollmentRequest(ctx context.Context, orgId uuid.UUID, name string, er domain.EnrollmentRequest) (*domain.EnrollmentRequest, domain.Status) {
	addStatusIfNeeded(&er)
	credentialName, credentialUID := enrollmentCSRFromContext(ctx)

	if errs := er.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	err := h.allowCreationOrUpdate(ctx, orgId, name)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if name != *er.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}

	request, isTPM, err := newSignRequestFromEnrollment(h.ca.Cfg, &er)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if isTPM {
		if err := h.verifyTPMEnrollmentRequest(&er, name); err != nil {
			return nil, domain.StatusBadRequest(err.Error())
		}
	}

	result, oldER, created, err := h.store.Mutate(ctx, orgId, name, nil, func(mutation *enrollmentrequeststore.EnrollmentRequestMutation) error {
		if mutation.EnrollmentRequest == nil {
			er.Status.EnrollmentCertificateName, er.Status.EnrollmentCertificateUid = credentialName, credentialUID
			mutation.EnrollmentRequest = &er
			return nil
		}
		current := mutation.EnrollmentRequest
		if err := common.CheckResourceVersionConflict(&current.Metadata, &er.Metadata); err != nil {
			return err
		}
		if !enrollmentrequeststore.Pending(current) && !manuallyRejected(current) && !reflect.DeepEqual(current.Spec, er.Spec) {
			return flterrors.ErrResourceVersionConflict
		}
		if current.Spec.Csr != er.Spec.Csr {
			if current.Status != nil {
				domain.RemoveStatusCondition(&current.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
			}
			if isTPM {
				addStatusIfNeeded(current)
				checked := domain.FindStatusCondition(er.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
				domain.SetStatusCondition(&current.Status.Conditions, *checked)
			}
		}
		current.Spec = er.Spec
		labels := lo.FromPtrOr(er.Metadata.Labels, map[string]string{})
		if labels != nil {
			current.Metadata.Labels = &labels
		}
		if er.Metadata.Annotations != nil {
			current.Metadata.Annotations = er.Metadata.Annotations
		}
		return nil
	})
	h.callbackEnrollmentRequestUpdated(ctx, domain.EnrollmentRequestKind, orgId, name, oldER, result, created, err)
	return result, common.StoreErrorToApiStatus(err, created, domain.EnrollmentRequestKind, &name)
}

// Only metadata.labels and spec can be patched. If we try to patch other fields, HTTP 400 Bad Request is returned.
func (h *ServiceHandler) PatchEnrollmentRequest(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest) (*domain.EnrollmentRequest, domain.Status) {
	currentObj, err := h.store.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}

	newObj := &domain.EnrollmentRequest{}
	err = common.ApplyJSONPatch(ctx, currentObj, newObj, patch, "/enrollmentrequests/"+name)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	if errs := newObj.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if errs := currentObj.ValidateUpdate(newObj); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if !enrollmentrequeststore.Pending(currentObj) && !manuallyRejected(currentObj) && !reflect.DeepEqual(currentObj.Spec, newObj.Spec) {
		return nil, domain.StatusConflict("enrollment admission inputs are immutable after a decision")
	}

	common.NilOutManagedObjectMetaProperties(&newObj.Metadata)
	newObj.Metadata.ResourceVersion = currentObj.Metadata.ResourceVersion

	request, isTPM, err := newSignRequestFromEnrollment(h.ca.Cfg, newObj)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if err := signer.Verify(ctx, h.ca, request); err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	if currentObj.Spec.Csr != newObj.Spec.Csr {
		if newObj.Status != nil {
			domain.RemoveStatusCondition(&newObj.Status.Conditions, domain.ConditionTypeEnrollmentRequestTPMVerified)
		}
		if isTPM {
			addStatusIfNeeded(newObj)
			if err := h.verifyTPMEnrollmentRequest(newObj, name); err != nil {
				return nil, domain.StatusBadRequest(err.Error())
			}
		}
	}

	result, oldER, _, err := h.store.Mutate(ctx, orgId, name, currentObj, func(mutation *enrollmentrequeststore.EnrollmentRequestMutation) error {
		if err := mutation.RequireExisting(); err != nil {
			return err
		}
		mutation.EnrollmentRequest = newObj
		return nil
	})
	h.callbackEnrollmentRequestUpdated(ctx, domain.EnrollmentRequestKind, orgId, name, oldER, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
}

func (h *ServiceHandler) DeleteEnrollmentRequest(ctx context.Context, orgId uuid.UUID, name string) domain.Status {
	deleted, err := h.store.Delete(ctx, orgId, name)
	if errors.Is(err, enrollmentrequeststore.ErrEnrolledDeviceExists) {
		return domain.StatusConflict(fmt.Sprintf("cannot delete ER %q: device exists", name))
	}
	if err == nil && deleted != uuid.Nil {
		h.callbackEnrollmentRequestDeleted(ctx, orgId, deleted, name)
	}
	return common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
}

func (h *ServiceHandler) GetEnrollmentRequestStatus(ctx context.Context, orgId uuid.UUID, name string) (*domain.EnrollmentRequest, domain.Status) {
	result, err := h.store.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
}

func (h *ServiceHandler) DenyEnrollmentRequestsForRevokedCredential(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, limit int) (int64, domain.Status) {
	count, err := h.store.DenyEnrollmentRequestsForRevokedCredential(ctx, orgId, credentialUID, credentialName, limit)
	if err != nil {
		return 0, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &credentialName)
	}
	return count, domain.StatusOK()
}

func (h *ServiceHandler) ReplaceEnrollmentRequestStatus(ctx context.Context, orgId uuid.UUID, name string, er domain.EnrollmentRequest) (*domain.EnrollmentRequest, domain.Status) {
	if digest, ok := ctx.Value(tpmChallengeCredentialKey{}).(string); ok && digest != "" {
		result, err := h.completeTPMChallenge(ctx, orgId, name, er, digest)
		return result, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
	}
	addStatusIfNeeded(&er)

	result, oldER, err := h.updateStatus(ctx, orgId, &er)
	h.callbackEnrollmentRequestUpdated(ctx, domain.EnrollmentRequestKind, orgId, name, oldER, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.EnrollmentRequestKind, &name)
}

func newSignRequestFromEnrollment(cfg *ca.Config, er *domain.EnrollmentRequest) (signer.SignRequest, bool, error) {
	csrData, isTPM, err := tpm.NormalizeEnrollmentCSR(er.Spec.Csr)
	if err != nil {
		return nil, false, fmt.Errorf("failed to normalize CSR: %w", err)
	}

	var opts []signer.SignRequestOption
	if er.Status != nil && er.Status.Certificate != nil {
		certBytes := []byte(*er.Status.Certificate)
		opts = append(opts, signer.WithIssuedCertificateBytes(certBytes))
	}

	if er.Metadata.Name != nil {
		opts = append(opts, signer.WithResourceName(*er.Metadata.Name))
	}

	request, err := signer.NewSignRequestFromBytes(cfg.DeviceManagementSignerName, csrData, opts...)

	if err != nil {
		return nil, isTPM, err
	}

	return request, isTPM, nil
}

func (h *ServiceHandler) allowCreationOrUpdate(ctx context.Context, orgId uuid.UUID, name string) error {
	device, err := h.deviceStore.Get(ctx, orgId, name)
	if errors.Is(err, flterrors.ErrResourceNotFound) {
		return nil // Device not found: allow to create or update
	}
	if device != nil {
		return flterrors.ErrDuplicateName // Duplicate name: creation blocked
	}
	return err
}

// callbackEnrollmentRequestUpdated is the enrollment request-specific callback that handles enrollment request events
func (h *ServiceHandler) callbackEnrollmentRequestUpdated(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	common.SafeEventCallback(h.log, func() {
		object := common.ResourceReference(resourceKind, name, newResource, oldResource)
		if err != nil {
			status := common.StoreErrorToApiStatus(err, created, string(resourceKind), &name)
			h.events.CreateEvent(ctx, orgId, common.GetResourceCreatedOrUpdatedFailureEvent(ctx, created, object, status, nil))
			return
		}
		var updateDetails *domain.ResourceUpdatedDetails
		if !created {
			var (
				oldEnrollmentRequest, newEnrollmentRequest *domain.EnrollmentRequest
				ok                                         bool
			)
			if oldEnrollmentRequest, newEnrollmentRequest, ok = common.CastResources[domain.EnrollmentRequest](oldResource, newResource); ok && oldEnrollmentRequest != nil && newEnrollmentRequest != nil {
				updateDetails = common.ComputeResourceUpdatedDetails(oldEnrollmentRequest.Metadata, newEnrollmentRequest.Metadata)
			}
		}
		h.events.CreateEvent(ctx, orgId, common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, created, object, updateDetails, h.log, nil))
	})
}

// callbackEnrollmentRequestDeleted is the enrollment request-specific callback that handles enrollment request deletion events
func (h *ServiceHandler) callbackEnrollmentRequestDeleted(ctx context.Context, orgId, uid uuid.UUID, name string) {
	common.SafeEventCallback(h.log, func() {
		h.events.HandleGenericResourceDeletedEvents(ctx, orgId, domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: name, Uid: model.UIDToAPI(uid)}, nil)
	})
}

func (h *ServiceHandler) GetEnrollmentConfig(ctx context.Context, orgId uuid.UUID, params domain.GetEnrollmentConfigParams) (*domain.EnrollmentConfig, domain.Status) {
	return h.enrollmentConfig.GetEnrollmentConfig(ctx, orgId, params)
}
