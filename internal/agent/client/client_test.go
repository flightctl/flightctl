package client

import (
	"context"
	"encoding/json"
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
	require.NotNil(device.Device)
	require.Equal("true", (*device.Device.Metadata.Annotations)[api.DeviceAnnotationRenderedConsoleOnly])
}

func TestManagementClient_GetRenderedDevicePreservesPrivateTransportAndReadinessPair(t *testing.T) {
	const canary = "private-transport-canary"
	var gotBootID, gotSequence string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBootID = r.URL.Query().Get("firmwareBootID")
		gotSequence = r.URL.Query().Get("firmwareReportSequence")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err := fmt.Fprintf(w, `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"device"},"firmwareTransport":{"apiVersion":"firmware-transport/v1","sources":[{"repository":"payload","url":"https://firmware.example/","auth":{"modes":["bearer"],"token":%q}}]}}`, canary)
		require.NoError(t, err)
	}))
	defer server.Close()

	config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
	httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
	require.NoError(t, err)
	bootID := "boot-current"
	sequence := int64(8)
	rendered, statusCode, _, err := NewManagement(httpClient, nil).GetRenderedDevice(context.Background(), "device", &RenderedDeviceParams{
		FirmwareBootID:         &bootID,
		FirmwareReportSequence: &sequence,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, statusCode)
	require.Equal(t, bootID, gotBootID)
	require.Equal(t, "8", gotSequence)
	require.NotNil(t, rendered)
	require.Equal(t, "device", *rendered.Device.Metadata.Name)
	require.Contains(t, string(rendered.FirmwareTransport), canary)
	deviceJSON, err := json.Marshal(rendered.Device)
	require.NoError(t, err)
	require.NotContains(t, string(deviceJSON), canary, "credentials must stay outside the core Device")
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
