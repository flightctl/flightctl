package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/consts"
	api "github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	agenttransportv1beta1 "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	transportv1beta1 "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
)

const containmentFirmwareMessage = "spec.firmware is not supported in v1beta1"

type containmentHarness struct {
	suite      *ServiceTestSuite
	ctx        context.Context
	orgId      uuid.UUID
	events     events.Service
	devStore   *devicestore.DeviceStore
	fleetStore *fleetstore.FleetStore
	deviceSvc  deviceservice.Service
	fleetSvc   fleetservice.Service
	public     *httptest.Server
}

func newContainmentHarness() *containmentHarness {
	suite := NewServiceTestSuite()
	suite.Setup()
	DeferCleanup(suite.Teardown)

	h := &containmentHarness{
		suite:      suite,
		ctx:        suite.Ctx,
		orgId:      suite.OrgID,
		devStore:   devicestore.NewDeviceStore(suite.DB, suite.Log.WithField("pkg", "device-store")),
		fleetStore: fleetstore.NewFleetStore(suite.DB, suite.Log.WithField("pkg", "fleet-store")),
	}
	ctrl := gomock.NewController(GinkgoT())
	producer := queues.NewMockQueueProducer(ctrl)
	producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	h.events = events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
	h.deviceSvc = deviceservice.NewDeviceServiceHandler(h.devStore, nil, h.fleetStore, h.events, nil, "", suite.Log)
	h.fleetSvc = fleetservice.NewServiceHandler(h.fleetStore, nil, h.events, suite.Log)
	h.public = h.newPublicServer()
	DeferCleanup(h.public.Close)
	return h
}

func (h *containmentHarness) newPublicServer() *httptest.Server {
	swagger, err := apiv1beta1.GetSpec()
	Expect(err).ToNot(HaveOccurred())
	handler := transportv1beta1.NewTransportHandler(nil, nil, h.deviceSvc, nil, nil, nil, nil, nil, nil, nil, h.fleetSvc, nil, nil, nil, nil,
		convertv1beta1.NewConverter(), nil, nil, nil, nil)
	identity := h.ctx.Value(consts.MappedIdentityCtxKey)
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCtx := context.WithValue(util.WithOrganizationID(r.Context(), h.orgId), consts.MappedIdentityCtxKey, identity)
			next.ServeHTTP(w, r.WithContext(requestCtx))
		})
	})
	router.Route(server.ServerUrlApiv1, func(r chi.Router) {
		r.Use(oapimiddleware.OapiRequestValidatorWithOptions(swagger, &oapimiddleware.Options{
			ErrorHandler:          apiserver.OapiErrorHandlerForVersion(versioning.V1Beta1),
			MultiErrorHandler:     apiserver.OapiMultiErrorHandler,
			SilenceServersWarning: true,
		}))
		r.Use(transportv1beta1.RejectFirmware)
		server.HandlerWithOptions(handler, server.ChiServerOptions{
			BaseRouter: r,
			ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
				apiserver.OapiErrorHandlerForVersion(versioning.V1Beta1)(w, err.Error(), http.StatusBadRequest)
			},
		})
	})
	return httptest.NewServer(router)
}

func (h *containmentHarness) send(method, path string, body any) (int, string) {
	return h.sendURL(h.public.URL+server.ServerUrlApiv1+path, method, body)
}

