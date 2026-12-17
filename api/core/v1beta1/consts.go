package v1beta1

import (
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/google/uuid"
)

var (
	NullOrgId = uuid.MustParse("00000000-0000-0000-0000-000000000000")
)

const (
	APIGroup = "flightctl.io"

	CertificateSigningRequestAPIVersion = "v1beta1"
	CertificateSigningRequestKind       = "CertificateSigningRequest"
	CertificateSigningRequestListKind   = "CertificateSigningRequestList"

	DeviceAPIVersion = "v1beta1"
	DeviceKind       = "Device"
	DeviceListKind   = "DeviceList"

	DeviceAnnotationConsole = "device-controller/console"
	// DeviceAnnotationRenderedConsoleOnly marks a rendered-device response that carries
	// console state without updating the device's rendered spec.
	DeviceAnnotationRenderedConsoleOnly = "device-controller/renderedConsoleOnly"
	DeviceAnnotationRemoteSession       = "device-controller/remote-session"
	// DeviceAnnotationLogs carries the device's pending log sessions.
	DeviceAnnotationLogs = "device-controller/logs"
	// DeviceAnnotationRenderedLogsOnly marks a rendered-device response that carries
	// log session state without updating the device's rendered spec.
	DeviceAnnotationRenderedLogsOnly = "device-controller/renderedLogsOnly"
	DeviceAnnotationRenderedVersion  = "device-controller/renderedVersion"
	DeviceAnnotationManagedLabels    = "device-controller/managedLabels"
	// Per-application device-level lifecycle overrides (desiredState/restartGeneration), as a JSON-encoded map keyed by application name
	DeviceAnnotationApplicationLifecycle = "device-controller/applicationLifecycle"
	// Device-local cache of the owning fleet's FleetAnnotationApplicationLifecycle value, ignored for standalone devices
	DeviceAnnotationFleetApplicationLifecycle = "device-controller/fleetApplicationLifecycle"
	// Used After database restore , all devices will be marked with this annotation
	DeviceAnnotationAwaitingReconnect = "device-controller/awaitingReconnect"
	// After restore when device has a new spec version than what we know,
	DeviceAnnotationConflictPaused = "device-controller/conflictPaused"
	// This annotation is populated after a device was rolled out by the fleet-rollout task
	DeviceAnnotationTemplateVersion = "fleet-controller/templateVersion"
	// This annotation is populated after a device was rendered by the device-render task
	DeviceAnnotationRenderedTemplateVersion = "fleet-controller/renderedTemplateVersion"
	// This annotation stores the hash of the device spec that was last rendered
	DeviceAnnotationRenderedSpecHash = "device-controller/renderedSpecHash"
	// When this annotation is present, it means that the device has been selected for rollout in a batch
	DeviceAnnotationSelectedForRollout = "fleet-controller/selectedForRollout"
	DeviceAnnotationLastRolloutError   = "fleet-controller/lastRolloutError"

	// DeviceLabelOsMode carries the device's OS management mode, one of the
	// OsModeType values. Devices whose agent does not report a mode carry no
	// such label.
	DeviceLabelOsMode = "feature.flightctl.io/os.mode"

	// TODO: make configurable
	// DeviceDisconnectedTimeout is the duration after which a device is considered to be not reporting and set to unknown status.
	DeviceDisconnectedTimeout = 5 * time.Minute

	DeviceQueryConsoleSessionMetadata = "metadata"

	EnrollmentRequestAPIVersion = "v1beta1"
	EnrollmentRequestKind       = "EnrollmentRequest"
	EnrollmentRequestListKind   = "EnrollmentRequestList"

	FleetAPIVersion = "v1beta1"
	FleetKind       = "Fleet"
	FleetListKind   = "FleetList"

	FleetAnnotationTemplateVersion             = "fleet-controller/templateVersion"
	FleetAnnotationDeltaPrepareResourceVersion = "delta-worker/sourceResourceVersion"
	FleetAnnotationDeltaPrepareGeneration      = "delta-worker/sourceGeneration"
	// The last template version that has been processed by device selection reconciler.  It is used for new rollout detection
	FleetAnnotationDeployingTemplateVersion = "fleet-controller/deployingTemplateVersion"
	// The index to the current batch.  Contains an integer
	FleetAnnotationBatchNumber = "fleet-controller/batchNumber"
	// Indicates if the current batch has been approved
	FleetAnnotationRolloutApproved = "fleet-controller/rolloutApproved"
	// What is the active approval method: If automatic then it is based in the last batch success percentage.  Otherwise
	// it requires manual approval
	FleetAnnotationRolloutApprovalMethod = "fleet-controller/rolloutApprovalMethod"
	// A report specifying the completion report of the last batch
	FleetAnnotationLastBatchCompletionReport = "fleet-controller/lastBatchCompletionReport"
	// A frozen digest of device selection definition during rollout
	FleetAnnotationDeviceSelectionConfigDigest = "fleet-controller/deviceSelectionConfigDigest"
	// Per-application fleet-level lifecycle default (desiredState only), as a JSON-encoded map keyed by application name
	FleetAnnotationApplicationLifecycle = "fleet-controller/applicationLifecycle"
	// The requestID related to an event
	EventAnnotationRequestID = "event-controller/requestID"

	// AuthProvider annotation indicating it was created by a super admin
	AuthProviderAnnotationCreatedBySuperAdmin = "auth-provider/createdBySuperAdmin"

	// AnnotationWorkloadType is set by the control plane on QuadletApplication to
	// indicate the workload category. Consumers (e.g. the agent) use it to select
	// the appropriate application handler without re-parsing the inline content.
	AnnotationWorkloadType = "flightctl.io/workload-type"
	// WorkloadTypeVM is the value of AnnotationWorkloadType for KubeVirt VM workloads.
	WorkloadTypeVM = "vm"

	RepositoryAPIVersion = "v1beta1"
	RepositoryKind       = "Repository"
	RepositoryListKind   = "RepositoryList"

	// RepositoryAnnotationInstallationSeed records the registry that supplied a seed's initial credentials.
	RepositoryAnnotationInstallationSeed = "flightctl.io/installation-seed"

	EnrollmentHookPolicyAPIVersion = "v1beta1"
	EnrollmentHookPolicyKind       = "EnrollmentHookPolicy"
	EnrollmentHookPolicyListKind   = "EnrollmentHookPolicyList"

	LabelSyncMappingAPIVersion = "v1beta1"
	LabelSyncMappingKindValue  = "LabelSyncMapping"
	LabelSyncMappingListKind   = "LabelSyncMappingList"

	AuthProviderAPIVersion = "v1beta1"
	AuthProviderKind       = "AuthProvider"
	AuthProviderListKind   = "AuthProviderList"
	// DefaultAuthProviderPrompt is the authorization prompt exposed when prompt is omitted.
	DefaultAuthProviderPrompt = "select_account"

	AuthConfigAPIVersion = "v1beta1"
	AuthConfigKind       = "AuthConfig"

	ResourceSyncAPIVersion = "v1beta1"
	ResourceSyncKind       = "ResourceSync"
	ResourceSyncListKind   = "ResourceSyncList"

	TemplateVersionAPIVersion = "v1beta1"
	TemplateVersionKind       = "TemplateVersion"
	TemplateVersionListKind   = "TemplateVersionList"

	EventAPIVersion = "v1beta1"
	EventKind       = "Event"
	EventListKind   = "EventList"

	EventAnnotationDelayDeviceRender = "fleet-controller/delayDeviceRender"

	OrganizationAPIVersion = "v1beta1"
	OrganizationKind       = "Organization"
	OrganizationListKind   = "OrganizationList"
	OrganizationIDQueryKey = "org_id"

	StatusKind = "Status"

	SystemKind                = "System"
	SystemComponentDB         = "database"
	SystemComponentQueue      = "queue"
	SystemComponentEncryption = "encryption"

	// External role names - these come from authentication providers and are mapped to internal roles
	ExternalRoleAdmin     = "flightctl-admin"
	ExternalRoleOrgAdmin  = "flightctl-org-admin"
	ExternalRoleOperator  = "flightctl-operator"
	ExternalRoleViewer    = "flightctl-viewer"
	ExternalRoleInstaller = "flightctl-installer"

	// Internal role constants - used within flightctl for authorization
	RoleAdmin     = "admin"     // Full access to all resources
	RoleOrgAdmin  = "org-admin" // Full access to all resources within an organization
	RoleOperator  = "operator"  // Manage devices, fleets, resourcesyncs
	RoleViewer    = "viewer"    // Read-only access to devices, fleets, resourcesyncs
	RoleInstaller = "installer" // Limited access for device installation
)

