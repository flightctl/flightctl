package device

import (
	"context"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

// GetRenderedDeviceWithRedactedCredentials returns the rendered device with
// registry credentials redacted for user-facing API callers. Agents and
// internal service callers should use Service.GetRenderedDevice directly.
func GetRenderedDeviceWithRedactedCredentials(ctx context.Context, svc Service, orgId uuid.UUID, name string, params domain.GetRenderedDeviceParams) (*domain.Device, domain.Status) {
	device, status := svc.GetRenderedDevice(ctx, orgId, name, params)
	if device == nil {
		return nil, status
	}
	return redactRenderedCredentials(device), status
}

func redactRenderedCredentials(device *domain.Device) *domain.Device {
	if device == nil || device.Spec == nil || device.Spec.ConfigResources == nil {
		return device
	}

	resources := make([]domain.ConfigResource, len(*device.Spec.ConfigResources))
	copy(resources, *device.Spec.ConfigResources)
	for i := range resources {
		redactConfigResourceCredentials(&resources[i])
	}

	redacted := *device
	spec := *device.Spec
	spec.ConfigResources = &resources
	redacted.Spec = &spec
	return &redacted
}

func redactConfigResourceCredentials(resource *domain.ConfigResource) {
	kind, err := resource.Discriminator()
	if err != nil || kind != string(api.Registry) {
		return
	}
	registry, err := resource.AsRegistryConfigResource()
	if err != nil {
		return
	}
	redacted := false
	for i := range registry.Access {
		auth := registry.Access[i].Authentication
		if auth == nil {
			continue
		}
		authKind, err := auth.Discriminator()
		if err != nil || authKind != string(api.Docker) {
			continue
		}
		dockerAuth, err := auth.AsDockerAuth()
		if err != nil {
			continue
		}
		dockerAuth.Password = api.MaskedValuePlaceholder
		if err := auth.FromDockerAuth(dockerAuth); err != nil {
			continue
		}
		redacted = true
	}
	if redacted {
		_ = resource.FromRegistryConfigResource(registry)
	}
}
