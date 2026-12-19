package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceStage(t *testing.T) {
	tests := []struct {
		name       string
		conditions []Condition
		capability *bool
		want       UpdateStage
	}{
		{"When preparing is active it should show Downloading", []Condition{{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStatePreparing)}}, nil, UpdateStageDownloading},
		{"When reboot direction is confirmed it should show Rebooting", []Condition{{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStateRebooting)}}, new(true), UpdateStageRebooting},
		{"When reboot direction is unknown it should show unavailable", []Condition{{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStateRebooting)}}, nil, UpdateStageUnavailable},
		{"When two active conditions exist it should show unavailable", []Condition{
			{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStatePreparing)},
			{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStateApplyingUpdate)},
		}, nil, UpdateStageUnavailable},
		{"When two matching active conditions exist it should show unavailable", []Condition{
			{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStatePreparing)},
			{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(UpdateStatePreparing)},
		}, nil, UpdateStageUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := &DeviceStatus{Conditions: tc.conditions, SystemInfo: DeviceSystemInfo{RebootDirectionSupported: tc.capability}}
			require.Equal(t, tc.want, DeviceStage(status))
		})
	}
}

func TestUpdateStageReason(t *testing.T) {
	tests := []struct {
		stage  UpdateStage
		reason UpdateState
	}{
		{UpdateStageDownloading, UpdateStatePreparing},
		{UpdateStageStaged, UpdateStateReadyToUpdate},
		{UpdateStageApplying, UpdateStateApplyingUpdate},
		{UpdateStageRebooting, UpdateStateRebooting},
		{UpdateStageRollingBack, UpdateStateRollingBack},
	}
	for _, tc := range tests {
		reason, ok := tc.stage.Reason()
		require.True(t, ok)
		require.Equal(t, tc.reason, reason)
		parsed, ok := ParseUpdateStage(string(tc.stage))
		require.True(t, ok)
		require.Equal(t, tc.stage, parsed)
	}
	_, ok := ParseUpdateStage("unknown")
	require.False(t, ok)
}
