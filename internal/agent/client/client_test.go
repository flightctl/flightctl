package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
)

func TestNewFromConfigWithRetry(t *testing.T) {
	require := require.New(t)
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, err := w.Write([]byte("Server error"))
			require.NoError(err)
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte(`{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"test"}}`))
			require.NoError(err)
		}
	}))
	defer server.Close()

	config := &baseclient.Config{
		Service: baseclient.Service{
			Server: server.URL,
		},
	}

	retryConfig := poll.Config{
		BaseDelay: 10 * time.Millisecond,
		Factor:    2.0,
		MaxDelay:  100 * time.Millisecond,
		MaxSteps:  3,
	}

	log := log.NewPrefixLogger("test")
	client, err := NewFromConfig(config, log, WithHTTPRetry(retryConfig))
	require.NoError(err)
	require.NotNil(client)

	// trigger retries
	ctx := context.Background()
	resp, err := client.GetRenderedDeviceWithResponse(ctx, "test", nil)
	require.NoError(err)

	// should succeeded after 3 attempts
	require.Equal(3, attempts)
	require.Equal(http.StatusOK, resp.StatusCode())
}

func TestManagementClient_StatusConflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(statusConflictResponse))
	defer server.Close()

	config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
	httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
	require.NoError(t, err)

	management := NewManagement(httpClient, nil)
	err = management.UpdateDeviceStatus(context.Background(), "test-device", api.Device{})
	require.ErrorIs(t, err, ErrStatusConflict)
}

func TestManagementClient_DeviceNotFoundHandling(t *testing.T) {
	require := require.New(t)

	t.Run("returns ErrDeviceNotFound for 404 with device not found content", func(t *testing.T) {
		// Create a test server that returns 404 with device not found content
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, err := w.Write([]byte(`Device of name "test-device" not found`))
			require.NoError(err)
		}))
		defer server.Close()

		// Create management client
		config := &baseclient.Config{
			Service: baseclient.Service{
				Server: server.URL,
			},
		}

		retryConfig := poll.Config{
			BaseDelay: 10 * time.Millisecond,
			Factor:    2.0,
			MaxDelay:  100 * time.Millisecond,
			MaxSteps:  3,
		}

		log := log.NewPrefixLogger("test")
		httpClient, err := NewFromConfig(config, log, WithHTTPRetry(retryConfig))
		require.NoError(err)
		require.NotNil(httpClient)

		// Create management client wrapper
		managementClient := NewManagement(httpClient, nil)

		// Call GetRenderedDevice
		ctx := context.Background()
		device, statusCode, _, err := managementClient.GetRenderedDevice(ctx, "test-device", nil)

		// Verify the response
		if err == nil {
			t.Logf("Expected error but got nil. StatusCode: %d, Device: %v", statusCode, device)
		}
		require.Error(err)
		require.Equal(ErrDeviceNotFound, err)
		require.Equal(http.StatusNotFound, statusCode)
		require.Nil(device)
	})

	t.Run("returns generic 404 for 404 without device not found content", func(t *testing.T) {
		// Create a test server that returns 404 without device not found content
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, err := w.Write([]byte(`Resource not found`))
			require.NoError(err)
		}))
		defer server.Close()

		// Create management client
		config := &baseclient.Config{
			Service: baseclient.Service{
				Server: server.URL,
			},
		}

		retryConfig := poll.Config{
			BaseDelay: 10 * time.Millisecond,
			Factor:    2.0,
			MaxDelay:  100 * time.Millisecond,
			MaxSteps:  3,
		}

		log := log.NewPrefixLogger("test")
		httpClient, err := NewFromConfig(config, log, WithHTTPRetry(retryConfig))
		require.NoError(err)
		require.NotNil(httpClient)

		// Create management client wrapper
		managementClient := NewManagement(httpClient, nil)

		// Call GetRenderedDevice
		ctx := context.Background()
		device, statusCode, _, err := managementClient.GetRenderedDevice(ctx, "test-device", nil)

		// Verify the response - should be generic 404, not ErrDeviceNotFound
		require.NoError(err)
		require.Equal(http.StatusNotFound, statusCode)
		require.Nil(device)
	})

	t.Run("returns generic 404 for 404 with empty body", func(t *testing.T) {
		// Create a test server that returns 404 with empty body
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			// No body written
		}))
		defer server.Close()

		// Create management client
		config := &baseclient.Config{
			Service: baseclient.Service{
				Server: server.URL,
			},
		}

		retryConfig := poll.Config{
			BaseDelay: 10 * time.Millisecond,
			Factor:    2.0,
			MaxDelay:  100 * time.Millisecond,
			MaxSteps:  3,
		}

		log := log.NewPrefixLogger("test")
		httpClient, err := NewFromConfig(config, log, WithHTTPRetry(retryConfig))
		require.NoError(err)
		require.NotNil(httpClient)

		// Create management client wrapper
		managementClient := NewManagement(httpClient, nil)

		// Call GetRenderedDevice
		ctx := context.Background()
		device, statusCode, _, err := managementClient.GetRenderedDevice(ctx, "test-device", nil)

		// Verify the response - should be generic 404, not ErrDeviceNotFound
		require.NoError(err)
		require.Equal(http.StatusNotFound, statusCode)
		require.Nil(device)
	})
}

