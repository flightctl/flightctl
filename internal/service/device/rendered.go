package device

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/samber/lo"
)

func cloneRenderedUpdatePolicy(device *domain.Device) (*domain.DeviceUpdatePolicySpec, error) {
	if device.Spec == nil {
		return nil, nil
	}
	return store.CloneJSON(device.Spec.UpdatePolicy)
}

func setRenderedOSHints(candidate *devicestore.DeviceRendered, hints *RenderedOSHints) {
	if hints != nil {
		candidate.DeltaImage = hints.DeltaImage
		candidate.DeltaEstimates = &devicestore.DeviceDeltaEstimates{OSDeltaSize: hints.DeltaSize, ApplicationDeltaSizes: hints.AppDeltaSizes}
	}
}

func applyRenderedUpdate(m *devicestore.DeviceMutation, candidate *devicestore.DeviceRendered, specHash string, configFingerprints []domain.DependencySyncConfigRefStatus) (string, error) {
	device := m.Device
	ann := util.EnsureMap(lo.FromPtr(device.Metadata.Annotations))
	next, err := domain.GetNextDeviceRenderedVersion(ann, device.Status)
	if err != nil {
		return "", err
	}
	ann[domain.DeviceAnnotationRenderedVersion] = next
	if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
		ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
	}
	if ann[domain.DeviceAnnotationFleetRolloutRenderHold] == ann[domain.DeviceAnnotationTemplateVersion] {
		delete(ann, domain.DeviceAnnotationFleetRolloutRenderHold)
	}
	ann[domain.DeviceAnnotationRenderedSpecHash] = specHash
	device.Metadata.Annotations = &ann

	applyDependencySyncFingerprints(device, configFingerprints)
	m.Rendered = candidate
	return next, nil
}

// setDeliveredSpecHash includes published configuration resources in the agent's failed-spec identity.
// The stored hash remains the worker's key for skipping unchanged authored input.
func setDeliveredSpecHash(device *domain.Device) error {
	specHash := device.SpecHash()
	if specHash == "" || device.Spec == nil {
		return nil
	}
	resources := lo.FromPtr(device.Spec.ConfigResources)
	if len(resources) == 0 {
		return nil
	}
	data, err := json.Marshal(resources)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(append([]byte(specHash+"\x00"), data...))
	annotations := maps.Clone(*device.Metadata.Annotations)
	annotations[domain.DeviceAnnotationRenderedSpecHash] = hex.EncodeToString(digest[:])
	device.Metadata.Annotations = &annotations
	return nil
}

func setRenderedCondition(device *domain.Device, condition domain.Condition) bool {
	if device.Status == nil {
		device.Status = lo.ToPtr(domain.NewDeviceStatus())
	}
	return domain.SetStatusCondition(&device.Status.Conditions, condition)
}

func shouldPublishRenderedDevice(in gateInput, specHash string, fingerprints []domain.DependencySyncConfigRefStatus, forceUpdate, capabilityRecheck, comparePayload bool) (bool, error) {
	if forceUpdate || in.Device.Version() == "" {
		return true, nil
	}
	// Capability events re-evaluate gates; first publication and recovery are handled above.
	if capabilityRecheck {
		return false, nil
	}
	if comparePayload {
		return renderedPayloadChanged(in)
	}
	storedHash, hashExists := lo.FromPtr(in.Device.Metadata.Annotations)[domain.DeviceAnnotationRenderedSpecHash]
	if !hashExists || storedHash != specHash {
		return true, nil
	}
	if len(fingerprints) == 0 && (in.Device.Spec == nil || in.Device.Spec.Firmware == nil) {
		return false, nil
	}
	if len(fingerprints) != 0 && !sameDependencyFingerprints(in.Device.Status, fingerprints) {
		return true, nil
	}
	return renderedPayloadChanged(in)
}

func renderedPayloadChanged(in gateInput) (bool, error) {
	// The spec hash can also identify a failed render, so compare the published payload.
	stored, err := in.StoredRendered()
	if err != nil {
		return false, err
	}
	candidate := in.Candidate
	return stored == nil || stored.OsImage != candidate.OsImage || !equalStrings(stored.DeltaImage, candidate.DeltaImage) ||
		!sameRenderedJSON(stored.Config, candidate.Config) || !sameRenderedJSON(stored.ConfigResources, candidate.ConfigResources) ||
		!sameRenderedJSON(stored.Applications, candidate.Applications) || !reflect.DeepEqual(stored.UpdatePolicy, candidate.UpdatePolicy) ||
		!sameDeltaEstimates(stored.DeltaEstimates, candidate.DeltaEstimates), nil
}

// clearRenderedHTTPResources withdraws firmware access while leaving the
// last admitted OS, app and registry resources available during a hold.
func clearRenderedHTTPResources(m *devicestore.DeviceMutation) (string, error) {
	if m.Device.Version() == "" {
		return "", nil
	}
	stored, err := m.StoredRendered()
	if err != nil || stored == nil || stored.ConfigResources == "" {
		return "", err
	}
	var resources []domain.ConfigResource
	if json.Unmarshal([]byte(stored.ConfigResources), &resources) != nil {
		return "", fmt.Errorf("invalid stored configuration resources")
	}
	before := len(resources)
	resources = slices.DeleteFunc(resources, isFirmwareHTTPConfigResource)
	if len(resources) == before {
		return "", nil
	}
	data, err := json.Marshal(resources)
	if err != nil {
		return "", fmt.Errorf("could not encode retained configuration resources")
	}
	annotations := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
	version, err := domain.GetNextDeviceRenderedVersion(annotations, m.Device.Status)
	if err != nil {
		return "", err
	}
	annotations[domain.DeviceAnnotationRenderedVersion] = version
	m.Device.Metadata.Annotations = &annotations
	candidate := *stored
	candidate.ConfigResources = string(data)
	m.Rendered = &candidate
	return version, nil
}

