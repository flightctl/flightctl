package domain

import (
	"fmt"

	v1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	apiversioning "github.com/flightctl/flightctl/api/versioning"
)

// ========== API Group ==========

const APIGroup = v1beta1.APIGroup

// ========== API Versioning ==========

const (
	QualifiedV1Alpha1 = apiversioning.QualifiedV1Alpha1
	QualifiedV1Beta1  = apiversioning.QualifiedV1Beta1
)

// ========== CertificateSigningRequest ==========

const (
	CertificateSigningRequestAPIVersion = v1beta1.CertificateSigningRequestAPIVersion
	CertificateSigningRequestKind       = v1beta1.CertificateSigningRequestKind
	CertificateSigningRequestListKind   = v1beta1.CertificateSigningRequestListKind
)

// ========== Device ==========

const (
	DeviceAPIVersion = v1beta1.DeviceAPIVersion
	DeviceKind       = v1beta1.DeviceKind
	DeviceListKind   = v1beta1.DeviceListKind
)

// Device annotation keys
const (
	DeviceAnnotationConsole                         = v1beta1.DeviceAnnotationConsole
	DeviceAnnotationRenderedConsoleOnly             = v1beta1.DeviceAnnotationRenderedConsoleOnly
	DeviceAnnotationRemoteSession                   = v1beta1.DeviceAnnotationRemoteSession
	DeviceAnnotationLogs                            = v1beta1.DeviceAnnotationLogs
	DeviceAnnotationRenderedLogsOnly                = v1beta1.DeviceAnnotationRenderedLogsOnly
	DeviceAnnotationRenderedVersion                 = v1beta1.DeviceAnnotationRenderedVersion
	DeviceAnnotationManagedLabels                   = v1beta1.DeviceAnnotationManagedLabels
	DeviceAnnotationAwaitingReconnect               = v1beta1.DeviceAnnotationAwaitingReconnect
	DeviceAnnotationConflictPaused                  = v1beta1.DeviceAnnotationConflictPaused
	DeviceAnnotationTemplateVersion                 = v1beta1.DeviceAnnotationTemplateVersion
	DeviceAnnotationRenderedTemplateVersion         = v1beta1.DeviceAnnotationRenderedTemplateVersion
	DeviceAnnotationRenderedSpecHash                = v1beta1.DeviceAnnotationRenderedSpecHash
	DeviceAnnotationFleetRolloutRenderHold          = "fleet-controller/renderHold"
	DeviceAnnotationSelectedForRollout              = v1beta1.DeviceAnnotationSelectedForRollout
	DeviceAnnotationLastRolloutError                = v1beta1.DeviceAnnotationLastRolloutError
	DeviceAnnotationLastRolloutErrorTemplateVersion = "fleet-controller/lastRolloutErrorTemplateVersion"
	DeviceAnnotationApplicationLifecycle            = v1beta1.DeviceAnnotationApplicationLifecycle
	DeviceAnnotationFleetApplicationLifecycle       = v1beta1.DeviceAnnotationFleetApplicationLifecycle
)

const DeviceDisconnectedTimeout = v1beta1.DeviceDisconnectedTimeout
const DeviceQueryConsoleSessionMetadata = v1beta1.DeviceQueryConsoleSessionMetadata

// ========== EnrollmentRequest ==========

const (
	EnrollmentRequestAPIVersion = v1beta1.EnrollmentRequestAPIVersion
	EnrollmentRequestKind       = v1beta1.EnrollmentRequestKind
	EnrollmentRequestListKind   = v1beta1.EnrollmentRequestListKind
)

// ========== Fleet ==========

const (
	FleetAPIVersion = v1beta1.FleetAPIVersion
	FleetKind       = v1beta1.FleetKind
	FleetListKind   = v1beta1.FleetListKind
)

