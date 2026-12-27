package device

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/contextutil"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/healthchecker"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/rendered"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/service/repository"
	catalogservice "github.com/flightctl/flightctl/internal/service/updatercatalog"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/flightctl/flightctl/pkg/jsonpatch"
	"github.com/flightctl/flightctl/pkg/k8s/selector/selection"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
)

// DeviceServiceHandler implements Service.
type DeviceServiceHandler struct {
	deviceStore       devicestore.Store
	catalogStore      catalogstore.Store
	fleetStore        fleetstore.Store
	events            events.Service
	kvStore           kvstore.KVStore
	agentGate         *semaphore.Weighted
	agentEndpoint     string
	log               logrus.FieldLogger
	callEventCallback store.EventCallbackCaller
	policyCatalog     *catalogservice.Service
	policyHub         *rendered.FirmwarePolicyHub
	policyWait        time.Duration
	firmwareEnabled   bool
	descriptors       firmware.ApprovedDescriptorProvider
	repositoryService repository.Service
	acquisition       []firmwarepolicy.AcquisitionAuthorization
}

// HandlerOption configures optional dependencies of a DeviceServiceHandler.
type HandlerOption func(*DeviceServiceHandler)

// WithFirmwareAcquisition permits acquisition on explicitly qualified devices.
func WithFirmwareAcquisition(allowed []firmwarepolicy.AcquisitionAuthorization) HandlerOption {
	return func(h *DeviceServiceHandler) {
		h.firmwareEnabled = true
		h.acquisition = slices.Clone(allowed)
	}
}

// WithApprovedDescriptorProvider sets the source of approved firmware updater
// releases. Without it, every lookup reports the releases as unavailable.
func WithApprovedDescriptorProvider(provider firmware.ApprovedDescriptorProvider) HandlerOption {
	return func(h *DeviceServiceHandler) {
		h.firmwareEnabled = true
		h.descriptors = provider
	}
}

// WithRepositoryService sets the tenant-scoped Repository service that firmware
// admission uses to validate the artifact and signature repositories a device
// references. Without it, firmware that references a repository is rejected.
func WithRepositoryService(repositoryService repository.Service) HandlerOption {
	return func(h *DeviceServiceHandler) {
		h.repositoryService = repositoryService
	}
}

// NewDeviceServiceHandler creates a new DeviceServiceHandler instance.
// catalogStore is optional — when nil, catalog item ref validation is skipped.
func NewDeviceServiceHandler(
	deviceStore devicestore.Store,
	catalogStore catalogstore.Store,
	fleetStore fleetstore.Store,
	events events.Service,
	kvStore kvstore.KVStore,
	agentEndpoint string,
	log logrus.FieldLogger,
	opts ...HandlerOption,
) Service {
	h := &DeviceServiceHandler{
		deviceStore:       deviceStore,
		catalogStore:      catalogStore,
		fleetStore:        fleetStore,
		events:            events,
		kvStore:           kvStore,
		agentGate:         semaphore.NewWeighted(common.MaxConcurrentAgents),
		agentEndpoint:     agentEndpoint,
		log:               log,
		callEventCallback: store.CallEventCallback(domain.DeviceKind, log),
		descriptors:       firmware.UnavailableDescriptorProvider{},
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

var _ Service = (*DeviceServiceHandler)(nil)

func (h *DeviceServiceHandler) HealthcheckDevices(ctx context.Context, orgId uuid.UUID, names []string) error {
	return h.deviceStore.Healthcheck(ctx, orgId, names)
}

// SanitizeDevice clears status and managed metadata from an untrusted device document
// (HTTP body). Trusted callers that must preserve Owner/annotations must not use this.
func SanitizeDevice(device *domain.Device) {
	if device == nil {
		return
	}
	device.Status = nil
	common.NilOutManagedObjectMetaProperties(&device.Metadata)
}

// CreateDeviceFromUntrusted sanitizes an untrusted device document, then creates it.
func CreateDeviceFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, device domain.Device) (*domain.Device, domain.Status) {
	SanitizeDevice(&device)
	return svc.CreateDevice(ctx, orgId, device)
}

// ReplaceDeviceFromUntrusted sanitizes an untrusted device document, then replaces it.
func ReplaceDeviceFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, name string, device domain.Device, fieldsToUnset []string, enforceOwnership bool, enforceCapabilities bool) (*domain.Device, domain.Status) {
	SanitizeDevice(&device)
	return svc.ReplaceDevice(ctx, orgId, name, device, fieldsToUnset, enforceOwnership, enforceCapabilities)
}

func (h *DeviceServiceHandler) CreateDevice(ctx context.Context, orgId uuid.UUID, device domain.Device) (*domain.Device, domain.Status) {
	if device.Spec != nil && device.Spec.Decommissioning != nil {
		h.log.WithError(flterrors.ErrDecommission).Error("attempt to create decommissioned device")
		return nil, domain.StatusBadRequest(flterrors.ErrDecommission.Error())
	}

	if errs := device.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if status := common.ValidateCatalogItemRefs(ctx, orgId, h.catalogStore, device.Spec); status != domain.StatusOK() {
		return nil, status
	}

	repositoryRefs, status := h.admitFirmware(ctx, orgId, nil, device.Spec, true, device.Metadata.Owner)
	if status.Code != http.StatusOK {
		return nil, status
	}

	_ = common.UpdateServiceSideStatus(ctx, orgId, &device, h.fleetStore, h.log)

	name := lo.FromPtr(device.Metadata.Name)
	var result *domain.Device
	var err error
	if repositoryRefs == nil {
		result, err = h.deviceStore.Create(ctx, orgId, &device, nil)
	} else {
		result, err = h.createWithRepositoryRefs(ctx, orgId, &device, *repositoryRefs)
	}
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, nil, result, true, err)
	return result, common.StoreErrorToApiStatus(err, true, domain.DeviceKind, device.Metadata.Name)
}

// createWithRepositoryRefs creates a device together with its repository
// references in one transaction, so that a failed reference write leaves no
// device behind. Like any device creation, it is not retried.
func (h *DeviceServiceHandler) createWithRepositoryRefs(ctx context.Context, orgId uuid.UUID, device *domain.Device, repositoryRefs []string) (*domain.Device, error) {
	name := lo.FromPtr(device.Metadata.Name)
	var created *domain.Device
	err := h.deviceStore.WithTransaction(ctx, func(txCtx context.Context) error {
		var err error
		if created, err = h.deviceStore.Create(txCtx, orgId, device, nil); err != nil {
			return err
		}
		applied, err := h.deviceStore.ReplaceRepositoryRefsIfCurrent(txCtx, orgId, name, lo.FromPtr(created.Metadata.Generation), repositoryRefs...)
		if err != nil {
			return err
		}
		if !applied {
			return fmt.Errorf("repository references of new device %q were not written", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// admitFirmware validates the desired firmware of a device spec that a write
// is about to store, and returns the repository references to store with it.
//
// When the write creates the device or changes its spec, and the resulting spec
// has firmware, the updater release is authorized and the configuration and
// repository references are validated now; a write that keeps the stored spec
// stores nothing new. A device spec is always concrete, so template parameters
// are rejected.
//
// For a standalone device, the references are the complete set of its
// configuration and firmware references, or only its configuration references
// when the write withdraws its firmware. nil leaves the stored references as
// they are, which is always the case for a device that a fleet owns.
func (h *DeviceServiceHandler) admitFirmware(ctx context.Context, orgId uuid.UUID, stored, candidate *domain.DeviceSpec, creating bool, owner *string) (*[]string, domain.Status) {
	if !h.firmwareEnabled || contextutil.IsPublicV1Beta1(ctx) {
		return nil, domain.StatusOK()
	}
	standalone := lo.FromPtr(owner) == ""
	if candidate == nil || candidate.Firmware == nil {
		if creating || stored == nil || stored.Firmware == nil || !standalone {
			return nil, domain.StatusOK()
		}
		var config *[]domain.ConfigProviderSpec
		if candidate != nil {
			config = candidate.Config
		}
		refs := firmware.RepositoryDependencySet(firmware.CollectConfigRepositoryRefs(config), nil)
		return &refs, domain.StatusOK()
	}
	if !creating && stored != nil && domain.DeviceSpecsAreEqual(*stored, *candidate) {
		return nil, domain.StatusOK()
	}
	admission, status := firmware.ValidateFirmwareIntent(ctx, orgId, h.descriptors, h.repositoryService, candidate, firmware.FirmwareStandalone)
	if status.Code != http.StatusOK || !standalone {
		return nil, status
	}
	refs := firmware.RepositoryDependencySet(firmware.CollectConfigRepositoryRefs(candidate.Config), admission.ConcreteRepositoryRefs)
	return &refs, domain.StatusOK()
}

func convertDeviceListParams(params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*devicestore.DeviceListParams, domain.Status) {
	listParams, status := common.PrepareListParams(params.Continue, params.LabelSelector, params.FieldSelector, params.Limit)
	if status != domain.StatusOK() {
		return nil, status
	}
	listParams.AnnotationSelector = annotationSelector
	return &devicestore.DeviceListParams{
		ListParams: *listParams,
		CveID:      params.CveId,
	}, domain.StatusOK()
}

func convertDeviceStageListParams(params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*devicestore.DeviceListParams, domain.Status) {
	storeParams, status := convertDeviceListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return nil, status
	}
	remaining, stages, _ := storeParams.FieldSelector.Partition("status.updateStage")
	if len(stages) == 0 {
		return storeParams, status
	}
	if len(stages) != 1 {
		return nil, domain.StatusBadRequest("status.updateStage requires one equality value")
	}
	requirement := stages[0]
	values := requirement.Values()
	operator := requirement.Operator()
	if ((operator != selection.Equals && operator != selection.DoubleEquals) || len(values) != 1) &&
		(operator != selection.In || len(values) == 0) {
		return nil, domain.StatusBadRequest("status.updateStage requires equality or a nonempty in set")
	}
	selected := make(map[string]struct{}, len(values))
	for _, value := range values {
		stage := value.String()
		if _, ok := domain.ParseUpdateStage(stage); !ok {
			return nil, domain.StatusBadRequest("unsupported status.updateStage value")
		}
		if _, exists := selected[stage]; exists {
			return nil, domain.StatusBadRequest("duplicate status.updateStage value")
		}
		selected[stage] = struct{}{}
		storeParams.UpdateStages = append(storeParams.UpdateStages, stage)
	}
	storeParams.FieldSelector = remaining
	return storeParams, status
}

func (h *DeviceServiceHandler) ListDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*domain.DeviceList, domain.Status) {
	storeParams, status := convertDeviceStageListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return nil, status
	}

	// Check if SummaryOnly is true
	if params.SummaryOnly != nil && *params.SummaryOnly {
		if len(storeParams.UpdateStages) > 0 {
			return nil, domain.StatusBadRequest("status.updateStage is not supported with summaryOnly")
		}
		// Check for unsupported parameters
		if params.Limit != nil || params.Continue != nil {
			return nil, domain.StatusBadRequest("parameters such as 'limit', and 'continue' are not supported when 'summaryOnly' is true")
		}

		result, err := h.deviceStore.Summary(ctx, orgId, storeParams.ListParams)

		switch err {
		case nil:
			// Create an empty DeviceList and set the summary
			emptyList, _ := model.DevicesToApiResource([]model.Device{}, nil, nil)
			emptyList.Summary = result
			return &emptyList, domain.StatusOK()
		default:
			return nil, domain.StatusInternalServerError(err.Error())
		}
	}

	if storeParams.Limit == 0 {
		storeParams.Limit = common.MaxRecordsPerListRequest
	} else if storeParams.Limit > common.MaxRecordsPerListRequest {
		return nil, domain.StatusBadRequest(fmt.Sprintf("limit cannot exceed %d", common.MaxRecordsPerListRequest))
	} else if storeParams.Limit < 0 {
		return nil, domain.StatusBadRequest("limit cannot be negative")
	}

	result, err := h.deviceStore.List(ctx, orgId, *storeParams)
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

func (h *DeviceServiceHandler) ListConnectivityChangedDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, cutoffTime time.Time) (*domain.DeviceList, domain.Status) {
	storeParams, status := convertDeviceListParams(params, nil)
	if status.Code != http.StatusOK {
		return nil, status
	}

	// Check if SummaryOnly is true
	if params.SummaryOnly != nil && *params.SummaryOnly {
		// Check for unsupported parameters
		return nil, domain.StatusBadRequest("summaryOnly is not supported for disconnected devices")
	}

	if params.FieldSelector != nil {
		return nil, domain.StatusBadRequest("fieldSelector is not supported for disconnected devices")
	}

	if params.LabelSelector != nil {
		return nil, domain.StatusBadRequest("labelSelector is not supported for disconnected devices")
	}

	if storeParams.Limit == 0 {
		storeParams.Limit = common.MaxRecordsPerListRequest
	} else if storeParams.Limit > common.MaxRecordsPerListRequest {
		return nil, domain.StatusBadRequest(fmt.Sprintf("limit cannot exceed %d", common.MaxRecordsPerListRequest))
	} else if storeParams.Limit < 0 {
		return nil, domain.StatusBadRequest("limit cannot be negative")
	}

	result, err := h.deviceStore.ListConnectivityChanged(ctx, orgId, storeParams.ListParams, cutoffTime)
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

func (h *DeviceServiceHandler) ListDevicesByServiceCondition(ctx context.Context, orgId uuid.UUID, conditionType string, conditionStatus string, listParams store.ListParams) (*domain.DeviceList, domain.Status) {
	result, err := h.deviceStore.ListDevicesByServiceCondition(ctx, orgId, conditionType, conditionStatus, listParams)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) GetDevice(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, domain.Status) {
	result, err := h.deviceStore.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) ReplaceDevice(ctx context.Context, orgId uuid.UUID, name string, device domain.Device, fieldsToUnset []string, enforceOwnership bool, enforceCapabilities bool) (*domain.Device, domain.Status) {
	if device.Spec != nil && device.Spec.Decommissioning != nil {
		h.log.WithError(flterrors.ErrDecommission).Error("attempt to set decommissioned status when replacing device, or to replace decommissioned device")
		return nil, domain.StatusBadRequest(flterrors.ErrDecommission.Error())
	}

	if errs := device.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if name != *device.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}

	if status := common.ValidateCatalogItemRefs(ctx, orgId, h.catalogStore, device.Spec); status != domain.StatusOK() {
		return nil, status
	}

	publicAPI := contextutil.IsPublicV1Beta1(ctx)
	var callbackStatus domain.Status
	result, before, created, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		creating := m.Device == nil
		if creating {
			repositoryRefs, admitted := h.admitFirmware(ctx, orgId, nil, device.Spec, true, device.Metadata.Owner)
			if admitted.Code != http.StatusOK {
				callbackStatus = admitted
				return common.ApiStatusToErr(admitted)
			}
			m.RepositoryRefs = repositoryRefs
			status := domain.NewDeviceStatus()
			m.Device = &domain.Device{
				ApiVersion: domain.DeviceAPIVersion,
				Kind:       domain.DeviceKind,
				Metadata:   device.Metadata,
				Spec:       device.Spec,
				Status:     &status,
			}
			m.Device.Metadata.Name = lo.ToPtr(name)
			// Intentional: brand-new devices have no LastSeen yet, so USSS leaves
			// summary/applications as Unknown until the agent first reports in.
			_ = common.UpdateServiceSideStatus(ctx, orgId, m.Device, h.fleetStore, h.log)
			return pruneLifecycleOnCurrent(h.log, m.Device)
		}
		current := m.Device
		if err := rejectDecommissionedDevice(current); err != nil {
			return err
		}
		if err := common.CheckResourceVersionConflict(&current.Metadata, &device.Metadata); err != nil {
			return err
		}
		spec := device.Spec
		if publicAPI || !h.firmwareEnabled {
			spec = firmware.PreserveOmittedFirmware(spec, current.Spec)
		} else if err := firmware.ValidateFirmwareReplacement(spec, current.Spec, firmware.DeviceFirmwarePatchPath); err != nil {
			callbackStatus = domain.StatusBadRequest(err.Error())
			return common.ApiStatusToErr(callbackStatus)
		}
		if enforceOwnership && len(lo.FromPtr(current.Metadata.Owner)) != 0 && !domain.DeviceSpecsAreEqual(lo.FromPtr(current.Spec), lo.FromPtr(spec)) {
			return flterrors.ErrUpdatingResourceWithOwnerNotAllowed
		}
		if enforceCapabilities && isPackageModeOsTargetConflict(current, &device) {
			return flterrors.ErrOsTargetNotSupportedOnPackageMode
		}
		owner := current.Metadata.Owner
		if device.Metadata.Owner != nil || lo.Contains(fieldsToUnset, "owner") {
			owner = device.Metadata.Owner
		}
		if spec != nil {
			repositoryRefs, admitted := h.admitFirmware(ctx, orgId, current.Spec, spec, false, owner)
			if admitted.Code != http.StatusOK {
				callbackStatus = admitted
				return common.ApiStatusToErr(admitted)
			}
			m.RepositoryRefs = repositoryRefs
			current.Spec = spec
		}
		if device.Metadata.Labels != nil || lo.Contains(fieldsToUnset, "labels") {
			current.Metadata.Labels = device.Metadata.Labels
		}
		if device.Metadata.Annotations != nil || lo.Contains(fieldsToUnset, "annotations") {
			current.Metadata.Annotations = device.Metadata.Annotations
		}
		current.Metadata.Owner = owner
		_ = common.UpdateServiceSideStatus(ctx, orgId, current, h.fleetStore, h.log)
		return pruneLifecycleOnCurrent(h.log, current)
	}, devicestore.WithTimestamp())
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, created, err)
	if err != nil && callbackStatus.Code != 0 {
		return result, callbackStatus
	}
	return result, common.StoreErrorToApiStatus(err, created, domain.DeviceKind, &name)
}

