package status

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const statusVersionTestName = "status-version-test"

func TestStatusReportsUseResourceVersion(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := NewManager(statusVersionTestName, log.NewPrefixLogger("test"))
	manager.SetClient(management)
	var reportedVersions []string

	management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(statusVersionDevice("5"), http.StatusOK, false, nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil)

	require.NoError(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStatePreparing)))
	require.NoError(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStateReadyToUpdate)))
	require.Equal(t, []string{"5", "6"}, reportedVersions)
}

func TestStatusReportRefreshesAfterVersionConflict(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := NewManager(statusVersionTestName, log.NewPrefixLogger("test"))
	manager.SetClient(management)
	var reportedVersions []string

	management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(statusVersionDevice("5"), http.StatusOK, false, nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(client.ErrStatusConflict)
	management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(statusVersionDevice("8"), http.StatusOK, false, nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil)

	require.Error(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStatePreparing)))
	require.NoError(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStateApplyingUpdate)))
	require.Equal(t, []string{"5", "8"}, reportedVersions)
	require.Equal(t, string(v1beta1.UpdateStateApplyingUpdate), v1beta1.FindStatusCondition(manager.Get(ctx).Conditions, v1beta1.ConditionTypeDeviceUpdating).Reason)
}

func TestStatusReportDuringRenderedGate(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := NewManager(statusVersionTestName, log.NewPrefixLogger("test"))
	manager.SetClient(management)
	var reportedVersions []string

	management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(nil, http.StatusConflict, false, nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil)

	require.NoError(t, manager.UpdateCondition(ctx, v1beta1.Condition{
		Type: v1beta1.ConditionTypeDeviceEnrollmentHooks, Status: v1beta1.ConditionStatusTrue,
		Reason: "Succeeded", Message: "Enrollment hooks completed",
	}))
	require.Empty(t, reportedVersions)
}

func TestStatusReportRetriesAfterVersionLookupFailure(t *testing.T) {
	tests := []struct {
		name   string
		device *v1beta1.Device
		code   int
		err    error
	}{
		{name: "When rendered lookup has a transport error it should retry", err: errors.New("rendered lookup failed")},
		{name: "When rendered lookup returns a server error it should retry", code: http.StatusServiceUnavailable},
		{name: "When rendered lookup returns a non-enrollment conflict it should retry", code: http.StatusConflict, err: errors.New("no rendered version")},
		{name: "When a render hold returns no content it should retry", code: http.StatusNoContent},
		{name: "When rendered lookup omits the version it should retry", device: &v1beta1.Device{}, code: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			management := client.NewMockManagement(ctrl)
			manager := NewManager(statusVersionTestName, log.NewPrefixLogger("test"))
			manager.SetClient(management)
			var reportedVersions []string

			management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(tt.device, tt.code, false, tt.err)
			require.ErrorIs(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStatePreparing)), deviceerrors.ErrFailedToPushStatus)

			management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(statusVersionDevice("7"), http.StatusOK, false, nil)
			management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil)
			require.NoError(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStateApplyingUpdate)))
			require.Equal(t, []string{"7"}, reportedVersions)
			require.Equal(t, string(v1beta1.UpdateStateApplyingUpdate), v1beta1.FindStatusCondition(manager.Get(ctx).Conditions, v1beta1.ConditionTypeDeviceUpdating).Reason)
		})
	}
}

func TestStatusReportsOneTimeWindowEligibilityWhenVersionUnavailable(t *testing.T) {
	tests := []struct {
		name string
		code int
		err  error
	}{
		{name: "When a render hold returns no content it should report eligibility", code: http.StatusNoContent},
		{name: "When no rendered version exists it should report eligibility", code: http.StatusConflict, err: errors.New("no rendered version")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			management := client.NewMockManagement(ctrl)
			manager := NewManager(statusVersionTestName, log.NewPrefixLogger("test"))
			manager.SetClient(management)
			var patches []v1beta1.PatchRequest
			var reportedVersions []string

			gomock.InOrder(
				management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(nil, tt.code, false, tt.err),
				management.EXPECT().PatchDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusPatch(&patches)).Return(nil),
				management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(nil, tt.code, false, tt.err),
				management.EXPECT().GetRenderedDevice(gomock.Any(), statusVersionTestName, nil).Return(statusVersionDevice("7"), http.StatusOK, false, nil),
				management.EXPECT().UpdateDeviceStatus(gomock.Any(), statusVersionTestName, gomock.Any()).Do(captureStatusVersion(&reportedVersions)).Return(nil),
			)

			_, err := manager.Update(ctx, statusVersionSetEligibility)
			require.ErrorIs(t, err, deviceerrors.ErrFailedToPushStatus)
			require.ErrorIs(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStatePreparing)), deviceerrors.ErrFailedToPushStatus)
			require.NoError(t, manager.UpdateCondition(ctx, statusVersionCondition(v1beta1.UpdateStateApplyingUpdate)))
			require.Len(t, patches, 1)
			require.Equal(t, v1beta1.PatchRequest{{Op: v1beta1.Add, Path: "/status/systemInfo/oneTimeWindowsEligible", Value: true}}, patches[0])
			require.Equal(t, []string{"7"}, reportedVersions)
		})
	}
}

func statusVersionDevice(version string) *v1beta1.Device {
	return &v1beta1.Device{Metadata: v1beta1.ObjectMeta{ResourceVersion: lo.ToPtr(version)}}
}

func statusVersionCondition(reason v1beta1.UpdateState) v1beta1.Condition {
	return v1beta1.Condition{
		Type: v1beta1.ConditionTypeDeviceUpdating, Status: v1beta1.ConditionStatusTrue,
		Reason: string(reason), Message: string(reason),
	}
}

func captureStatusVersion(versions *[]string) func(context.Context, string, v1beta1.Device, ...any) {
	return func(_ context.Context, _ string, device v1beta1.Device, _ ...any) {
		if device.Metadata.ResourceVersion != nil {
			*versions = append(*versions, *device.Metadata.ResourceVersion)
		}
	}
}

func statusVersionSetEligibility(status *v1beta1.DeviceStatus) error {
	status.SystemInfo.OneTimeWindowsEligible = lo.ToPtr(true)
	return nil
}

func captureStatusPatch(patches *[]v1beta1.PatchRequest) func(context.Context, string, v1beta1.PatchRequest, ...any) {
	return func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
		*patches = append(*patches, patch)
	}
}
