package spec

import (
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
)

func logSessionOnlyDevice() *v1beta1.Device {
	annotations := map[string]string{v1beta1.DeviceAnnotationRenderedLogsOnly: "true"}
	return &v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{Annotations: &annotations},
		Spec: &v1beta1.DeviceSpec{LogSessions: &[]v1beta1.DeviceLogSession{
			{SessionID: "session-a"},
		}},
	}
}

func TestIsLogSessionOnlyResponse(t *testing.T) {
	testCases := []struct {
		name   string
		device *v1beta1.Device
		want   bool
	}{
		{name: "When there is no device it should not be a log session response"},
		{name: "When there are no annotations it should not be a log session response", device: &v1beta1.Device{}},
		{name: "When the marker is present it should be a log session response", device: logSessionOnlyDevice(), want: true},
		{
			name: "When the console marker is present it should not be a log session response",
			device: &v1beta1.Device{Metadata: v1beta1.ObjectMeta{Annotations: &map[string]string{
				v1beta1.DeviceAnnotationRenderedConsoleOnly: "true",
			}}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isLogSessionOnlyResponse(tc.device))
		})
	}
}

func TestDevicePublisher_LogSessionOnlyUpdate(t *testing.T) {
	require := require.New(t)
	v := setupWithInitialVersion(t, "7")
	defer v.finish()

	logWatcher := v.notifier.WatchLogSessions()
	update := logSessionOnlyDevice()
	v.mockClient.EXPECT().GetRenderedDevice(gomock.Any(), v.deviceName, gomock.Any()).
		Return(update, http.StatusOK, false, nil)

	require.NoError(v.notifier.pollAndPublish(v.ctx))

	published, popped, err := logWatcher.TryPop()
	require.NoError(err)
	require.True(popped)
	require.Equal(update, published)

	_, popped, err = v.watcher.TryPop()
	require.NoError(err)
	require.False(popped, "a log session must not reach the spec watcher")

	_, popped, err = v.consoleWatcher.TryPop()
	require.NoError(err)
	require.False(popped, "a log session must not reach the console watcher")

	require.Equal("7", v.notifier.lastKnownVersion,
		"when a log session wakes the poll it should not look like a new rendered version")
}

func TestDevicePublisher_ConsoleUpdateDoesNotReachTheLogSessionWatcher(t *testing.T) {
	require := require.New(t)
	v := setupWithInitialVersion(t, "7")
	defer v.finish()

	logWatcher := v.notifier.WatchLogSessions()
	annotations := map[string]string{v1beta1.DeviceAnnotationRenderedConsoleOnly: "true"}
	console := &v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{Annotations: &annotations},
		Spec:     &v1beta1.DeviceSpec{Consoles: &[]v1beta1.DeviceConsole{}},
	}
	v.mockClient.EXPECT().GetRenderedDevice(gomock.Any(), v.deviceName, gomock.Any()).
		Return(console, http.StatusOK, false, nil)

	require.NoError(v.notifier.pollAndPublish(v.ctx))

	_, popped, err := v.consoleWatcher.TryPop()
	require.NoError(err)
	require.True(popped)

	_, popped, err = logWatcher.TryPop()
	require.NoError(err)
	require.False(popped)
}

func TestStoppingThePublisherReleasesTheLogSessionWatcher(t *testing.T) {
	require := require.New(t)
	v := setupWithInitialVersion(t, "7")
	defer v.finish()

	logWatcher := v.notifier.WatchLogSessions()
	v.notifier.stop()

	// A watcher that is never released leaves the agent's log session manager
	// blocked in Pop for the rest of the process's life.
	_, err := logWatcher.Pop()
	require.Error(err, "stopping the publisher should release the log session watcher")
}
