package domain

import (
	"slices"

	"github.com/samber/lo"
)

type AgentCapability string

const (
	AgentCapabilityConfigResources           AgentCapability = "configResources"
	AgentCapabilityOneTimeWindows            AgentCapability = "oneTimeWindows"
	AgentCapabilitiesResourceKey                             = "device:agentCapabilities"
	AgentCapabilityOneTimeWindowsDescription                 = "one-time maintenance windows"
)

type AgentCapabilityDefinition struct {
	Name        AgentCapability
	Description string
	Supported   func(*DeviceSystemInfo) bool
	// WithholdFromSpec edits a rendered copy. Copy nested fields before editing them.
	WithholdFromSpec func(*DeviceSpec)
}

var agentCapabilities = []AgentCapabilityDefinition{
	{
		Name:        AgentCapabilityConfigResources,
		Description: "registry configuration resources",
		Supported: func(info *DeviceSystemInfo) bool {
			return info != nil && info.ConfigResourcesSupported != nil && *info.ConfigResourcesSupported
		},
	},
	{
		Name:        AgentCapabilityOneTimeWindows,
		Description: AgentCapabilityOneTimeWindowsDescription,
		Supported: func(info *DeviceSystemInfo) bool {
			return info != nil && info.OneTimeWindowsEligible != nil && *info.OneTimeWindowsEligible
		},
		WithholdFromSpec: StripOneTimeWindows,
	},
}

func AgentCapabilities() []AgentCapabilityDefinition {
	return slices.Clone(agentCapabilities)
}

// SupportedAgentCapabilities returns explicitly supported capability names in sorted order.
func SupportedAgentCapabilities(status *DeviceStatus) []AgentCapability {
	if status == nil {
		return nil
	}
	return supportedAgentCapabilities(&status.SystemInfo, agentCapabilities)
}

// DeviceHasStagedFleetTemplate reports whether a fleet member is waiting to render its desired template.
func DeviceHasStagedFleetTemplate(device *Device) bool {
	if !device.IsManaged() || device.Metadata.OwnerUid == nil {
		return false
	}
	annotations := lo.FromPtr(device.Metadata.Annotations)
	return annotations[DeviceAnnotationTemplateVersion] != annotations[DeviceAnnotationRenderedTemplateVersion]
}

func supportedAgentCapabilities(info *DeviceSystemInfo, capabilities []AgentCapabilityDefinition) []AgentCapability {
	var supported []AgentCapability
	for _, definition := range capabilities {
		if definition.Supported(info) {
			supported = append(supported, definition.Name)
		}
	}
	slices.Sort(supported)
	return supported
}