var KnownExternalRoles = []string{ExternalRoleAdmin, ExternalRoleOrgAdmin, ExternalRoleOperator, ExternalRoleViewer, ExternalRoleInstaller}

// UpdateState is an alias to consts.UpdateState for API compatibility.
type UpdateState = consts.UpdateState

const (
	UpdateStatePreparing      = consts.UpdateStatePreparing
	UpdateStateReadyToUpdate  = consts.UpdateStateReadyToUpdate
	UpdateStateApplyingUpdate = consts.UpdateStateApplyingUpdate
	UpdateStateRebooting      = consts.UpdateStateRebooting
	UpdateStateUpdated        = consts.UpdateStateUpdated
	UpdateStateCanceled       = consts.UpdateStateCanceled
	UpdateStateError          = consts.UpdateStateError
	UpdateStateRollingBack    = consts.UpdateStateRollingBack
	UpdateStateRetrying       = consts.UpdateStateRetrying
)

type DecommissionState string

const (
	// The agent has received the request to decommission from the service.
	DecommissionStateStarted DecommissionState = "Started"
	// The agent has completed its decommissioning actions.
	DecommissionStateComplete DecommissionState = "Completed"
	// The agent has encoutered an error while decommissioning.
	DecommissionStateError DecommissionState = "Error"
)

