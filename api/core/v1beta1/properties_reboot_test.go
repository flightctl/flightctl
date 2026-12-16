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