// ReplaceDeviceSpec is the internal-reconciler counterpart to ReplaceDevice: it overwrites
// Spec and merges setAnnotations/deleteAnnotations into the existing annotation map, without
// requiring the caller's resourceVersion to match. Ownership is re-verified against the
// freshly-loaded device on every retry attempt (not a stale caller-held snapshot), so a
// concurrent owner change is still caught. Labels are never touched.
func (h *DeviceServiceHandler) ReplaceDeviceSpec(ctx context.Context, orgId uuid.UUID, name string, expectedOwner *string, spec domain.DeviceSpec, setAnnotations map[string]string, deleteAnnotations []string, options ...SpecUpdateOptions) (*domain.Device, domain.Status) {
	var held bool
	var oldConditions, newConditions []domain.Condition
	result, before, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		held, oldConditions, newConditions = false, nil, nil
		if err := m.RequireExisting(); err != nil {
			return err
		}
		current := m.Device
		if err := rejectDecommissionedDevice(current); err != nil {
			return err
		}
		if util.DefaultIfNil(current.Metadata.Owner, "") != util.DefaultIfNil(expectedOwner, "") {
			return flterrors.ErrUpdatingResourceWithOwnerNotAllowed
		}
		if h.firmwareEnabled && domain.DeviceRequiresFirmwareHold(current) {
			held = true
			var err error
			oldConditions, newConditions, err = h.holdForFirmware(ctx, orgId, current)
			return err
		}
		if !h.firmwareEnabled {
			spec = *firmware.PreserveOmittedFirmware(&spec, current.Spec)
		}
		for _, option := range options {
			m.FleetDependencyRefs = option.FleetDependencyRefs
		}
		current.Spec = &spec
		ann := util.EnsureMap(lo.FromPtr(current.Metadata.Annotations))
		for k, v := range setAnnotations {
			ann[k] = v
		}
		for _, k := range deleteAnnotations {
			delete(ann, k)
		}
		current.Metadata.Annotations = &ann
		_ = common.UpdateServiceSideStatus(ctx, orgId, current, h.fleetStore, h.log)
		return pruneLifecycleOnCurrent(h.log, current)
	}, devicestore.WithTimestamp())
	if err == nil && held {
		if newConditions != nil {
			h.diffAndEmitConditionEvents(ctx, orgId, result, oldConditions, newConditions)
		}
		return result, firmwareHoldStatus(name)
	}
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

// SetDeviceOwner sets (newOwner non-nil) or clears (newOwner nil) only Owner, re-verified
// against the freshly-loaded device's owner on every retry attempt. Spec/Labels/Annotations
// are never part of the write payload, so this cannot race with heartbeats or clobber a
// concurrently-rendered spec the way a full ReplaceDevice call would.
func (h *DeviceServiceHandler) SetDeviceOwner(ctx context.Context, orgId uuid.UUID, name string, expectedOwner *string, newOwner *string) (*domain.Device, domain.Status) {
	result, before, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		current := m.Device
		if err := rejectDecommissionedDevice(current); err != nil {
			return err
		}
		if util.DefaultIfNil(current.Metadata.Owner, "") != util.DefaultIfNil(expectedOwner, "") {
			return flterrors.ErrUpdatingResourceWithOwnerNotAllowed
		}
		current.Metadata.Owner = newOwner
		return nil
	})
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) UpdateDevice(ctx context.Context, orgId uuid.UUID, name string, device domain.Device, fieldsToUnset []string) (*domain.Device, error) {
	if device.Spec != nil && device.Spec.Decommissioning != nil {
		h.log.WithError(flterrors.ErrDecommission).Error("attempt to set decommissioned status when replacing device, or to replace decommissioned device")
		return nil, flterrors.ErrDecommission
	}

	if errs := device.Validate(); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if name != *device.Metadata.Name {
		return nil, fmt.Errorf("resource name specified in metadata does not match name in path")
	}

	// Ownership is never enforced on UpdateDevice (agent/console trusted path).
	result, before, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		current := m.Device
		if err := rejectDecommissionedDevice(current); err != nil {
			return err
		}
		if device.Spec != nil {
			spec := firmware.PreserveOmittedFirmware(device.Spec, current.Spec)
			owner := current.Metadata.Owner
			if device.Metadata.Owner != nil || lo.Contains(fieldsToUnset, "owner") {
				owner = device.Metadata.Owner
			}
			refs, status := h.admitFirmware(ctx, orgId, current.Spec, spec, false, owner)
			if status.Code != http.StatusOK {
				return common.ApiStatusToErr(status)
			}
			m.RepositoryRefs = refs
			current.Spec = spec
		}
		if device.Metadata.Labels != nil || lo.Contains(fieldsToUnset, "labels") {
			current.Metadata.Labels = device.Metadata.Labels
		}
		if device.Metadata.Annotations != nil || lo.Contains(fieldsToUnset, "annotations") {
			current.Metadata.Annotations = device.Metadata.Annotations
		}
		if device.Metadata.Owner != nil || lo.Contains(fieldsToUnset, "owner") {
			current.Metadata.Owner = device.Metadata.Owner
		}
		_ = common.UpdateServiceSideStatus(ctx, orgId, current, h.fleetStore, h.log)
		return pruneLifecycleOnCurrent(h.log, current)
	}, devicestore.WithTimestamp())
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	return result, err
}

func (h *DeviceServiceHandler) DeleteDevice(ctx context.Context, orgId uuid.UUID, name string) domain.Status {
	_, err := h.deviceStore.Delete(ctx, orgId, name, h.callbackDeviceDeleted)
	return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

// (GET /api/v1/devices/{name}/status)
func (h *DeviceServiceHandler) GetDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, domain.Status) {
	result, err := h.deviceStore.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) GetDeviceLastSeen(ctx context.Context, orgId uuid.UUID, name string) (*domain.DeviceLastSeen, domain.Status) {
	lastSeen, err := h.deviceStore.GetLastSeen(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}

	if lastSeen == nil {
		return nil, domain.StatusNoContent()
	}

	return &domain.DeviceLastSeen{
		LastSeen: *lastSeen,
	}, domain.StatusOK()
}

var errEnrollmentHookTransitionConflict = errors.New("enrollment hook outcome cannot follow the stored condition")

func enrollmentHookConflictStatus() domain.Status {
	status := domain.NewFailureStatus(http.StatusConflict, domain.StatusReasonEnrollmentHookTransitionConflict, errEnrollmentHookTransitionConflict.Error())
	status.Details = &domain.StatusDetails{}
	return status
}

func enrollmentHookConflictStatusWithCondition(condition *domain.Condition) domain.Status {
	status := enrollmentHookConflictStatus()
	status.Details.EnrollmentHooksCondition = condition
	return status
}

func staleStatusVersionStatus(stored *domain.Device) domain.Status {
	status := domain.NewFailureStatus(http.StatusConflict, domain.StatusReasonStaleStatusVersion, flterrors.ErrStaleStatusVersion.Error())
	status.Details = &domain.StatusDetails{}
	if stored != nil && stored.Status != nil {
		status.Details.AgentStatusVersion = stored.Status.AgentStatusVersion
	}
	return status
}

// validateDeviceStatus validates a status write. A supplied firmware status is
// validated by validateChangedFirmwareStatus, only when it differs from the
// stored one, so that unchanged stored evidence is not judged again.
func validateDeviceStatus(d *domain.Device) []error {
	allErrs := append([]error{}, validation.ValidateResourceName(d.Metadata.Name)...)
	if d.Status != nil {
		allErrs = append(allErrs, domain.ValidateUniqueConditionTypes(d.Status.Conditions)...)
		allErrs = append(allErrs, validateAgentStatusFields(d)...)
	}
	return allErrs
}

// validateDeviceStatusAfterPatch validates the result of a status patch. It
// rejects duplicate condition types introduced by the patch while allowing
// unrelated writes when the stored status already contains duplicates.
func validateDeviceStatusAfterPatch(current, patched *domain.Device) []error {
	allErrs := append([]error{}, validation.ValidateResourceName(patched.Metadata.Name)...)
	if patched.Status != nil {
		var currentConditions []domain.Condition
		if current.Status != nil {
			currentConditions = current.Status.Conditions
		}
		allErrs = append(allErrs, domain.ValidateNoNewDuplicateConditionTypes(currentConditions, patched.Status.Conditions)...)
		allErrs = append(allErrs, validateAgentStatusFields(patched)...)
	}
	return allErrs
}

