package v1beta1

import "time"

// The firmware updater implementation is retained internally while its public
// API is redesigned. These types are deliberately absent from openapi.yaml and
// are not part of the served v1beta1 contract.
type FirmwareActualState struct {
	// Active Whether an overlay has been verified active by its activation check.
	Active *bool `json:"active,omitempty"`

	// RawVersion Firmware version text as reported by the device firmware.
	RawVersion *string `json:"rawVersion,omitempty"`

	// Version Observed firmware version.
	Version *string `json:"version,omitempty"`
}

// FirmwareAttemptPhase Phase of a firmware attempt. Succeeded, Failed and Canceled are terminal phases.
type FirmwareAttemptPhase string

// FirmwareAttemptStatus FirmwareAttemptStatus reports the current or most recent firmware attempt. An attempt canceled because newer desired firmware superseded it keeps its own identity; a cancellation is neither a successful nor a failed activation.
type FirmwareAttemptStatus struct {
	// CancellationReason Reason a firmware attempt was canceled. It is required when the attempt phase is Canceled.
	CancellationReason *FirmwareCancellationReason `json:"cancellationReason,omitempty"`

	// Changed Whether the attempt has changed firmware or boot configuration on the device.
	Changed bool `json:"changed"`

	// Error FirmwareError describes a firmware failure.
	Error *FirmwareError `json:"error,omitempty"`

	// Id Identifier of the attempt.
	Id string `json:"id"`

	// Phase Phase of a firmware attempt. Succeeded, Failed and Canceled are terminal phases.
	Phase FirmwareAttemptPhase `json:"phase"`

	// Recovery Recovery actions available to the operator.
	Recovery []FirmwareRecoveryAction `json:"recovery"`

	// RenderedVersion Rendered device version that the attempt applies.
	RenderedVersion string `json:"renderedVersion"`

	// RetryGeneration Retry generation that the attempt consumed.
	RetryGeneration int64 `json:"retryGeneration"`

	// SpecHash Hash of the firmware specification that the attempt applies.
	SpecHash string `json:"specHash"`

	// StartedAt Time at which the attempt started.
	StartedAt time.Time `json:"startedAt"`

	// UpdatedAt Time at which the attempt status last changed.
	UpdatedAt time.Time `json:"updatedAt"`

	// Updater FirmwareAttemptUpdater identifies the updater release pinned for an attempt. It is absent when the attempt was rejected before an updater release was selected.
	Updater *FirmwareAttemptUpdater `json:"updater,omitempty"`
}

// FirmwareAttemptUpdater FirmwareAttemptUpdater identifies the updater release pinned for an attempt. It is absent when the attempt was rejected before an updater release was selected.
type FirmwareAttemptUpdater struct {
	// BuildDigest Digest of the immutable delivery image of the updater release.
	BuildDigest string `json:"buildDigest"`

	// ConfigDigest Digest of the updater configuration that the attempt applies.
	ConfigDigest string `json:"configDigest"`

	// ManifestDigest Digest of the verified extraction manifest of the updater package. It is required before the updater changes the device.
	ManifestDigest *string `json:"manifestDigest,omitempty"`

	// Name Name of the updater.
	Name string `json:"name"`

	// Protocol Version of the firmware workflow protocol that the updater release implements.
	Protocol int `json:"protocol"`

	// SchemaDigest Digest of the configuration schema that the attempt was validated against.
	SchemaDigest string `json:"schemaDigest"`

	// Version Version of the updater release.
	Version string `json:"version"`
}

// FirmwareBudgetKey Name of the resource budget that a ResourceLimitExceeded failure exceeded. It is required when the reason is ResourceLimitExceeded and must be absent for every other reason. The updater release defines the valid budget names.
type FirmwareBudgetKey = string

// FirmwareCancellationReason Reason a firmware attempt was canceled. It is required when the attempt phase is Canceled.
type FirmwareCancellationReason string

