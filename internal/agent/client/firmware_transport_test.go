package client

import (
	"net/http"
	"net/http/httptest"
	"testing"

	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetFirmwareTransport(t *testing.T) {
	const valid = `{"apiVersion":"firmware-transport/v1","sources":[{"repository":"artifact","url":"https://firmware.example.test/","auth":{"modes":["bearer"],"token":"agent-canary"}}]}`
	for _, test := range []struct {
		name, body, cache string
		code              int
	}{
		{name: "When sources match it should return the requested binding", body: valid, cache: "no-store", code: http.StatusOK},
		{name: "When the render is stale it should hold acquisition", body: valid, cache: "no-store", code: http.StatusConflict},
		{name: "When the response can be cached it should reject it", body: valid, code: http.StatusOK},
		{name: "When the source differs it should reject it", body: `{"apiVersion":"firmware-transport/v1","sources":[{"repository":"other","url":"https://firmware.example.test/"}]}`, cache: "no-store", code: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/devices/device/firmwaretransport", r.URL.Path)
				assert.Equal(t, "13", r.URL.Query().Get("renderedVersion"))
				assert.Equal(t, "boot", r.URL.Query().Get("firmwareBootID"))
				assert.Equal(t, "17", r.URL.Query().Get("firmwareReportSequence"))
				assert.Equal(t, []string{"artifact"}, r.URL.Query()["repository"])
				if test.cache != "" {
					w.Header().Set("Cache-Control", test.cache)
				}
				w.WriteHeader(test.code)
				_, err := w.Write([]byte(test.body))
				assert.NoError(t, err)
			}))
			defer server.Close()

			httpClient, err := NewFromConfig(&baseclient.Config{Service: baseclient.Service{Server: server.URL}}, log.NewPrefixLogger("test"))
			require.NoError(t, err)
			binding, err := NewManagement(httpClient, nil).GetFirmwareTransport(t.Context(), "device", agentclient.GetFirmwareTransportParams{
				RenderedVersion: "13", FirmwareBootID: "boot", FirmwareReportSequence: 17, Repository: []string{"artifact"},
			})
			if test.body == valid && test.cache == "no-store" && test.code == http.StatusOK {
				require.NoError(t, err)
				require.Len(t, binding.Sources, 1)
				require.NotNil(t, binding.Sources[0].Auth)
				require.Equal(t, "agent-canary", binding.Sources[0].Auth.Token)
			} else {
				require.ErrorIs(t, err, ErrFirmwareTransportUnavailable)
				require.Empty(t, binding.Sources)
			}
		})
	}
}
