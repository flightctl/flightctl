//go:build linux

package packagemodemigration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	e2e "github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/stretchr/testify/require"
)

func TestWaitForEnrollmentRequestRespectsDeadline(t *testing.T) {
	srv := blockingServer(t)

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = e2e.WaitForEnrollmentRequestWithContext(ctx, client, "test-id", 50*time.Millisecond)
	elapsed := time.Since(start)

	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, elapsed, 2*time.Second, "must unblock near the deadline, not hang")
}

func TestWaitForEnrollmentRequestSucceeds(t *testing.T) {
	// A server that returns a valid enrollment request on GET.
	er := v1beta1.EnrollmentRequest{Metadata: v1beta1.ObjectMeta{Name: strPtr("test-id")}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(er); err != nil {
			t.Errorf("encoding enrollment request response: %v", err)
		}
	}))
	defer srv.Close()

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	result, err := e2e.WaitForEnrollmentRequestWithContext(context.Background(), client, "test-id", 50*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestApproveEnrollmentRespectsDeadline(t *testing.T) {
	srv := blockingServer(t)

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = e2e.ApproveEnrollmentWithContext(ctx, client, "test-id", map[string]string{"key": "val"})
	elapsed := time.Since(start)

	require.Error(t, err)
	require.Less(t, elapsed, 2*time.Second)
}

func TestApproveEnrollmentPreservesLabels(t *testing.T) {
	var receivedLabels map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var approval v1beta1.EnrollmentRequestApproval
		if err := json.NewDecoder(r.Body).Decode(&approval); err != nil {
			// A partial decode can still populate Labels. Rejecting the
			// request keeps the label assertions below from passing on a body
			// the handler never fully understood.
			t.Errorf("decoding approval request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if approval.Labels != nil {
			receivedLabels = *approval.Labels
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	err = e2e.ApproveEnrollmentWithContext(context.Background(), client, "test-id",
		map[string]string{"fleet": "my-fleet", "test-id": "abc"})
	require.NoError(t, err)
	require.Equal(t, "my-fleet", receivedLabels["fleet"])
	require.Equal(t, "abc", receivedLabels["test-id"])
}

func TestCheckDeviceOnlineRespectsDeadline(t *testing.T) {
	srv := blockingServer(t)

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = e2e.CheckDeviceOnlineWithContext(ctx, client, "test-device")
	elapsed := time.Since(start)

	require.Error(t, err)
	require.Less(t, elapsed, 2*time.Second)
}

func TestCheckDeviceOnlineReturnsNilWhenNotReady(t *testing.T) {
	// Return a device that is NOT online.
	device := v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{Name: strPtr("test-device")},
		Status: &v1beta1.DeviceStatus{
			Summary: v1beta1.DeviceSummaryStatus{Status: v1beta1.DeviceSummaryStatusDegraded},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(device); err != nil {
			t.Errorf("encoding device response: %v", err)
		}
	}))
	defer srv.Close()

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	result, err := e2e.CheckDeviceOnlineWithContext(context.Background(), client, "test-device")
	require.NoError(t, err)
	require.Nil(t, result, "non-online device must return nil")
}

func TestCheckDeviceOnlineReturnsDeviceWhenOnline(t *testing.T) {
	device := v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{Name: strPtr("test-device")},
		Status: &v1beta1.DeviceStatus{
			Summary: v1beta1.DeviceSummaryStatus{Status: v1beta1.DeviceSummaryStatusOnline},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(device); err != nil {
			t.Errorf("encoding device response: %v", err)
		}
	}))
	defer srv.Close()

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	result, err := e2e.CheckDeviceOnlineWithContext(context.Background(), client, "test-device")
	require.NoError(t, err)
	require.NotNil(t, result, "online device must be returned")
}

func TestPreCanceledContextReturnsImmediately(t *testing.T) {
	var requestCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := apiclient.NewClientWithResponses(srv.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled

	_, err = e2e.WaitForEnrollmentRequestWithContext(ctx, client, "test-id", 50*time.Millisecond)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
}

func strPtr(s string) *string { return &s }

// blockingServer returns a test server whose handler blocks until the test
// finishes, so a client deadline is what ends the request. The release channel
// is closed before the server is, so teardown does not wait out a fixed sleep.
func blockingServer(t *testing.T) *httptest.Server {
	t.Helper()

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// Cleanups run in reverse order, so the release registered last runs
	// first and Close never blocks on an in-flight handler.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	return srv
}