func validateAgentStatusFields(d *domain.Device) []error {
	if d.Status == nil {
		return nil
	}
	var allErrs []error
	if version := d.Status.AgentStatusVersion; version != nil && (*version < 1 || *version > domain.MaxAgentStatusVersion) {
		allErrs = append(allErrs, fmt.Errorf("status.agentStatusVersion must be between 1 and %d", domain.MaxAgentStatusVersion))
	}
	allErrs = append(allErrs, validateEnrollmentHookOutcome(enrollmentHookOutcome(d))...)
	return allErrs
}

func enrollmentHookOutcome(device *domain.Device) *domain.EnrollmentHookOutcome {
	if device == nil || device.Status == nil || device.Status.EnrollmentHooks == nil {
		return nil
	}
	return device.Status.EnrollmentHooks.Outcome
}

func enrollmentHookSnapshot(device *domain.Device) *domain.EnrollmentHookSnapshot {
	if device == nil || device.Status == nil || device.Status.EnrollmentHooks == nil {
		return nil
	}
	return device.Status.EnrollmentHooks.Snapshot
}

func validateEnrollmentHookOutcome(outcome *domain.EnrollmentHookOutcome) []error {
	if outcome == nil {
		return nil
	}
	var errs []error
	switch outcome.Status {
	case domain.EnrollmentHookOutcomeStatusSucceeded, domain.EnrollmentHookOutcomeStatusContinued, domain.EnrollmentHookOutcomeStatusFailed:
	default:
		errs = append(errs, fmt.Errorf("status.enrollmentHooks.outcome.status must be one of %s, %s, or %s",
			domain.EnrollmentHookOutcomeStatusSucceeded, domain.EnrollmentHookOutcomeStatusContinued, domain.EnrollmentHookOutcomeStatusFailed))
	}
	if outcome.ObservedAt.IsZero() {
		errs = append(errs, errors.New("status.enrollmentHooks.outcome.observedAt is required"))
	}
	if outcome.Message != nil && utf8.RuneCountInString(*outcome.Message) > domain.MaxEnrollmentHookOutcomeMessageLength {
		errs = append(errs, fmt.Errorf("status.enrollmentHooks.outcome.message must be at most %d characters", domain.MaxEnrollmentHookOutcomeMessageLength))
	}
	return errs
}

// applyEnrollmentHookOutcome applies an agent-reported hook outcome to the
// service-owned EnrollmentHooks condition. current is the device as stored for
// this write attempt, so a manual override that lands between attempts wins.
// The returned conditions are the full service-owned set.
func applyEnrollmentHookOutcome(current *domain.Device, outcome *domain.EnrollmentHookOutcome) ([]domain.Condition, error) {
	var stored []domain.Condition
	if current != nil && current.Status != nil {
		stored = current.Status.Conditions
	}
	serviceConditions := lo.Filter(append([]domain.Condition(nil), stored...), func(c domain.Condition, _ int) bool {
		return c.Type.IsServiceConditionType()
	})
	if outcome == nil {
		return serviceConditions, nil
	}
	condition := domain.FindStatusCondition(serviceConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	if condition == nil {
		return nil, errEnrollmentHookTransitionConflict
	}
	if serviceOwnedEnrollmentHookState(condition) {
		if manualEnrollmentHookOverride(condition) && enrollmentHookOutcomeMatches(current, outcome) {
			return serviceConditions, nil
		}
		return nil, errEnrollmentHookTransitionConflict
	}
	if terminalEnrollmentHookCondition(condition) {
		if enrollmentHookOutcomeMatches(current, outcome) {
			return serviceConditions, nil
		}
		return nil, errEnrollmentHookTransitionConflict
	}
	if !pendingEnrollmentHookGate(condition) {
		return nil, errEnrollmentHookTransitionConflict
	}
	next := domain.Condition{
		Type:    domain.ConditionTypeDeviceEnrollmentHooks,
		Message: lo.FromPtr(outcome.Message),
	}
	switch outcome.Status {
	case domain.EnrollmentHookOutcomeStatusSucceeded:
		next.Status, next.Reason = domain.ConditionStatusTrue, domain.EnrollmentHooksReasonSucceeded
	case domain.EnrollmentHookOutcomeStatusContinued:
		next.Status, next.Reason = domain.ConditionStatusTrue, domain.EnrollmentHooksReasonContinued
	case domain.EnrollmentHookOutcomeStatusFailed:
		next.Status, next.Reason = domain.ConditionStatusFalse, domain.EnrollmentHooksReasonFailed
	default:
		return nil, errEnrollmentHookTransitionConflict
	}
	domain.SetStatusCondition(&serviceConditions, next)
	return serviceConditions, nil
}

func pendingEnrollmentHookGate(condition *domain.Condition) bool {
	return condition != nil && condition.Status == domain.ConditionStatusFalse && condition.Reason == domain.EnrollmentHooksReasonPending
}

func serviceOwnedEnrollmentHookState(condition *domain.Condition) bool {
	if condition.Status == domain.ConditionStatusFalse && condition.Reason == domain.EnrollmentHooksReasonNotifyPending {
		return true
	}
	return manualEnrollmentHookOverride(condition)
}

func manualEnrollmentHookOverride(condition *domain.Condition) bool {
	return condition != nil && condition.Status == domain.ConditionStatusTrue && condition.Reason == domain.EnrollmentHooksReasonManualOverride
}

func enrollmentHookOutcomeMatches(device *domain.Device, outcome *domain.EnrollmentHookOutcome) bool {
	reported := enrollmentHookOutcome(device)
	return reported != nil && reported.Status == outcome.Status
}

func terminalEnrollmentHookCondition(condition *domain.Condition) bool {
	switch condition.Reason {
	case domain.EnrollmentHooksReasonSucceeded, domain.EnrollmentHooksReasonContinued:
		return condition.Status == domain.ConditionStatusTrue
	case domain.EnrollmentHooksReasonFailed:
		return condition.Status == domain.ConditionStatusFalse
	default:
		return false
	}
}

// firmwareStatusRejection reports a status write that would erase an
// outstanding firmware attempt.
type firmwareStatusRejection struct {
	err    error
	stored *domain.FirmwareStatus
}

func (r firmwareStatusRejection) Error() string { return r.err.Error() }

// validateChangedFirmwareStatus validates the structure of a firmware status
// that a write supplies, and its contents against the retained evidence of the
// releases that produced it, unless it is unchanged from the stored one, which
// was validated when it was stored.
func (h *DeviceServiceHandler) validateChangedFirmwareStatus(ctx context.Context, stored, supplied *domain.FirmwareStatus) domain.Status {
	if !h.firmwareEnabled || supplied == nil || firmware.FirmwareStatusEqual(stored, supplied) {
		return domain.StatusOK()
	}
	if stored != nil && reflect.DeepEqual(supplied.Attempt, stored.Attempt) && reflect.DeepEqual(supplied.Components, stored.Components) {
		readiness := *supplied
		readiness.Attempt, readiness.Components = nil, nil
		supplied = &readiness
	}
	return firmware.ValidateFirmwareStatus(ctx, h.descriptors, supplied)
}

func storedFirmwareStatus(device *domain.Device) *domain.FirmwareStatus {
	if device == nil || device.Status == nil {
		return nil
	}
	return device.Status.Firmware
}

// rejectsAcquisitionReadyReport reports whether a status write from a
// non-device identity attempts to change firmware acquisition readiness.
func (h *DeviceServiceHandler) rejectsAcquisitionReadyReport(stored *domain.Device, supplied *domain.FirmwareStatus, refreshLastSeen bool) bool {
	return h.firmwareEnabled && !refreshLastSeen && reportsAcquisitionReady(supplied) &&
		!firmware.FirmwareStatusEqual(storedFirmwareStatus(stored), supplied)
}

func staleAgentStatusVersion(incoming, stored *domain.Device) bool {
	if incoming == nil || incoming.Status == nil || incoming.Status.AgentStatusVersion == nil {
		return false
	}
	var storedVersion int64
	if stored != nil && stored.Status != nil {
		storedVersion = lo.FromPtr(stored.Status.AgentStatusVersion)
	}
	return *incoming.Status.AgentStatusVersion <= storedVersion
}

func (h *DeviceServiceHandler) ReplaceDeviceStatus(ctx context.Context, orgId uuid.UUID, name string, incomingDevice domain.Device, refreshLastSeen bool) (*domain.Device, domain.Status) {
	if errs := validateDeviceStatus(&incomingDevice); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if incomingDevice.Metadata.Name == nil || *incomingDevice.Metadata.Name == "" {
		return nil, domain.StatusBadRequest("device name is required")
	}
	if name != *incomingDevice.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}
	if incomingDevice.Status == nil {
		return nil, domain.StatusBadRequest("device status is required")
	}
	if !refreshLastSeen {
		// The status version and hook outcome are agent-owned. A caller using
		// the user-facing status API must not advance the agent's sequence or
		// move the enrollment gate.
		incomingDevice.Status.AgentStatusVersion = nil
		if incomingDevice.Status.EnrollmentHooks != nil {
			incomingDevice.Status.EnrollmentHooks.Outcome = nil
		}
	}
	suppliedFirmware := incomingDevice.Status.Firmware

	// UpdateServiceSideStatus() needs to know the latest .metadata.annotations[device-controller/renderedVersion]
	// that the agent does not provide or only have an outdated knowledge of
	originalDevice, err := h.deviceStore.GetWithTimestamp(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}

	// Reject a known stale version before validating firmware. UpdateStatus
	// repeats the comparison against the current row inside the mutation.
	if staleAgentStatusVersion(&incomingDevice, originalDevice) {
		observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonStaleStatusVersion)
		return nil, staleStatusVersionStatus(originalDevice)
	}

	// Only the Device may change firmware acquisition readiness. An unchanged
	// full status write from another identity is allowed, matching the PATCH path.
	if h.rejectsAcquisitionReadyReport(originalDevice, suppliedFirmware, refreshLastSeen) {
		return nil, firmwareStatusWriteError(errFirmwareReadinessNotReportedByDevice)
	}

	if status := h.validateChangedFirmwareStatus(ctx, storedFirmwareStatus(originalDevice), suppliedFirmware); status.Code != http.StatusOK {
		return nil, status
	}

	incomingOutcome := enrollmentHookOutcome(&incomingDevice)
	if _, err := applyEnrollmentHookOutcome(originalDevice, incomingOutcome); err != nil {
		observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonEnrollmentHookTransitionConflict)
		return nil, enrollmentHookConflictStatusWithCondition(enrollmentHooksConditionOf(originalDevice))
	}

	legacyStatusWrite := incomingDevice.Status.AgentStatusVersion == nil
	if legacyStatusWrite {
		h.log.Debugf("device %s/%s status write omitted status.agentStatusVersion", orgId, name)
	}

	if refreshLastSeen {
		if h.agentGate.Acquire(ctx, 1) == nil {
			defer h.agentGate.Release(1)
		}
		incomingDevice.Status.LastSeen = lo.ToPtr(time.Now())
		// Agent status updates are an explicit liveness signal. Persist it immediately
		// because Status.LastSeen is stored outside the status JSON, while rendered
		// device heartbeats are intentionally batched by the healthchecker.
		if err := h.deviceStore.Healthcheck(ctx, orgId, []string{name}); err != nil {
			return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
		}
	}

	deviceToStore := &domain.Device{}
	*deviceToStore = *originalDevice

	incomingHooks := incomingDevice.Status.EnrollmentHooks
	common.KeepDBDeviceStatus(&incomingDevice, deviceToStore)
	deviceToStore.Status = incomingDevice.Status
	_ = common.UpdateServiceSideStatus(ctx, orgId, deviceToStore, h.fleetStore, h.log)

	// The firmware status is decided against the device stored when each write
	// attempt runs: an omitted firmware status keeps the stored one, and a
	// supplied one may not erase an outstanding attempt.
	reported := deviceToStore.Status
	mergeStatus := func(current *domain.Device) (*domain.DeviceStatus, error) {
		status := *reported
		status.EnrollmentHooks = incomingHooks
		storedStatus := lo.FromPtr(current.Status)
		common.KeepDBEnrollmentStatus(&status, &storedStatus)
		stored := storedFirmwareStatus(current)
		if !h.firmwareEnabled || suppliedFirmware == nil {
			status.Firmware = stored
			return &status, nil
		}
		status.Firmware = suppliedFirmware
		if err := firmware.CheckFirmwareAttemptRetained(stored, status.Firmware); err != nil {
			return nil, firmwareStatusRejection{err: err, stored: stored}
		}
		return &status, nil
	}
	mergeServiceConditions := func(current *domain.Device, _ *domain.DeviceStatus) ([]domain.Condition, error) {
		return applyEnrollmentHookOutcome(current, incomingOutcome)
	}

	updateOpts := []devicestore.UpdateStatusOption{devicestore.WithStatusMerge(mergeStatus)}
	if incomingOutcome != nil {
		updateOpts = append(updateOpts, devicestore.WithServiceConditions(mergeServiceConditions))
	}
	result, before, eventPersisted, err := h.writeStatusWithUpdateEvent(ctx, orgId, name, func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
		return h.deviceStore.UpdateStatus(txCtx, orgId, deviceToStore, originalDevice, updateOpts...)
	})
	if eventPersisted {
		ctx = context.WithValue(ctx, updateEventPersistedKey{}, true)
	}
	if errors.Is(err, flterrors.ErrStaleStatusVersion) {
		observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonStaleStatusVersion)
		return nil, staleStatusVersionStatus(before)
	}
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	if errors.Is(err, errEnrollmentHookTransitionConflict) {
		observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonEnrollmentHookTransitionConflict)
		return nil, enrollmentHookConflictStatusWithCondition(enrollmentHooksConditionOf(before))
	}
	var rejection firmwareStatusRejection
	if errors.As(err, &rejection) {
		response := domain.StatusBadRequest(rejection.Error())
		if suppliedFirmware != nil && suppliedFirmware.Attempt == nil {
			response.Reason = domain.StatusReasonFirmwareAttemptMissing
			response.Details = &domain.StatusDetails{Firmware: rejection.stored}
		}
		return nil, response
	}
	if err == nil {
		reason := ""
		if legacyStatusWrite {
			reason = agentStatusWriteReasonLegacyNoStatusVersion
		}
		observeAgentStatusWrite(agentStatusWriteResultAccepted, reason)
	}
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) ReplaceServiceOwnedStatus(ctx context.Context, orgId uuid.UUID, name string, device domain.Device) (*domain.Device, domain.Status) {
	if device.Metadata.Name == nil || *device.Metadata.Name == "" {
		return nil, domain.StatusBadRequest("device name is required")
	}
	if name != *device.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}
	if device.Status == nil {
		return nil, domain.StatusBadRequest("device status is required")
	}
	result, _, err := h.deviceStore.ReplaceServiceOwnedStatus(ctx, orgId, &device)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) ClearDeltaPreparingIfCurrent(ctx context.Context, orgID uuid.UUID, name string, generation int64) (bool, domain.Status) {
	matched, err := h.deviceStore.ClearDeltaPreparingIfCurrent(ctx, orgID, name, generation)
	return matched, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) PatchDeviceStatus(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest, refreshLastSeen bool) (*domain.Device, domain.Status) {
	currentObj, err := h.deviceStore.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}

	// Fast-fail validation against the pre-mutate snapshot (400s). The Mutate callback
	// reapplies the patch against the CAS-fresh current on every attempt.
	if status := h.validateDeviceStatusPatch(ctx, currentObj, patch, name, refreshLastSeen); status.Code != http.StatusOK {
		return nil, status
	}

	// An agent status patch is a liveness signal like a full status update:
	// persist last_seen before the summary recompute inside Mutate reads it.
	if refreshLastSeen {
		if h.agentGate.Acquire(ctx, 1) == nil {
			defer h.agentGate.Release(1)
		}
		if err := h.deviceStore.Healthcheck(ctx, orgId, []string{name}); err != nil {
			return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
		}
	}

	var callbackStatus domain.Status
	hookAdapterApplied := false
	result, before, eventPersisted, err := h.writeStatusWithUpdateEvent(ctx, orgId, name, func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
		result, before, _, err := h.deviceStore.Mutate(txCtx, orgId, name, currentObj, func(m *devicestore.DeviceMutation) error {
			if err := m.RequireExisting(); err != nil {
				return err
			}
			if err := rejectDecommissionedDevice(m.Device); err != nil {
				return err
			}
			patched, adapterApplied, err := applyDeviceStatusPatch(txCtx, m.Device, patch, name, refreshLastSeen, h.firmwareEnabled)
			if err != nil {
				callbackStatus = firmwareStatusWriteError(err)
				return err
			}
			if status := h.validateChangedFirmwareStatus(txCtx, storedFirmwareStatus(m.Device), storedFirmwareStatus(patched)); status.Code != http.StatusOK {
				callbackStatus = status
				return common.ApiStatusToErr(status)
			}
			hookAdapterApplied = adapterApplied
			m.Device.Status = patched.Status
			_ = common.UpdateServiceSideStatus(txCtx, orgId, m.Device, h.fleetStore, h.log)
			return nil
		}, devicestore.WithTimestamp())
		return result, before, err
	})
	if eventPersisted {
		ctx = context.WithValue(ctx, updateEventPersistedKey{}, true)
	}
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	if err != nil && callbackStatus.Code != 0 {
		return result, callbackStatus
	}
	if err == nil && hookAdapterApplied {
		h.log.Debugf("device %s/%s status patch applied the enrollment hook outcome adapter", orgId, name)
		observeAgentStatusWrite(agentStatusWriteResultAccepted, agentStatusWriteReasonLegacyStatusPatch)
	}
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) validateDeviceStatusPatch(ctx context.Context, current *domain.Device, patch domain.PatchRequest, name string, refreshLastSeen bool) domain.Status {
	patched, _, err := applyDeviceStatusPatch(ctx, current, patch, name, refreshLastSeen, h.firmwareEnabled)
	if err != nil {
		return firmwareStatusWriteError(err)
	}
	return h.validateChangedFirmwareStatus(ctx, storedFirmwareStatus(current), storedFirmwareStatus(patched))
}

