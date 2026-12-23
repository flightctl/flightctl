package v1beta1

import (
	"encoding/json"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// The public v1beta1 contract does not expose firmware. These helpers copy
// only the public fields across the boundary so private firmware state can
// never leak into a public response or be accepted from a public request.

func deviceSpecToDomain(in apiv1beta1.DeviceSpec) domain.DeviceSpec {
	out := domain.DeviceSpec{
		Applications:    in.Applications,
		Config:          in.Config,
		Consoles:        in.Consoles,
		Decommissioning: in.Decommissioning,
		LogSessions:     in.LogSessions,
		Os:              in.Os,
		Resources:       in.Resources,
		Systemd:         in.Systemd,
		UpdatePolicy:    in.UpdatePolicy,
		ConfigResources: configResourcesToDomain(in.ConfigResources),
	}
	return out
}

func deviceSpecFromDomain(in domain.DeviceSpec) apiv1beta1.DeviceSpec {
	out := apiv1beta1.DeviceSpec{
		Applications:    in.Applications,
		Config:          in.Config,
		Consoles:        in.Consoles,
		Decommissioning: in.Decommissioning,
		LogSessions:     in.LogSessions,
		Os:              in.Os,
		Resources:       in.Resources,
		Systemd:         in.Systemd,
		UpdatePolicy:    in.UpdatePolicy,
		ConfigResources: configResourcesFromDomain(in.ConfigResources),
	}
	return out
}

func configResourcesToDomain(in *[]apiv1beta1.ConfigResource) *[]domain.ConfigResource {
	if in == nil {
		return nil
	}
	out := make([]domain.ConfigResource, 0, len(*in))
	for _, resource := range *in {
		out = append(out, configResourceToDomain(resource))
	}
	return &out
}

func configResourcesFromDomain(in *[]domain.ConfigResource) *[]apiv1beta1.ConfigResource {
	if in == nil {
		return nil
	}
	out := make([]apiv1beta1.ConfigResource, 0, len(*in))
	for _, resource := range *in {
		converted, err := configResourceFromDomain(resource)
		if err != nil {
			continue
		}
		out = append(out, converted)
	}
	return &out
}

func configResourceToDomain(in apiv1beta1.ConfigResource) domain.ConfigResource {
	var out domain.ConfigResource
	kind, err := in.Discriminator()
	if err != nil {
		return out
	}
	switch kind {
	case string(apiv1beta1.Registry):
		return configResourceUnionToDomain(in)
	case string(apiv1beta1.HttpConfigResourceTypeHttp):
		httpResource, err := in.AsHttpConfigResource()
		if err != nil {
			return out
		}
		_ = out.FromPrivateHttpConfigResource(domain.PrivateHttpConfigResource{
			HttpConfig: httpResource.HttpConfig,
			Name:       httpResource.Name,
			Repository: httpResource.Repository,
			Type:       domain.PrivateHttpConfigResourceType(httpResource.Type),
			Url:        httpResource.Url,
		})
	}
	return out
}

func configResourceFromDomain(in domain.ConfigResource) (apiv1beta1.ConfigResource, error) {
	var out apiv1beta1.ConfigResource
	kind, err := in.Discriminator()
	if err != nil {
		return out, err
	}
	switch kind {
	case string(domain.PrivateRegistry):
		return configResourceUnionFromDomain(in)
	case string(domain.PrivateHttpConfigResourceTypeHttp):
		httpResource, err := in.AsPrivateHttpConfigResource()
		if err != nil {
			return out, err
		}
		err = out.FromHttpConfigResource(apiv1beta1.HttpConfigResource{
			HttpConfig: httpResource.HttpConfig,
			Name:       httpResource.Name,
			Repository: httpResource.Repository,
			Type:       apiv1beta1.HttpConfigResourceType(httpResource.Type),
			Url:        httpResource.Url,
		})
		return out, err
	default:
		return out, nil
	}
}

func configResourceUnionToDomain(in apiv1beta1.ConfigResource) domain.ConfigResource {
	var out domain.ConfigResource
	raw, err := json.Marshal(in)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func configResourceUnionFromDomain(in domain.ConfigResource) (apiv1beta1.ConfigResource, error) {
	var out apiv1beta1.ConfigResource
	raw, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}

func deviceStatusToDomain(in *apiv1beta1.DeviceStatus) *domain.DeviceStatus {
	if in == nil {
		return nil
	}
	return &domain.DeviceStatus{
		AgentStatusVersion:   in.AgentStatusVersion,
		Applications:         in.Applications,
		ApplicationsSummary:  in.ApplicationsSummary,
		Capabilities:         in.Capabilities,
		Conditions:           in.Conditions,
		Config:               in.Config,
		DeltaGeneration:      in.DeltaGeneration,
		DependencySync:       in.DependencySync,
		EnrollmentCredential: in.EnrollmentCredential,
		EnrollmentHooks:      in.EnrollmentHooks,
		Integrity:            in.Integrity,
		LastSeen:             in.LastSeen,
		Lifecycle:            in.Lifecycle,
		Os:                   in.Os,
		Resources:            in.Resources,
		Summary:              in.Summary,
		SystemInfo:           in.SystemInfo,
		SystemInfoStatus:     in.SystemInfoStatus,
		Systemd:              in.Systemd,
		UpdateContext:        in.UpdateContext,
		Updated:              in.Updated,
	}
}

func deviceStatusFromDomain(in *domain.DeviceStatus) *apiv1beta1.DeviceStatus {
	if in == nil {
		return nil
	}
	return &apiv1beta1.DeviceStatus{
		AgentStatusVersion:   in.AgentStatusVersion,
		Applications:         in.Applications,
		ApplicationsSummary:  in.ApplicationsSummary,
		Capabilities:         in.Capabilities,
		Conditions:           in.Conditions,
		Config:               in.Config,
		DeltaGeneration:      in.DeltaGeneration,
		DependencySync:       in.DependencySync,
		EnrollmentCredential: in.EnrollmentCredential,
		EnrollmentHooks:      in.EnrollmentHooks,
		Integrity:            in.Integrity,
		LastSeen:             in.LastSeen,
		Lifecycle:            in.Lifecycle,
		Os:                   in.Os,
		Resources:            in.Resources,
		Summary:              in.Summary,
		SystemInfo:           in.SystemInfo,
		SystemInfoStatus:     in.SystemInfoStatus,
		Systemd:              in.Systemd,
		UpdateContext:        in.UpdateContext,
		Updated:              in.Updated,
	}
}

func statusDetailsFromDomain(in *domain.StatusDetails) *apiv1beta1.StatusDetails {
	if in == nil {
		return nil
	}
	return &apiv1beta1.StatusDetails{
		AgentStatusVersion:       in.AgentStatusVersion,
		EnrollmentHooksCondition: in.EnrollmentHooksCondition,
	}
}

// DeviceSpecToDomain converts a public device spec to the private model. It
// intentionally drops firmware, which the public contract cannot express.
func DeviceSpecToDomain(in apiv1beta1.DeviceSpec) domain.DeviceSpec {
	return deviceSpecToDomain(in)
}

// DeviceSpecFromDomain converts a private device spec to the public model,
// omitting firmware and other private fields.
func DeviceSpecFromDomain(in domain.DeviceSpec) apiv1beta1.DeviceSpec {
	return deviceSpecFromDomain(in)
}

// DeviceStatusToDomain converts a public device status to the private model.
// It intentionally drops firmware, which the public contract cannot express.
func DeviceStatusToDomain(in *apiv1beta1.DeviceStatus) *domain.DeviceStatus {
	return deviceStatusToDomain(in)
}

// DeviceStatusFromDomain converts a private device status to the public model,
// omitting firmware.
func DeviceStatusFromDomain(in *domain.DeviceStatus) *apiv1beta1.DeviceStatus {
	return deviceStatusFromDomain(in)
}
