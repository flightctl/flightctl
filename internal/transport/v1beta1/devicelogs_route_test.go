package transportv1beta1

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiserver "github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/auth"
	authcommon "github.com/flightctl/flightctl/internal/auth/common"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/go-chi/chi/v5"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// logsRouter assembles the request path the server builds for the versioned
// API: the real authentication and authorization middleware, then the real
// OpenAPI request validator over the embedded document, then the generated
// route table in front of the transport handler.
//
// The validator is given the same options the server gives it, and in
// particular no AuthenticationFunc. That omission is deliberate: credentials
// are checked by the middleware above, not by the validator, so the test fails
// the same way the server would if the document ever asked the validator to
// authenticate.
func logsRouter(t *testing.T, authN authcommon.MultiAuthNMiddleware, authZ auth.AuthZMiddleware, svc devicelogs.Service) chi.Router {
	t.Helper()

	spec, err := api.GetSpec()
	require.NoError(t, err)

	log := logrus.New()
	log.SetOutput(io.Discard)

	router := chi.NewRouter()
	router.Use(auth.CreateAuthNMiddleware(authN, log))
	router.Use(auth.CreateAuthZMiddleware(authZ, log))
	router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{SilenceServersWarning: true}))
	apiserver.HandlerWithOptions(logsHandler(svc), apiserver.ChiServerOptions{BaseRouter: router, BaseURL: "/api/v1"})

	return router
}

// TestGetDeviceLogsRoute drives the assembled route with synthetic credentials
// and a stub service. The authorized case is the regression: it reaches the
// service rather than being refused by the validator. The remaining cases show
// that the refusals which should still happen are unaffected, and that each is
// produced by the component responsible for it.
func TestGetDeviceLogsRoute(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		query         string
		authenticated bool
		permitted     bool
		wantStatus    int
		wantCalls     int
	}{
		{"When an authenticated caller holds the logs permission it should reach the service", "source=journal", true, true, http.StatusOK, 1},
		{"When the caller presents no usable token it should still be refused by authentication", "source=journal", false, false, http.StatusUnauthorized, 0},
		{"When the caller lacks the logs permission it should still be refused by authorization", "source=journal", true, false, http.StatusForbidden, 0},
		{"When the source is outside the documented set it should still be refused by schema validation", "source=unsupported", true, true, http.StatusBadRequest, 0},
		{"When the required source is absent it should still be refused by schema validation", "", true, true, http.StatusBadRequest, 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			authN := authcommon.NewMockMultiAuthNMiddleware(ctrl)
			authN.EXPECT().GetAuthToken(gomock.Any()).Return("synthetic-token", nil).AnyTimes()
			if testCase.authenticated {
				identity := authcommon.NewMockIdentity(ctrl)
				identity.EXPECT().GetUsername().Return("synthetic-user").AnyTimes()
				provider := authcommon.NewMockAuthNMiddleware(ctrl)
				provider.EXPECT().GetIdentity(gomock.Any(), gomock.Any()).Return(identity, nil).AnyTimes()
				authN.EXPECT().ValidateTokenAndGetProvider(gomock.Any(), gomock.Any()).Return(provider, nil).AnyTimes()
			} else {
				authN.EXPECT().ValidateTokenAndGetProvider(gomock.Any(), gomock.Any()).Return(nil, errors.New("token not accepted")).AnyTimes()
			}

			// Pinning the arguments asserts that the permission the middleware
			// checks is still the one the route declares.
			authZ := auth.NewMockAuthZMiddleware(ctrl)
			authZ.EXPECT().CheckPermission(gomock.Any(), "devices/logs", "get").Return(testCase.permitted, nil).AnyTimes()

			svc := &stubLogService{
				stream: &recordedStream{records: []devicelogs.Record{{Content: "synthetic log line\n"}}},
				status: domain.StatusOK(),
			}

			request := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?"+testCase.query, nil)
			response := httptest.NewRecorder()
			logsRouter(t, authN, authZ, svc).ServeHTTP(response, request)

			require.Equal(t, testCase.wantStatus, response.Code, response.Body.String())
			require.Equal(t, testCase.wantCalls, svc.calls)
		})
	}
}