func applyDeviceStatusPatch(ctx context.Context, current *domain.Device, patch domain.PatchRequest, name string, refreshLastSeen bool, firmwareEnabled bool) (*domain.Device, bool, error) {
	// ClassifyFirmwareStatusPatch distinguishes an omitted firmware field from an
	// explicit null or an invalid value before the private JSON patch is applied.
	firmwareOutcome, publicAPI, err := classifyStatusPatchFirmware(ctx, current, patch, firmwareEnabled)
	if err != nil {
		return nil, false, err
	}
	now := time.Now()
	patched := &domain.Device{}
	if err := common.ApplyPrivateJSONPatch(ctx, current, patched, patch, "PrivateDevice"); err != nil {
		return nil, false, err
	}
	if current.Status != nil && patched.Status != nil {
		// Status.LastSeen is tagged json:"-" and does not survive the JSON
		// round-trip inside ApplyJSONPatch. Without restoring it, the caller's
		// UpdateServiceSideStatus sees a nil LastSeen, treats the device as
		// disconnected, and overwrites the summary with Unknown. Agent-originated
		// patches stamp the current time like a full status update does;
		// everything else keeps the stored value.
		if refreshLastSeen {
			patched.Status.LastSeen = lo.ToPtr(now)
		} else {
			patched.Status.LastSeen = current.Status.LastSeen
		}
	}
	if errs := validateDeviceStatusAfterPatch(current, patched); len(errs) > 0 {
		return nil, false, errors.Join(errs...)
	}
	if errs := patched.Validate(); len(errs) > 0 {
		return nil, false, errors.Join(errs...)
	}
	if !reflect.DeepEqual(patched.Metadata, current.Metadata) {
		return nil, false, errors.New("metadata is immutable")
	}
	if current.ApiVersion != patched.ApiVersion {
		return nil, false, errors.New("apiVersion is immutable")
	}
	if current.Kind != patched.Kind {
		return nil, false, errors.New("kind is immutable")
	}
	// Compare specs semantically rather than byte-wise: ApplyJSONPatch round-trips the
	// whole device through JSON, and generated union types keep their payload as
	// json.RawMessage. Insignificant byte differences (jsonb spacing from Postgres, Go's
	// HTML escaping) would make reflect.DeepEqual report a spurious mutation.
	if (current.Spec == nil) != (patched.Spec == nil) ||
		!domain.DeviceSpecsAreEqual(lo.FromPtr(current.Spec), lo.FromPtr(patched.Spec)) {
		return nil, false, errors.New("spec is immutable")
	}
	if !reflect.DeepEqual(lo.FromPtr(current.Status).AgentStatusVersion, lo.FromPtr(patched.Status).AgentStatusVersion) {
		return nil, false, errors.New("status.agentStatusVersion is immutable through status patch")
	}
	if !reflect.DeepEqual(enrollmentHookOutcome(current), enrollmentHookOutcome(patched)) {
		return nil, false, errors.New("status.enrollmentHooks.outcome is immutable through status patch")
	}
	if !reflect.DeepEqual(enrollmentHookSnapshot(current), enrollmentHookSnapshot(patched)) {
		return nil, false, errors.New("status.enrollmentHooks.snapshot is immutable through status patch")
	}
	// EnrollmentHooks is service-owned; an agent's allowed transition is applied
	// through the same outcome method as the full status write.
	adapterApplied, err := applyEnrollmentHookStatusPatch(current, patched, now)
	if err != nil {
		return nil, false, err
	}
	// The enrollment credential projection and its revocation condition are service-owned.
	if err := preserveEnrollmentCredentialStatusOnPatch(current, patched, patch, refreshLastSeen); err != nil {
		return nil, false, err
	}
	if publicAPI {
		preservePublicFirmwareStatus(current, patched)
	} else if firmwareEnabled {
		if err := applyFirmwareStatusPatchOutcome(firmwareOutcome, storedFirmwareStatus(current), patched, patch); err != nil {
			return nil, false, err
		}
	} else if patched.Status != nil {
		patched.Status.Firmware = storedFirmwareStatus(current)
	}
	if firmwareEnabled && !refreshLastSeen && reportsAcquisitionReady(storedFirmwareStatus(patched)) &&
		!firmware.FirmwareStatusEqual(storedFirmwareStatus(current), storedFirmwareStatus(patched)) {
		return nil, false, errFirmwareReadinessNotReportedByDevice
	}
	common.NilOutManagedObjectMetaProperties(&patched.Metadata)
	patched.Metadata.ResourceVersion = nil
	return patched, adapterApplied, nil
}

func classifyStatusPatchFirmware(ctx context.Context, current *domain.Device, patch domain.PatchRequest, firmwareEnabled bool) (firmware.FirmwareStatusPatchOutcome, bool, error) {
	if contextutil.IsPublicV1Beta1(ctx) {
		if firmware.FirmwareStatusPatchTargetsFirmware(patch) {
			return firmware.FirmwareStatusOmitted, true, errFirmwareStatusUnsupportedPublic
		}
		return firmware.FirmwareStatusOmitted, true, nil
	}
	if !firmwareEnabled {
		return firmware.FirmwareStatusOmitted, false, nil
	}
	outcome, err := firmware.ClassifyFirmwareStatusPatch(current, patch)
	return outcome, false, err
}

// preservePublicFirmwareStatus keeps the private status the public contract
// cannot express, even when a patch replaces or removes the enclosing status.
func preservePublicFirmwareStatus(current, patched *domain.Device) {
	stored := storedFirmwareStatus(current)
	if stored == nil {
		if patched.Status != nil {
			patched.Status.Firmware = nil
		}
		return
	}
	if patched.Status == nil {
		patched.Status = &domain.DeviceStatus{}
	}
	patched.Status.Firmware = stored
}

// applyFirmwareStatusPatchOutcome keeps the stored firmware status when a
// status patch omits it, and rejects a patch whose firmware status, removed or
// rewritten, would erase an outstanding attempt.
func applyFirmwareStatusPatchOutcome(outcome firmware.FirmwareStatusPatchOutcome, stored *domain.FirmwareStatus, patched *domain.Device, patch domain.PatchRequest) error {
	if (outcome == firmware.FirmwareStatusOmitted || outcome == firmware.FirmwareStatusRemoved) && patched.Status == nil && stored != nil {
		return errors.New("status cannot be removed while firmware status exists")
	}
	switch outcome {
	case firmware.FirmwareStatusOmitted:
		if patched.Status != nil {
			patched.Status.Firmware = stored
		}
		return nil
	case firmware.FirmwareStatusRemoved:
		if err := firmware.CheckFirmwareAttemptRetained(stored, nil); err != nil {
			return err
		}
		if patched.Status != nil {
			patched.Status.Firmware = nil
		}
		return nil
	default:
		reported := storedFirmwareStatus(patched)
		return firmware.CheckFirmwareAttemptRetained(stored, reported)
	}
}

var errEnrollmentHooksStatusPatch = errors.New("EnrollmentHooks condition cannot be modified via status patch; use the dedicated enrollment hook override endpoint")

