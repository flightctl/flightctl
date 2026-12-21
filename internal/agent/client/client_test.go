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

func TestGetDeviceStatusContractMapping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		wantErr error
	}{
		{
			name: "When the status read succeeds it should return the device",
			code: http.StatusOK,
			body: `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"device"},"status":{"agentStatusVersion":7}}`,
		},
		{
			name:    "When the status read is not routed it should report an unsupported contract",
			code:    http.StatusNotFound,
			body:    `{"code":404,"reason":"NotFound"}`,
			wantErr: ErrStatusContractUnsupported,
		},
		{
			name:    "When the status read is not allowed it should report an unsupported contract",
			code:    http.StatusMethodNotAllowed,
			body:    `{}`,
			wantErr: ErrStatusContractUnsupported,
		},
		{
			name:    "When the stored version is newer it should report a stale status version",
			code:    http.StatusConflict,
			body:    `{"code":409,"reason":"StaleStatusVersion"}`,
			wantErr: ErrStaleStatusVersion,
		},
		{
			name: "When the status read fails it should return a generic error",
			code: http.StatusInternalServerError,
			body: `{"code":500,"reason":"InternalServerError"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				_, err := w.Write([]byte(tc.body))
				require.NoError(t, err)
			}))
			defer server.Close()
			config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
			httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			device, statusCode, err := NewManagement(httpClient, nil).GetDeviceStatus(context.Background(), "device")
			require.Equal(t, tc.code, statusCode)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, device)
				return
			}
			if tc.code == http.StatusOK {
				require.NoError(t, err)
				require.NotNil(t, device)
				require.Equal(t, "device", *device.Metadata.Name)
				require.NotNil(t, device.Status)
				require.Equal(t, int64(7), *device.Status.AgentStatusVersion)
				return
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrStatusContractUnsupported)
			require.NotErrorIs(t, err, ErrStaleStatusVersion)
		})
	}
}

func TestUpdateDeviceStatusRecognizesStatusRejections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		code   int
		want   error
	}{
		{name: "When the reason is a stale status version it should report a stale version", code: http.StatusConflict, reason: api.StatusReasonStaleStatusVersion, want: ErrStaleStatusVersion},
		{name: "When the reason is a hook transition conflict it should report the hook conflict", code: http.StatusConflict, reason: api.StatusReasonEnrollmentHookTransitionConflict, want: ErrEnrollmentHookTransitionConflict},
		{name: "When the reason is another conflict it should report neither conflict", code: http.StatusConflict, reason: "Conflict"},
		{name: "When the server rejects the status fields it should identify the bad request", code: http.StatusBadRequest, reason: "BadRequest", want: ErrStatusWriteBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				_, err := fmt.Fprintf(w, `{"code":%d,"reason":%q}`, tc.code, tc.reason)
				require.NoError(t, err)
			}))
			defer server.Close()
			config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
			httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			err = NewManagement(httpClient, nil).UpdateDeviceStatus(context.Background(), "device", api.Device{})
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NotErrorIs(t, err, ErrStaleStatusVersion)
			require.NotErrorIs(t, err, ErrEnrollmentHookTransitionConflict)
		})
	}
}

func TestUpdateDeviceStatusVerifiesFirmwareWasStored(t *testing.T) {
	version := int64(1)
	request := api.Device{Status: &api.DeviceStatus{
		AgentStatusVersion: &version,
		Firmware:           &api.FirmwareStatus{BootID: "boot"},
	}}
	for _, tc := range []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name: "When the response contains firmware it should accept the write",
			body: `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"device"},"status":{"agentStatusVersion":1,"firmware":{"bootID":"boot","components":[],"observedAt":"2026-01-01T00:00:00Z"}}}`,
		},
		{
			name:    "When the response omits firmware it should report an unsupported contract",
			body:    `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"device"},"status":{"agentStatusVersion":1}}`,
			wantErr: ErrStatusContractUnsupported,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, err := w.Write([]byte(tc.body))
				require.NoError(t, err)
			}))
			defer server.Close()
			config := &baseclient.Config{Service: baseclient.Service{Server: server.URL}}
			httpClient, err := NewFromConfig(config, log.NewPrefixLogger("test"))
			require.NoError(t, err)

			err = NewManagement(httpClient, nil).UpdateDeviceStatus(context.Background(), "device", request)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
