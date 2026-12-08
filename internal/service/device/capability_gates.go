package device

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/samber/lo"
)

const unsupportedCapabilitiesReason = "UnsupportedCapabilities"

type capabilityGate struct {
	requires         func(gateInput) (bool, error)
	withholdRendered func(*devicestore.DeviceRendered)
}

type gateInput struct {
	Device         *domain.Device
	Candidate      *devicestore.DeviceRendered
	StoredRendered func() (*devicestore.DeviceRendered, error)
}

var capabilityGates = map[domain.AgentCapability]capabilityGate{
	domain.AgentCapabilityConfigResources: {
		requires:         configResourcesRequired,
		withholdRendered: func(candidate *devicestore.DeviceRendered) { candidate.ConfigResources = "[]" },
	},
	domain.AgentCapabilityOneTimeWindows: {
		requires: func(in gateInput) (bool, error) {
			return domain.DeviceSpecHasOneTimeWindows(in.Device.Spec), nil
		},
	},
}

func configResourcesRequired(in gateInput) (bool, error) {
	required, err := hasRegistryConfigResources(in.Candidate.ConfigResources)
	if err != nil || required {
		return required, err
	}
	// A decommission revision without registry resources can proceed without the cleanup lookup.
	if in.Device.Spec != nil && in.Device.Spec.Decommissioning != nil {
		return false, nil
	}
	// Removing previously published registry resources requires agent-side cleanup.
	stored, err := in.StoredRendered()
	if err != nil || stored == nil {
		return false, err
	}
	return hasRegistryConfigResources(stored.ConfigResources)
}

func hasRegistryConfigResources(raw string) (bool, error) {
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}
	var resources []domain.ConfigResource
	if err := json.Unmarshal([]byte(raw), &resources); err != nil {
		return false, fmt.Errorf("decoding rendered configuration resources: %w", err)
	}
	// HTTP firmware resources are gated by acquisition readiness. The
	// existing capability advertises registry support only.
	return slices.ContainsFunc(resources, func(resource domain.ConfigResource) bool {
		return !isHTTPConfigResource(resource)
	}), nil
}

// IsCapabilityBlocked identifies the intentional hold returned by a rendered write.
func IsCapabilityBlocked(status domain.Status) bool {
	return status.Code == http.StatusConflict && status.Reason == unsupportedCapabilitiesReason
}

func missingCapabilities(in gateInput, definitions []domain.AgentCapabilityDefinition, gates map[domain.AgentCapability]capabilityGate) (string, error) {
	var info *domain.DeviceSystemInfo
	if in.Device.Status != nil {
		info = &in.Device.Status.SystemInfo
	}
	decommissioning := in.Device.Spec != nil && in.Device.Spec.Decommissioning != nil
	var missing []string
	var withholders []func(*devicestore.DeviceRendered)
	for _, definition := range definitions {
		gate, ok := gates[definition.Name]
		if !ok || definition.Supported(info) {
			continue
		}
		required, err := gate.requires(in)
		if err != nil {
			return "", err
		}
		if !required {
			continue
		}
		if decommissioning {
			if gate.withholdRendered != nil {
				withholders = append(withholders, gate.withholdRendered)
			}
		} else {
			missing = append(missing, definition.Description)
		}
	}
	for _, withhold := range withholders {
		withhold(in.Candidate)
	}
	slices.Sort(missing)
	return strings.Join(missing, ", "), nil
}

func recordCapabilityBlock(device *domain.Device, missing, specHash string) (string, bool) {
	message := fmt.Sprintf("Device agent does not support: %s. Upgrade the agent before applying this configuration.", missing)
	conditionChanged := setRenderedCondition(device, domain.Condition{
		Type:    domain.ConditionTypeDeviceAgentCompatible,
		Status:  domain.ConditionStatusFalse,
		Reason:  unsupportedCapabilitiesReason,
		Message: message,
	})
	ann := util.EnsureMap(lo.FromPtr(device.Metadata.Annotations))
	storedHash, hasHash := ann[domain.DeviceAnnotationRenderedSpecHash]
	markersChanged := !hasHash || storedHash != specHash
	ann[domain.DeviceAnnotationRenderedSpecHash] = specHash
	if template, ok := ann[domain.DeviceAnnotationTemplateVersion]; ok {
		markersChanged = markersChanged || ann[domain.DeviceAnnotationRenderedTemplateVersion] != template
		ann[domain.DeviceAnnotationRenderedTemplateVersion] = template
	}
	device.Metadata.Annotations = &ann
	return message, conditionChanged || markersChanged
}
