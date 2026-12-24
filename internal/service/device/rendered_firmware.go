package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

func (h *DeviceServiceHandler) acquisitionReady(ctx context.Context, orgId uuid.UUID, name string, device *domain.Device) (bool, error) {
	if len(h.acquisition) == 0 || h.descriptors == nil || device.Spec == nil || device.Spec.Firmware == nil || rejectDecommissionedDevice(device) != nil {
		return false, nil
	}
	report := storedFirmwareStatus(device)
	if !reportsAcquisitionReady(report) || report.BootID == "" || report.ObservedAt.IsZero() {
		return false, nil
	}
	target := device.Spec.Firmware
	profile := acquisitionTargetProfile(report.Support)
	if profile == "" {
		return false, nil
	}
	approved, err := h.descriptors.LookupRelease(ctx, target.Updater.Name, target.Updater.Version)
	if err != nil {
		return false, firmware.ErrFirmwareTransportBackendUnavailable
	}
	if approved == nil || !approved.Approved || !approved.AcquisitionContinuation || approved.Protocol != 1 || len(approved.DescriptorJSON) == 0 {
		return false, nil
	}
	digest := firmwarepolicy.Hash(approved.DescriptorJSON)
	if !h.firmwareAcquisitionGranted(orgId, name, profile, lo.FromPtr(report.Support.ProfileRevision), digest) {
		return false, nil
	}
	return slices.ContainsFunc(report.Support.Updaters, func(u domain.FirmwareSupportedUpdater) bool {
		return u.Name == target.Updater.Name && u.Version == target.Updater.Version && u.Protocol == approved.Protocol &&
			u.BuildDigest == approved.BuildDigest && u.SchemaDigest == approved.SchemaDigest && lo.FromPtr(u.DescriptorDigest) == digest
	}), nil
}

// firmwareAcquisitionGranted reports whether the configured authorization
// admits this organization, device, profile, profile revision and descriptor.
func (h *DeviceServiceHandler) firmwareAcquisitionGranted(orgID uuid.UUID, name, profile, revision, digest string) bool {
	if profile == "" || revision == "" || digest == "" {
		return false
	}
	return slices.ContainsFunc(h.acquisition, func(a firmwarepolicy.AcquisitionAuthorization) bool {
		return a.Organization == orgID.String() && a.Device == name && a.Profile == profile &&
			a.ProfileRevision == revision && a.DescriptorDigest == digest
	})
}

func acquisitionTargetProfile(support *domain.FirmwareSupportStatus) string {
	profile := lo.FromPtr(support.Profile)
	if lo.FromPtr(support.ProfileRevision) == "" {
		return ""
	}
	return profile
}

func (h *DeviceServiceHandler) renderFirmwareTransport(ctx context.Context, orgId uuid.UUID, name string, device *domain.Device) ([]domain.ConfigResource, bool, error) {
	ready, err := h.acquisitionReady(ctx, orgId, name, device)
	if err != nil {
		h.logFirmwareTransportUnavailable(name, "firmware acquisition readiness could not be checked")
		return nil, false, err
	}
	if !ready {
		return nil, false, err
	}
	resources, err := firmware.ResolveFirmwareTransport(ctx, orgId, h.descriptors, h.repositoryService, device.Spec.Firmware)
	if errors.Is(err, firmware.ErrFirmwareTransportNotConfigured) {
		h.logFirmwareTransportUnavailable(name, "firmware transport requires a repository service")
		return nil, false, err
	}
	if errors.Is(err, firmware.ErrFirmwareTransportBackendUnavailable) {
		h.logFirmwareTransportUnavailable(name, "firmware transport authorization backend is unavailable")
		return nil, false, err
	}
	if err != nil {
		h.logFirmwareTransportUnavailable(name, "firmware Repository transport is unavailable")
		return nil, false, nil
	}
	return resources, true, nil
}

func (h *DeviceServiceHandler) renderDeviceConfigResources(ctx context.Context, orgID uuid.UUID, name string, device *domain.Device, existing string) (resources string, held bool, err error) {
	if !h.firmwareEnabled {
		return existing, false, nil
	}
	firmware, acquire, err := h.renderFirmwareTransport(ctx, orgID, name, device)
	if err != nil {
		return "", false, err
	}
	if domain.DeviceRequiresFirmwareHold(device) && !acquire {
		return "", true, nil
	}
	resources, err = appendFirmwareConfigResources(existing, firmware)
	return resources, false, err
}

