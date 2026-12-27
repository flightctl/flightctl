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
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/consts"
	api "github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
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
	suite       *ServiceTestSuite
	ctx         context.Context
	orgId       uuid.UUID
	devStore    *devicestore.DeviceStore
	fleetStore  *fleetstore.FleetStore
	enrollStore enrollmentrequeststore.Store
	tvStore     templateversionstore.Store
	deviceSvc   deviceservice.Service
	fleetSvc    fleetservice.Service
	eventsSvc   events.Service
	eventSvc    eventservice.Service
	tvSvc       templateversionservice.Service
	public      *httptest.Server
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
		enrollStore: enrollmentrequeststore.NewEnrollmentRequestStore(
			suite.DB, suite.Log.WithField("pkg", "enrollment-request-store")),
		tvStore: templateversionstore.NewTemplateVersionStore(
			suite.DB, suite.Log.WithField("pkg", "template-version-store")),
	}
	ctrl := gomock.NewController(GinkgoT())
	producer := queues.NewMockQueueProducer(ctrl)
	producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	h.eventsSvc = events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
	h.eventSvc = eventservice.NewServiceHandler(suite.EventStore, h.eventsSvc)
	h.deviceSvc = deviceservice.NewDeviceServiceHandler(h.devStore, nil, h.fleetStore, h.eventsSvc, nil, "", suite.Log)
	h.fleetSvc = fleetservice.NewServiceHandler(h.fleetStore, nil, h.eventsSvc, suite.Log)
	h.tvSvc = templateversionservice.NewServiceHandler(h.tvStore, nil, h.eventsSvc, suite.Log)
	h.public = h.newPublicServer()
	DeferCleanup(h.public.Close)
	return h
}

