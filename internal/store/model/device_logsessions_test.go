package model

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func renderedDeviceWithAnnotations(annotations map[string]string) *Device {
	annotations[domain.DeviceAnnotationRenderedVersion] = "7"
	return &Device{
		NamedResource: NamedResource{Name: "dev", Annotations: annotations},
		Spec:          MakeJSONField(domain.DeviceSpec{}),
	}
}

func logSessionAnnotation(t *testing.T, sessions ...domain.DeviceLogSession) string {
	t.Helper()
	encoded, err := json.Marshal(sessions)
	require.NoError(t, err)
	return string(encoded)
}

func TestRenderedDeviceCarriesLogSessions(t *testing.T) {
	require := require.New(t)
	expires := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	device := renderedDeviceWithAnnotations(map[string]string{
		domain.DeviceAnnotationLogs: logSessionAnnotation(t,
			domain.DeviceLogSession{SessionID: "session-a", ExpiresAt: expires},
			domain.DeviceLogSession{SessionID: "session-b", ExpiresAt: expires},
		),
	})

	rendered, err := device.ToApiResource(WithRendered(context.Background(), nil))
	require.NoError(err)
	require.NotNil(rendered.Spec.LogSessions)
	require.Equal([]domain.DeviceLogSession{
		{SessionID: "session-a", ExpiresAt: expires},
		{SessionID: "session-b", ExpiresAt: expires},
	}, rendered.Spec.GetLogSessions())
}

func TestRenderedDeviceHasAnEmptyLogSessionListWhenNoneArePending(t *testing.T) {
	require := require.New(t)
	device := renderedDeviceWithAnnotations(map[string]string{})

	rendered, err := device.ToApiResource(WithRendered(context.Background(), nil))
	require.NoError(err)
	require.NotNil(rendered.Spec.LogSessions)
	require.Empty(rendered.Spec.GetLogSessions())
}

func TestAPendingLogSessionKeepsTheRenderedDeviceFresh(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		wantDevice  bool
	}{
		{
			name:        "When nothing is pending the known version should short-circuit the read",
			annotations: map[string]string{},
		},
		{
			name: "When a log session is pending the known version should be ignored",
			annotations: map[string]string{
				domain.DeviceAnnotationLogs: logSessionAnnotation(t, domain.DeviceLogSession{SessionID: "session-a"}),
			},
			wantDevice: true,
		},
		{
			name: "When a console session is pending the known version should be ignored",
			annotations: map[string]string{
				domain.DeviceAnnotationConsole: `[{"sessionID":"c","sessionMetadata":"{}"}]`,
			},
			wantDevice: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			device := renderedDeviceWithAnnotations(tc.annotations)

			rendered, err := device.ToApiResource(WithRendered(context.Background(), lo.ToPtr("7")))
			require.NoError(err)
			if tc.wantDevice {
				require.NotNil(rendered)
				return
			}
			require.Nil(rendered)
		})
	}
}

func TestRenderedDeviceRejectsAMalformedLogSessionAnnotation(t *testing.T) {
	require := require.New(t)
	device := renderedDeviceWithAnnotations(map[string]string{domain.DeviceAnnotationLogs: "not-json"})

	_, err := device.ToApiResource(WithRendered(context.Background(), nil))
	require.Error(err)
	require.Contains(err.Error(), "log sessions")
}
