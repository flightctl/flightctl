package service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	agentapi "github.com/flightctl/flightctl/api/agent/v1beta1"
	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	agentserver "github.com/flightctl/flightctl/internal/api/server/agent"
	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/healthchecker"
	agenttransport "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	transport "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/go-chi/chi/v5"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Rendered registry credentials", func() {
	const (
		deviceName       = "rendered-credentials"
		registryUsername = "registry-user"
		registryPassword = "registry-password"
		authoredSecret   = "authored-config-secret"
	)

	var (
		suite        *ServiceTestSuite
		userHandler  http.Handler
		agentHandler http.Handler
	)

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		healthchecker.HealthChecks.Initialize(suite.Ctx, suite.Device, suite.Log)

		_, status := suite.Device.CreateDevice(suite.Ctx, suite.OrgID, api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec:     &api.DeviceSpec{},
		})
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)

		report := api.NewDeviceStatus()
		report.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		_, status = suite.Device.ReplaceDeviceStatus(suite.Ctx, suite.OrgID, deviceName, api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Status:   &report,
		}, false)
		Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)

		renderedConfig := `[{"name":"inline","inline":[{"path":"/etc/authored.conf","content":"` + authoredSecret + `"}]}]`
		configResources := `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"` + registryUsername + `","password":"` + registryPassword + `"},"consumers":[{"type":"os"}]}]}]`
		updateStatus := suite.Device.UpdateRenderedDevice(suite.Ctx, suite.OrgID, deviceName, renderedConfig, "[]", configResources, "spec-hash", "", nil, true, nil)
		Expect(updateStatus.Code).To(Equal(int32(http.StatusOK)), updateStatus.Message)

		userHandler = newRenderedCredentialsUserHandler(suite)
		agentHandler = newRenderedCredentialsAgentHandler(suite, deviceName)
	})

	AfterEach(func() {
		suite.Teardown()
	})

	It("When the same rendered device is fetched it should mask only user-facing registry credentials", func() {
		userStatus, userBody := credentialsTestGetRenderedDevice(userHandler, deviceName)
		Expect(userStatus).To(Equal(http.StatusOK), string(userBody))
		agentStatus, agentBody := credentialsTestGetRenderedDevice(agentHandler, deviceName)
		Expect(agentStatus).To(Equal(http.StatusOK), string(agentBody))

		// The agent keeps usable credentials while the user-facing response does not.
		Expect(string(agentBody)).To(ContainSubstring(registryPassword))
		Expect(string(agentBody)).NotTo(ContainSubstring(api.MaskedValuePlaceholder))
		Expect(string(userBody)).NotTo(ContainSubstring(registryPassword))
		Expect(string(userBody)).To(ContainSubstring(api.MaskedValuePlaceholder))

		// Authored config remains untouched: this change is limited to configResources.
		Expect(string(userBody)).To(ContainSubstring(authoredSecret))
		Expect(string(agentBody)).To(ContainSubstring(authoredSecret))

		userAgent := credentialsTestRegistryAuth(userBody)
		agentAuth := credentialsTestRegistryAuth(agentBody)
		Expect(userAgent.Username).To(Equal(registryUsername))
		Expect(userAgent.Password).To(Equal(api.MaskedValuePlaceholder))
		Expect(agentAuth.Username).To(Equal(registryUsername))
		Expect(agentAuth.Password).To(Equal(registryPassword))

		// Direct service callers, such as workers and periodic tasks, keep real credentials.
		internal, internalStatus := suite.Device.GetRenderedDevice(suite.Ctx, suite.OrgID, deviceName, api.GetRenderedDeviceParams{})
		Expect(internalStatus.Code).To(Equal(int32(http.StatusOK)), internalStatus.Message)
		internalBody, err := json.Marshal(internal)
		Expect(err).NotTo(HaveOccurred())
		internalAuth := credentialsTestRegistryAuth(internalBody)
		Expect(internalAuth.Username).To(Equal(registryUsername))
		Expect(internalAuth.Password).To(Equal(registryPassword))

		userAgentResource := credentialsTestRegistryResource(userBody)
		agentAuthResource := credentialsTestRegistryResource(agentBody)
		Expect(userAgentResource.Name).To(Equal(agentAuthResource.Name))
		Expect(userAgentResource.Registry).To(Equal(agentAuthResource.Registry))
		Expect(userAgentResource.Scheme).To(Equal(agentAuthResource.Scheme))
		Expect(userAgentResource.SkipServerVerification).To(Equal(agentAuthResource.SkipServerVerification))
		Expect(userAgentResource.Access[0].Scope).To(Equal(agentAuthResource.Access[0].Scope))
		Expect(userAgentResource.Access[0].Consumers).To(Equal(agentAuthResource.Access[0].Consumers))
	})
})