// FirmwareComponentState Observed state of a firmware component or overlay.
type FirmwareComponentState string

// FirmwareComponentStatus FirmwareComponentStatus reports the selected and the observed state of one firmware component or overlay. Selected and observed values are reported separately, and an observed value that is not known is absent.
type FirmwareComponentStatus struct {
	// Actual FirmwareActualState reports the firmware observed on the device. Values that cannot be observed are absent.
	Actual *FirmwareActualState `json:"actual,omitempty"`

	// BootID Boot ID of the device when the component was observed.
	BootID string `json:"bootID"`

	// Error FirmwareError describes a firmware failure.
	Error *FirmwareError `json:"error,omitempty"`

	// Managed Whether the firmware specification manages the component.
	Managed bool `json:"managed"`

	// Name Name of the firmware component or overlay.
	Name string `json:"name"`

	// Observation FirmwareObservation carries evidence about a firmware component or overlay observed on the device.
	Observation *FirmwareObservation `json:"observation,omitempty"`

	// ObservedAt Time at which the component was observed.
	ObservedAt time.Time `json:"observedAt"`

	// Selected FirmwareSelectedArtifact identifies the artifact selected for a firmware component or overlay.
	Selected *FirmwareSelectedArtifact `json:"selected,omitempty"`

	// State Observed state of a firmware component or overlay.
	State FirmwareComponentState `json:"state"`

	// Type Type of a firmware status entry, either a firmware component or a device tree overlay.
	Type FirmwareComponentType `json:"type"`
}

// FirmwareComponentType Type of a firmware status entry, either a firmware component or a device tree overlay.
type FirmwareComponentType string

// FirmwareError FirmwareError describes a firmware failure.
type FirmwareError struct {
	// Component Name of the affected firmware component or overlay, when known.
	Component *string `json:"component,omitempty"`

	// ExceededBudget Name of the resource budget that a ResourceLimitExceeded failure exceeded. It is required when the reason is ResourceLimitExceeded and must be absent for every other reason. The updater release defines the valid budget names.
	ExceededBudget *FirmwareBudgetKey `json:"exceededBudget,omitempty"`

	// Message Human-readable description of the failure.
	Message string `json:"message"`

	// Phase Phase of a firmware attempt. Succeeded, Failed and Canceled are terminal phases.
	Phase *FirmwareAttemptPhase `json:"phase,omitempty"`

	// Reason Machine-readable reason for the failure. ResourceLimitExceeded is the reason for every failure caused by exceeding a resource budget of the updater release, and such an error must name the budget in exceededBudget.
	Reason string `json:"reason"`

	// Retryable Whether the agent retries preparation automatically. It does not permit retrying activation.
	Retryable bool `json:"retryable"`
}

// FirmwareObservation FirmwareObservation carries evidence about a firmware component or overlay observed on the device.
type FirmwareObservation struct {
	// Backend FirmwareObservationBackend carries updater-specific observation data and identifies the schema that defines it.
	Backend *FirmwareObservationBackend `json:"backend,omitempty"`

	// ProducerIdentity Identity of the component that produced the observation, when known.
	ProducerIdentity *string `json:"producerIdentity,omitempty"`
}

// FirmwareObservationBackend FirmwareObservationBackend carries updater-specific observation data and identifies the schema that defines it.
type FirmwareObservationBackend struct {
	// Data Updater-specific observation data. The observation schema identified by updater and schemaDigest defines every allowed field.
	Data map[string]interface{} `json:"data"`

	// SchemaDigest Digest of the observation schema that defines data.
	SchemaDigest string `json:"schemaDigest"`

	// Updater Name of the updater that produced the observation.
	Updater string `json:"updater"`
}

