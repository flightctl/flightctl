package service_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/store"
	transport "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/go-chi/chi/v5"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Firmware write containment", func() {
	var suite *ServiceTestSuite
	var handler http.Handler

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		spec, err := api.GetSpec()
		Expect(err).NotTo(HaveOccurred())
		router := chi.NewRouter()
		router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{
			ErrorHandler:          apiserver.OapiErrorHandler,
			MultiErrorHandler:     apiserver.OapiMultiErrorHandler,
			SilenceServersWarning: true,
		}))
		routes := transport.NewTransportHandler(nil, nil, suite.Device, nil, nil, nil, nil, nil, nil, nil, suite.Fleet, nil, nil, nil, nil, convert.NewConverter(), nil, nil, nil, nil)
		handler = server.HandlerWithOptions(routes, server.ChiServerOptions{BaseRouter: router, BaseURL: "/api/v1"})
	})

	AfterEach(func() { suite.Teardown() })

	DescribeTable("When a firmware-bearing write is submitted it should reject it without stored side effects",
		func(resource, method string) {
			name := fmt.Sprintf("firmware-%s-%s", resource, strings.ToLower(method))
			root := "/spec"
			kind := "Device"
			if resource == "fleets" {
				root = "/spec/template/spec"
				kind = "Fleet"
			}

			if method != http.MethodPost {
				if resource == "devices" {
					_, status := suite.Device.CreateDevice(suite.Ctx, suite.OrgID, api.Device{
						Metadata: api.ObjectMeta{Name: &name},
						Spec:     &api.DeviceSpec{},
					})
					Expect(status.Code).To(Equal(int32(http.StatusCreated)))
				} else {
					_, status := suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, api.Fleet{Metadata: api.ObjectMeta{Name: &name}})
					Expect(status.Code).To(Equal(int32(http.StatusCreated)))
				}
			}

			beforeDevice, deviceErr := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
			beforeFleet, fleetStatus := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, name, api.GetFleetParams{})
			beforeEvents, err := suite.EventStore.List(suite.Ctx, suite.OrgID, store.ListParams{Limit: 100})
			Expect(err).NotTo(HaveOccurred())

			firmware := map[string]any{
				"updater": map[string]any{
					"name":    "nvidia-orin",
					"version": "0.1.0",
					"config":  map[string]any{},
				},
			}
			spec := map[string]any{"firmware": firmware}
			if resource == "fleets" {
				spec = map[string]any{"template": map[string]any{"spec": spec}}
			}

			var payload any
			if method == http.MethodPatch {
				payload = []any{map[string]any{
					"op":    "add",
					"path":  root + "/firmware",
					"value": firmware,
				}}
			} else {
				payload = map[string]any{
					"apiVersion": "flightctl.io/v1beta1",
					"kind":       kind,
					"metadata":   map[string]any{"name": name},
					"spec":       spec,
				}
			}
			data, err := json.Marshal(payload)
			Expect(err).NotTo(HaveOccurred())

			path := "/api/v1/" + resource
			if method != http.MethodPost {
				path += "/" + name
			}
			request := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(suite.Ctx)
			request.Header.Set("Content-Type", "application/json")
			if method == http.MethodPatch {
				request.Header.Set("Content-Type", "application/json-patch+json")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
			expectedMessage := "spec.firmware is not supported in v1beta1"
			if method == http.MethodPatch {
				expectedMessage = root + "/firmware is not supported in v1beta1"
			}
			Expect(response.Body.String()).To(ContainSubstring(expectedMessage))

			afterDevice, afterDeviceErr := suite.DeviceStore.Get(suite.Ctx, suite.OrgID, name)
			afterFleet, afterFleetStatus := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, name, api.GetFleetParams{})
			afterEvents, err := suite.EventStore.List(suite.Ctx, suite.OrgID, store.ListParams{Limit: 100})
			Expect(err).NotTo(HaveOccurred())
			Expect(afterEvents.Items).To(HaveLen(len(beforeEvents.Items)))

			if method == http.MethodPost {
				if resource == "devices" {
					Expect(afterDeviceErr).To(HaveOccurred())
				} else {
					Expect(afterFleetStatus.Code).To(Equal(int32(http.StatusNotFound)))
				}
				return
			}

			if resource == "devices" {
				Expect(deviceErr).NotTo(HaveOccurred())
				Expect(afterDeviceErr).NotTo(HaveOccurred())
				Expect(afterDevice).To(Equal(beforeDevice))
			} else {
				Expect(fleetStatus.Code).To(Equal(int32(http.StatusOK)))
				Expect(afterFleetStatus.Code).To(Equal(int32(http.StatusOK)))
				Expect(afterFleet).To(Equal(beforeFleet))
			}
		},
		Entry("device create", "devices", http.MethodPost),
		Entry("device replace", "devices", http.MethodPut),
		Entry("device patch", "devices", http.MethodPatch),
		Entry("fleet create", "fleets", http.MethodPost),
		Entry("fleet replace", "fleets", http.MethodPut),
		Entry("fleet patch", "fleets", http.MethodPatch),
	)
})