func sameDependencyFingerprints(status *domain.DeviceStatus, candidate []domain.DependencySyncConfigRefStatus) bool {
	if status == nil || status.DependencySync == nil {
		return false
	}
	fingerprintMap := func(refs []domain.DependencySyncConfigRefStatus) map[string]*string {
		return lo.SliceToMap(refs, func(ref domain.DependencySyncConfigRefStatus) (string, *string) {
			return ref.ConfigProviderName, ref.Fingerprint
		})
	}
	return maps.EqualFunc(fingerprintMap(lo.FromPtr(status.DependencySync.ConfigRefs)), fingerprintMap(candidate), equalStrings)
}

func sameRenderedJSON(a, b string) bool {
	if a == b {
		return true
	}
	parse := func(raw string) ([]any, bool) {
		if strings.TrimSpace(raw) == "" {
			return nil, true
		}
		if !json.Valid([]byte(raw)) {
			return nil, false
		}
		var items []any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		err := decoder.Decode(&items)
		return items, err == nil
	}
	x, okX := parse(a)
	y, okY := parse(b)
	return okX && okY && (len(x) == 0 && len(y) == 0 || reflect.DeepEqual(x, y))
}

func sameDeltaEstimates(a, b *devicestore.DeviceDeltaEstimates) bool {
	x, y := lo.FromPtr(a), lo.FromPtr(b)
	withoutOmitted := func(estimates map[string]*string) map[string]*string {
		return lo.PickBy(estimates, func(_ string, size *string) bool { return size != nil })
	}
	return equalStrings(x.OSDeltaSize, y.OSDeltaSize) && maps.EqualFunc(withoutOmitted(x.ApplicationDeltaSizes), withoutOmitted(y.ApplicationDeltaSizes), equalStrings)
}

func equalStrings(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func applyDependencySyncFingerprints(device *domain.Device, fingerprints []domain.DependencySyncConfigRefStatus) {
	if len(fingerprints) == 0 {
		return
	}
	now := time.Now()
	prevByName := map[string]domain.DependencySyncConfigRefStatus{}
	if device.Status != nil && device.Status.DependencySync != nil && device.Status.DependencySync.ConfigRefs != nil {
		for _, ref := range *device.Status.DependencySync.ConfigRefs {
			prevByName[ref.ConfigProviderName] = ref
		}
	}
	refs := make([]domain.DependencySyncConfigRefStatus, 0, len(fingerprints))
	for _, fp := range fingerprints {
		ref := domain.DependencySyncConfigRefStatus{
			ConfigProviderName: fp.ConfigProviderName,
			Fingerprint:        fp.Fingerprint,
		}
		if prev, ok := prevByName[fp.ConfigProviderName]; ok && prev.Fingerprint != nil && *prev.Fingerprint == lo.FromPtr(fp.Fingerprint) {
			ref.LastUpdatedAt = prev.LastUpdatedAt
		} else {
			ref.LastUpdatedAt = &now
		}
		refs = append(refs, ref)
	}
	if device.Status == nil {
		status := domain.NewDeviceStatus()
		device.Status = &status
	}
	device.Status.DependencySync = &domain.DependencySyncStatus{ConfigRefs: &refs}
}

// redactRenderedCredentials returns a copy of the rendered device whose
// registry passwords are replaced with the API masking placeholder. The
// authored spec and all non-registry config resources are left untouched.
func redactRenderedCredentials(device *domain.Device) (*domain.Device, error) {
	if device == nil || device.Spec == nil || device.Spec.ConfigResources == nil {
		return device, nil
	}

	resources := make([]domain.ConfigResource, len(*device.Spec.ConfigResources))
	copy(resources, *device.Spec.ConfigResources)
	for i := range resources {
		if err := redactConfigResourceCredentials(&resources[i]); err != nil {
			return nil, err
		}
	}

	redacted := *device
	spec := *device.Spec
	spec.ConfigResources = &resources
	redacted.Spec = &spec
	return &redacted, nil
}

func redactConfigResourceCredentials(resource *domain.ConfigResource) error {
	kind, err := resource.Discriminator()
	if err != nil {
		return err
	}
	if kind != "registry" {
		return nil
	}
	registry, err := resource.AsRegistryConfigResource()
	if err != nil {
		return err
	}
	for i := range registry.Access {
		auth := registry.Access[i].Authentication
		if auth == nil {
			continue
		}
		authKind, err := auth.Discriminator()
		if err != nil {
			return err
		}
		if authKind != string(domain.Docker) {
			return fmt.Errorf("unsupported registry authentication type %q", authKind)
		}
		dockerAuth, err := auth.AsDockerAuth()
		if err != nil {
			return err
		}
		dockerAuth.Password = domain.MaskedValuePlaceholder
		if err := auth.FromDockerAuth(dockerAuth); err != nil {
			return err
		}
	}
	return resource.FromRegistryConfigResource(registry)
}
