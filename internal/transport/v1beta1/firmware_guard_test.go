package transportv1beta1

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRejectFirmware(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{
			name:       "When a device create contains firmware it should reject",
			method:     http.MethodPost,
			path:       "/api/v1/devices",
			body:       `{"metadata":{"name":"device"},"spec":{"firmware":{"items":[]}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a device replace contains firmware it should reject",
			method:     http.MethodPut,
			path:       "/api/v1/devices/device",
			body:       `{"metadata":{"name":"device"},"spec":{"firmware":null}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a fleet create contains template firmware it should reject",
			method:     http.MethodPost,
			path:       "/api/v1/fleets",
			body:       `{"metadata":{"name":"fleet"},"spec":{"template":{"spec":{"firmware":{"items":[]}}}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a device patch targets firmware it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/devices/device",
			body:       `[{"op":"add","path":"/spec/firmware","value":{}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a fleet patch targets a firmware child it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/fleets/fleet",
			body:       `[{"op":"replace","path":"/spec/template/spec/firmware/items/0","value":{}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a device patch replaces the spec with firmware it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/devices/device",
			body:       `[{"op":"replace","path":"/spec","value":{"firmware":{"items":[]}}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a device patch copies firmware to a public field it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/devices/device",
			body:       `[{"op":"copy","from":"/spec/firmware","path":"/metadata/labels/firmware"}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a fleet patch moves an ancestor containing firmware it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/fleets/fleet",
			body:       `[{"op":"move","from":"/spec/template/spec","path":"/spec/template/spec"}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a device patch replaces the spec without firmware it should pass",
			method:     http.MethodPatch,
			path:       "/api/v1/devices/device",
			body:       `[{"op":"replace","path":"/spec","value":{"os":{"image":"quay.io/test/os:latest"}}}]`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "When a fleet patch replaces the template with firmware it should reject",
			method:     http.MethodPatch,
			path:       "/api/v1/fleets/fleet",
			body:       `[{"op":"replace","path":"/spec/template","value":{"spec":{"firmware":{"items":[]}}}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "When a fleet patch replaces the template spec without firmware it should pass",
			method:     http.MethodPatch,
			path:       "/api/v1/fleets/fleet",
			body:       `[{"op":"replace","path":"/spec/template/spec","value":{"os":{"image":"quay.io/test/os:latest"}}}]`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "When a device patch only changes metadata it should pass",
			method:     http.MethodPatch,
			path:       "/api/v1/devices/device",
			body:       `[{"op":"add","path":"/metadata/labels/site","value":"lab"}]`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "When a fleet write has no firmware it should pass",
			method:     http.MethodPut,
			path:       "/api/v1/fleets/fleet",
			body:       `{"metadata":{"name":"fleet"},"spec":{"template":{"spec":{"os":{"image":"quay.io/test/os:latest"}}}}}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "When a status write contains firmware it should pass",
			method:     http.MethodPut,
			path:       "/api/v1/devices/device/status",
			body:       `{"status":{"firmware":{}}}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "When a read contains firmware it should pass",
			method:     http.MethodGet,
			path:       "/api/v1/devices/device",
			body:       `{"spec":{"firmware":{}}}`,
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var receivedBody string
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				receivedBody = string(body)
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			recorder := httptest.NewRecorder()
			RejectFirmware(next).ServeHTTP(recorder, req)

			require.Equal(t, tt.wantStatus, recorder.Code)
			if tt.wantStatus == http.StatusOK {
				require.Equal(t, tt.body, receivedBody)
				return
			}
			require.Empty(t, receivedBody)
			require.Contains(t, recorder.Body.String(), firmwareUnsupportedMessage)
		})
	}
}
