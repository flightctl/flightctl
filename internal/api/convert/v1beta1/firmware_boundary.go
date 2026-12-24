package v1beta1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

const FirmwareRejectionMessage = "spec.firmware is not supported in v1beta1"

// The public v1beta1 contract does not expose firmware. These helpers copy
// only the public fields across the boundary so private firmware state can
// never leak into a public response or be accepted from a public request.

func deviceSpecToDomain(in apiv1beta1.DeviceSpec) (domain.DeviceSpec, error) {
	configResources, err := configResourcesToDomain(in.ConfigResources)
	if err != nil {
		return domain.DeviceSpec{}, err
	}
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
		ConfigResources: configResources,
	}
	return out, nil
}

func deviceSpecFromDomain(in domain.DeviceSpec) (apiv1beta1.DeviceSpec, error) {
	configResources, err := configResourcesFromDomain(in.ConfigResources)
	if err != nil {
		return apiv1beta1.DeviceSpec{}, err
	}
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
		ConfigResources: configResources,
	}
	return out, nil
}

func configResourcesToDomain(in *[]apiv1beta1.ConfigResource) (*[]domain.ConfigResource, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]domain.ConfigResource, 0, len(*in))
	for i, resource := range *in {
		converted, err := configResourceToDomain(resource)
		if err != nil {
			return nil, fmt.Errorf("configResources[%d]: %w", i, err)
		}
		out = append(out, converted)
	}
	return &out, nil
}

func configResourcesFromDomain(in *[]domain.ConfigResource) (*[]apiv1beta1.ConfigResource, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]apiv1beta1.ConfigResource, 0, len(*in))
	for i, resource := range *in {
		converted, err := configResourceFromDomain(resource)
		if err != nil {
			return nil, fmt.Errorf("configResources[%d]: %w", i, err)
		}
		out = append(out, converted)
	}
	return &out, nil
}

func configResourceToDomain(in apiv1beta1.ConfigResource) (domain.ConfigResource, error) {
	var out domain.ConfigResource
	kind, err := in.Discriminator()
	if err != nil {
		return out, err
	}
	switch kind {
	case string(apiv1beta1.Registry):
		return configResourceUnionToDomain(in)
	case string(apiv1beta1.HttpConfigResourceTypeHttp):
		httpResource, err := in.AsHttpConfigResource()
		if err != nil {
			return out, err
		}
		if err := out.FromPrivateHttpConfigResource(domain.PrivateHttpConfigResource{
			HttpConfig: httpResource.HttpConfig,
			Name:       httpResource.Name,
			Repository: httpResource.Repository,
			Type:       domain.PrivateHttpConfigResourceType(httpResource.Type),
			Url:        httpResource.Url,
		}); err != nil {
			return out, err
		}
		return out, nil
	default:
		return out, fmt.Errorf("unsupported config resource type %q", kind)
	}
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
		return out, fmt.Errorf("unsupported config resource type %q", kind)
	}
}

func configResourceUnionToDomain(in apiv1beta1.ConfigResource) (domain.ConfigResource, error) {
	var out domain.ConfigResource
	raw, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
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
		Conditions:           conditionsFromDomain(in.Conditions),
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
	out := &apiv1beta1.StatusDetails{
		EnrollmentHooksCondition: conditionFromDomain(in.EnrollmentHooksCondition),
	}
	if in.AgentStatusVersion != nil {
		version := *in.AgentStatusVersion
		out.AgentStatusVersion = &version
	}
	if out.AgentStatusVersion == nil && out.EnrollmentHooksCondition == nil {
		return nil
	}
	return out
}

func conditionsFromDomain(in []apiv1beta1.Condition) []apiv1beta1.Condition {
	if in == nil {
		return nil
	}
	out := make([]apiv1beta1.Condition, 0, len(in))
	for _, condition := range in {
		if !isFirmwareCondition(condition) {
			out = append(out, condition)
		}
	}
	return out
}

func conditionFromDomain(in *apiv1beta1.Condition) *apiv1beta1.Condition {
	if in == nil || isFirmwareCondition(*in) {
		return nil
	}
	out := *in
	return &out
}

func isFirmwareCondition(condition apiv1beta1.Condition) bool {
	return isFirmwareReason(condition.Reason) || strings.Contains(strings.ToLower(condition.Message), "firmware")
}

func isFirmwareReason(reason string) bool {
	return strings.Contains(strings.ToLower(reason), "firmware")
}

func sanitizeStatusText(code int32, reason, message string) (string, string) {
	if !isFirmwareReason(reason) && !containsFirmwareStatusText(message) {
		return reason, message
	}
	generic := http.StatusText(int(code))
	if generic == "" {
		generic = "Unknown error"
	}
	return generic, generic
}

func containsFirmwareStatusText(message string) bool {
	if message == FirmwareRejectionMessage || isResourceNotFoundMessage(message) {
		return false
	}
	return strings.Contains(strings.ToLower(message), "firmware")
}

func isResourceNotFoundMessage(message string) bool {
	return strings.Contains(message, ` of name "`) && strings.HasSuffix(message, `" not found`)
}

// DeviceSpecToDomain converts a public device spec to the private model. It
// intentionally drops firmware, which the public contract cannot express.
func DeviceSpecToDomain(in apiv1beta1.DeviceSpec) (domain.DeviceSpec, error) {
	return deviceSpecToDomain(in)
}

// DeviceSpecFromDomain converts a private device spec to the public model,
// omitting firmware and other private fields.
func DeviceSpecFromDomain(in domain.DeviceSpec) (apiv1beta1.DeviceSpec, error) {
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
