package v1beta1

import (
	"testing"

	"github.com/google/uuid"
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

func TestDeviceIsManagedByUID(t *testing.T) {
	fleetUID := uuid.NewString()
	otherUID := uuid.NewString()
	fleet := &Fleet{Metadata: ObjectMeta{Name: lo.ToPtr("fleet"), Uid: &fleetUID}}
	for _, tt := range []struct {
		name   string
		device *Device
		fleet  *Fleet
		want   bool
	}{
		{
			name:   "When the owner has no UID it should not be managed by a re-created fleet",
			device: &Device{Metadata: ObjectMeta{Owner: lo.ToPtr("Fleet/fleet")}},
			fleet:  fleet,
			want:   false,
		},
		{
			name:   "When the owner UID matches it should be managed",
			device: &Device{Metadata: ObjectMeta{Owner: lo.ToPtr("Fleet/fleet"), OwnerUid: &fleetUID}},
			fleet:  fleet,
			want:   true,
		},
		{
			name:   "When the owner UID differs it should not be managed",
			device: &Device{Metadata: ObjectMeta{Owner: lo.ToPtr("Fleet/fleet"), OwnerUid: &otherUID}},
			fleet:  fleet,
			want:   false,
		},
		{
			name:   "When neither object has a UID it should compare names",
			device: &Device{Metadata: ObjectMeta{Owner: lo.ToPtr("Fleet/fleet")}},
			fleet:  &Fleet{Metadata: ObjectMeta{Name: lo.ToPtr("fleet")}},
			want:   true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.device.IsManagedBy(tt.fleet))
		})
	}
}
