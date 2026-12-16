package device

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
)

type Service interface {
	CreateDevice(ctx context.Context, orgId uuid.UUID, device domain.Device) (*domain.Device, domain.Status)
	ListDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*domain.DeviceList, domain.Status)
	ListDeviceKeysForEndpointBackfill(ctx context.Context, cutoff time.Time, after *domain.DeviceKey, limit int) ([]domain.DeviceKey, error)
	ListDevicesByServiceCondition(ctx context.Context, orgId uuid.UUID, conditionType string, conditionStatus string, listParams store.ListParams) (*domain.DeviceList, domain.Status)
	UpdateDevice(ctx context.Context, orgId uuid.UUID, name string, device domain.Device, fieldsToUnset []string) (*domain.Device, error)
	GetDevice(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, domain.Status)
	ReplaceDevice(ctx context.Context, orgId uuid.UUID, name string, device domain.Device, fieldsToUnset []string, enforceOwnership bool, enforceCapabilities bool) (*domain.Device, domain.Status)
	// ReplaceDeviceSpec overwrites Spec and merges the given annotation changes for an
	// internal reconciler that already owns this device (fleet rollout). It does not
	// require the caller's resourceVersion to match, and never touches Labels or Owner,
	// so it cannot race with agent status heartbeats or clobber concurrent label/owner
	// writes. expectedOwner is checked against the freshly loaded owner on every retry
	// attempt; a mismatch returns a conflict so callers can detect it exactly as they
	// would a resourceVersion conflict today. A device with desired firmware or an
	// outstanding firmware attempt is held instead: its spec and annotations are left
	// unchanged and the returned status satisfies IsFirmwareHold. When supplied,
	// fleet dependency references commit atomically with the spec and annotations.
	ReplaceDeviceSpec(ctx context.Context, orgId uuid.UUID, name string, expectedOwner *string, spec domain.DeviceSpec, setAnnotations map[string]string, deleteAnnotations []string, options ...SpecUpdateOptions) (*domain.Device, domain.Status)
	// HoldDeviceForFirmware records the firmware hold condition on a device that
	// an internal reconciler owning it (fleet rollout) must not roll out:
	// because sourceHasFirmware reports that the source of its new spec
	// carries firmware, or because the device, as freshly loaded on every
	// attempt, has desired firmware or an outstanding firmware attempt. It
	// reports whether the device is held; a device that needs no hold is left
	// unchanged. expectedOwner is checked like in ReplaceDeviceSpec.
	HoldDeviceForFirmware(ctx context.Context, orgId uuid.UUID, name string, expectedOwner *string, sourceHasFirmware bool) (bool, domain.Status)
	// SetDeviceOwner sets (or clears, when newOwner is nil) only the Owner field.
	// Like ReplaceDeviceSpec, it skips resourceVersion matching and never touches
	// Spec/Labels/Annotations, so fleet-selector reassignment can't race with heartbeats
	// or silently overwrite a concurrently-rendered spec.
	SetDeviceOwner(ctx context.Context, orgId uuid.UUID, name string, expectedOwner *string, newOwner *string) (*domain.Device, domain.Status)
	DeleteDevice(ctx context.Context, orgId uuid.UUID, name string) domain.Status
	GetDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, domain.Status)
	GetDeviceLastSeen(ctx context.Context, orgId uuid.UUID, name string) (*domain.DeviceLastSeen, domain.Status)
	ReplaceDeviceStatus(ctx context.Context, orgId uuid.UUID, name string, device domain.Device, refreshLastSeen bool) (*domain.Device, domain.Status)
	// ReplaceServiceOwnedStatus writes service_conditions from the device's
	// service-owned status fields. Agent status JSON is unchanged.
	ReplaceServiceOwnedStatus(ctx context.Context, orgId uuid.UUID, name string, device domain.Device) (*domain.Device, domain.Status)
	// ClearDeltaPreparingIfCurrent atomically clears preparation only for the matching device generation.
	ClearDeltaPreparingIfCurrent(ctx context.Context, orgID uuid.UUID, name string, generation int64) (bool, domain.Status)
	PatchDeviceStatus(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest, refreshLastSeen bool) (*domain.Device, domain.Status)
	GetFirmwarePolicy(ctx context.Context, orgId uuid.UUID, name string, knownRevision int64, knownDigest string) (*firmwarepolicy.View, domain.Status)
	AcknowledgeFirmwarePolicy(ctx context.Context, orgId uuid.UUID, name string, receipt firmwarepolicy.Receipt) domain.Status
	GetRenderedDevice(ctx context.Context, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams) (*domain.Device, domain.Status)
	// GetRenderedDeviceWithFirmwarePolicyCheck is GetRenderedDevice plus a
	// firmware-policy startup signal derived from the same device load. Timed-out
	// long polls still perform that one load when the check is requested so the
	// caller does not need a follow-up GetDevice.
	GetRenderedDeviceWithFirmwarePolicyCheck(ctx context.Context, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams) (*domain.Device, bool, domain.Status)
	PatchDevice(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest, enforceOwnership bool, enforceCapabilities bool) (*domain.Device, domain.Status)
	DecommissionDevice(ctx context.Context, orgId uuid.UUID, name string, decom domain.DeviceDecommission) (*domain.Device, domain.Status)
	ResumeDevices(ctx context.Context, orgId uuid.UUID, request domain.DeviceResumeRequest) (domain.DeviceResumeResponse, domain.Status)
	// UpdateDeviceAnnotations merges annotations into the device and removes
	// deleteKeys. Supply AnnotationUpdateOptions.Merge when what to write
	// depends on what is already stored, so the decision is made against the
	// device the write is applied to rather than against a caller's snapshot.
	UpdateDeviceAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string, options ...AnnotationUpdateOptions) domain.Status
	StopDeviceApplication(ctx context.Context, orgId uuid.UUID, name string, appName string) (*domain.Device, domain.Status)
	StartDeviceApplication(ctx context.Context, orgId uuid.UUID, name string, appName string) (*domain.Device, domain.Status)
	RestartDeviceApplication(ctx context.Context, orgId uuid.UUID, name string, appName string) (*domain.Device, domain.Status)
	OverrideDeviceEnrollmentHook(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, domain.Status)
	OverrideDeviceEnrollmentCredential(ctx context.Context, orgId uuid.UUID, name string, request domain.DeviceEnrollmentCredentialOverrideRequest) (*domain.Device, domain.Status)
	RequestOCIRepositoryReconcile(ctx context.Context, orgId uuid.UUID, name string) error
	// UpdateRenderedDevice stores a new rendered output of the device. A device with
	// desired firmware or an outstanding firmware attempt is held instead: its rendered
	// output is left unchanged and the returned status satisfies IsFirmwareHold.
	// ExpectedGeneration, when supplied, is checked inside the rendered mutation.
	UpdateRenderedDevice(ctx context.Context, orgId uuid.UUID, name, renderedConfig, renderedApplications, renderedConfigResources, specHash, osImage string, configFingerprints []domain.DependencySyncConfigRefStatus, forceUpdate bool, osHints *RenderedOSHints, options ...RenderedDeviceOptions) domain.Status
	SetDeviceServiceConditions(ctx context.Context, orgId uuid.UUID, name string, conditions []domain.Condition) domain.Status
	ReplaceDeviceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, spec *domain.DeviceSpec) (firmware.RepositoryRefsOutcome, domain.Status)
	GetDeviceRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, domain.Status)
	CountDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (int64, domain.Status)
	UnmarkDevicesRolloutSelection(ctx context.Context, orgId uuid.UUID, fleetName string) domain.Status
	MarkDevicesRolloutSelection(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector, limit *int) domain.Status
	GetDeviceCompletionCounts(ctx context.Context, orgId uuid.UUID, owner string, templateVersion string, updateTimeout *time.Duration) ([]domain.DeviceCompletionCount, domain.Status)
	CountDevicesByLabels(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector, groupBy []string) ([]map[string]any, domain.Status)
	GetDevicesSummary(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*domain.DevicesSummary, domain.Status)
	UpdateServiceSideDeviceStatus(ctx context.Context, orgId uuid.UUID, device domain.Device) bool
	SetOutOfDate(ctx context.Context, orgId uuid.UUID, owner string) error
	UpdateServerSideDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) error
	ForceUpdateServerSideDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) error
	FlagDevicesForRevokedEnrollmentCredential(ctx context.Context, orgId uuid.UUID, credentialName string, limit int) (int64, domain.Status)
	ListConnectivityChangedDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, cutoffTime time.Time) (*domain.DeviceList, domain.Status)
	ListLabels(ctx context.Context, orgId uuid.UUID, params domain.ListLabelsParams) (*domain.LabelList, domain.Status)
	// HealthcheckDevices records device heartbeats for the given names (batched by the healthchecker).
	HealthcheckDevices(ctx context.Context, orgId uuid.UUID, names []string) error
}