func (h *DeviceServiceHandler) holdRenderedFirmware(ctx context.Context, orgID uuid.UUID, mutation *devicestore.DeviceMutation) (string, error) {
	_, _, holdErr := h.holdForFirmware(ctx, orgID, mutation.Device)
	if holdErr != nil && !errors.Is(holdErr, store.ErrMutateSkipWrite) {
		return "", holdErr
	}
	version, err := clearRenderedHTTPResources(mutation)
	if err != nil {
		return "", err
	}
	if version == "" {
		return "", holdErr
	}
	return version, nil
}

func (h *DeviceServiceHandler) logFirmwareTransportUnavailable(name, message string) {
	if h.log != nil {
		h.log.WithField("device", name).Warn(message)
	}
}

// filterRenderedHTTPResources projects HTTP credentials only to the enrolled
// device. The rest of the rendered config resources follow the normal path.
// Repository withdrawal is handled by the ReferencedRepositoryUpdated re-render,
// not by this read-time projection.
func (h *DeviceServiceHandler) filterRenderedHTTPResources(ctx context.Context, orgID uuid.UUID, name string, device *domain.Device, consoleOnly bool) {
	if device == nil || device.Spec == nil || device.Spec.ConfigResources == nil ||
		!slices.ContainsFunc(*device.Spec.ConfigResources, isFirmwareHTTPConfigResource) {
		return
	}
	identity, _ := ctx.Value(consts.IdentityCtxKey).(interface {
		IsAgent() bool
		GetUsername() string
		GetOrgID() string
	})
	report := storedFirmwareStatus(device)
	allowed := !consoleOnly && identity != nil && identity.IsAgent() &&
		identity.GetUsername() == name && identity.GetOrgID() == orgID.String() &&
		reportsAcquisitionReady(report) && rejectDecommissionedDevice(device) == nil
	var targetDigest, profile, revision string
	if allowed {
		targetDigest, _ = firmwaretransport.TargetDigest(device.Spec.Firmware)
		profile = acquisitionTargetProfile(report.Support)
		revision = lo.FromPtr(report.Support.ProfileRevision)
	}
	kept := make([]domain.ConfigResource, 0, len(*device.Spec.ConfigResources))
	for _, resource := range *device.Spec.ConfigResources {
		if !isFirmwareHTTPConfigResource(resource) {
			kept = append(kept, resource)
			continue
		}
		if targetDigest == "" {
			continue
		}
		entry, err := resource.AsPrivateHttpConfigResource()
		if err != nil || entry.Consumer == nil || entry.Consumer.IntentDigest != targetDigest {
			continue
		}
		if !h.firmwareAcquisitionGranted(orgID, name, profile, revision, entry.Consumer.DescriptorDigest) {
			continue
		}
		if !slices.ContainsFunc(report.Support.Updaters, func(updater domain.FirmwareSupportedUpdater) bool {
			target := device.Spec.Firmware.Updater
			return updater.Name == target.Name && updater.Version == target.Version &&
				lo.FromPtr(updater.DescriptorDigest) == entry.Consumer.DescriptorDigest
		}) {
			continue
		}
		kept = append(kept, resource)
	}
	spec := *device.Spec
	spec.ConfigResources = &kept
	device.Spec = &spec
}

func isHTTPConfigResource(resource domain.ConfigResource) bool {
	kind, _ := resource.Discriminator()
	return kind == string(domain.HttpConfigResourceTypeHttp)
}

// isFirmwareHTTPConfigResource reports whether the resource is an HTTP entry
// admitted for the firmware consumer. Non-firmware HTTP consumers keep their
// bindings during a firmware hold or withdrawal.
func isFirmwareHTTPConfigResource(resource domain.ConfigResource) bool {
	entry, err := resource.AsPrivateHttpConfigResource()
	return err == nil && entry.Consumer != nil && entry.Consumer.Type == domain.HttpConfigResourceConsumerTypeFirmware
}

func appendFirmwareConfigResources(rendered string, firmware []domain.ConfigResource) (string, error) {
	if len(firmware) == 0 {
		return rendered, nil
	}
	var resources []domain.ConfigResource
	if rendered != "" && json.Unmarshal([]byte(rendered), &resources) != nil {
		return "", errors.New("invalid rendered configuration resources")
	}
	resources = append(resources, firmware...)
	if errs := domain.ValidateConfigResourcesInternal(resources); len(errs) != 0 {
		return "", fmt.Errorf("invalid rendered configuration resources: %w", errs[0])
	}
	data, err := json.Marshal(resources)
	if err != nil {
		return "", errors.New("could not encode rendered configuration resources")
	}
	return string(data), nil
}