// FirmwareRecoveryAction FirmwareRecoveryAction describes an operator action that recovers from a firmware failure.
type FirmwareRecoveryAction struct {
	// Code Identifier of the recovery action.
	Code string `json:"code"`

	// DocumentationURL Link to documentation for the recovery action.
	DocumentationURL *string `json:"documentationURL,omitempty"`

	// Message Description of the recovery action.
	Message string `json:"message"`

	// RequiresPhysicalAccess Whether the recovery action requires physical access to the device.
	RequiresPhysicalAccess bool `json:"requiresPhysicalAccess"`
}

// FirmwareSelectedArtifact FirmwareSelectedArtifact identifies the artifact selected for a firmware component or overlay.
type FirmwareSelectedArtifact struct {
	// Source FirmwareSelectedSource identifies where a selected artifact comes from and its immutable digest, without credentials or signed URL parameters.
	Source FirmwareSelectedSource `json:"source"`

	// Version Firmware version of the selected artifact.
	Version *string `json:"version,omitempty"`
}

// FirmwareSelectedSource FirmwareSelectedSource identifies where a selected artifact comes from and its immutable digest, without credentials or signed URL parameters.
type FirmwareSelectedSource struct {
	// Digest Digest of the selected artifact.
	Digest string `json:"digest"`

	// Identity Sanitized identity of the artifact source.
	Identity string `json:"identity"`

	// Kind Kind of the artifact source, for example http.
	Kind string `json:"kind"`
}

// FirmwareSpec Desired firmware is expressed in the approved updater release's configuration object. When firmware is absent, installed device firmware is left unmanaged.
type FirmwareSpec struct {
	// RetryGeneration Counter that requests a new firmware attempt with unchanged versions and artifacts. Increase it only after the cause of a failed attempt has been resolved. It is not a command to force flashing.
	RetryGeneration *int64 `json:"retryGeneration,omitempty"`

	// Updater FirmwareUpdaterSpec selects the approved updater release that applies the firmware, by exact name and version, together with its updater-specific configuration. Executable paths, runtime flags, privileges and trust anchors are not configurable; the approved updater release defines them.
	Updater FirmwareUpdaterSpec `json:"updater"`
}

// FirmwareStatus FirmwareStatus reports firmware support on the device, the current or most recent firmware attempt and the observed state of each firmware component and overlay.
type FirmwareStatus struct {
	// Attempt FirmwareAttemptStatus reports the current or most recent firmware attempt. An attempt canceled because newer desired firmware superseded it keeps its own identity; a cancellation is neither a successful nor a failed activation.
	Attempt *FirmwareAttemptStatus `json:"attempt,omitempty"`

	// BootID Boot ID of the device when the firmware status was observed.
	BootID string `json:"bootID"`

	// Components Observed state of each firmware component and overlay.
	Components []FirmwareComponentStatus `json:"components"`

	// ObservedAt Time at which the firmware status was observed.
	ObservedAt time.Time `json:"observedAt"`

	// ObservedBootTimeNs Diagnostic monotonic nanoseconds since boot when the observation was collected.
	ObservedBootTimeNs *int64 `json:"observedBootTimeNs,omitempty"`

	// Support FirmwareSupportStatus reports whether the agent can manage firmware on the device and which updater releases it can run. Agents report readiness even when no firmware is managed. Omission of support from a firmware status means eligibility is unknown.
	Support *FirmwareSupportStatus `json:"support,omitempty"`
}

// FirmwareSupportStatus FirmwareSupportStatus reports whether the agent can manage firmware on the device and which updater releases it can run. Agents report readiness even when no firmware is managed. Omission of support from a firmware status means eligibility is unknown.
type FirmwareSupportStatus struct {
	// AcquisitionReady Whether the current boot can run firmware acquisition under an approved acquisition profile. Requires support API version 2. This does not authorize apply.
	AcquisitionReady *bool `json:"acquisitionReady,omitempty"`

	// ApiVersion Version of the firmware support contract that the agent reports.
	ApiVersion int `json:"apiVersion"`

	// Profile Firmware profile detected for the device hardware, when known.
	Profile *string `json:"profile,omitempty"`

	// ProfileRevision Revision of the detected firmware profile, when known.
	ProfileRevision *string `json:"profileRevision,omitempty"`

	// Reason Reason firmware management is or is not supported.
	Reason *string `json:"reason,omitempty"`

	// Supported Whether firmware management is supported on the device.
	Supported bool `json:"supported"`

	// Updaters Updater releases that the agent can run.
	Updaters []FirmwareSupportedUpdater `json:"updaters"`
}