// applyEnrollmentHookStatusPatch converts the condition transition a 1.4 agent
// reports into the typed outcome the full status write uses. It reports whether
// the adapter applied an outcome.
func applyEnrollmentHookStatusPatch(current, patched *domain.Device, observedAt time.Time) (bool, error) {
	before := enrollmentHooksConditionOf(current)
	after := enrollmentHooksConditionOf(patched)
	if reflect.DeepEqual(before, after) {
		return false, nil
	}
	outcome := enrollmentHookPatchOutcome(after, observedAt)
	if outcome == nil || !pendingEnrollmentHookGate(before) {
		return false, errEnrollmentHooksStatusPatch
	}
	serviceConditions, err := applyEnrollmentHookOutcome(current, outcome)
	if err != nil {
		return false, errEnrollmentHooksStatusPatch
	}
	condition := domain.FindStatusCondition(serviceConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	if condition == nil {
		return false, errEnrollmentHooksStatusPatch
	}
	replaceStatusCondition(&patched.Status.Conditions, *condition)
	if patched.Status.EnrollmentHooks == nil {
		patched.Status.EnrollmentHooks = &domain.DeviceEnrollmentHooksStatus{}
	}
	if patched.Status.EnrollmentHooks.Snapshot == nil && current.Status != nil && current.Status.EnrollmentHooks != nil {
		patched.Status.EnrollmentHooks.Snapshot = current.Status.EnrollmentHooks.Snapshot
	}
	patched.Status.EnrollmentHooks.Outcome = outcome
	return true, nil
}

func enrollmentHooksConditionOf(device *domain.Device) *domain.Condition {
	if device == nil || device.Status == nil {
		return nil
	}
	return domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
}

// enrollmentHookPatchOutcome maps the terminal condition a 1.4 patch reports to
// the typed outcome. A non-terminal or unknown condition has no mapping.
func enrollmentHookPatchOutcome(condition *domain.Condition, observedAt time.Time) *domain.EnrollmentHookOutcome {
	if condition == nil {
		return nil
	}
	var status domain.EnrollmentHookOutcomeStatus
	switch {
	case condition.Status == domain.ConditionStatusTrue && condition.Reason == domain.EnrollmentHooksReasonSucceeded:
		status = domain.EnrollmentHookOutcomeStatusSucceeded
	case condition.Status == domain.ConditionStatusTrue && condition.Reason == domain.EnrollmentHooksReasonContinued:
		status = domain.EnrollmentHookOutcomeStatusContinued
	case condition.Status == domain.ConditionStatusFalse && condition.Reason == domain.EnrollmentHooksReasonFailed:
		status = domain.EnrollmentHookOutcomeStatusFailed
	default:
		return nil
	}
	outcome := &domain.EnrollmentHookOutcome{Status: status, ObservedAt: observedAt}
	if condition.Message != "" {
		outcome.Message = lo.ToPtr(boundEnrollmentHookOutcomeMessage(condition.Message))
	}
	return outcome
}

// boundEnrollmentHookOutcomeMessage keeps a 1.4 agent's condition message
// within the bound the outcome validator enforces, so a stored outcome cannot
// block later status writes. New agents already apply the same bound.
func boundEnrollmentHookOutcomeMessage(message string) string {
	if utf8.RuneCountInString(message) <= domain.MaxEnrollmentHookOutcomeMessageLength {
		return message
	}
	return string([]rune(message)[:domain.MaxEnrollmentHookOutcomeMessageLength])
}

func replaceStatusCondition(conditions *[]domain.Condition, replacement domain.Condition) {
	for index := range *conditions {
		if (*conditions)[index].Type == replacement.Type {
			(*conditions)[index] = replacement
			return
		}
	}
	*conditions = append(*conditions, replacement)
}

func preserveEnrollmentCredentialStatusOnPatch(current, patched *domain.Device, patch domain.PatchRequest, agent bool) error {
	projection := func(device *domain.Device) (*domain.DeviceEnrollmentCredentialStatus, []domain.Condition) {
		if device == nil || device.Status == nil {
			return nil, nil
		}
		var conditions []domain.Condition
		for _, condition := range device.Status.Conditions {
			if condition.Type == domain.ConditionTypeDeviceEnrollmentCredentialRevoked {
				conditions = append(conditions, condition)
			}
		}
		return device.Status.EnrollmentCredential, conditions
	}
	before, beforeConditions := projection(current)
	after, afterConditions := projection(patched)
	if !reflect.DeepEqual(before, after) {
		return errors.New("enrollmentCredential cannot be modified via status patch")
	}
	if slices.EqualFunc(beforeConditions, afterConditions, func(before, after domain.Condition) bool {
		if !before.LastTransitionTime.Equal(after.LastTransitionTime) {
			return false
		}
		before.LastTransitionTime = after.LastTransitionTime
		return reflect.DeepEqual(before, after)
	}) {
		return nil
	}
	// Agents replace the full array with the conditions they report. Restore
	// the stored revocation condition when that replacement omits it.
	if agent && patched.Status != nil && len(afterConditions) == 0 {
		for _, op := range patch {
			if op.Op == domain.PatchOpReplace && op.Path == "/status/conditions" {
				patched.Status.Conditions = append(patched.Status.Conditions, beforeConditions...)
				return nil
			}
		}
	}
	return errors.New("EnrollmentCredentialRevoked condition cannot be modified via status patch")
}

func (h *DeviceServiceHandler) GetRenderedDevice(ctx context.Context, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams) (*domain.Device, domain.Status) {
	device, _, status := h.getRenderedDevice(ctx, orgId, name, params, false)
	return device, status
}

func (h *DeviceServiceHandler) GetRenderedDeviceWithFirmwarePolicyCheck(ctx context.Context, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams) (*domain.Device, bool, domain.Status) {
	return h.getRenderedDevice(ctx, orgId, name, params, true)
}

func (h *DeviceServiceHandler) getRenderedDevice(ctx context.Context, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams, checkFirmwarePolicy bool) (*domain.Device, bool, domain.Status) {
	var (
		kvRenderedVersion       string
		kvSpecUpdated           bool
		err                     error
		isAgent                 bool
		consoleNotification     bool
		logsNotification        bool
		processedAwaitReconnect bool
	)

	if _, isAgent = ctx.Value(consts.AgentCtxKey).(string); isAgent {
		if err := healthchecker.HealthChecks.Instance().Add(ctx, orgId, name); err != nil {
			h.log.WithError(err).Errorf("failed to add healthcheck to device %s", name)
			return nil, false, domain.StatusInternalServerError(fmt.Sprintf("failed to add healthcheck to device %s: %v", name, err))
		}

		// Process awaiting reconnect annotation if present and KV store contains the awaiting reconnection key
		processedAwaitReconnect = h.processAwaitingReconnectIfNeeded(ctx, orgId, name, params.KnownRenderedVersion)
	}

	if params.KnownRenderedVersion != nil && !processedAwaitReconnect {
		n, gotNotification, err := rendered.Bus.Instance().WaitForNotification(ctx, orgId, name, *params.KnownRenderedVersion)
		if err != nil {
			h.log.Errorf("GetRenderedDevice %s/%s: failed to wait for notification: %v", orgId, name, err)
			return nil, false, domain.StatusInternalServerError(fmt.Sprintf("failed to wait for notification: %v", err))
		}
		if !gotNotification {
			// Idle long-polls normally return 204 without a store read. When the
			// agent asks for the firmware-policy signal, perform that one load
			// here so the transport does not need a follow-up GetDevice.
			if !checkFirmwarePolicy {
				return nil, false, domain.StatusNoContent()
			}
			result, err := h.loadRenderedDevice(ctx, orgId, name)
			if err != nil {
				return h.firmwarePolicyWhenRenderedUnavailable(ctx, orgId, name, err)
			}
			return nil, h.deviceRequiresFirmwarePolicy(result), domain.StatusNoContent()
		}
		switch n.Type {
		case rendered.NotificationTypeSpecUpdated:
			kvSpecUpdated = true
			kvRenderedVersion = n.RenderedVersion
		case rendered.NotificationTypeConsole:
			consoleNotification = isAgent
		case rendered.NotificationTypeDeviceLogs:
			logsNotification = isAgent
		}
	}
	// When processedAwaitReconnect we skip WaitForNotification and return the current device (200)
	// so the agent sees the updated state and re-pushes its status.

	if isAgent {
		if h.agentGate.Acquire(ctx, 1) == nil {
			defer h.agentGate.Release(1)
		}
	}

	result, err := h.loadRenderedDevice(ctx, orgId, name)
	if err != nil {
		if checkFirmwarePolicy {
			return h.firmwarePolicyWhenRenderedUnavailable(ctx, orgId, name, err)
		}
		return nil, false, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	policyRequired := checkFirmwarePolicy && h.deviceRequiresFirmwarePolicy(result)
	if domain.IsDeviceEnrollmentHooksGated(result) {
		reason := ""
		if cond := domain.FindStatusCondition(result.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks); cond != nil {
			reason = cond.Reason
		}
		return nil, policyRequired, domain.StatusConflict(fmt.Sprintf("device is gated by enrollment hooks (reason: %s)", reason))
	}
	// GetRendered composes non-rendered fields from the current desired spec. Do
	// not expose those staged fields to the agent while a Fleet rollout or an
	// agent-capability gate is holding the rendered write.
	if domain.DeviceHasPendingFleetRenderHold(result) || domain.DeviceHasPendingOneTimeWindowsRenderHold(result) {
		if consoleNotification {
			consoleResponse := renderedConsoleOnlyResponse(result)
			h.clearConsoleNotification(ctx, orgId, name)
			// Keep the response at 200 for compatibility with agents predating the
			// console-only response code. Those agents deliver every 200 response to
			// their console watcher, while newer agents use the marker to route this
			// response away from the regular spec watcher. The response contains no
			// staged fields from the held spec; its policy is from the last admitted
			// render.
			return consoleResponse, policyRequired, domain.StatusOK()
		}
		if logsNotification {
			logsResponse := renderedLogSessionOnlyResponse(result)
			h.clearDeviceLogsNotification(ctx, orgId, name)
			return logsResponse, policyRequired, domain.StatusOK()
		}
		return nil, policyRequired, domain.StatusNoContent()
	}
	newVersion := result.Version()
	if kvSpecUpdated && newVersion != "" && kvRenderedVersion != newVersion {
		// If the rendered version in the KV store is different from the one we just fetched,
		// we set the new version in the KV store. An empty kvRenderedVersion means the key is
		// missing (e.g. the KV store was restarted without persistence); it must be restored
		// too, otherwise every long-poll returns immediately with the full rendered device.
		if err = rendered.Bus.Instance().StoreAndNotify(ctx, orgId, name, newVersion); err != nil {
			h.log.Errorf("GetRenderedDevice %s/%s: failed to set rendered version in kvstore: %v", orgId, name, err)
		}
	}
	// Use the published resources so per-request filtering keeps the same spec identity.
	if err := setDeliveredSpecHash(result); err != nil {
		return nil, policyRequired, domain.StatusInternalServerError("failed to hash rendered configuration resources")
	}
	h.filterRenderedHTTPResources(ctx, orgId, name, result, consoleNotification)
	if consoleNotification {
		// The current rendered spec is safe to return here because no render is
		// being held. Mark it so newer agents route the console session to their
		// console-only watcher while older agents continue consuming the full
		// response through the regular watcher.
		consoleResponse := renderedConsoleNotificationResponse(result)
		h.clearConsoleNotification(ctx, orgId, name)
		return consoleResponse, policyRequired, domain.StatusOK()
	}
	if logsNotification {
		// The marker routes the response to the agent's log session watcher
		// instead of its spec watcher, so waking the long poll for a log
		// session never looks like a new rendered version to reconcile.
		logsResponse := renderedLogsNotificationResponse(result)
		h.clearDeviceLogsNotification(ctx, orgId, name)
		return logsResponse, policyRequired, domain.StatusOK()
	}
	return result, policyRequired, domain.StatusOK()
}

func (h *DeviceServiceHandler) loadRenderedDevice(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	result, err := h.deviceStore.GetRendered(ctx, orgId, name, nil, h.agentEndpoint)
	if err != nil {
		h.log.Errorf("GetRenderedDevice %s/%s: failed to get rendered device: %v", orgId, name, err)
		return nil, err
	}
	return result, nil
}

// firmwarePolicyWhenRenderedUnavailable handles policy-check requests when
// GetRendered cannot return a body. Firmware hold before the first render leaves
// no renderedVersion annotation; ErrNoRenderedVersion must still surface stored
// desired firmware so the agent can start its private policy receiver. The
// response stays empty and does not write a rendered version or release the hold.
func (h *DeviceServiceHandler) firmwarePolicyWhenRenderedUnavailable(ctx context.Context, orgId uuid.UUID, name string, renderErr error) (*domain.Device, bool, domain.Status) {
	if !errors.Is(renderErr, flterrors.ErrNoRenderedVersion) {
		return nil, false, common.StoreErrorToApiStatus(renderErr, false, domain.DeviceKind, &name)
	}
	current, err := h.deviceStore.Get(ctx, orgId, name)
	if err != nil {
		h.log.Errorf("GetRenderedDevice %s/%s: failed to read desired firmware for policy check: %v", orgId, name, err)
		return nil, false, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	return nil, h.deviceRequiresFirmwarePolicy(current), domain.StatusNoContent()
}

// deviceRequiresFirmwarePolicy reports whether stored desired firmware should
// start the agent's private policy receiver. Decommissioning devices are excluded.
func (h *DeviceServiceHandler) deviceRequiresFirmwarePolicy(device *domain.Device) bool {
	return h.firmwareEnabled && device != nil && device.Spec != nil && device.Spec.Decommissioning == nil && device.Spec.Firmware != nil
}

func renderedConsoleNotificationResponse(device *domain.Device) *domain.Device {
	response := *device
	annotations := util.EnsureMap(maps.Clone(lo.FromPtr(device.Metadata.Annotations)))
	annotations[domain.DeviceAnnotationRenderedConsoleOnly] = "true"
	response.Metadata.Annotations = &annotations
	return &response
}

func (h *DeviceServiceHandler) clearConsoleNotification(ctx context.Context, orgId uuid.UUID, name string) {
	if err := rendered.Bus.Instance().ClearConsoleNotification(ctx, orgId, name); err != nil {
		h.log.Warnf("GetRenderedDevice %s/%s: failed to clear console notification: %v", orgId, name, err)
	}
}

// renderedConsoleOnlyResponse lets the agent reconcile console sessions while
// a fleet render is held without exposing any fields from the staged fleet spec.
func renderedConsoleOnlyResponse(device *domain.Device) *domain.Device {
	annotations := map[string]string{domain.DeviceAnnotationRenderedConsoleOnly: "true"}
	var consoles *[]domain.DeviceConsole
	var updatePolicy *domain.DeviceUpdatePolicySpec
	if device != nil && device.Spec != nil && device.Spec.Consoles != nil {
		copy := append([]domain.DeviceConsole(nil), (*device.Spec.Consoles)...)
		consoles = &copy
	}
	if device != nil && device.Spec != nil {
		updatePolicy = device.Spec.UpdatePolicy
	}
	var name *string
	if device != nil {
		name = device.Metadata.Name
	}
	return &domain.Device{
		ApiVersion: domain.DeviceAPIVersion,
		Kind:       domain.DeviceKind,
		Metadata: domain.ObjectMeta{
			Name:        name,
			Annotations: &annotations,
		},
		Spec: &domain.DeviceSpec{Consoles: consoles, UpdatePolicy: updatePolicy},
	}
}

func renderedLogsNotificationResponse(device *domain.Device) *domain.Device {
	response := *device
	annotations := util.EnsureMap(maps.Clone(lo.FromPtr(device.Metadata.Annotations)))
	annotations[domain.DeviceAnnotationRenderedLogsOnly] = "true"
	response.Metadata.Annotations = &annotations
	return &response
}

func (h *DeviceServiceHandler) clearDeviceLogsNotification(ctx context.Context, orgId uuid.UUID, name string) {
	if err := rendered.Bus.Instance().ClearDeviceLogsNotification(ctx, orgId, name); err != nil {
		h.log.Warnf("GetRenderedDevice %s/%s: failed to clear device log notification: %v", orgId, name, err)
	}
}

// renderedLogSessionOnlyResponse lets the agent answer log sessions while a
// fleet render is held without exposing any field of the staged fleet spec.
func renderedLogSessionOnlyResponse(device *domain.Device) *domain.Device {
	annotations := map[string]string{domain.DeviceAnnotationRenderedLogsOnly: "true"}
	var sessions *[]domain.DeviceLogSession
	if device != nil && device.Spec != nil && device.Spec.LogSessions != nil {
		copied := append([]domain.DeviceLogSession(nil), (*device.Spec.LogSessions)...)
		sessions = &copied
	}
	var name *string
	if device != nil {
		name = device.Metadata.Name
	}
	return &domain.Device{
		ApiVersion: domain.DeviceAPIVersion,
		Kind:       domain.DeviceKind,
		Metadata: domain.ObjectMeta{
			Name:        name,
			Annotations: &annotations,
		},
		Spec: &domain.DeviceSpec{LogSessions: sessions},
	}
}

// Only metadata.labels and spec can be patched. If we try to patch other fields, HTTP 400 Bad Request is returned.
func (h *DeviceServiceHandler) PatchDevice(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest, enforceOwnership bool, enforceCapabilities bool) (*domain.Device, domain.Status) {
	if errs := common.ValidateAuthoredConfigPatch(patch, false); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	currentObj, err := h.deviceStore.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}

	// Fast-fail validation against the pre-mutate snapshot (400s). The Mutate callback reapplies
	// the patch against the CAS-fresh current on every attempt so ownership/spec checks stay correct.
	if status := h.validateDevicePatch(ctx, orgId, currentObj, patch, name); status.Code != http.StatusOK {
		return nil, status
	}
	mutateOptions := []devicestore.MutateOption{devicestore.WithTimestamp()}
	if explicitRemovals, ok := managedLabelMapReplacement(patch); ok {
		mutateOptions = append(mutateOptions, devicestore.WithManagedLabelMapReplacement(explicitRemovals))
	}

	var callbackStatus domain.Status
	result, before, _, err := h.deviceStore.Mutate(ctx, orgId, name, currentObj, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		current := m.Device
		if err := rejectDecommissionedDevice(current); err != nil {
			return err
		}
		patched, err := applyDevicePatch(ctx, current, patch, name)
		if err != nil {
			callbackStatus = domain.StatusBadRequest(err.Error())
			return err
		}
		if status := common.ValidateCatalogItemRefs(ctx, orgId, h.catalogStore, patched.Spec); status != domain.StatusOK() {
			callbackStatus = status
			return common.ApiStatusToErr(status)
		}
		if enforceOwnership && len(lo.FromPtr(current.Metadata.Owner)) != 0 && !domain.DeviceSpecsAreEqual(lo.FromPtr(current.Spec), lo.FromPtr(patched.Spec)) {
			return flterrors.ErrUpdatingResourceWithOwnerNotAllowed
		}
		if enforceCapabilities && isPackageModeOsTargetConflict(current, patched) {
			return flterrors.ErrOsTargetNotSupportedOnPackageMode
		}
		repositoryRefs, admitted := h.admitFirmware(ctx, orgId, current.Spec, patched.Spec, false, current.Metadata.Owner)
		if admitted.Code != http.StatusOK {
			callbackStatus = admitted
			return common.ApiStatusToErr(admitted)
		}
		m.RepositoryRefs = repositoryRefs

		current.Spec = patched.Spec
		current.Metadata.Labels = patched.Metadata.Labels
		if patched.Status != nil {
			current.Status = patched.Status
		}
		_ = common.UpdateServiceSideStatus(ctx, orgId, current, h.fleetStore, h.log)
		return pruneLifecycleOnCurrent(h.log, current)
	}, mutateOptions...)
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	if err != nil && callbackStatus.Code != 0 {
		return result, callbackStatus
	}
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) validateDevicePatch(ctx context.Context, orgId uuid.UUID, current *domain.Device, patch domain.PatchRequest, name string) domain.Status {
	patched, err := applyDevicePatch(ctx, current, patch, name)
	if err != nil {
		return domain.StatusBadRequest(err.Error())
	}
	if status := common.ValidateCatalogItemRefs(ctx, orgId, h.catalogStore, patched.Spec); status != domain.StatusOK() {
		return status
	}
	_, status := h.admitFirmware(ctx, orgId, current.Spec, patched.Spec, false, current.Metadata.Owner)
	return status
}

func (h *DeviceServiceHandler) FlagDevicesForRevokedEnrollmentCredential(ctx context.Context, orgId uuid.UUID, credentialName string, limit int) (int64, domain.Status) {
	count, err := h.deviceStore.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credentialName, limit)
	if err != nil {
		return 0, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &credentialName)
	}
	return count, domain.StatusOK()
}