func TestManagementClient_GetRenderedDeviceReturnsConsoleOnly202(t *testing.T) {
	require := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, err := w.Write([]byte(`{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"test-device","annotations":{"device-controller/renderedConsoleOnly":"true"}},"spec":{"consoles":[]}}`))
		require.NoError(err)
	}))
	defer server.Close()

	config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
	retryConfig := poll.Config{BaseDelay: 10 * time.Millisecond, Factor: 2.0, MaxDelay: 100 * time.Millisecond, MaxSteps: 3}
	logger := log.NewPrefixLogger("test")
	httpClient, err := NewFromConfig(config, logger, WithHTTPRetry(retryConfig))
	require.NoError(err)
	managementClient := NewManagement(httpClient, nil)

	device, statusCode, _, err := managementClient.GetRenderedDevice(context.Background(), "test-device", nil)
	require.NoError(err)
	require.Equal(http.StatusAccepted, statusCode)
	require.NotNil(device)
	require.Equal("true", (*device.Metadata.Annotations)[api.DeviceAnnotationRenderedConsoleOnly])
}

func TestUpdateDeviceStatusRecognizesFirmwareSequenceConflict(t *testing.T) {
	for _, reason := range []string{api.StatusReasonFirmwareReportSequenceConflict, "Conflict"} {
		t.Run(reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, err := fmt.Fprintf(w, `{"code":409,"reason":%q}`, reason)
				require.NoError(t, err)
			}))
			defer server.Close()
			config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
			httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			err = NewManagement(httpClient, nil).UpdateDeviceStatus(context.Background(), "device", api.Device{})
			require.Error(t, err)
			if reason == api.StatusReasonFirmwareReportSequenceConflict {
				require.ErrorIs(t, err, ErrFirmwareReportSequenceConflict)
			} else {
				require.NotErrorIs(t, err, ErrFirmwareReportSequenceConflict)
			}
		})
	}
}

func statusConflictResponse(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusConflict)
}

func TestGetRenderedDeviceDistinguishesEnrollmentGate(t *testing.T) {
	tests := []struct {
		name    string
		message string
		reason  string
		wantErr bool
	}{
		{name: "When the enrollment gate reason is reported it should preserve the conflict", message: "render blocked", reason: api.StatusReasonEnrollmentHooksGated},
		{name: "When an older server reports the gate message it should preserve the conflict", message: api.StatusMessageEnrollmentHooksGated + " (reason: Pending)", reason: http.StatusText(http.StatusConflict)},
		{name: "When an older server omits the reason it should preserve the conflict", message: api.StatusMessageEnrollmentHooksGated + " (reason: Pending)"},
		{name: "When another reason uses the gate message it should reject the conflict", message: api.StatusMessageEnrollmentHooksGated + " (reason: Pending)", reason: "OtherConflict", wantErr: true},
		{name: "When no rendered version exists it should reject the conflict", message: "no rendered version", reason: http.StatusText(http.StatusConflict), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := renderedConflictServer(t, tt.message, tt.reason)
			defer server.Close()
			config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
			httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			device, code, _, err := NewManagement(httpClient, nil).GetRenderedDevice(context.Background(), "device", nil)
			require.Nil(t, device)
			require.Equal(t, http.StatusConflict, code)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func renderedConflictServer(t *testing.T, message, reason string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if _, err := fmt.Fprintf(w, `{"code":409,"reason":%q,"message":%q}`, reason, message); err != nil {
			t.Errorf("write rendered conflict response: %v", err)
		}
	}))
}
