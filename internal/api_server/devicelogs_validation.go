package apiserver

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/transport"
	"github.com/getkin/kin-openapi/openapi3"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
)

// newV1Beta1OapiMiddleware validates v1beta1 requests against the spec. The
// device logs endpoint reports a request the spec refuses with the same
// InvalidParameters reason its own validation uses, so a client classifying
// log errors by reason sees one answer whichever check refused the request.
func newV1Beta1OapiMiddleware(spec *openapi3.T) func(http.Handler) http.Handler {
	build := func(errorHandler func(http.ResponseWriter, string, int)) func(http.Handler) http.Handler {
		return oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{
			ErrorHandler:          errorHandler,
			MultiErrorHandler:     OapiMultiErrorHandler,
			SilenceServersWarning: true, // Suppress Host header mismatch warnings
		})
	}
	general := build(OapiErrorHandlerForVersion(versioning.V1Beta1))
	deviceLogs := build(deviceLogsOapiErrorHandler)

	return func(next http.Handler) http.Handler {
		generalHandler := general(next)
		deviceLogsHandler := deviceLogs(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isDeviceLogsRequest(r) {
				deviceLogsHandler.ServeHTTP(w, r)
				return
			}
			generalHandler.ServeHTTP(w, r)
		})
	}
}

func deviceLogsOapiErrorHandler(w http.ResponseWriter, message string, statusCode int) {
	if statusCode != http.StatusBadRequest {
		OapiErrorHandlerForVersion(versioning.V1Beta1)(w, message, statusCode)
		return
	}
	transport.WriteJSONFailureForVersion(w, versioning.V1Beta1,
		domain.NewFailureStatus(http.StatusBadRequest, devicelogs.ReasonInvalidParameters, fmt.Sprintf("API Error: %s", message)))
}

// isDeviceLogsRequest matches GET .../devices/{name}/logs.
func isDeviceLogsRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	n := len(segments)
	return n >= 3 && segments[n-1] == "logs" && segments[n-2] != "" && segments[n-3] == "devices"
}