func applyDevicePatch(ctx context.Context, current *domain.Device, patch domain.PatchRequest, name string) (*domain.Device, error) {
	raw, err := jsonpatch.ApplyToJSON(current, patch)
	if err != nil {
		return nil, err
	}
	publicAPI := contextutil.IsPublicV1Beta1(ctx)
	if !publicAPI {
		if err := firmware.ValidatePatchedFirmwareJSON(raw, firmware.DeviceFirmwarePatchPath); err != nil {
			return nil, err
		}
	}
	patched := &domain.Device{}
	if err := common.DecodePrivatePatchedJSON(ctx, raw, patched, "PrivateDevice"); err != nil {
		return nil, err
	}
	if publicAPI {
		// The public contract cannot express firmware. Discard any value an
		// ancestor patch may have carried and keep the stored intent.
		if patched.Spec != nil {
			patched.Spec.Firmware = nil
		}
		patched.Spec = firmware.PreserveOmittedFirmwareOnPatch(patched.Spec, current.Spec)
	} else if !firmware.FirmwareRemovedByPatch(patch, firmware.DeviceFirmwarePatchPath) {
		// Only an explicit removal withdraws the firmware; any other patch that
		// leaves it absent keeps the stored firmware.
		patched.Spec = firmware.PreserveOmittedFirmwareOnPatch(patched.Spec, current.Spec)
	}
	if current.Status != nil && patched.Status != nil {
		patched.Status.LastSeen = current.Status.LastSeen
		patched.Status.SystemInfo.AdditionalProperties = current.Status.SystemInfo.AdditionalProperties
	}
	if errs := patched.Validate(); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if errs := current.ValidateUpdate(patched); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if patched.Spec != nil && patched.Spec.Decommissioning != nil {
		return nil, errors.New("spec.decommissioning cannot be changed via patch request")
	}
	common.NilOutManagedObjectMetaProperties(&patched.Metadata)
	patched.Metadata.ResourceVersion = nil
	return patched, nil
}

func managedLabelMapReplacement(patch domain.PatchRequest) ([]string, bool) {
	hasReplacement := false
	var explicitRemovals []string
	for _, operation := range patch {
		switch {
		case operation.Path == "/metadata/labels" && operation.Op == "remove":
			// A whole-map removal is an explicit clear request. Leave managed keys absent
			// so the store guard rejects clearing them.
			return nil, false
		case operation.Path == "/metadata/labels" && (operation.Op == "add" || operation.Op == "replace"):
			hasReplacement = true
		case operation.Op == "remove" && strings.HasPrefix(operation.Path, "/metadata/labels/"):
			explicitRemovals = append(explicitRemovals, operation.Path)
		}
	}
	return explicitRemovals, hasReplacement
}

func (h *DeviceServiceHandler) SetOutOfDate(ctx context.Context, orgId uuid.UUID, owner string) error {
	return h.deviceStore.SetOutOfDate(ctx, orgId, owner)
}

func (h *DeviceServiceHandler) UpdateServerSideDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) error {
	device, err := h.deviceStore.GetWithTimestamp(ctx, orgId, name)
	if err != nil {
		return err
	}
	previous := snapshotDeviceForStatusUpdate(device)
	if changed := common.UpdateServiceSideStatus(ctx, orgId, device, h.fleetStore, h.log); changed {
		clearAgentStatusVersion(device)
		result, before, eventPersisted, err := h.writeStatusWithUpdateEvent(ctx, orgId, name, func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
			return h.deviceStore.UpdateStatus(txCtx, orgId, device, previous, devicestore.WithStatusMerge(func(current *domain.Device) (*domain.DeviceStatus, error) {
				fresh := snapshotDeviceForStatusUpdate(current)
				common.UpdateServiceSideStatus(txCtx, orgId, fresh, h.fleetStore, h.log)
				return fresh.Status, nil
			}))
		})
		if eventPersisted {
			ctx = context.WithValue(ctx, updateEventPersistedKey{}, true)
		}
		h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
		if err != nil {
			h.log.WithError(err).Errorf("failed to update status for device %s/%s", orgId, name)
			return err
		}
	}
	return nil
}

func (h *DeviceServiceHandler) ForceUpdateServerSideDeviceStatus(ctx context.Context, orgId uuid.UUID, name string) error {
	device, err := h.deviceStore.GetWithTimestamp(ctx, orgId, name)
	if err != nil {
		return err
	}
	previous := snapshotDeviceForStatusUpdate(device)
	common.UpdateServiceSideStatus(ctx, orgId, device, h.fleetStore, h.log)
	clearAgentStatusVersion(device)
	result, before, eventPersisted, err := h.writeStatusWithUpdateEvent(ctx, orgId, name, func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
		return h.deviceStore.UpdateStatus(txCtx, orgId, device, previous, devicestore.WithStatusMerge(func(current *domain.Device) (*domain.DeviceStatus, error) {
			fresh := snapshotDeviceForStatusUpdate(current)
			common.UpdateServiceSideStatus(txCtx, orgId, fresh, h.fleetStore, h.log)
			return fresh.Status, nil
		}))
	})
	if eventPersisted {
		ctx = context.WithValue(ctx, updateEventPersistedKey{}, true)
	}
	h.callEventCallback(ctx, h.callbackDeviceUpdated, orgId, name, before, result, false, err)
	if err != nil {
		h.log.WithError(err).Errorf("failed to update status for device %s/%s", orgId, name)
		return err
	}
	return nil
}

// clearAgentStatusVersion marks a service-side status write as not an agent
// report: the store preserves the stored agent version instead of comparing it
// with itself.
func clearAgentStatusVersion(device *domain.Device) {
	if device != nil && device.Status != nil {
		device.Status.AgentStatusVersion = nil
	}
}

