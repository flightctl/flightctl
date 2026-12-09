package client

import (
	"net/http"
	"net/http/httptest"
	"testing"

	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAcquisitionRenderRequiresFullResponse(t *testing.T) {
	const rendered = `{"metadata":{"name":"device","annotations":{"device-controller/renderedVersion":"1"}},"spec":{}}`
	const console = `{"metadata":{"name":"device","annotations":{"device-controller/renderedVersion":"1","device-controller/renderedConsoleOnly":"true"}},"spec":{}}`
	for _, tc := range []struct {
		name   string
		body   string
		isFull bool
	}{
		{name: "When the full render removes firmware it should confirm cancellation", body: rendered, isFull: true},
		{name: "When a console response omits firmware it should keep the attempt", body: console},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/devices/device/rendered", r.URL.Path)
				assert.Empty(t, r.URL.RawQuery)
				assert.Contains(t, r.Header.Get("Cache-Control"), "no-cache")
				_, err := w.Write([]byte(tc.body))
				assert.NoError(t, err)
			}))
			defer server.Close()

			httpClient, err := NewFromConfig(&baseclient.Config{Service: baseclient.Service{Server: server.URL}}, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			target, err := NewManagement(httpClient, nil).GetAcquisitionRender(t.Context(), "device")
			if tc.isFull {
				require.NoError(t, err)
				require.Equal(t, "1", target.Version())
				require.Nil(t, target.Spec.Firmware)
			} else {
				require.ErrorIs(t, err, ErrFirmwareRenderUnavailable)
				require.Nil(t, target)
			}
		})
	}
}