func (h *containmentHarness) sendURL(url, method string, body any) (int, string) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		Expect(err).ToNot(HaveOccurred())
		if text, ok := body.(string); ok {
			raw = []byte(text)
		}
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(h.ctx, method, url, reader)
	Expect(err).ToNot(HaveOccurred())
	if body != nil {
		contentType := "application/json"
		if method == http.MethodPatch {
			contentType = "application/json-patch+json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	Expect(err).ToNot(HaveOccurred())
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	Expect(err).ToNot(HaveOccurred())
	return resp.StatusCode, string(raw)
}

func (h *containmentHarness) seedDevice(name string, mutate func(*api.Device)) *api.Device {
	device := api.Device{
		ApiVersion: "v1beta1",
		Kind:       api.DeviceKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
		Spec:       &api.DeviceSpec{},
	}
	if mutate != nil {
		mutate(&device)
	}
	created, err := h.devStore.Create(h.ctx, h.orgId, &device, nil)
	Expect(err).ToNot(HaveOccurred())
	return created
}

func (h *containmentHarness) seedFleet(name string, mutate func(*api.Fleet)) *api.Fleet {
	fleet := api.Fleet{
		ApiVersion: "v1beta1",
		Kind:       api.FleetKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
		Spec: api.FleetSpec{
			Selector: &api.LabelSelector{MatchLabels: &map[string]string{"site": "lab"}},
		},
	}
	if mutate != nil {
		mutate(&fleet)
	}
	created, err := h.fleetStore.Create(h.ctx, h.orgId, &fleet)
	Expect(err).ToNot(HaveOccurred())
	return created
}

func (h *containmentHarness) storedDevice(name string) *api.Device {
	device, err := h.devStore.Get(h.ctx, h.orgId, name)
	Expect(err).ToNot(HaveOccurred())
	return device
}

func (h *containmentHarness) storedFleet(name string) *api.Fleet {
	fleet, err := h.fleetStore.Get(h.ctx, h.orgId, name)
	Expect(err).ToNot(HaveOccurred())
	return fleet
}

func (h *containmentHarness) eventCount() int {
	list, err := h.suite.EventStore.List(h.ctx, h.orgId, store.ListParams{Limit: 1000})
	Expect(err).ToNot(HaveOccurred())
	return len(list.Items)
}

func (h *containmentHarness) templateVersionCount() int64 {
	var count int64
	Expect(h.suite.DB.WithContext(h.ctx).Table("template_versions").Where("org_id = ?", h.orgId).Count(&count).Error).To(Succeed())
	return count
}

func containmentFirmware() *api.FirmwareSpec {
	return &api.FirmwareSpec{
		RetryGeneration: lo.ToPtr(int64(3)),
		Updater: api.FirmwareUpdaterSpec{
			Name:    "nvidia-orin",
			Version: "0.1.0",
			Config:  map[string]any{"intent": map[string]any{"profile": "orin-example-profile"}},
		},
	}
}

func containmentFirmwareStatus() *api.FirmwareStatus {
	return &api.FirmwareStatus{
		BootID:     "boot-1",
		ObservedAt: time.Date(2026, time.November, 9, 10, 5, 0, 0, time.UTC),
		Components: []api.FirmwareComponentStatus{},
	}
}

func containmentFirmwareJSON() string {
	raw, err := json.Marshal(containmentFirmware())
	Expect(err).ToNot(HaveOccurred())
	return string(raw)
}

func (h *containmentHarness) newPrivateAgentServer(deviceSvc deviceservice.Service, mountPrivate bool) *httptest.Server {
	handler := agenttransportv1beta1.NewAgentTransportHandler(deviceSvc, nil, nil, convertv1beta1.NewConverter(), nil, h.suite.Log)
	identity := middleware.NewAgentIdentity("dev-a", h.orgId.String(), "dev-a", time.Now().Add(time.Hour))
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCtx := context.WithValue(util.WithOrganizationID(r.Context(), h.orgId), consts.IdentityCtxKey, identity)
			next.ServeHTTP(w, r.WithContext(requestCtx))
		})
	})
	if mountPrivate {
		router.Route("/internal", handler.RegisterPrivateRoutes)
	}
	return httptest.NewServer(router)
}

func privateStatusBody(deviceName string, version int64, firmware any) map[string]any {
	status := api.NewDeviceStatus()
	status.AgentStatusVersion = lo.ToPtr(version)
	raw, err := json.Marshal(status)
	Expect(err).ToNot(HaveOccurred())
	var value map[string]any
	Expect(json.Unmarshal(raw, &value)).To(Succeed())
	if firmware != nil {
		value["firmware"] = firmware
	}
	return map[string]any{
		"apiVersion": "v1beta1",
		"kind":       api.DeviceKind,
		"metadata":   map[string]any{"name": deviceName},
		"status":     value,
	}
}

func fullContainmentFirmwareStatus() map[string]any {
	var firmware map[string]any
	Expect(json.Unmarshal([]byte(fullFirmwareStatusJSON), &firmware)).To(Succeed())
	overlay := map[string]any{
		"name":    "camera-overlay",
		"type":    "overlay",
		"managed": true,
		"state":   "Pending",
		"observation": map[string]any{
			"backend": map[string]any{
				"updater":      "nvidia-orin",
				"schemaDigest": observationSchemaDigest,
				"data":         map[string]any{"dmiVersion": "1.0.0"},
			},
		},
		"observedAt": "2026-11-09T10:05:00Z",
		"bootID":     "boot-1",
	}
	firmware["components"] = append(firmware["components"].([]any), overlay)
	return firmware
}

