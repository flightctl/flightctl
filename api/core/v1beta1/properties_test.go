package v1beta1

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestDeviceIsUpdatedWithAgentCompatibility(t *testing.T) {
	require.True(t, ConditionTypeDeviceAgentCompatible.IsServiceConditionType())
	require.False(t, (&Device{}).IsAgentCapabilityBlocked())
	fleet := &Fleet{Metadata: ObjectMeta{Name: lo.ToPtr("fleet"), Annotations: lo.ToPtr(map[string]string{FleetAnnotationTemplateVersion: "v2"})}}
	for _, state := range []ConditionStatus{"", ConditionStatusFalse, ConditionStatusTrue, ConditionStatusUnknown} {
		t.Run("When compatibility is "+string(state)+" it should reflect the device and fleet update state", func(t *testing.T) {
			status := NewDeviceStatus()
			status.Config.RenderedVersion = "4"
			if state != "" {
				status.Conditions = []Condition{{Type: ConditionTypeDeviceAgentCompatible, Status: state}}
			}
			device := &Device{Metadata: ObjectMeta{Owner: lo.ToPtr("Fleet/fleet"), Annotations: lo.ToPtr(map[string]string{
				DeviceAnnotationRenderedVersion: "4", DeviceAnnotationRenderedTemplateVersion: "v2",
			})}, Status: &status}
			require.Equal(t, state != ConditionStatusFalse, device.IsUpdatedToDeviceSpec())
			require.Equal(t, state != ConditionStatusFalse, device.IsUpdatedToFleetSpec(fleet))
		})
	}
}
