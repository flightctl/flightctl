package device

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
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

func setRenderedCondition(device *domain.Device, condition domain.Condition) bool {
	if device.Status == nil {
		device.Status = lo.ToPtr(domain.NewDeviceStatus())
	}
	return domain.SetStatusCondition(&device.Status.Conditions, condition)
}

func renderedContentChanged(in gateInput, specHash string, fingerprints []domain.DependencySyncConfigRefStatus, capabilityRecheck bool) (bool, error) {
	storedHash, hashExists := lo.FromPtr(in.Device.Metadata.Annotations)[domain.DeviceAnnotationRenderedSpecHash]
	if in.Device.Version() == "" || !hashExists || storedHash != specHash {
		return true, nil
	}
	if !capabilityRecheck && len(fingerprints) == 0 && len(in.Candidate.Firmware) == 0 {
		return false, nil
	}
	if len(fingerprints) != 0 && !sameDependencyFingerprints(in.Device.Status, fingerprints) {
		return true, nil
	}
	// Failure markers also record the candidate hash, so compare against the actual published payload.
	stored, err := in.StoredRendered()
	if err != nil {
		return false, err
	}
	candidate := in.Candidate
	return stored == nil || stored.OsImage != candidate.OsImage || !equalStrings(stored.DeltaImage, candidate.DeltaImage) ||
		!sameRenderedJSON(stored.Config, candidate.Config) || !sameRenderedJSON(stored.ConfigResources, candidate.ConfigResources) ||
		!sameRenderedJSON(stored.Applications, candidate.Applications) || !reflect.DeepEqual(stored.UpdatePolicy, candidate.UpdatePolicy) ||
		!sameDeltaEstimates(stored.DeltaEstimates, candidate.DeltaEstimates) || !sameRenderedFirmware(stored.Firmware, candidate.Firmware), nil
}

func sameRenderedFirmware(stored, candidate json.RawMessage) bool {
	if len(stored) == 0 && len(candidate) == 0 {
		return true
	}
	var before, after common.FirmwareTransportSnapshot
	return json.Unmarshal(stored, &before) == nil && json.Unmarshal(candidate, &after) == nil && matchesFirmwareTransport(&before, &after)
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