// snapshotDeviceForStatusUpdate deep-copies metadata maps and status so later
// in-place mutations (annotations, conditions, USSS) do not alter event baselines.
func snapshotDeviceForStatusUpdate(device *domain.Device) *domain.Device {
	if device == nil {
		return nil
	}
	previous := *device
	if device.Metadata.Annotations != nil {
		ann := maps.Clone(*device.Metadata.Annotations)
		previous.Metadata.Annotations = &ann
	}
	if device.Metadata.Labels != nil {
		labels := maps.Clone(*device.Metadata.Labels)
		previous.Metadata.Labels = &labels
	}
	if device.Status != nil {
		status := *device.Status
		if device.Status.Conditions != nil {
			status.Conditions = append([]domain.Condition(nil), device.Status.Conditions...)
		}
		// LastSeen is a pointer; copy the value so later writes to Status.LastSeen
		// on the live device do not mutate the event baseline snapshot.
		if device.Status.LastSeen != nil {
			ls := *device.Status.LastSeen
			status.LastSeen = &ls
		}
		previous.Status = &status
	}
	return &previous
}

func (h *DeviceServiceHandler) DecommissionDevice(ctx context.Context, orgId uuid.UUID, name string, decom domain.DeviceDecommission) (*domain.Device, domain.Status) {
	result, before, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		// Product rule: refuse a second decommission without emitting a success event.
		// Map ErrDecommission → ErrResourceVersionConflict to preserve the historical API.
		if err := rejectDecommissionedDevice(m.Device); err != nil {
			return flterrors.ErrResourceVersionConflict
		}
		applyDeviceDecommission(m.Device, decom)
		// Former store DecommissionDevice did not bump generation; keep that contract.
		m.PreserveGeneration = true
		return nil
	}, devicestore.WithDecommissionManagedLabelCleanup())
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	h.callEventCallback(ctx, h.callbackDeviceDecommission, orgId, name, before, result, false, nil)
	return result, common.StoreErrorToApiStatus(nil, false, domain.DeviceKind, &name)
}

// applyDeviceDecommission sets Spec.Decommissioning, Lifecycle Decommissioning, and clears Owner/Labels.
func applyDeviceDecommission(device *domain.Device, decom domain.DeviceDecommission) {
	spec := domain.DeviceSpec{}
	if device.Spec != nil {
		spec = *device.Spec
	}
	spec.Decommissioning = &decom
	device.Spec = &spec

	status := domain.NewDeviceStatus()
	if device.Status != nil {
		status = *device.Status
	}
	status.Lifecycle.Status = domain.DeviceLifecycleStatusDecommissioning
	device.Status = &status

	device.Metadata.Owner = nil
	// Clearing labels deletes their device_labels rows through the store trigger.
	device.Metadata.Labels = nil
	if annotations := lo.FromPtr(device.Metadata.Annotations); annotations != nil {
		delete(annotations, domain.DeviceAnnotationManagedLabels)
		if len(annotations) == 0 {
			device.Metadata.Annotations = nil
		}
	}
}

func (h *DeviceServiceHandler) UpdateDeviceAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string, options ...AnnotationUpdateOptions) domain.Status {
	var opts []devicestore.UpdateAnnotationsOption
	for _, option := range options {
		if option.Merge != nil {
			opts = append(opts, devicestore.WithAnnotationMerge(option.Merge))
		}
	}
	err := h.deviceStore.UpdateAnnotations(ctx, orgId, name, annotations, deleteKeys, opts...)
	return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) UpdateRenderedDevice(ctx context.Context, orgId uuid.UUID, name, renderedConfig, renderedApplications, renderedConfigResources, specHash, osImage string, configFingerprints []domain.DependencySyncConfigRefStatus, forceUpdate bool, osHints *RenderedOSHints, options ...RenderedDeviceOptions) domain.Status {
	specValid := domain.Condition{
		Type:   domain.ConditionTypeDeviceSpecValid,
		Status: domain.ConditionStatusTrue,
		Reason: "Valid",
	}
	capabilityRecheck := slices.ContainsFunc(options, func(option RenderedDeviceOptions) bool { return option.CapabilityRecheck })
	comparePayload := slices.ContainsFunc(options, func(option RenderedDeviceOptions) bool { return option.CompareRenderedPayload })
	definitions := domain.AgentCapabilities()
	var renderedVersion string
	var wrote, held bool
	var blockedMessage string
	updated, previous, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		renderedVersion, blockedMessage, wrote, held = "", "", false, false
		if err := m.RequireExisting(); err != nil {
			return err
		}
		device := m.Device
		if (capabilityRecheck && domain.DeviceHasStagedFleetTemplate(device)) ||
			(comparePayload && domain.DeviceHasPendingFleetRenderHold(device)) {
			return store.ErrMutateSkipWrite
		}
		for _, option := range options {
			if option.ExpectedGeneration != nil && lo.FromPtr(device.Metadata.Generation) != *option.ExpectedGeneration {
				return flterrors.ErrResourceVersionConflict
			}
		}
		configResources, firmwareHeld, err := h.renderDeviceConfigResources(ctx, orgId, name, device, renderedConfigResources)
		if err != nil {
			return err
		}
		held = firmwareHeld
		if held {
			renderedVersion, err = h.holdRenderedFirmware(ctx, orgId, m)
			wrote = err == nil
			return err
		}

		renderedUpdatePolicy, err := cloneRenderedUpdatePolicy(device)
		if err != nil {
			return err
		}
		candidate := &devicestore.DeviceRendered{
			Config:          renderedConfig,
			Applications:    renderedApplications,
			ConfigResources: configResources,
			OsImage:         osImage,
			UpdatePolicy:    renderedUpdatePolicy,
		}
		setRenderedOSHints(candidate, osHints)
		input := gateInput{Device: device, Candidate: candidate, StoredRendered: m.StoredRendered}
		missing, err := missingCapabilities(input, definitions, capabilityGates)
		if err != nil {
			return err
		}
		if missing != "" {
			var changed bool
			blockedMessage, changed = recordCapabilityBlock(device, missing, specHash)
			wrote = common.UpdateServiceSideStatus(ctx, orgId, device, h.fleetStore, h.log) || changed
		} else {
			recovering := device.IsAgentCapabilityBlocked()
			publish, err := shouldPublishRenderedDevice(input, specHash, configFingerprints, recovering || forceUpdate, capabilityRecheck, comparePayload)
			if err != nil {
				return err
			}
			if publish {
				renderedVersion, err = applyRenderedUpdate(m, candidate, specHash, configFingerprints)
				if err != nil {
					return err
				}
			}
			if recovering {
				setRenderedCondition(device, domain.Condition{Type: domain.ConditionTypeDeviceAgentCompatible, Status: domain.ConditionStatusTrue, Reason: "Compatible"})
			}
			changed := setRenderedCondition(device, specValid)
			wrote = common.UpdateServiceSideStatus(ctx, orgId, device, h.fleetStore, h.log) || changed || publish
		}
		if !wrote {
			return store.ErrMutateSkipWrite
		}
		return nil
	}, devicestore.WithStoredRendered())
	if err != nil {
		h.log.Errorf("Failed to update rendered device %s/%s: %v", orgId, name, err)
		return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	if wrote {
		if !held {
			h.callbackDeviceUpdated(ctx, domain.DeviceKind, orgId, name, previous, updated, false, nil)
		}
		h.diffAndEmitConditionEvents(ctx, orgId, updated, serviceConditionsFromDevice(previous), serviceConditionsFromDevice(updated))
	}
	if blockedMessage != "" {
		return domain.NewFailureStatus(http.StatusConflict, unsupportedCapabilitiesReason, blockedMessage)
	}
	if renderedVersion != "" {
		if err := rendered.Bus.Instance().StoreAndNotify(ctx, orgId, name, renderedVersion); err != nil {
			h.log.Errorf("Failed to publish rendered device %s/%s: %v", orgId, name, err)
		}
	}
	if held {
		return firmwareHoldStatus(name)
	}
	return domain.StatusOK()
}

func (h *DeviceServiceHandler) SetDeviceServiceConditions(ctx context.Context, orgId uuid.UUID, name string, conditions []domain.Condition) domain.Status {
	return h.setServiceConditions(ctx, orgId, name, func(device *domain.Device) []domain.Condition {
		if h.firmwareEnabled && domain.DeviceRequiresFirmwareHold(device) {
			merged, _ := common.MergeStatusConditions(conditions, []domain.Condition{firmwareHoldCondition()})
			return merged
		}
		return conditions
	})
}

// setServiceConditions merges into the service conditions of the device the
// conditions that conditionsFor returns for the device loaded on each
// mutation attempt.
func (h *DeviceServiceHandler) setServiceConditions(ctx context.Context, orgId uuid.UUID, name string, conditionsFor func(*domain.Device) []domain.Condition) domain.Status {
	var oldConditions, newConditions []domain.Condition
	result, _, _, err := h.deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		oldConditions, newConditions = nil, nil
		if err := m.RequireExisting(); err != nil {
			return err
		}
		existing := serviceConditionsFromDevice(m.Device)
		merged, changed := common.MergeStatusConditions(existing, conditionsFor(m.Device))
		if !changed {
			return store.ErrMutateSkipWrite
		}
		oldConditions = existing
		newConditions = merged
		replaceServiceConditionsOnDevice(m.Device, merged)
		return nil
	})
	if err != nil {
		return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	if result != nil {
		h.diffAndEmitConditionEvents(ctx, orgId, result, oldConditions, newConditions)
		if enrollmentHooksConditionChanged(oldConditions, newConditions) {
			// Use Load() so unit/integration tests that never Initialize the
			// Bus do not plant an empty singleton that blocks later Initialize.
			if vm := rendered.Bus.Load(); vm != nil {
				if err := vm.NotifyEnrollmentHooks(ctx, orgId, name); err != nil {
					h.log.Errorf("Failed to notify enrollment hooks watchers for device %s/%s: %v", orgId, name, err)
				}
			}
		}
	}
	return domain.StatusOK()
}

// enrollmentHooksConditionChanged reports whether the EnrollmentHooks condition
// reason, status, or message differs between old and new service conditions.
func enrollmentHooksConditionChanged(oldConditions, newConditions []domain.Condition) bool {
	oldCond := domain.FindStatusCondition(oldConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	newCond := domain.FindStatusCondition(newConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	if oldCond == nil && newCond == nil {
		return false
	}
	if oldCond == nil || newCond == nil {
		return true
	}
	return oldCond.Reason != newCond.Reason ||
		oldCond.Status != newCond.Status ||
		oldCond.Message != newCond.Message
}

// serviceConditionsFromDevice returns service-owned conditions from
// Status.Conditions (agent and service conditions are stored separately but
// exposed together by Get).
func serviceConditionsFromDevice(device *domain.Device) []domain.Condition {
	if device == nil || device.Status == nil {
		return nil
	}
	var out []domain.Condition
	for _, c := range device.Status.Conditions {
		if c.Type.IsServiceConditionType() {
			out = append(out, c)
		}
	}
	return out
}

// replaceServiceConditionsOnDevice swaps service-owned conditions on Status while
// preserving agent conditions. NewDeviceFromApiResource routes service types into
// the service_conditions column on persist.
func replaceServiceConditionsOnDevice(device *domain.Device, serviceConds []domain.Condition) {
	if device.Status == nil {
		status := domain.NewDeviceStatus()
		device.Status = &status
	}
	var agent []domain.Condition
	for _, c := range device.Status.Conditions {
		if !c.Type.IsServiceConditionType() {
			agent = append(agent, c)
		}
	}
	device.Status.Conditions = append(agent, serviceConds...)
}

// diffAndEmitConditionEvents compares old and new conditions and emits events for condition changes
func (h *DeviceServiceHandler) diffAndEmitConditionEvents(ctx context.Context, orgId uuid.UUID, device *domain.Device, oldConditions, newConditions []domain.Condition) {
	oldEnrollmentHooksCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	newEnrollmentHooksCondition := domain.FindStatusCondition(newConditions, domain.ConditionTypeDeviceEnrollmentHooks)
	wasEnrollmentHooksGated := oldEnrollmentHooksCondition != nil && oldEnrollmentHooksCondition.Status == domain.ConditionStatusFalse
	isEnrollmentHooksGated := newEnrollmentHooksCondition != nil && newEnrollmentHooksCondition.Status == domain.ConditionStatusFalse
	if wasEnrollmentHooksGated && !isEnrollmentHooksGated {
		updates := &domain.ResourceUpdatedDetails{
			UpdatedFields: []domain.ResourceUpdatedDetailsUpdatedFields{domain.UpdatedFieldEnrollmentHooksCondition},
		}
		event := common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, false, domain.DeviceKind,
			lo.FromPtr(device.Metadata.Name), updates, h.log, lo.FromPtr(device.Metadata.Annotations))
		if event != nil {
			h.events.CreateEvent(ctx, orgId, event)
		}
	}

	// Track condition changes for MultipleOwners
	oldMultipleOwnersCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeDeviceMultipleOwners)
	newMultipleOwnersCondition := domain.FindStatusCondition(newConditions, domain.ConditionTypeDeviceMultipleOwners)

	// Check if MultipleOwners condition changed
	multipleOwnersConditionChanged := common.HasConditionChanged(oldMultipleOwnersCondition, newMultipleOwnersCondition)

	if multipleOwnersConditionChanged {
		createEvent := func(c context.Context, e *domain.Event) { h.events.CreateEvent(c, orgId, e) }
		common.EmitMultipleOwnersEvents(ctx, device, oldMultipleOwnersCondition, newMultipleOwnersCondition,
			createEvent, common.GetDeviceMultipleOwnersDetectedEvent, common.GetDeviceMultipleOwnersResolvedEvent,
			h.log,
		)
	}

	// Track condition changes for SpecValid
	oldSpecValidCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeDeviceSpecValid)
	newSpecValidCondition := domain.FindStatusCondition(newConditions, domain.ConditionTypeDeviceSpecValid)

	// Check if SpecValid condition changed
	specValidConditionChanged := common.HasConditionChanged(oldSpecValidCondition, newSpecValidCondition)

	if specValidConditionChanged {
		createEvent := func(c context.Context, e *domain.Event) { h.events.CreateEvent(c, orgId, e) }
		common.EmitSpecValidEvents(ctx, device, oldSpecValidCondition, newSpecValidCondition,
			createEvent, common.GetDeviceSpecValidEvent, common.GetDeviceSpecInvalidEvent,
			h.log)
	}

	// Track condition changes for EnrollmentHooks
	enrollmentHooksConditionChanged := common.HasConditionChanged(oldEnrollmentHooksCondition, newEnrollmentHooksCondition)

	if enrollmentHooksConditionChanged {
		createEvent := func(c context.Context, e *domain.Event) { h.events.CreateEvent(c, orgId, e) }
		common.EmitEnrollmentHookEvents(ctx, device, oldEnrollmentHooksCondition, newEnrollmentHooksCondition,
			createEvent, h.log)
	}
}