var _ = Describe("Firmware public API containment", func() {
	var h *containmentHarness

	BeforeEach(func() {
		h = newContainmentHarness()
	})

	Context("public device writes", func() {
		It("When a device create contains firmware it should reject it without creating the device", func() {
			body := `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"dev-a"},"spec":{"firmware":` + containmentFirmwareJSON() + `}}`
			code, response := h.send(http.MethodPost, "/devices", body)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			_, err := h.devStore.Get(h.ctx, h.orgId, "dev-a")
			Expect(errors.Is(err, flterrors.ErrResourceNotFound)).To(BeTrue())
		})

		It("When a device replacement contains firmware it should reject it without changing the device or emitting events", func() {
			created := h.seedDevice("dev-a", func(device *api.Device) {
				device.Metadata.Labels = &map[string]string{"site": "lab"}
			})
			beforeEvents := h.eventCount()
			body := `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"dev-a","resourceVersion":` + fmt.Sprintf("%q", *created.Metadata.ResourceVersion) + `,"labels":{"site":"changed"}},"spec":{"os":{"image":"quay.io/example/os:new"},"firmware":` + containmentFirmwareJSON() + `}}`

			code, response := h.send(http.MethodPut, "/devices/dev-a", body)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			stored := h.storedDevice("dev-a")
			Expect(stored.Metadata.Labels).To(Equal(created.Metadata.Labels))
			Expect(stored.Metadata.Generation).To(Equal(created.Metadata.Generation))
			Expect(stored.Spec).To(Equal(created.Spec))
			Expect(h.eventCount()).To(Equal(beforeEvents))
		})

		It("When a device patch contains firmware it should reject it without applying the other operations", func() {
			created := h.seedDevice("dev-a", nil)
			beforeEvents := h.eventCount()
			patch := `[
				{"op":"add","path":"/spec/firmware","value":` + containmentFirmwareJSON() + `},
				{"op":"add","path":"/metadata/labels/containment-test","value":"true"}
			]`

			code, response := h.send(http.MethodPatch, "/devices/dev-a", patch)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			stored := h.storedDevice("dev-a")
			Expect(stored.Metadata.Labels).To(Equal(created.Metadata.Labels))
			Expect(stored.Metadata.Generation).To(Equal(created.Metadata.Generation))
			Expect(stored.Spec).To(Equal(created.Spec))
			Expect(h.eventCount()).To(Equal(beforeEvents))
		})
	})

	Context("public fleet writes", func() {
		It("When a fleet create contains template firmware it should reject it without creating the fleet", func() {
			body := `{"apiVersion":"v1beta1","kind":"Fleet","metadata":{"name":"fleet-a"},"spec":{"selector":{"matchLabels":{"site":"lab"}},"template":{"spec":{"firmware":` + containmentFirmwareJSON() + `}}}}`
			code, response := h.send(http.MethodPost, "/fleets", body)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			_, err := h.fleetStore.Get(h.ctx, h.orgId, "fleet-a")
			Expect(errors.Is(err, flterrors.ErrResourceNotFound)).To(BeTrue())
		})

		It("When a fleet replacement contains template firmware it should reject it without changing the fleet or creating template versions", func() {
			created := h.seedFleet("fleet-a", nil)
			beforeEvents := h.eventCount()
			beforeVersions := h.templateVersionCount()
			body := `{"apiVersion":"v1beta1","kind":"Fleet","metadata":{"name":"fleet-a","resourceVersion":` + fmt.Sprintf("%q", *created.Metadata.ResourceVersion) + `},"spec":{"selector":{"matchLabels":{"site":"lab"}},"template":{"spec":{"os":{"image":"quay.io/example/os:new"},"firmware":` + containmentFirmwareJSON() + `}}}}`

			code, response := h.send(http.MethodPut, "/fleets/fleet-a", body)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			stored := h.storedFleet("fleet-a")
			Expect(stored.Metadata.Generation).To(Equal(created.Metadata.Generation))
			Expect(stored.Spec).To(Equal(created.Spec))
			Expect(h.templateVersionCount()).To(Equal(beforeVersions))
			Expect(h.eventCount()).To(Equal(beforeEvents))
		})

		It("When a fleet patch contains template firmware it should reject it without applying the other operations", func() {
			created := h.seedFleet("fleet-a", nil)
			beforeEvents := h.eventCount()
			beforeVersions := h.templateVersionCount()
			patch := `[
				{"op":"add","path":"/spec/template/spec/firmware","value":` + containmentFirmwareJSON() + `},
				{"op":"add","path":"/metadata/labels/containment-test","value":"true"}
			]`

			code, response := h.send(http.MethodPatch, "/fleets/fleet-a", patch)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(response).To(ContainSubstring(containmentFirmwareMessage))

			stored := h.storedFleet("fleet-a")
			Expect(stored.Metadata.Labels).To(Equal(created.Metadata.Labels))
			Expect(stored.Metadata.Generation).To(Equal(created.Metadata.Generation))
			Expect(stored.Spec).To(Equal(created.Spec))
			Expect(h.templateVersionCount()).To(Equal(beforeVersions))
			Expect(h.eventCount()).To(Equal(beforeEvents))
		})
	})

	Context("public reads and updates of stored firmware", func() {
		It("When stored firmware exists it should be omitted from public device reads", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				device.Spec.Firmware = containmentFirmware()
				device.Status = &api.DeviceStatus{Firmware: containmentFirmwareStatus()}
			})

			code, response := h.send(http.MethodGet, "/devices/dev-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))
		})

		It("When stored template firmware exists it should be omitted from public fleet reads", func() {
			h.seedFleet("fleet-a", func(fleet *api.Fleet) {
				fleet.Spec.Template.Spec.Firmware = containmentFirmware()
			})

			code, response := h.send(http.MethodGet, "/fleets/fleet-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))
		})

		It("When a public device update omits firmware it should preserve the stored firmware", func() {
			created := h.seedDevice("dev-a", func(device *api.Device) {
				device.Spec.Firmware = containmentFirmware()
			})
			body := `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"dev-a","resourceVersion":` + fmt.Sprintf("%q", *created.Metadata.ResourceVersion) + `},"spec":{"os":{"image":"quay.io/example/os:new"}}}`

			code, response := h.send(http.MethodPut, "/devices/dev-a", body)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))
			Expect(h.storedDevice("dev-a").Spec.Firmware).To(Equal(containmentFirmware()))
		})

		It("When a public fleet update omits firmware it should preserve the stored template firmware", func() {
			created := h.seedFleet("fleet-a", func(fleet *api.Fleet) {
				fleet.Spec.Template.Spec.Firmware = containmentFirmware()
			})
			body := `{"apiVersion":"v1beta1","kind":"Fleet","metadata":{"name":"fleet-a","resourceVersion":` + fmt.Sprintf("%q", *created.Metadata.ResourceVersion) + `},"spec":{"selector":{"matchLabels":{"site":"lab"}},"template":{"spec":{"os":{"image":"quay.io/example/os:new"}}}}}`

			code, response := h.send(http.MethodPut, "/fleets/fleet-a", body)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))
			Expect(h.storedFleet("fleet-a").Spec.Template.Spec.Firmware).To(Equal(containmentFirmware()))
		})
	})

	Context("non-firmware public behavior", func() {
		It("When a device and fleet use only public fields it should keep accepting writes", func() {
			deviceBody := `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"dev-a"},"spec":{"os":{"image":"quay.io/example/os:1"}}}`
			code, response := h.send(http.MethodPost, "/devices", deviceBody)
			Expect(code).To(Equal(http.StatusCreated), response)

			fleetBody := `{"apiVersion":"v1beta1","kind":"Fleet","metadata":{"name":"fleet-a"},"spec":{"selector":{"matchLabels":{"site":"lab"}},"template":{"spec":{"os":{"image":"quay.io/example/os:1"}}}}}`
			code, response = h.send(http.MethodPost, "/fleets", fleetBody)
			Expect(code).To(Equal(http.StatusCreated), response)
			created := h.storedFleet("fleet-a")

			updatedBody := `{"apiVersion":"v1beta1","kind":"Fleet","metadata":{"name":"fleet-a","resourceVersion":` + fmt.Sprintf("%q", *created.Metadata.ResourceVersion) + `},"spec":{"selector":{"matchLabels":{"site":"lab"}},"template":{"spec":{"os":{"image":"quay.io/example/os:2"}}}}}`
			code, response = h.send(http.MethodPut, "/fleets/fleet-a", updatedBody)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(*h.storedFleet("fleet-a").Metadata.Generation).To(BeNumerically(">", *created.Metadata.Generation))
		})
	})

	Context("private agent routes", func() {
		It("When the server gate is off it should return 404 for every private route without side effects", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				device.Spec.Firmware = containmentFirmware()
			})
			agent := h.newPrivateAgentServer(h.deviceSvc, false)
			DeferCleanup(agent.Close)
			beforeEvents := h.eventCount()
			before := h.storedDevice("dev-a")

			for _, call := range []struct {
				method string
				path   string
				body   any
			}{
				{method: http.MethodGet, path: "/internal/devices/dev-a/rendered"},
				{method: http.MethodPut, path: "/internal/devices/dev-a/status", body: privateStatusBody("dev-a", 1, nil)},
				{method: http.MethodPost, path: "/internal/enrollmentrequests", body: `{"metadata":{"name":"request"},"spec":{"csr":"csr"}}`},
				{method: http.MethodGet, path: "/internal/devices/dev-a/firmwarepolicy"},
				{method: http.MethodPut, path: "/internal/devices/dev-a/firmwarepolicy", body: `{}`},
			} {
				code, response := h.sendURL(agent.URL+call.path, call.method, call.body)
				Expect(code).To(Equal(http.StatusNotFound), "%s %s: %s", call.method, call.path, response)
			}

			after := h.storedDevice("dev-a")
			Expect(after.Status).To(Equal(before.Status))
			Expect(h.eventCount()).To(Equal(beforeEvents))
		})

		It("When the server gate is on it should round-trip private firmware status and reject a stale version", func() {
			evidence := &retainedFirmwareEvidence{}
			privateSvc := deviceservice.NewDeviceServiceHandler(h.devStore, nil, h.fleetStore, h.events, nil, "", h.suite.Log,
				deviceservice.WithApprovedDescriptorProvider(evidence))
			_, status := privateSvc.CreateDevice(h.ctx, h.orgId, api.Device{
				ApiVersion: "v1beta1",
				Kind:       api.DeviceKind,
				Metadata:   api.ObjectMeta{Name: lo.ToPtr("dev-a")},
				Spec:       &api.DeviceSpec{},
			})
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			_, err := setDeviceRendered(h.ctx, h.devStore, h.orgId, "dev-a", "", "", "spec-hash", "", nil, false)
			Expect(err).ToNot(HaveOccurred())
			agent := h.newPrivateAgentServer(privateSvc, true)
			DeferCleanup(agent.Close)

			firmware := fullContainmentFirmwareStatus()
			code, response := h.sendURL(agent.URL+"/internal/devices/dev-a/status", http.MethodPut, privateStatusBody("dev-a", 11, firmware))
			Expect(code).To(Equal(http.StatusOK), response)

			code, response = h.sendURL(agent.URL+"/internal/devices/dev-a/rendered", http.MethodGet, nil)
			Expect(code).To(Equal(http.StatusOK), response)
			var rendered api.Device
			Expect(json.Unmarshal([]byte(response), &rendered)).To(Succeed())
			Expect(rendered.Status).ToNot(BeNil())
			Expect(rendered.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(11))))
			Expect(rendered.Status.Firmware).ToNot(BeNil())
			Expect(rendered.Status.Firmware.Attempt).ToNot(BeNil())
			Expect(rendered.Status.Firmware.Attempt.RetryGeneration).To(Equal(int64(2)))
			Expect(rendered.Status.Firmware.Attempt.Recovery).To(HaveLen(1))
			Expect(rendered.Status.Firmware.Components).To(HaveLen(2))
			Expect(rendered.Status.Firmware.Components[1].Name).To(Equal("camera-overlay"))
			Expect(rendered.Status.Firmware.Components[1].Type).To(Equal(api.PrivateFirmwareComponentTypeOverlay))

			code, response = h.sendURL(agent.URL+"/internal/devices/dev-a/status", http.MethodPut, privateStatusBody("dev-a", 10, firmware))
			Expect(code).To(Equal(http.StatusConflict), response)
			var conflict api.Status
			Expect(json.Unmarshal([]byte(response), &conflict)).To(Succeed())
			Expect(conflict.Reason).To(Equal(api.StatusReasonStaleStatusVersion))
			Expect(conflict.Details).ToNot(BeNil())
			Expect(conflict.Details.AgentStatusVersion).To(Equal(lo.ToPtr(int64(11))))
			Expect(conflict.Details.Firmware).ToNot(BeNil())
			Expect(conflict.Details.Firmware.Attempt.RetryGeneration).To(Equal(int64(2)))

			stored := h.storedDevice("dev-a")
			Expect(stored.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(11))))
			Expect(stored.Status.Firmware.Attempt.RetryGeneration).To(Equal(int64(2)))
		})
	})
})