// FirmwareSupportedUpdater FirmwareSupportedUpdater identifies an updater release that the agent can run.
type FirmwareSupportedUpdater struct {
	// BuildDigest Digest of the immutable delivery image of the updater release.
	BuildDigest string `json:"buildDigest"`

	// Cached Whether the updater release is already available on the device. An updater release that is not cached can still be fetched when it is needed.
	Cached *bool `json:"cached,omitempty"`

	// DescriptorDigest Digest of the exact approved release descriptor reported for acquisition.
	DescriptorDigest *string `json:"descriptorDigest,omitempty"`

	// Name Name of the updater.
	Name string `json:"name"`

	// Protocol Version of the firmware workflow protocol that the updater release implements.
	Protocol int `json:"protocol"`

	// SchemaDigest Digest of the configuration schema of the updater release.
	SchemaDigest string `json:"schemaDigest"`

	// Version Version of the updater release.
	Version string `json:"version"`
}

// FirmwareUpdaterSpec FirmwareUpdaterSpec selects the approved updater release that applies the firmware, by exact name and version, together with its updater-specific configuration. Executable paths, runtime flags, privileges and trust anchors are not configurable; the approved updater release defines them.
type FirmwareUpdaterSpec struct {
	// Config Updater-specific desired state and configuration. The updater defines its target model, version intent, and artifact sources. The closed configuration schema of the selected updater release defines every allowed field. In a fleet template, only string fields that the updater release designates as templatable may use template parameters.
	Config map[string]interface{} `json:"config"`

	// Name Name of the approved updater. In a fleet template the value may use template parameters.
	Name string `json:"name"`

	// Version Exact version of the approved updater release. In a fleet template the value may use template parameters.
	Version string `json:"version"`
}

// DeviceSpecInternal is the internal device spec. Firmware is intentionally
// excluded from the public DeviceSpec schema.
type DeviceSpecInternal struct {
	// Applications List of application providers.
	Applications *[]ApplicationProviderSpec `json:"applications,omitempty"`

	// Config List of config providers.
	Config *[]ConfigProviderSpec `json:"config,omitempty"`

	// ConfigResources Configuration resources that the agent translates into component-specific settings.
	ConfigResources *[]ConfigResource `json:"configResources,omitempty"`

	// Consoles The list of active console sessions.
	Consoles *[]DeviceConsole `json:"consoles,omitempty"`

	// Decommissioning Metadata about a device decommissioning request.
	Decommissioning *DeviceDecommission `json:"decommissioning,omitempty"`

	// Firmware Desired firmware is expressed in the approved updater release's configuration object. When firmware is absent, installed device firmware is left unmanaged.
	Firmware *FirmwareSpec `json:"firmware,omitempty"`

	// LogSessions The list of pending log sessions.
	LogSessions *[]DeviceLogSession `json:"logSessions,omitempty"`

	// Os Either a specific OCI image reference, or a reference to a catalog item version that can be resolved to an OCI image ref.
	Os *DeviceOsSpec `json:"os,omitempty"`

	// Resources Array of resource monitor configurations.
	Resources *[]ResourceMonitor `json:"resources,omitempty"`

	// Systemd The systemd services to monitor.
	Systemd *struct {
		// MatchPatterns A list of match patterns.
		MatchPatterns *[]string `json:"matchPatterns,omitempty"`
	} `json:"systemd,omitempty"`

	// UpdatePolicy Specifies the policy for managing device updates, including when updates should be downloaded and applied.
	UpdatePolicy *DeviceUpdatePolicySpec `json:"updatePolicy,omitempty"`
}

