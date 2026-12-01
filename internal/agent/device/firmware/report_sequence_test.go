package firmware

import (
	"context"
	"strconv"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestFirmwareReportSequenceRecoversWhenCounterIsLost(t *testing.T) {
	for _, test := range []struct {
		name       string
		stored     api.DeviceStatus
		checkPath  string
		checkValue any
	}{
		{name: "When no firmware status exists it should test the status snapshot", checkPath: "/status", checkValue: &api.DeviceStatus{}},
		{name: "When the old report has no sequence it should test the firmware snapshot", stored: api.DeviceStatus{Firmware: &api.FirmwareStatus{BootID: "old-boot"}},
			checkPath: "/status/firmware", checkValue: &api.FirmwareStatus{BootID: "old-boot"}},
		{name: "When the old report has a sequence it should test the sequence", stored: api.DeviceStatus{Firmware: &api.FirmwareStatus{ReportSequence: lo.ToPtr(int64(100))}},
			checkPath: firmwareReportSequencePath, checkValue: int64(100)},
	} {
		t.Run(test.name, func(t *testing.T) {
			testFirmwareReportSequenceRecovery(t, &test.stored, test.checkPath, test.checkValue)
		})
	}
}

func testFirmwareReportSequenceRecovery(t *testing.T, stored *api.DeviceStatus, checkPath string, checkValue any) {
	t.Helper()
	ctx := context.Background()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	dataDir := t.TempDir()
	manager := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) {
		return systeminfo.FirmwareHostInfo{BootID: "new-boot"}, nil
	}, rw, dataDir)
	client := client.NewMockManagement(gomock.NewController(t))
	manager.ConfigureReportRecovery("device", client)
	watermark := firmwareReportSequenceRange
	gomock.InOrder(
		client.EXPECT().PatchDeviceStatusWithResult(gomock.Any(), "device", api.PatchRequest{
			{Op: api.Test, Path: "/metadata/name", Value: "device"},
		}).Return(&api.Device{Status: stored}, nil),
		client.EXPECT().PatchDeviceStatusWithResult(gomock.Any(), "device", gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, patch api.PatchRequest, _ ...agentclient.RequestEditorFn) (*api.Device, error) {
				pending, err := rw.ReadFile(manager.sequencePath)
				require.NoError(t, err)
				require.Equal(t, strconv.FormatInt(-watermark, 10), string(pending))
				require.Len(t, patch, 2)
				require.Equal(t, api.PatchRequest{
					{Op: api.Test, Path: checkPath, Value: checkValue},
				}, patch[:1])
				require.Equal(t, "/status/firmware", patch[1].Path)
				reset := patch[1].Value.(api.FirmwareStatus)
				require.Equal(t, "new-boot", reset.BootID)
				require.WithinDuration(t, time.Now(), reset.ObservedAt, time.Minute)
				require.Equal(t, &watermark, reset.ReportSequence)
				require.True(t, *reset.ReadinessOnly)
				require.Nil(t, reset.Support)
				return &api.Device{Status: &api.DeviceStatus{Firmware: &reset}}, nil
			}),
	)
	var report api.DeviceStatus
	require.NoError(t, manager.Status(ctx, &report))
	require.Equal(t, lo.ToPtr(watermark+1), report.Firmware.ReportSequence)
}