// Fleet annotation keys
const (
	FleetAnnotationTemplateVersion             = v1beta1.FleetAnnotationTemplateVersion
	FleetAnnotationDeltaPrepareResourceVersion = v1beta1.FleetAnnotationDeltaPrepareResourceVersion
	FleetAnnotationDeltaPrepareGeneration      = v1beta1.FleetAnnotationDeltaPrepareGeneration
	FleetAnnotationDeployingTemplateVersion    = v1beta1.FleetAnnotationDeployingTemplateVersion
	FleetAnnotationBatchNumber                 = v1beta1.FleetAnnotationBatchNumber
	FleetAnnotationRolloutApproved             = v1beta1.FleetAnnotationRolloutApproved
	FleetAnnotationRolloutApprovalMethod       = v1beta1.FleetAnnotationRolloutApprovalMethod
	FleetAnnotationLastBatchCompletionReport   = v1beta1.FleetAnnotationLastBatchCompletionReport
	FleetAnnotationDeviceSelectionConfigDigest = v1beta1.FleetAnnotationDeviceSelectionConfigDigest
	FleetAnnotationApplicationLifecycle        = v1beta1.FleetAnnotationApplicationLifecycle
)

// ========== Event ==========

const (
	EventAPIVersion                  = v1beta1.EventAPIVersion
	EventKind                        = v1beta1.EventKind
	EventListKind                    = v1beta1.EventListKind
	EventAnnotationRequestID         = v1beta1.EventAnnotationRequestID
	EventAnnotationDelayDeviceRender = v1beta1.EventAnnotationDelayDeviceRender
	// EventAnnotationDeltaGeneration ties a device render notification to its prepared spec.
	EventAnnotationDeltaGeneration = "flightctl.io/delta-generation"

	OCIRepositoryChangeResourceKey = "oci:repository"

	EventAnnotationEnrollmentCertificateName       = "flightctl.io/enrollment-certificate-name"
	EventAnnotationEnrollmentPolicyName            = "flightctl.io/enrollment-policy-name"
	EventAnnotationEnrollmentPolicyResourceVersion = "flightctl.io/enrollment-policy-resource-version"
)

// ========== Repository ==========

const (
	RepositoryAPIVersion                 = v1beta1.RepositoryAPIVersion
	RepositoryKind                       = v1beta1.RepositoryKind
	RepositoryListKind                   = v1beta1.RepositoryListKind
	RepositoryAnnotationInstallationSeed = v1beta1.RepositoryAnnotationInstallationSeed
)

// ========== EnrollmentApprovalPolicy ==========

const (
	EnrollmentApprovalPolicyAPIVersion = v1beta1.EnrollmentApprovalPolicyAPIVersion
	EnrollmentApprovalPolicyKind       = v1beta1.EnrollmentApprovalPolicyKind
	EnrollmentApprovalPolicyListKind   = v1beta1.EnrollmentApprovalPolicyListKind
)

// ========== EnrollmentHookPolicy ==========

const (
	EnrollmentHookPolicyAPIVersion = v1beta1.EnrollmentHookPolicyAPIVersion
	EnrollmentHookPolicyKind       = v1beta1.EnrollmentHookPolicyKind
	EnrollmentHookPolicyListKind   = v1beta1.EnrollmentHookPolicyListKind
)

// ========== LabelSyncMapping ==========

const (
	LabelSyncMappingAPIVersion = v1beta1.LabelSyncMappingAPIVersion
	LabelSyncMappingKind       = v1beta1.LabelSyncMappingKindValue
	LabelSyncMappingListKind   = v1beta1.LabelSyncMappingListKind
)

// ========== AuthProvider ==========

const (
	AuthProviderAPIVersion                    = v1beta1.AuthProviderAPIVersion
	AuthProviderKind                          = v1beta1.AuthProviderKind
	AuthProviderListKind                      = v1beta1.AuthProviderListKind
	AuthProviderAnnotationCreatedBySuperAdmin = v1beta1.AuthProviderAnnotationCreatedBySuperAdmin
)

// ========== AuthConfig ==========

const (
	AuthConfigAPIVersion = v1beta1.AuthConfigAPIVersion
	AuthConfigKind       = v1beta1.AuthConfigKind
)

// ========== ResourceSync ==========

type ResourceSyncType = v1beta1.ResourceSyncType