func (h *containmentHarness) newPublicServer(deviceServices ...deviceservice.Service) *httptest.Server {
	swagger, err := apiv1beta1.GetSpec()
	Expect(err).ToNot(HaveOccurred())
	deviceSvc := h.deviceSvc
	if len(deviceServices) > 0 {
		deviceSvc = deviceServices[0]
	}
	handler := transportv1beta1.NewTransportHandler(nil, nil, deviceSvc, nil, nil, nil, nil, h.suite.EnrollmentRequest, nil, h.eventSvc, h.fleetSvc, nil, nil, nil, h.tvSvc,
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

func (h *containmentHarness) seedTemplateVersion(fleet, name string, status *api.TemplateVersionStatus) *api.TemplateVersion {
	owner := util.SetResourceOwner(api.FleetKind, fleet)
	templateVersion := api.TemplateVersion{
		ApiVersion: "v1beta1",
		Kind:       api.TemplateVersionKind,
		Metadata: api.ObjectMeta{
			Name:  lo.ToPtr(name),
			Owner: owner,
		},
		Spec:   api.TemplateVersionSpec{Fleet: fleet},
		Status: status,
	}
	created, err := h.tvStore.Create(h.ctx, h.orgId, &templateVersion)
	Expect(err).ToNot(HaveOccurred())
	return created
}

func (h *containmentHarness) seedEnrollmentRequest(name string, mutate func(*api.EnrollmentRequest)) *api.EnrollmentRequest {
	request := api.EnrollmentRequest{
		ApiVersion: "v1beta1",
		Kind:       api.EnrollmentRequestKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
		Spec:       api.EnrollmentRequestSpec{Csr: "test-csr"},
		Status:     &api.EnrollmentRequestStatus{Conditions: []api.Condition{}},
	}
	if mutate != nil {
		mutate(&request)
	}
	created, err := h.enrollStore.Create(h.ctx, h.orgId, &request)
	Expect(err).ToNot(HaveOccurred())
	return created
}

func (h *containmentHarness) seedEvent(name, message string, fields ...api.ResourceUpdatedDetailsUpdatedFields) {
	details := &api.EventDetails{}
	Expect(details.FromResourceUpdatedDetails(api.ResourceUpdatedDetails{UpdatedFields: fields})).To(Succeed())
	h.createEvent(name, api.EventReasonResourceUpdated, api.EventTypeNormal, message, details)
}

func (h *containmentHarness) seedEventWithReason(name string, reason api.EventReason, message string) {
	h.createEvent(name, reason, api.EventTypeWarning, message, nil)
}

func (h *containmentHarness) createEvent(name string, reason api.EventReason, eventType api.EventType, message string, details *api.EventDetails) {
	event := api.Event{
		ApiVersion:     "v1beta1",
		Kind:           api.EventKind,
		Metadata:       api.ObjectMeta{Name: lo.ToPtr(name)},
		InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: "dev-a"},
		Reason:         reason,
		Source:         api.EventSource{Component: "containment-test"},
		Actor:          "service:containment-test",
		Type:           eventType,
		Message:        message,
		Details:        details,
	}
	Expect(h.suite.EventStore.Create(h.ctx, h.orgId, &event)).To(Succeed())
}

func containmentConditions() []api.Condition {
	return []api.Condition{
		{
			Type:    api.ConditionTypeDeviceSpecValid,
			Status:  api.ConditionStatusTrue,
			Reason:  "Valid",
			Message: "The resource is valid.",
		},
		{
			Type:    api.ConditionTypeDeviceSpecValid,
			Status:  api.ConditionStatusUnknown,
			Reason:  api.DeviceSpecValidReasonFirmwareUnsupported,
			Message: "The device is held because device rendering does not support its firmware state.",
		},
		{
			Type:    api.ConditionTypeFleetValid,
			Status:  api.ConditionStatusFalse,
			Reason:  api.FleetValidReasonFirmwareRenderingUnsupported,
			Message: "The fleet template carries firmware.",
		},
	}
}

func containmentConsumerConfigResource() api.ConfigResource {
	var resource api.ConfigResource
	Expect(json.Unmarshal([]byte(`{"name":"http:vendor","type":"http","repository":"vendor","url":"https://repo.example.com","consumer":{"type":"firmware","intentDigest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","descriptorDigest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},"httpConfig":{"skipServerVerification":true}}`), &resource)).To(Succeed())
	return resource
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

		It("When a device patch removes the spec it should preserve the stored firmware", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				device.Spec.Firmware = containmentFirmware()
				device.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/example/os:1"}
			})

			code, response := h.send(http.MethodPatch, "/devices/dev-a", `[{"op":"remove","path":"/spec"}]`)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))

			stored := h.storedDevice("dev-a")
			Expect(stored.Spec).ToNot(BeNil())
			Expect(stored.Spec.Firmware).To(Equal(containmentFirmware()))
		})

		It("When a device patch replaces the spec with an empty object it should preserve the stored firmware", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				device.Spec.Firmware = containmentFirmware()
				device.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/example/os:1"}
			})

			code, response := h.send(http.MethodPatch, "/devices/dev-a", `[{"op":"replace","path":"/spec","value":{}}]`)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))

			stored := h.storedDevice("dev-a")
			Expect(stored.Spec).ToNot(BeNil())
			Expect(stored.Spec.Firmware).To(Equal(containmentFirmware()))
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
				device.Spec.ConfigResources = &[]api.ConfigResource{containmentConsumerConfigResource()}
				device.Status = &api.DeviceStatus{
					Conditions: containmentConditions(),
					Firmware:   containmentFirmwareStatus(),
				}
			})

			code, response := h.send(http.MethodGet, "/devices/dev-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))
			Expect(response).ToNot(ContainSubstring(`"consumer"`))
			Expect(response).To(ContainSubstring(`"skipServerVerification":true`))

			var device apiv1beta1.Device
			Expect(json.Unmarshal([]byte(response), &device)).To(Succeed())
			Expect(device.Status).ToNot(BeNil())
			Expect(device.Status.Conditions).To(HaveLen(1))
			Expect(device.Status.Conditions[0].Reason).To(Equal("Valid"))
		})

		It("When stored template firmware exists it should be omitted from public fleet reads", func() {
			h.seedFleet("fleet-a", func(fleet *api.Fleet) {
				fleet.Spec.Template.Spec.Firmware = containmentFirmware()
				fleet.Status = &api.FleetStatus{Conditions: containmentConditions()}
			})

			code, response := h.send(http.MethodGet, "/fleets/fleet-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

			var fleet apiv1beta1.Fleet
			Expect(json.Unmarshal([]byte(response), &fleet)).To(Succeed())
			Expect(fleet.Status).ToNot(BeNil())
			Expect(fleet.Status.Conditions).To(HaveLen(1))
			Expect(fleet.Status.Conditions[0].Reason).To(Equal("Valid"))
		})

		It("When stored template-version firmware exists it should be omitted from public reads", func() {
			h.seedFleet("fleet-a", nil)
			h.seedTemplateVersion("fleet-a", "tv-a", &api.TemplateVersionStatus{
				Conditions: containmentConditions(),
				Firmware:   containmentFirmware(),
			})

			code, response := h.send(http.MethodGet, "/fleets/fleet-a/templateversions/tv-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

			var templateVersion apiv1beta1.TemplateVersion
			Expect(json.Unmarshal([]byte(response), &templateVersion)).To(Succeed())
			Expect(templateVersion.Status).ToNot(BeNil())
			Expect(templateVersion.Status.Conditions).To(HaveLen(1))
			Expect(templateVersion.Status.Conditions[0].Reason).To(Equal("Valid"))
		})

		It("When stored enrollment firmware exists it should be omitted from public reads", func() {
			h.seedEnrollmentRequest("er-a", func(request *api.EnrollmentRequest) {
				request.Status = &api.EnrollmentRequestStatus{Conditions: containmentConditions()}
				request.Spec.DeviceStatus = &api.DeviceStatus{
					Conditions: containmentConditions(),
					Firmware:   containmentFirmwareStatus(),
				}
			})

			code, response := h.send(http.MethodGet, "/enrollmentrequests/er-a", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

			var request apiv1beta1.EnrollmentRequest
			Expect(json.Unmarshal([]byte(response), &request)).To(Succeed())
			Expect(request.Status).ToNot(BeNil())
			Expect(request.Status.Conditions).To(HaveLen(1))
			Expect(request.Status.Conditions[0].Reason).To(Equal("Valid"))
			Expect(request.Spec.DeviceStatus).ToNot(BeNil())
			Expect(request.Spec.DeviceStatus.Conditions).To(HaveLen(1))
			Expect(request.Spec.DeviceStatus.Conditions[0].Reason).To(Equal("Valid"))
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

	Context("public event reads", func() {
		It("When firmware update events exist it should omit firmware-only events and fields", func() {
			h.seedEvent("event-ordinary", "Device was updated successfully (spec).", api.Spec)
			h.seedEvent("event-mixed", "Device was updated successfully (spec, status.firmware).", api.Spec, api.UpdatedFieldStatusFirmware)
			h.seedEvent("event-firmware", "Device was updated successfully (status.firmware).", api.UpdatedFieldStatusFirmware)

			code, response := h.send(http.MethodGet, "/events", nil)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

			var events apiv1beta1.EventList
			Expect(json.Unmarshal([]byte(response), &events)).To(Succeed())
			Expect(events.Items).To(HaveLen(2))
			messages := map[string]string{}
			for _, event := range events.Items {
				messages[*event.Metadata.Name] = event.Message
				details, err := event.Details.AsResourceUpdatedDetails()
				Expect(err).ToNot(HaveOccurred())
				Expect(details.UpdatedFields).To(Equal([]apiv1beta1.ResourceUpdatedDetailsUpdatedFields{apiv1beta1.Spec}))
			}
			Expect(messages).To(Equal(map[string]string{
				"event-ordinary": "Device was updated successfully (spec).",
				"event-mixed":    "Device was updated successfully (spec).",
			}))
		})

		It("When firmware hold events exist it should omit them and preserve ordinary invalid events", func() {
			h.seedEventWithReason("event-device-hold", api.EventReasonDeviceSpecInvalid,
				"Device specification is invalid: "+api.DeviceFirmwareHoldMessage)
			h.seedEventWithReason("event-fleet-hold", api.EventReasonFleetInvalid,
				"Fleet specification is invalid: "+api.FleetFirmwareHoldMessage+" repository is missing.")
			h.seedEventWithReason("event-ordinary-invalid", api.EventReasonDeviceSpecInvalid,
				`Device specification is invalid: config "firmware" is invalid.`)

			code, response := h.send(http.MethodGet, "/events", nil)
			Expect(code).To(Equal(http.StatusOK), response)

			var events apiv1beta1.EventList
			Expect(json.Unmarshal([]byte(response), &events)).To(Succeed())
			Expect(events.Items).To(HaveLen(1))
			Expect(*events.Items[0].Metadata.Name).To(Equal("event-ordinary-invalid"))
			Expect(events.Items[0].Message).To(Equal(`Device specification is invalid: config "firmware" is invalid.`))
		})
	})

	Context("public error responses", func() {
		DescribeTable("firmware-specific failures",
			func(code int32, reason, message string) {
				ctrl := gomock.NewController(GinkgoT())
				deviceSvc := deviceservice.NewMockService(ctrl)
				version := int64(42)
				status := api.NewFailureStatus(code, reason, message)
				status.Details = &api.StatusDetails{
					AgentStatusVersion: &version,
					Firmware:           containmentFirmwareStatus(),
				}
				deviceSvc.EXPECT().GetDevice(gomock.Any(), h.orgId, "dev-a").Return(nil, status)
				public := h.newPublicServer(deviceSvc)
				DeferCleanup(public.Close)

				actualCode, response := h.sendURL(public.URL+server.ServerUrlApiv1+"/devices/dev-a", http.MethodGet, nil)
				Expect(actualCode).To(Equal(int(code)), response)
				Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

				var publicStatus apiv1beta1.Status
				Expect(json.Unmarshal([]byte(response), &publicStatus)).To(Succeed())
				Expect(publicStatus.Reason).To(Equal(http.StatusText(int(code))))
				Expect(publicStatus.Message).To(Equal(http.StatusText(int(code))))
				Expect(publicStatus.Details).ToNot(BeNil())
				Expect(publicStatus.Details.AgentStatusVersion).To(Equal(&version))
			},
			Entry("missing firmware attempt", int32(http.StatusBadRequest), api.StatusReasonFirmwareAttemptMissing, "firmware attempt is missing"),
			Entry("device firmware hold", int32(http.StatusConflict), api.DeviceSpecValidReasonFirmwareUnsupported, "device rendering does not support firmware state"),
			Entry("fleet firmware hold", int32(http.StatusConflict), api.FleetValidReasonFirmwareRenderingUnsupported, "fleet rendering does not support firmware state"),
		)
	})

	Context("public status writes", func() {
		It("When a status patch writes firmware it should reject it without changing the stored status", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				status := api.NewDeviceStatus()
				status.Firmware = containmentFirmwareStatus()
				device.Status = &status
			})
			before := h.storedDevice("dev-a")

			code, response := h.send(http.MethodPatch, "/devices/dev-a/status", `[{"op":"replace","path":"/status/firmware","value":{"bootID":"other"}}]`)
			Expect(code).To(Equal(http.StatusBadRequest), response)
			Expect(strings.ToLower(response)).ToNot(ContainSubstring("firmware"))

			after := h.storedDevice("dev-a")
			Expect(after.Status).To(Equal(before.Status))
		})

		It("When a status patch changes ordinary fields it should preserve the stored firmware", func() {
			h.seedDevice("dev-a", func(device *api.Device) {
				status := api.NewDeviceStatus()
				status.Firmware = containmentFirmwareStatus()
				device.Status = &status
			})
			before := h.storedDevice("dev-a")

			code, response := h.send(http.MethodPatch, "/devices/dev-a/status", `[{"op":"replace","path":"/status/os/image","value":"quay.io/example/os:patched"}]`)
			Expect(code).To(Equal(http.StatusOK), response)
			Expect(response).ToNot(ContainSubstring(`"firmware"`))

			after := h.storedDevice("dev-a")
			Expect(after.Status.Firmware).To(Equal(before.Status.Firmware))
			Expect(after.Status.Os.Image).To(Equal("quay.io/example/os:patched"))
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
})
