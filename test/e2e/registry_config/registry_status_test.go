package registry_config_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/stretchr/testify/require"
)

// TestWaitForRegistryDeviceStatusRetainsVersionError checks that an interrupted poll preserves the last status diagnosis.
func TestWaitForRegistryDeviceStatusRetainsVersionError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) > 1 {
			cancel()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"metadata":{"name":"device"},"status":{}}`)
	}))
	defer server.Close()
	client, err := apiclient.NewClientWithResponses(server.URL, apiclient.WithHTTPClient(server.Client()))
	require.NoError(t, err)

	err = waitForRegistryDeviceStatus(ctx, &e2e.Harness{Client: client}, "device", "a rendered version", registryRenderAtLeast(2))
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "parse desired version")
}
