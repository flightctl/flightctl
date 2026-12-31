package projection

import (
	"encoding/json"
	"errors"
	"fmt"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/store/model"
)

// BuildDeviceProjection converts the stored flattened projection into the
// InstanceChannel payload. It is the report-side counterpart of Build: the
// same projection package owns both shapes so the child does not invent a
// second serialization of the allowlisted fields.
func (b *Builder) BuildDeviceProjection(device *model.FederatedDevice) (*instancev1.DeviceProjection, error) {
	if device == nil {
		return nil, errors.New("federated device must not be nil")
	}
	if err := device.Validate(); err != nil {
		return nil, err
	}

	projection := &instancev1.DeviceProjection{
		Fingerprint:    device.Fingerprint,
		Name:           device.Name,
		SourceInstance: device.SourceInstance,
		SourceOrg:      device.SourceOrg,
		Labels:         make(map[string]string, len(device.Labels)),
	}
	for key, value := range device.Labels {
		projection.Labels[key] = value
	}
	if device.Status != nil {
		projection.StatusJson = append([]byte(nil), device.Status.Data...)
	}
	if device.FleetRef != nil {
		projection.FleetRefJson = append([]byte(nil), device.FleetRef.Data...)
	}

	catalogRefs, err := splitRawReferenceArray("catalog_refs", device.CatalogRefs)
	if err != nil {
		return nil, err
	}
	projection.CatalogRefsJson = catalogRefs

	repositoryRefs, err := splitRawReferenceArray("repository_refs", device.RepositoryRefs)
	if err != nil {
		return nil, err
	}
	projection.RepositoryRefsJson = repositoryRefs
	return projection, nil
}

// BuildReportProjection is an alias for BuildDeviceProjection.
func (b *Builder) BuildReportProjection(device *model.FederatedDevice) (*instancev1.DeviceProjection, error) {
	return b.BuildDeviceProjection(device)
}

func splitRawReferenceArray(field string, value *model.JSONField[json.RawMessage]) ([][]byte, error) {
	if value == nil || len(value.Data) == 0 {
		return nil, nil
	}
	var records []json.RawMessage
	if err := json.Unmarshal(value.Data, &records); err != nil {
		return nil, fmt.Errorf("%s must contain a JSON array: %w", field, err)
	}
	result := make([][]byte, 0, len(records))
	for _, record := range records {
		result = append(result, append([]byte(nil), record...))
	}
	return result, nil
}