const (
	ResourceSyncAPIVersion  = v1beta1.ResourceSyncAPIVersion
	ResourceSyncKind        = v1beta1.ResourceSyncKind
	ResourceSyncListKind    = v1beta1.ResourceSyncListKind
	ResourceSyncTypeFleet   = v1beta1.ResourceSyncTypeFleet
	ResourceSyncTypeCatalog = v1beta1.ResourceSyncTypeCatalog
)

// ========== Catalog ==========

const (
	CatalogAPIVersion   = v1alpha1.CatalogAPIVersion
	CatalogKind         = v1alpha1.CatalogKind
	CatalogListKind     = v1alpha1.CatalogListKind
	CatalogItemKind     = v1alpha1.CatalogItemKind
	CatalogItemListKind = v1alpha1.CatalogItemListKind
)

// DefaultCatalogName is the name of the catalog provisioned automatically for every organization.
const DefaultCatalogName = "default"
const DefaultCatalogDisplayName = "Default"

// ========== TemplateVersion ==========

const (
	TemplateVersionAPIVersion = v1beta1.TemplateVersionAPIVersion
	TemplateVersionKind       = v1beta1.TemplateVersionKind
	TemplateVersionListKind   = v1beta1.TemplateVersionListKind
)

// ========== Organization ==========

const (
	OrganizationAPIVersion = v1beta1.OrganizationAPIVersion
	OrganizationKind       = v1beta1.OrganizationKind
	OrganizationListKind   = v1beta1.OrganizationListKind
	OrganizationIDQueryKey = v1beta1.OrganizationIDQueryKey
)

// ========== System ==========

const (
	SystemKind                = v1beta1.SystemKind
	SystemComponentDB         = v1beta1.SystemComponentDB
	SystemComponentQueue      = v1beta1.SystemComponentQueue
	SystemComponentEncryption = v1beta1.SystemComponentEncryption
)

// ========== Roles ==========

// External role names - these come from authentication providers and are mapped to internal roles
const (
	ExternalRoleAdmin     = v1beta1.ExternalRoleAdmin
	ExternalRoleOrgAdmin  = v1beta1.ExternalRoleOrgAdmin
	ExternalRoleOperator  = v1beta1.ExternalRoleOperator
	ExternalRoleViewer    = v1beta1.ExternalRoleViewer
	ExternalRoleInstaller = v1beta1.ExternalRoleInstaller
)

// Internal role constants - used within flightctl for authorization
const (
	RoleAdmin     = v1beta1.RoleAdmin
	RoleOrgAdmin  = v1beta1.RoleOrgAdmin
	RoleOperator  = v1beta1.RoleOperator
	RoleViewer    = v1beta1.RoleViewer
	RoleInstaller = v1beta1.RoleInstaller
)

// ========== Update State ==========

type UpdateState = v1beta1.UpdateState

const (
	DeviceUpdateContextRollbackCompleted = v1beta1.DeviceUpdateContextRollbackCompleted
	DeviceUpdateContextRollbackFailed    = v1beta1.DeviceUpdateContextRollbackFailed
	DeviceUpdateContextRollbackTimedOut  = v1beta1.DeviceUpdateContextRollbackTimedOut
)

const (
	UpdateStatePreparing      = v1beta1.UpdateStatePreparing
	UpdateStateReadyToUpdate  = v1beta1.UpdateStateReadyToUpdate
	UpdateStateApplyingUpdate = v1beta1.UpdateStateApplyingUpdate
	UpdateStateRebooting      = v1beta1.UpdateStateRebooting
	UpdateStateUpdated        = v1beta1.UpdateStateUpdated
	UpdateStateCanceled       = v1beta1.UpdateStateCanceled
	UpdateStateError          = v1beta1.UpdateStateError
	UpdateStateRollingBack    = v1beta1.UpdateStateRollingBack
	UpdateStateRetrying       = v1beta1.UpdateStateRetrying
)

// ========== Decommission State ==========

type DecommissionState = v1beta1.DecommissionState

