package device

import (
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func renderedDeviceWithLogSession() *domain.Device {
	annotations := map[string]string{domain.DeviceAnnotationRenderedVersion: "7"}
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev"), Annotations: &annotations},
		Spec: &domain.DeviceSpec{
			Os:          &domain.DeviceOsSpec{Image: "staged:latest"},
			LogSessions: &[]domain.DeviceLogSession{{SessionID: "session-a", ExpiresAt: time.Now()}},
		},
	}
}

func TestRenderedLogsNotificationResponseMarksTheResponse(t *testing.T) {
	require := require.New(t)
	device := renderedDeviceWithLogSession()

	response := renderedLogsNotificationResponse(device)

	require.Equal("true", (*response.Metadata.Annotations)[domain.DeviceAnnotationRenderedLogsOnly])
	require.Equal("7", (*response.Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion])
	require.Len(response.Spec.GetLogSessions(), 1)

	_, marked := (*device.Metadata.Annotations)[domain.DeviceAnnotationRenderedLogsOnly]
	require.False(marked, "when the response is marked the stored device should be left alone")
}

func TestRenderedLogSessionOnlyResponseWithholdsTheHeldSpec(t *testing.T) {
	require := require.New(t)
	device := renderedDeviceWithLogSession()

	response := renderedLogSessionOnlyResponse(device)

	require.Equal(domain.DeviceKind, response.Kind)
	require.Equal("dev", lo.FromPtr(response.Metadata.Name))
	require.Equal(map[string]string{domain.DeviceAnnotationRenderedLogsOnly: "true"}, *response.Metadata.Annotations)
	require.Len(response.Spec.GetLogSessions(), 1)
	require.Equal("session-a", response.Spec.GetLogSessions()[0].SessionID)
	require.Nil(response.Spec.Os, "no field of the held spec should be exposed")
	require.Nil(response.Spec.Consoles)
}

func TestRenderedLogSessionOnlyResponseCopiesTheSessionList(t *testing.T) {
	require := require.New(t)
	device := renderedDeviceWithLogSession()

	response := renderedLogSessionOnlyResponse(device)
	(*device.Spec.LogSessions)[0].SessionID = "mutated"

	require.Equal("session-a", response.Spec.GetLogSessions()[0].SessionID)
}

func TestRenderedLogSessionOnlyResponseToleratesAnAbsentSpec(t *testing.T) {
	require := require.New(t)

	response := renderedLogSessionOnlyResponse(&domain.Device{})
	require.NotNil(response.Spec)
	require.Empty(response.Spec.GetLogSessions())
}
