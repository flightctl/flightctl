package v1beta1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceIsRebooting(t *testing.T) {
	tests := []struct {
		name    string
		reason  UpdateState
		status  ConditionStatus
		summary DeviceSummaryStatusType
		want    bool
	}{
		{name: "When forward reboot is active it should be rebooting", reason: UpdateStateRebooting, status: ConditionStatusTrue, want: true},
		{name: "When rollback reboot is active it should be rebooting", reason: UpdateStateRollingBack, status: ConditionStatusTrue, summary: DeviceSummaryStatusRebooting, want: true},
		{name: "When ordinary rollback is active it should not be rebooting", reason: UpdateStateRollingBack, status: ConditionStatusTrue, summary: DeviceSummaryStatusOnline},
		{name: "When rollback is terminal it should not be rebooting", reason: UpdateStateRollingBack, status: ConditionStatusFalse, summary: DeviceSummaryStatusRebooting},
		{name: "When other work has a rebooting summary it should not be rebooting", reason: UpdateStateApplyingUpdate, status: ConditionStatusTrue, summary: DeviceSummaryStatusRebooting},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := &Device{Status: &DeviceStatus{
				Summary: DeviceSummaryStatus{Status: tt.summary},
				Conditions: []Condition{{
					Type: ConditionTypeDeviceUpdating, Status: tt.status, Reason: string(tt.reason),
				}},
			}}
			require.Equal(t, tt.want, device.IsRebooting())
		})
	}

	var nilDevice *Device
	require.False(t, nilDevice.IsRebooting())
	require.False(t, (&Device{}).IsRebooting())
}

func TestDeviceIsConfirmedUpdateReboot(t *testing.T) {
	tests := []struct {
		name       string
		reason     UpdateState
		capability *bool
		want       bool
	}{
		{"When the agent confirms direction it should recognize forward reboot", UpdateStateRebooting, new(true), true},
		{"When the agent omits direction it should not guess", UpdateStateRebooting, nil, false},
		{"When the agent reports no support it should not guess", UpdateStateRebooting, new(false), false},
		{"When rolling back it should not report forward reboot", UpdateStateRollingBack, new(true), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			device := &Device{Status: &DeviceStatus{
				SystemInfo: DeviceSystemInfo{RebootDirectionSupported: tc.capability},
				Conditions: []Condition{{Type: ConditionTypeDeviceUpdating, Status: ConditionStatusTrue, Reason: string(tc.reason)}},
			}}
			require.Equal(t, tc.want, device.IsConfirmedUpdateReboot())
		})
	}
	var device *Device
	require.False(t, device.IsConfirmedUpdateReboot())
}