const (
	DecommissionStateStarted  = v1beta1.DecommissionStateStarted
	DecommissionStateComplete = v1beta1.DecommissionStateComplete
	DecommissionStateError    = v1beta1.DecommissionStateError
)

// ========== Rollout Reasons ==========

const (
	RolloutInactiveReason  = v1beta1.RolloutInactiveReason
	RolloutActiveReason    = v1beta1.RolloutActiveReason
	RolloutSuspendedReason = v1beta1.RolloutSuspendedReason
	RolloutWaitingReason   = v1beta1.RolloutWaitingReason
)

// ========== Batch Names ==========

const (
	PreliminaryBatchName   = v1beta1.PreliminaryBatchName
	FinalImplicitBatchName = v1beta1.FinalImplicitBatchName
)

// ========== System Resource Names ==========

const FlightCtlSystemResourceName = v1beta1.FlightCtlSystemResourceName

// ========== TPM Validation Reasons ==========

const (
	TPMVerificationFailedReason = v1beta1.TPMVerificationFailedReason
	TPMChallengeRequiredReason  = v1beta1.TPMChallengeRequiredReason
	TPMChallengeFailedReason    = v1beta1.TPMChallengeFailedReason
	TPMChallengeSucceededReason = v1beta1.TPMChallengeSucceededReason
)

// ========== ResourceSync Reasons ==========

const ResourceSyncNewHashDetectedReason = v1beta1.ResourceSyncNewHashDetectedReason

// ========== EnrollmentHooks Condition Reasons ==========

const (
	EnrollmentHooksReasonNotifyPending  = v1beta1.EnrollmentHooksReasonNotifyPending
	EnrollmentHooksReasonPending        = v1beta1.EnrollmentHooksReasonPending
	EnrollmentHooksReasonFailed         = v1beta1.EnrollmentHooksReasonFailed
	EnrollmentHooksReasonSucceeded      = v1beta1.EnrollmentHooksReasonSucceeded
	EnrollmentHooksReasonContinued      = v1beta1.EnrollmentHooksReasonContinued
	EnrollmentHooksReasonManualOverride = v1beta1.EnrollmentHooksReasonManualOverride

	FleetValidReasonFirmwareRenderingUnsupported = "FirmwareRenderingUnsupported"
	DeviceSpecValidReasonFirmwareUnsupported     = "FirmwareUnsupported"
)

// Firmware hold messages. A device or fleet is held when rendering does not
// support its firmware state. The public v1beta1 boundary uses these exact
// messages to recognize the resulting events, which carry no public details.
const (
	DeviceFirmwareHoldMessage = "The device keeps its current spec and rendered output because it has desired firmware or an outstanding firmware attempt, " +
		"or its template version carries firmware, and device rendering does not support firmware yet."
	FleetFirmwareHoldMessage = "The fleet template carries firmware, which device rendering does not support yet, so no template version is created from it."
)

// ========== Device Text ==========

const (
	DeviceOutOfDateText          = v1beta1.DeviceOutOfDateText
	DeviceOutOfSyncWithFleetText = v1beta1.DeviceOutOfSyncWithFleetText
)

// ========== Condition Reasons ==========

const (
	DeviceConditionBootstrapReason     = v1beta1.DeviceConditionBootstrapReason
	EnrollmentCredentialRevokedReason  = v1beta1.EnrollmentCredentialRevokedReason
	EnrollmentCredentialRevokedMessage = "The enrollment credential that admitted this device was revoked"
)

// EnrollmentCredentialRevocationBatchSize bounds how many enrollment requests
// or devices a single revocation bulk update may touch.
const EnrollmentCredentialRevocationBatchSize = 1000

func EnrollmentCredentialRevokedEnrollmentRequestMessage(credentialName string) string {
	return fmt.Sprintf("Enrollment credential %q was revoked; enrollment request rejected", credentialName)
}

// ========== Template Functions ==========

var (
	GetGoTemplateFuncMap = v1beta1.GetGoTemplateFuncMap
)

const DeviceHasImageModeFunc = v1beta1.DeviceHasImageModeFunc
