package transportv1beta1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	apiserver "github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/domain"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestApproveEnrollmentRequestRejectsUnknownFields(t *testing.T) {
	service := enrollmentrequestservice.NewMockService(gomock.NewController(t))
	handler := &TransportHandler{enrollmentrequest: service, converter: convertv1beta1.NewConverter()}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(
		http.MethodPut,
		"/enrollmentrequests/test/approval",
		strings.NewReader(`{"approved":true,"status":{"conditions":[]}}`),
	)

	handler.ApproveEnrollmentRequest(response, request, "test")

	require.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), `unknown field`)
}

func TestApproveEnrollmentRequestAcceptsSchemaFields(t *testing.T) {
	orgID := uuid.New()
	ctx := util.WithOrganizationID(context.Background(), orgID)
	service := enrollmentrequestservice.NewMockService(gomock.NewController(t))
	service.EXPECT().ApproveEnrollmentRequest(gomock.Any(), orgID, "test", domain.EnrollmentRequestApproval{
		Approved: true,
	}).Return(&domain.EnrollmentRequestApprovalStatus{Approved: true}, domain.StatusOK())
	handler := &TransportHandler{enrollmentrequest: service, converter: convertv1beta1.NewConverter()}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(
		http.MethodPut,
		"/enrollmentrequests/test/approval",
		strings.NewReader(`{"approved":true}`),
	).WithContext(ctx)

	handler.ApproveEnrollmentRequest(response, request, "test")

	require.Equal(t, http.StatusOK, response.Code)
}

func TestApproveEnrollmentRequestThroughRouterAcceptsRejectionBody(t *testing.T) {
	orgID := uuid.New()
	ctx := util.WithOrganizationID(context.Background(), orgID)
	service := enrollmentrequestservice.NewMockService(gomock.NewController(t))
	service.EXPECT().ApproveEnrollmentRequest(gomock.Any(), orgID, "test", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, approval domain.EnrollmentRequestApproval) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
			require.NotNil(t, approval.ReplaceLabels, "the OpenAPI validator should apply the replaceLabels default")
			require.False(t, *approval.ReplaceLabels)
			return &domain.EnrollmentRequestApprovalStatus{Approved: false}, domain.StatusOK()
		})
	handler := &TransportHandler{enrollmentrequest: service, converter: convertv1beta1.NewConverter()}
	spec, err := apiv1beta1.GetSpec()
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{SilenceServersWarning: true}))
	apiserver.HandlerWithOptions(handler, apiserver.ChiServerOptions{BaseRouter: router, BaseURL: "/api/v1"})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/enrollmentrequests/test/approval", strings.NewReader(`{"approved":false}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
}

func TestApproveEnrollmentRequestThroughRouterAcceptsPaddedReason(t *testing.T) {
	orgID := uuid.New()
	ctx := util.WithOrganizationID(context.Background(), orgID)
	service := enrollmentrequestservice.NewMockService(gomock.NewController(t))
	padded := "  " + strings.Repeat("a", 1024) + "  "
	service.EXPECT().ApproveEnrollmentRequest(gomock.Any(), orgID, "test", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, approval domain.EnrollmentRequestApproval) (*domain.EnrollmentRequestApprovalStatus, domain.Status) {
			require.NotNil(t, approval.Reason)
			require.Equal(t, padded, *approval.Reason)
			return &domain.EnrollmentRequestApprovalStatus{Approved: false}, domain.StatusOK()
		})
	handler := &TransportHandler{enrollmentrequest: service, converter: convertv1beta1.NewConverter()}
	spec, err := apiv1beta1.GetSpec()
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{SilenceServersWarning: true}))
	apiserver.HandlerWithOptions(handler, apiserver.ChiServerOptions{BaseRouter: router, BaseURL: "/api/v1"})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/enrollmentrequests/test/approval",
		strings.NewReader(`{"approved":false,"reason":"`+padded+`"}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
}