// DeviceStatusInternal is the internal device status. Firmware is intentionally
// excluded from the public DeviceStatus schema.
type DeviceStatusInternal struct {
	// AgentStatusVersion Monotonic agent-owned version of the device status. The agent increments it for every status write, and the service rejects a write whose version is not greater than the stored one. Agents that predate the field omit it.
	AgentStatusVersion *int64 `json:"agentStatusVersion,omitempty"`

	// Applications List of device application statuses.
	Applications []DeviceApplicationStatus `json:"applications"`

	// ApplicationsSummary A summary of the health of applications on the device.
	ApplicationsSummary DeviceApplicationsSummaryStatus `json:"applicationsSummary"`

	// Capabilities Capabilities reported by the device agent.
	Capabilities *DeviceCapabilities `json:"capabilities,omitempty"`

	// Conditions Conditions represent the observations of a the current state of a device.
	Conditions []Condition `json:"conditions"`

	// Config Current status of the device config.
	Config DeviceConfigStatus `json:"config"`

	// DeltaGeneration Pair counts (completed/total) for a prepare in flight. Per-pair phase is one DeltaGenerationProgress event per step, not a percent heartbeat. Condition messages carry the same completed/total counts.
	DeltaGeneration *DeltaGenerationStatus `json:"deltaGeneration,omitempty"`

	// DependencySync DependencySyncStatus represents the synchronization fingerprints for external dependencies of a device, captured at render time.
	DependencySync *DependencySyncStatus `json:"dependencySync,omitempty"`

	// EnrollmentCredential Server-owned enrollment credential revocation state for a device.
	EnrollmentCredential *DeviceEnrollmentCredentialStatus `json:"enrollmentCredential,omitempty"`

	// EnrollmentHooks Enrollment hooks state for a device.
	EnrollmentHooks *DeviceEnrollmentHooksStatus `json:"enrollmentHooks,omitempty"`

	// Firmware FirmwareStatus reports firmware support on the device, the current or most recent firmware attempt and the observed state of each firmware component and overlay.
	Firmware *FirmwareStatus `json:"firmware,omitempty"`

	// Integrity Summary status of the integrity of the device.
	Integrity DeviceIntegrityStatus `json:"integrity"`

	// LastSeen The last time the device was seen by the service (NOTE: this property is not returned by the API).
	LastSeen *time.Time `json:"-"`

	// Lifecycle Current status of the device lifecycle.
	Lifecycle DeviceLifecycleStatus `json:"lifecycle"`

	// Os Current status of the device OS.
	Os DeviceOsStatus `json:"os"`

	// Resources Current status of the resources of the device.
	Resources DeviceResourceStatus `json:"resources"`

	// Summary A summary of the health of the device hardware and operating system resources.
	Summary DeviceSummaryStatus `json:"summary"`

	// SystemInfo System information collected from the device. Capability fields require a server-first rollout: a server that does not recognize a field rejects the status update.
	SystemInfo DeviceSystemInfo `json:"systemInfo"`

	// SystemInfoStatus Status of the system information collection sources for a device.
	SystemInfoStatus *DeviceSystemInfoStatus `json:"systemInfoStatus,omitempty"`

	// Systemd List of systemd unit statuses.
	Systemd *[]SystemdUnitStatus `json:"systemd,omitempty"`

	// UpdateContext Reported terminal rollback result. Present only with an Updating condition whose status is False and reason is Error.
	UpdateContext *DeviceUpdateContext `json:"updateContext,omitempty"`

	// Updated Current status of the device update.
	Updated DeviceUpdatedStatus `json:"updated"`
}