const (
	// No rollout is currently active
	RolloutInactiveReason = "Inactive"
	// Rollout is in progress
	RolloutActiveReason = "Active"
	// Rollout is suspended
	RolloutSuspendedReason = "Suspended"
	// Rollout is pending on user approval
	RolloutWaitingReason = "Waiting"

	// The name of the preliminary batch
	PreliminaryBatchName = "preliminary batch"
	// The name of the final implicit batch
	FinalImplicitBatchName = "final implicit batch"

	// System-level resource name for events
	FlightCtlSystemResourceName = "flightctl-system"

	// TPM Validation Reasons

	// TPMVerificationFailedReason indicates a TPM Request failed initial validation
	TPMVerificationFailedReason = "TPMVerificationFailed"
	// TPMChallengeRequiredReason indicates a TPM Challenge is required
	TPMChallengeRequiredReason = "TPMChallengeRequired"
	// TPMChallengeFailedReason indicates that a TPM Challenge attempt failed
	TPMChallengeFailedReason = "TPMChallengeFailed"
	// TPMChallengeSucceededReason indicates that a TPM Challenge attempt succeed
	TPMChallengeSucceededReason = "TPMChallengeSucceeded"

	// ResourceSync New Hash Detected Reason
	ResourceSyncNewHashDetectedReason = "NewHashDetected"

	// EnrollmentHooks Condition Reasons
	EnrollmentHooksReasonNotifyPending  = "NotifyPending"
	EnrollmentHooksReasonPending        = "Pending"
	EnrollmentHooksReasonFailed         = "Failed"
	EnrollmentHooksReasonSucceeded      = "Succeeded"
	EnrollmentHooksReasonContinued      = "Continued"
	EnrollmentHooksReasonManualOverride = "ManualOverride"

	// FleetValidReasonFirmwareRenderingUnsupported is the reason of a false
	// Valid condition of a fleet whose template carries firmware, from which
	// no template version is created while rendering does not support it.
	FleetValidReasonFirmwareRenderingUnsupported = "FirmwareRenderingUnsupported"
	// DeviceSpecValidReasonFirmwareUnsupported is the reason of an unknown
	// SpecValid condition of a device whose desired firmware, outstanding
	// firmware attempt or source template firmware holds its spec and
	// rendered output unchanged while rendering does not support firmware.
	DeviceSpecValidReasonFirmwareUnsupported = "FirmwareUnsupported"
)

const (
	DeviceOutOfDateText          = "Device has not been updated to the latest device spec"
	DeviceOutOfSyncWithFleetText = "Device has not yet been scheduled for update to the fleet's latest spec."
)

// MaxAgentStatusVersion is the largest status version the agent can represent
// exactly in JSON (2^53-1).
const MaxAgentStatusVersion int64 = (1 << 53) - 1

// MaxEnrollmentHookOutcomeMessageLength is the maximum length of an
// enrollment hook outcome message.
const MaxEnrollmentHookOutcomeMessageLength = 250
