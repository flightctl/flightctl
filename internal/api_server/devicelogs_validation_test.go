package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	server "github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/service/devicelogs"
	transportv1beta1 "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// deviceLogsEntry builds the request path a device log call actually travels:
// the shared OpenAPI request validator this server mounts, the versioned
// router it mounts it on, and the generated handler that binds the query
// string before the transport sees it.
//
// Only the far end is stood in for. The service is the stand-in with no agent
// link dispatch layer, so it validates exactly as the real one does and then
// answers 503 rather than reaching for a device; a 400 from this stack
// therefore proves both the reason and that nothing was dispatched.
func deviceLogsEntry(t *testing.T) http.Handler {
	t.Helper()

	swagger, err := corev1beta1.GetSpec()
	require.NoError(t, err)

	// Constructed exactly as the server constructs it, so the test cannot
	// drift from production by configuring validation differently.
	middleware := newV1Beta1OapiMiddleware(swagger)

	handler := transportv1beta1.NewTransportHandler(
		nil, nil, nil, devicelogs.NewUnavailableServiceHandler(), nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, convert.NewConverter(), nil, nil, nil, nil)

	versioned := versioning.NewRouter(versioning.RouterConfig{
		Middlewares: []versioning.Middleware{middleware},
		RegisterRoutes: func(r chi.Router) {
			server.HandlerWithOptions(&customTransportHandler{handler}, server.ChiServerOptions{
				BaseRouter: r,
				ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
					OapiErrorHandlerForVersion(versioning.V1Beta1)(w, err.Error(), http.StatusBadRequest)
				},
			})
		},
	})

	// Mounted where the server mounts it, so the path the validator matches
	// against the spec is the path the router resolves.
	root := chi.NewRouter()
	root.Mount(server.ServerUrlApiv1, versioned)
	return root
}

type logsResult struct {
	code   int
	reason string
	body   string
}

func callDeviceLogs(t *testing.T, entry http.Handler, query string) logsResult {
	t.Helper()
	w := httptest.NewRecorder()
	entry.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?"+query, nil))

	var status corev1beta1.Status
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	return logsResult{code: w.Code, reason: status.Reason, body: w.Body.String()}
}

// TestDeviceLogsPathRefusalsAtTheServerEntry is the acceptance check for the
// path reasons, taken where a caller actually meets them.
//
// A transport-level test cannot answer this on its own: the OpenAPI request
// validator runs ahead of the handler and can refuse a parameter before the
// service ever sees it, which is a different answer from the one the service
// would have given.
func TestDeviceLogsPathRefusalsAtTheServerEntry(t *testing.T) {
	entry := deviceLogsEntry(t)

	overLimit := "/var/log/" + strings.Repeat("a", 4096)
	atLimit := "/var/log/" + strings.Repeat("a", 4096-len("/var/log/"))

	testCases := []struct {
		name   string
		query  string
		code   int
		reason string
	}{
		{
			name:   "When a supplied path is over the length bound it should be refused as not permitted",
			query:  "source=file&path=" + overLimit,
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
		},
		{
			name:   "When a supplied path escapes the permitted root it should be refused as not permitted",
			query:  "source=file&path=/etc/shadow",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
		},
		{
			name:   "When a supplied path ends with a separator it should be refused as not permitted",
			query:  "source=file&path=/var/log/sub/",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
		},
		{
			name:   "When the file path is omitted it should be an incomplete request",
			query:  "source=file",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
		},
		{
			name:   "When the file path is written empty it should be an incomplete request",
			query:  "source=file&path=",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
		},
		{
			name:   "When a journal request carries a path it should be an incomplete request",
			query:  "source=journal&path=/var/log/messages",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
		},
		{
			// The bound itself is unmoved: a path of exactly the maximum is
			// judged on its root and, being legal, reaches dispatch.
			name:   "When a supplied path is exactly the length bound it should reach dispatch",
			query:  "source=file&path=" + atLimit,
			code:   http.StatusServiceUnavailable,
			reason: devicelogs.ReasonDeviceUnreachable,
		},
		{
			name:   "When a legal file request is made it should reach dispatch",
			query:  "source=file&path=/var/log/messages&tailLines=10",
			code:   http.StatusServiceUnavailable,
			reason: devicelogs.ReasonDeviceUnreachable,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := callDeviceLogs(t, entry, tc.query)
			require.Equal(t, tc.code, got.code, "body: %s", got.body)
			require.Equal(t, tc.reason, got.reason, "body: %s", got.body)
		})
	}
}

// TestDeviceLogsSchemaValidationStillApplies guards the other half: moving a
// bound out of the schema must not stop the validator from refusing anything
// else the spec forbids, and must not let an unknown parameter or a wrong type
// through.
func TestDeviceLogsSchemaValidationStillApplies(t *testing.T) {
	entry := deviceLogsEntry(t)

	testCases := []struct {
		name  string
		query string
	}{
		{name: "an absent required source", query: "path=/var/log/messages"},
		{name: "a source outside the enumeration", query: "source=syslog"},
		{name: "a non-integer tailLines", query: "source=journal&tailLines=lots"},
		{name: "a non-boolean follow", query: "source=journal&follow=perhaps"},
		{name: "a boot outside the enumeration", query: "source=journal&boot=next"},
		{name: "a unit pattern over its own bound", query: "source=journal&units=" + strings.Repeat("u", 300)},
	}

	for _, tc := range testCases {
		t.Run("When the request carries "+tc.name+" it should still be refused", func(t *testing.T) {
			got := callDeviceLogs(t, entry, tc.query)
			require.Equal(t, http.StatusBadRequest, got.code, "body: %s", got.body)
		})
	}
}