// StatusDetailsInternal carries machine-readable recovery state for a rejected
// write, including firmware state that is not part of the public contract.
type StatusDetailsInternal struct {
	// AgentStatusVersion Last agent status version accepted by the server.
	AgentStatusVersion *int64 `json:"agentStatusVersion,omitempty"`

	// EnrollmentHooksCondition Condition contains details for one aspect of the current state of this API Resource.
	EnrollmentHooksCondition *Condition `json:"enrollmentHooksCondition,omitempty"`

	// Firmware FirmwareStatus reports firmware support on the device, the current or most recent firmware attempt and the observed state of each firmware component and overlay.
	Firmware *FirmwareStatus `json:"firmware,omitempty"`
}

// HttpConfigResourceInternal is the internal HTTP configuration resource.
// Consumer is intentionally excluded from the public schema.
type HttpConfigResourceInternal struct {
	// Consumer The approved use of this Repository on the device.
	Consumer HttpConfigResourceConsumer `json:"consumer"`

	// HttpConfig Configuration for HTTP transport.
	HttpConfig *HttpConfig `json:"httpConfig,omitempty"`

	// Name The literal http prefix followed by the Repository name.
	Name string `json:"name"`

	// Repository Name of the Repository in the device's organization.
	Repository string `json:"repository"`

	// Type Configuration resource kind.
	Type HttpConfigResourceType `json:"type"`

	// Url HTTPS base URL of the Repository.
	Url string `json:"url"`
}

// HttpConfigResourceType identifies an internal HTTP configuration resource.
type HttpConfigResourceType string

// HttpConfigResourceConsumer describes the internal authorized use of an HTTP
// configuration resource.
type HttpConfigResourceConsumer struct {
	// DescriptorDigest Digest of the approved updater release descriptor.
	DescriptorDigest string `json:"descriptorDigest"`

	// IntentDigest Digest of the admitted firmware target.
	IntentDigest string `json:"intentDigest"`

	// Type Kind of agent consumer authorized to use the Repository.
	Type HttpConfigResourceConsumerType `json:"type"`
}

// HttpConfigResourceConsumerType identifies an internal HTTP resource consumer.
type HttpConfigResourceConsumerType string

const (
	FirmwareAttemptPhaseAwaitingReboot   FirmwareAttemptPhase = "AwaitingReboot"
	FirmwareAttemptPhaseCanceled         FirmwareAttemptPhase = "Canceled"
	FirmwareAttemptPhaseFailed           FirmwareAttemptPhase = "Failed"
	FirmwareAttemptPhasePreparing        FirmwareAttemptPhase = "Preparing"
	FirmwareAttemptPhaseStaging          FirmwareAttemptPhase = "Staging"
	FirmwareAttemptPhaseSucceeded        FirmwareAttemptPhase = "Succeeded"
	FirmwareAttemptPhaseVerifying        FirmwareAttemptPhase = "Verifying"
	FirmwareAttemptPhaseWaitingForPolicy FirmwareAttemptPhase = "WaitingForPolicy"
)

const (
	FirmwareCancellationReasonSuperseded FirmwareCancellationReason = "Superseded"
)

const (
	FirmwareComponentStateActive  FirmwareComponentState = "Active"
	FirmwareComponentStateFailed  FirmwareComponentState = "Failed"
	FirmwareComponentStatePending FirmwareComponentState = "Pending"
	FirmwareComponentStateUnknown FirmwareComponentState = "Unknown"
)

const (
	FirmwareComponentTypeFirmware FirmwareComponentType = "firmware"
	FirmwareComponentTypeOverlay  FirmwareComponentType = "overlay"
)

const (
	HttpConfigResourceTypeHttp HttpConfigResourceType = "http"
)

const (
	HttpConfigResourceConsumerTypeFirmware HttpConfigResourceConsumerType      = "firmware"
	StatusFirmware                         ResourceUpdatedDetailsUpdatedFields = "status.firmware"
)