// RenderedOSHints is applied when persisting a rendered spec: optional OS
// deltaImage on the rendered OS spec and control-plane delta-size estimates for
// OS and application updates. The device store merges these estimates into the
// corresponding OS and application status fields when returning a device
// resource.
type RenderedOSHints struct {
	DeltaImage    *string
	DeltaSize     *string
	AppDeltaSizes map[string]*string
}

// SpecUpdateOptions binds fleet dependency references to the same owner-checked
// mutation as the spec and rollout annotations. Nil leaves references unchanged;
// an empty set clears fleet references, including those left by a previous owner.
type SpecUpdateOptions struct {
	FleetDependencyRefs *[]model.DependencyRef
}

// RenderedDeviceOptions constrains which render can be published.
type RenderedDeviceOptions struct {
	ExpectedGeneration     *int64
	CapabilityRecheck      bool
	CompareRenderedPayload bool
}

// AnnotationUpdateOptions makes an annotation update conditional on what is
// already stored.
type AnnotationUpdateOptions struct {
	// Merge returns the annotations to merge and the keys to delete, given the
	// device as currently stored, and replaces the annotations and deleteKeys
	// arguments when it is set. It runs again whenever a concurrent write
	// forces the update to be retried, so an annotation whose new value is a
	// function of its stored value keeps the entries another writer added in
	// the meantime. It must not modify current; an error from it abandons the
	// update without writing anything.
	Merge func(current *domain.Device) (map[string]string, []string, error)
}