// ReplaceDeviceRepositoryRefsIfCurrent replaces the repository references of
// a standalone device with the complete set computed from spec: its
// configuration repositories plus the artifact and signature repositories of
// its firmware. The set is computed before the store transaction opens; it is
// written only while the device still has the given generation and no owner.
// When the firmware references cannot be known, nothing is written.
func (h *DeviceServiceHandler) ReplaceDeviceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, spec *domain.DeviceSpec) (firmware.RepositoryRefsOutcome, domain.Status) {
	if !h.firmwareEnabled && spec != nil {
		specCopy := *spec
		specCopy.Firmware = nil
		spec = &specCopy
	}
	names, complete, err := firmware.CollectRepositoryDependencies(ctx, h.descriptors, spec, firmware.FirmwareStandalone)
	if err != nil {
		return 0, domain.StatusInternalServerError(fmt.Sprintf("computing repository references of device %q: %v", name, err))
	}
	if !complete {
		return firmware.RepositoryRefsIncomplete, domain.StatusOK()
	}
	applied, err := h.deviceStore.ReplaceRepositoryRefsIfCurrent(ctx, orgId, name, generation, names...)
	if err != nil {
		return 0, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	if !applied {
		return firmware.RepositoryRefsStale, domain.StatusOK()
	}
	return firmware.RepositoryRefsReplaced, domain.StatusOK()
}

func (h *DeviceServiceHandler) GetDeviceRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, domain.Status) {
	result, err := h.deviceStore.GetRepositoryRefs(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
}

func (h *DeviceServiceHandler) CountDevices(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (int64, domain.Status) {
	storeParams, status := convertDeviceListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return 0, status
	}
	result, err := h.deviceStore.Count(ctx, orgId, storeParams.ListParams)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) UnmarkDevicesRolloutSelection(ctx context.Context, orgId uuid.UUID, fleetName string) domain.Status {
	err := h.deviceStore.UnmarkRolloutSelection(ctx, orgId, fleetName)
	return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) MarkDevicesRolloutSelection(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector, limit *int) domain.Status {
	storeParams, status := convertDeviceListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return status
	}
	err := h.deviceStore.MarkRolloutSelection(ctx, orgId, storeParams.ListParams, limit)
	return common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) GetDeviceCompletionCounts(ctx context.Context, orgId uuid.UUID, owner string, templateVersion string, updateTimeout *time.Duration) ([]domain.DeviceCompletionCount, domain.Status) {
	result, err := h.deviceStore.CompletionCounts(ctx, orgId, owner, templateVersion, updateTimeout)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) CountDevicesByLabels(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector, groupBy []string) ([]map[string]any, domain.Status) {
	storeParams, status := convertDeviceListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return nil, status
	}
	result, err := h.deviceStore.CountByLabels(ctx, orgId, storeParams.ListParams, groupBy)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) GetDevicesSummary(ctx context.Context, orgId uuid.UUID, params domain.ListDevicesParams, annotationSelector *selector.AnnotationSelector) (*domain.DevicesSummary, domain.Status) {
	storeParams, status := convertDeviceListParams(params, annotationSelector)
	if status.Code != http.StatusOK {
		return nil, status
	}
	result, err := h.deviceStore.Summary(ctx, orgId, storeParams.ListParams)
	return result, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, nil)
}

func (h *DeviceServiceHandler) UpdateServiceSideDeviceStatus(ctx context.Context, orgId uuid.UUID, device domain.Device) bool {
	anyChanged := common.UpdateServiceSideStatus(ctx, orgId, &device, h.fleetStore, h.log)
	return anyChanged
}

func (h *DeviceServiceHandler) ResumeDevices(ctx context.Context, orgId uuid.UUID, request domain.DeviceResumeRequest) (domain.DeviceResumeResponse, domain.Status) {
	h.log.Infof("ResumeDevices called with label selector: %v, field selector: %v",
		request.LabelSelector, request.FieldSelector)

	// Create list params with both label and field selectors
	listParams, status := common.PrepareListParams(nil, request.LabelSelector, request.FieldSelector, nil)
	if status.Code != http.StatusOK {
		return domain.DeviceResumeResponse{}, status
	}
	// Remove conflictPaused annotation from all matching devices in a single SQL query
	resumedCount, deviceIDs, err := h.deviceStore.RemoveConflictPausedAnnotation(ctx, orgId, lo.FromPtr(listParams))
	if err != nil {
		var se *selector.SelectorError
		switch {
		case selector.AsSelectorError(err, &se):
			return domain.DeviceResumeResponse{}, domain.StatusBadRequest(se.Error())
		default:
			return domain.DeviceResumeResponse{}, domain.StatusInternalServerError(fmt.Sprintf("failed to resume devices: %v", err))
		}
	}

	h.log.Infof("Resumed %d devices: %v", resumedCount, deviceIDs)

	// Emit DeviceConflictResolved events for each resumed device
	if h.events != nil {
		for _, deviceID := range deviceIDs {
			event := common.GetDeviceConflictResolvedEvent(ctx, deviceID)
			h.events.CreateEvent(ctx, orgId, event)
		}
		h.log.Infof("Created DeviceConflictResolved events for %d devices", len(deviceIDs))
	}

	return domain.DeviceResumeResponse{
		ResumedDevices: int(resumedCount),
	}, domain.StatusOK()
}

// ListLabels only ever supports domain.DeviceKind (its monolith implementation never handled
// any other kind), so it moves here verbatim rather than to a new cross-resource home.
func (h *DeviceServiceHandler) ListLabels(ctx context.Context, orgId uuid.UUID, params domain.ListLabelsParams) (*domain.LabelList, domain.Status) {
	var err error

	kind := params.Kind

	listParams, status := common.PrepareListParams(nil, params.LabelSelector, params.FieldSelector, params.Limit)
	if status != domain.StatusOK() {
		return nil, status
	}
	var result domain.LabelList
	switch kind {
	case domain.DeviceKind:
		result, err = h.deviceStore.Labels(ctx, orgId, *listParams)
	default:
		return nil, domain.StatusBadRequest(fmt.Sprintf("unsupported kind: %s", kind))
	}

	if err == nil {
		return &result, domain.StatusOK()
	}

	var se *selector.SelectorError

	switch {
	case selector.AsSelectorError(err, &se):
		return nil, domain.StatusBadRequest(se.Error())
	default:
		return nil, domain.StatusInternalServerError(err.Error())
	}
}

// callbackDeviceUpdated is the device-specific callback that handles device events
func (h *DeviceServiceHandler) callbackDeviceUpdated(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	EmitDeviceUpdatedEvent(ctx, h.events, h.log, resourceKind, orgId, name, oldResource, newResource, created, err, h.firmwareEnabled)
}

// callbackDeviceDecommission is the device-specific callback that handles device decommission events
func (h *DeviceServiceHandler) callbackDeviceDecommission(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	EmitDeviceDecommissionEvent(ctx, h.events, resourceKind, orgId, name, created, err)
}

// callbackDeviceDeleted is the device-specific callback that handles device deletion events
func (h *DeviceServiceHandler) callbackDeviceDeleted(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	h.events.HandleGenericResourceDeletedEvents(ctx, resourceKind, orgId, name, oldResource, newResource, created, err)
}

// processAwaitingReconnectIfNeeded processes the awaiting reconnect annotation only if the KV store contains the awaiting reconnection key.
// Returns true if the annotation was processed (regardless of whether the device ended up ConflictPaused or Online).
func (h *DeviceServiceHandler) processAwaitingReconnectIfNeeded(ctx context.Context, orgId uuid.UUID, deviceName string, deviceReportedVersion *string) bool {
	// Check if KV store contains the awaiting reconnection key
	key := kvstore.AwaitingReconnectionKey{
		OrgID:      orgId,
		DeviceName: deviceName,
	}
	keyStr := key.ComposeKey()
	kvValue, err := h.kvStore.Get(ctx, keyStr)
	if err != nil {
		h.log.WithError(err).Warnf("failed to check awaiting reconnection key for device %s", deviceName)
		// Don't fail the request, just log the warning
		return false
	}

	if kvValue != nil && string(kvValue) == "true" {
		versionStr := "nil"
		if deviceReportedVersion != nil {
			versionStr = *deviceReportedVersion
		}
		h.log.Infof("Processing awaiting reconnect annotation for device %s (orgId: %s, version: %s)", deviceName, orgId, versionStr)
		// Only process the annotation if the KV store contains the key with value "true"
		wasConflictPaused, err := h.deviceStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, deviceReportedVersion)
		if err != nil {
			h.log.WithError(err).Warnf("failed to process awaiting reconnect annotation for device %s", deviceName)
			// Don't fail the request, just log the warning
			return false
		}
		h.log.Infof("Successfully processed awaiting reconnect annotation for device %s, wasConflictPaused: %t", deviceName, wasConflictPaused)
		// Successfully processed the annotation, now remove the key from KV store
		if err := h.kvStore.DeleteKeysForTemplateVersion(ctx, keyStr); err != nil {
			h.log.WithError(err).Warnf("failed to remove awaiting reconnection key for device %s", deviceName)
			// Don't fail the request, just log the warning
		} else {
			h.log.Infof("Successfully removed awaiting reconnection key for device %s", deviceName)
		}

		// Create event if device was moved to conflict paused state
		if wasConflictPaused && h.events != nil {
			h.log.Infof("Device %s was moved to conflict paused state, creating event", deviceName)
			event := common.GetDeviceConflictPausedEvent(ctx, deviceName)
			if event != nil {
				h.events.CreateEvent(ctx, orgId, event)
				h.log.Infof("Successfully created conflict paused event for device %s", deviceName)
			} else {
				h.log.Warnf("Failed to create conflict paused event for device %s - event is nil", deviceName)
			}
		}
		return true
	}
	h.log.Debugf("Skipping awaiting reconnect annotation processing for device %s - KV value is not 'true' (value: %s)", deviceName, string(kvValue))
	return false
}

// isPackageModeOsTargetConflict reports whether the incoming device spec newly assigns
// or changes an OS target (image or catalogItemRef) on a package-mode device.
// Clearing an OS target (nil/empty incoming) is not a conflict — that is the
// remediation path for a stuck package-mode device. Unrelated updates that retain
// the existing OS target are also not conflicts.
func isPackageModeOsTargetConflict(existing *domain.Device, incoming *domain.Device) bool {
	if existing.Status == nil {
		return false
	}
	// Prefer status.systemInfo.osMode, falling back to the deprecated
	// status.capabilities.osMode for devices reported by older agents.
	osMode := domain.DeviceStatusOsMode(existing.Status)
	if osMode == nil || *osMode != domain.OsModePackage {
		return false
	}

	if incoming.Spec == nil || incoming.Spec.Os == nil {
		return false
	}
	incomingHasTarget := incoming.Spec.Os.Image != "" || incoming.Spec.Os.CatalogItemRef != nil
	if !incomingHasTarget {
		return false
	}

	var existingOs *domain.DeviceOsSpec
	if existing.Spec != nil {
		existingOs = existing.Spec.Os
	}
	if existingOs == nil {
		return true
	}

	if incoming.Spec.Os.Image != existingOs.Image {
		return true
	}
	if !reflect.DeepEqual(incoming.Spec.Os.CatalogItemRef, existingOs.CatalogItemRef) {
		return true
	}
	return false
}