func newRenderedCredentialsUserHandler(suite *ServiceTestSuite) http.Handler {
	spec, err := api.GetSpec()
	Expect(err).NotTo(HaveOccurred())
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := util.WithOrganizationID(r.Context(), suite.OrgID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{
		ErrorHandler:          apiserver.OapiErrorHandlerForVersion(versioning.V1Beta1),
		MultiErrorHandler:     apiserver.OapiMultiErrorHandler,
		SilenceServersWarning: true,
	}))
	handler := transport.NewTransportHandler(nil, nil, suite.Device, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		convert.NewConverter(), nil, nil, nil, nil)
	return server.HandlerWithOptions(handler, server.ChiServerOptions{BaseRouter: router, BaseURL: "/api/v1"})
}

func newRenderedCredentialsAgentHandler(suite *ServiceTestSuite, deviceName string) http.Handler {
	spec, err := agentapi.GetSpec()
	Expect(err).NotTo(HaveOccurred())
	agentIdentity := middleware.NewAgentIdentity(deviceName, suite.OrgID.String(), deviceName, time.Now().Add(time.Hour))
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := util.WithOrganizationID(r.Context(), suite.OrgID)
			ctx = context.WithValue(ctx, consts.IdentityCtxKey, agentIdentity)
			ctx = context.WithValue(ctx, consts.AgentCtxKey, "true")
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	router.Route(agentserver.ServerUrlApiv1, func(r chi.Router) {
		r.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{
			ErrorHandler:          apiserver.OapiErrorHandler,
			SilenceServersWarning: true,
		}))
		handler := agenttransport.NewAgentTransportHandler(suite.Device, nil, nil, convert.NewConverter(), nil, suite.Log)
		agentserver.HandlerWithOptions(handler, agentserver.ChiServerOptions{
			BaseRouter: r,
			ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
				apiserver.OapiErrorHandler(w, err.Error(), http.StatusBadRequest)
			},
		})
	})
	return router
}

func credentialsTestGetRenderedDevice(handler http.Handler, deviceName string) (int, []byte) {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/devices/"+deviceName+"/rendered", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response.Code, response.Body.Bytes()
}

func credentialsTestRegistryResource(body []byte) api.RegistryConfigResource {
	var device api.Device
	Expect(json.Unmarshal(body, &device)).To(Succeed())
	Expect(device.Spec).NotTo(BeNil())
	Expect(device.Spec.ConfigResources).NotTo(BeNil())
	Expect(api.ValidateConfigResources(*device.Spec.ConfigResources)).To(BeEmpty())
	Expect(*device.Spec.ConfigResources).To(HaveLen(1))
	resource, err := (*device.Spec.ConfigResources)[0].AsRegistryConfigResource()
	Expect(err).NotTo(HaveOccurred())
	return resource
}

func credentialsTestRegistryAuth(body []byte) api.DockerAuth {
	resource := credentialsTestRegistryResource(body)
	Expect(resource.Access).To(HaveLen(1))
	Expect(resource.Access[0].Authentication).NotTo(BeNil())
	auth, err := resource.Access[0].Authentication.AsDockerAuth()
	Expect(err).NotTo(HaveOccurred())
	return auth
}
