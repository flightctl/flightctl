package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/stretchr/testify/require"
)

func TestV1Beta1OapiMiddlewareReportsLogParameterFailures(t *testing.T) {
	spec, err := corev1beta1.GetSpec()
	require.NoError(t, err)
	middleware := newV1Beta1OapiMiddleware(spec)
	reached := false
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantReason string
	}{
		{
			name:       "When tailLines is below its minimum it should report InvalidParameters",
			path:       "/api/v1/devices/dev/logs?source=journal&tailLines=0",
			wantStatus: http.StatusBadRequest,
			wantReason: devicelogs.ReasonInvalidParameters,
		},
		{
			name:       "When the source is not a known value it should report InvalidParameters",
			path:       "/api/v1/devices/dev/logs?source=bogus",
			wantStatus: http.StatusBadRequest,
			wantReason: devicelogs.ReasonInvalidParameters,
		},
		{
			name:       "When another endpoint fails validation it should keep the generic reason",
			path:       "/api/v1/devices?limit=notanumber",
			wantStatus: http.StatusBadRequest,
			wantReason: "Bad Request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached = false
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tt.path, nil))

			require.Equal(t, tt.wantStatus, recorder.Code, recorder.Body.String())
			require.False(t, reached)
			var status corev1beta1.Status
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &status))
			require.Equal(t, tt.wantReason, status.Reason)
		})
	}

	t.Run("When a log request is valid it should reach the handler", func(t *testing.T) {
		reached = false
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev/logs?source=journal&tailLines=5", nil))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.True(t, reached)
	})
}
