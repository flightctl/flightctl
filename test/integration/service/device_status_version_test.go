package service_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	agentv1beta1 "github.com/flightctl/flightctl/api/agent/v1beta1"
	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	agentserver "github.com/flightctl/flightctl/internal/api/server/agent"
	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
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

const (
	statusVersionDevice = "staer-site-17"
	statusImageDigest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type statusVersionHarness struct {
	suite *ServiceTestSuite
	ctx   context.Context
	orgId uuid.UUID
	store *devicestore.DeviceStore
	svc   deviceservice.Service
	user  *httptest.Server
	agent *httptest.Server
}

func newStatusVersionHarness() *statusVersionHarness {
	suite := NewServiceTestSuite()
	suite.Setup()

	h := &statusVersionHarness{
		suite: suite,
		ctx:   suite.Ctx,
		orgId: suite.OrgID,
	}
	h.store = devicestore.NewDeviceStore(suite.DB, suite.Log.WithField("pkg", "device-store"))
	fleetStore := fleetstore.NewFleetStore(suite.DB, suite.Log.WithField("pkg", "fleet-store"))
	ctrl := gomock.NewController(GinkgoT())
	producer := queues.NewMockQueueProducer(ctrl)
	producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	eventsSvc := events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
	h.svc = deviceservice.NewDeviceServiceHandler(h.store, nil, fleetStore, eventsSvc, nil, "", suite.Log)

	_, status := h.svc.CreateDevice(h.ctx, h.orgId, api.Device{
		ApiVersion: "v1beta1",
		Kind:       api.DeviceKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(statusVersionDevice)},
		Spec:       &api.DeviceSpec{},
	})
	Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)

	userSwagger, err := api.GetSpec()
	Expect(err).ToNot(HaveOccurred())
	userHandler := transportv1beta1.NewTransportHandler(nil, nil, h.svc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		convertv1beta1.NewConverter(), nil, nil, nil, nil)
	userRouter := chi.NewRouter()
	userRouter.Use(func(next http.Handler) http.Handler {
		identityValue := h.ctx.Value(consts.MappedIdentityCtxKey)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCtx := context.WithValue(util.WithOrganizationID(r.Context(), h.orgId), consts.MappedIdentityCtxKey, identityValue)
			next.ServeHTTP(w, r.WithContext(requestCtx))
		})
	})
	userRouter.Route(server.ServerUrlApiv1, func(r chi.Router) {
		r.Use(oapimiddleware.OapiRequestValidatorWithOptions(userSwagger, &oapimiddleware.Options{
			ErrorHandler:          apiserver.OapiErrorHandlerForVersion(versioning.V1Beta1),
			MultiErrorHandler:     apiserver.OapiMultiErrorHandler,
			SilenceServersWarning: true,
		}))
		server.HandlerWithOptions(userHandler, server.ChiServerOptions{
			BaseRouter: r,
			ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
				apiserver.OapiErrorHandlerForVersion(versioning.V1Beta1)(w, err.Error(), http.StatusBadRequest)
			},
		})
	})
	h.user = httptest.NewServer(userRouter)
	DeferCleanup(h.user.Close)

	h.agent = h.newAgentServer(statusVersionDevice)
	DeferCleanup(h.agent.Close)
	return h
}

func (h *statusVersionHarness) newAgentServer(agentName string) *httptest.Server {
	agentSwagger, err := agentv1beta1.GetSpec()
	Expect(err).ToNot(HaveOccurred())
	handler := agenttransportv1beta1.NewAgentTransportHandler(h.svc, nil, nil, convertv1beta1.NewConverter(), nil, h.suite.Log)
	agentIdentity := middleware.NewAgentIdentity(agentName, h.orgId.String(), agentName, time.Now().Add(time.Hour))
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCtx := context.WithValue(util.WithOrganizationID(r.Context(), h.orgId), consts.IdentityCtxKey, agentIdentity)
			next.ServeHTTP(w, r.WithContext(requestCtx))
		})
	})
	router.Route(agentserver.ServerUrlApiv1, func(r chi.Router) {
		r.Use(oapimiddleware.OapiRequestValidatorWithOptions(agentSwagger, &oapimiddleware.Options{
			ErrorHandler:          apiserver.OapiErrorHandler,
			SilenceServersWarning: true,
		}))
		agentserver.HandlerWithOptions(handler, agentserver.ChiServerOptions{
			BaseRouter: r,
			ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
				apiserver.OapiErrorHandler(w, err.Error(), http.StatusBadRequest)
			},
		})
	})
	return httptest.NewServer(router)
}

func (h *statusVersionHarness) teardown() {
	h.suite.Teardown()
}

func (h *statusVersionHarness) stored() *api.Device {
	device, err := h.store.Get(h.ctx, h.orgId, statusVersionDevice)
	Expect(err).ToNot(HaveOccurred())
	return device
}

func (h *statusVersionHarness) seed(status *api.DeviceStatus) *api.Device {
	serviceConditions := lo.Filter(status.Conditions, func(condition api.Condition, _ int) bool {
		return condition.Type.IsServiceConditionType()
	})
	_, _, err := h.store.UpdateStatus(h.ctx, h.orgId, &api.Device{
		ApiVersion: "v1beta1",
		Kind:       api.DeviceKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(statusVersionDevice)},
		Status:     status,
	}, nil, devicestore.WithServiceConditions(func(*api.Device, *api.DeviceStatus) ([]api.Condition, error) {
		return serviceConditions, nil
	}))
	Expect(err).ToNot(HaveOccurred())
	return h.stored()
}

func (h *statusVersionHarness) send(target *httptest.Server, method, path string, body any) (int, string) {
	raw, err := json.Marshal(body)
	Expect(err).ToNot(HaveOccurred())
	if text, ok := body.(string); ok {
		raw = []byte(text)
	}
	contentType := "application/json"
	if method == http.MethodPatch {
		contentType = "application/json-patch+json"
	}
	req, err := http.NewRequestWithContext(h.ctx, method, target.URL+server.ServerUrlApiv1+path, strings.NewReader(string(raw)))
	Expect(err).ToNot(HaveOccurred())
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	Expect(err).ToNot(HaveOccurred())
	defer resp.Body.Close()
	response, err := io.ReadAll(resp.Body)
	Expect(err).ToNot(HaveOccurred())
	return resp.StatusCode, string(response)
}

func (h *statusVersionHarness) getStatus(target *httptest.Server) *api.Device {
	code, body := h.send(target, http.MethodGet, "/devices/"+statusVersionDevice+"/status", nil)
	Expect(code).To(Equal(http.StatusOK), body)
	var device api.Device
	Expect(json.Unmarshal([]byte(body), &device)).To(Succeed())
	Expect(device.Status).ToNot(BeNil())
	return &device
}

func (h *statusVersionHarness) statusDocument(version *int64, extra map[string]any) map[string]any {
	status := api.NewDeviceStatus()
	status.Os.Image = "quay.io/example/os:reported"
	status.Os.ImageDigest = statusImageDigest
	status.AgentStatusVersion = version
	raw, err := json.Marshal(status)
	Expect(err).ToNot(HaveOccurred())
	var value map[string]any
	Expect(json.Unmarshal(raw, &value)).To(Succeed())
	for key, item := range extra {
		value[key] = item
	}
	return map[string]any{
		"apiVersion": "v1beta1",
		"kind":       api.DeviceKind,
		"metadata":   map[string]any{"name": statusVersionDevice},
		"status":     value,
	}
}

func applicationStatus(name string) map[string]any {
	return map[string]any{
		"name":     name,
		"ready":    "1/1",
		"restarts": 0,
		"status":   string(api.ApplicationStatusRunning),
		"embedded": false,
		"appType":  string(api.AppTypeContainer),
	}
}

func (h *statusVersionHarness) putStatus(version *int64, extra map[string]any) (int, string) {
	return h.send(h.agent, http.MethodPut, "/devices/"+statusVersionDevice+"/status", h.statusDocument(version, extra))
}

func (h *statusVersionHarness) patchStatus(patch api.PatchRequest) (int, string) {
	return h.send(h.user, http.MethodPatch, "/devices/"+statusVersionDevice+"/status", patch)
}

func decodeStatus(body string) *api.Status {
	var status api.Status
	Expect(json.Unmarshal([]byte(body), &status)).To(Succeed())
	return &status
}

func seededStatus(version int64, conditions ...api.Condition) *api.DeviceStatus {
	status := api.NewDeviceStatus()
	status.AgentStatusVersion = lo.ToPtr(version)
	status.Os.Image = "quay.io/example/os:seed"
	status.Conditions = conditions
	return &status
}

func pendingHookCondition(at time.Time) api.Condition {
	return api.Condition{
		Type:               domain.ConditionTypeDeviceEnrollmentHooks,
		Status:             domain.ConditionStatusFalse,
		Reason:             domain.EnrollmentHooksReasonPending,
		Message:            "hooks pending",
		LastTransitionTime: at,
	}
}

func hookCondition(status *api.DeviceStatus) *api.Condition {
	for index := range status.Conditions {
		if status.Conditions[index].Type == domain.ConditionTypeDeviceEnrollmentHooks {
			return &status.Conditions[index]
		}
	}
	return nil
}

func hookOutcomeBody(status api.EnrollmentHookOutcomeStatus, observedAt time.Time) map[string]any {
	return map[string]any{
		"status":     string(status),
		"observedAt": observedAt.Format(time.RFC3339),
	}
}

var _ = Describe("Device status version contract", func() {
	var h *statusVersionHarness

	BeforeEach(func() {
		h = newStatusVersionHarness()
	})

	AfterEach(func() {
		h.teardown()
	})

	Context("agent status read", func() {
		It("When the agent reads its status it should return the merged status and the version without the spec", func() {
			h.seed(seededStatus(100, api.Condition{
				Type:               domain.ConditionTypeDeviceSpecValid,
				Status:             domain.ConditionStatusTrue,
				Reason:             "Valid",
				LastTransitionTime: time.Now().UTC(),
			}))

			device := h.getStatus(h.agent)
			Expect(device.Spec).To(BeNil())
			Expect(device.Metadata.Labels).To(BeNil())
			Expect(device.Metadata.Annotations).To(BeNil())
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(100))))
			Expect(device.Status.Conditions).To(ContainElement(HaveField("Type", domain.ConditionTypeDeviceSpecValid)))
		})

		It("When another device reads the status it should be unauthorized", func() {
			h.seed(seededStatus(100))
			otherServer := h.newAgentServer("staer-site-18")
			DeferCleanup(otherServer.Close)

			code, body := h.send(otherServer, http.MethodGet, "/devices/"+statusVersionDevice+"/status", nil)
			Expect(code).To(Equal(http.StatusUnauthorized), body)
			Expect(body).ToNot(ContainSubstring(`"agentStatusVersion"`))
		})
	})

	Context("versioned full status writes", func() {
		It("When the agent writes a higher version it should store the status", func() {
			h.seed(seededStatus(100))

			code, body := h.putStatus(lo.ToPtr(int64(101)), map[string]any{
				"applications": []map[string]any{applicationStatus("new-app")},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(101))))
			Expect(device.Status.Applications).To(HaveLen(1))
			Expect(device.Status.Applications[0].Name).To(Equal("new-app"))
		})

		It("When the agent writes an equal or lower version it should reject it without writing", func() {
			h.seed(seededStatus(101))

			for _, version := range []int64{101, 100} {
				code, body := h.putStatus(lo.ToPtr(version), map[string]any{
					"applications": []map[string]any{applicationStatus("rejected-app")},
				})
				Expect(code).To(Equal(http.StatusConflict), "version %d: %s", version, body)
				Expect(decodeStatus(body).Reason).To(Equal(domain.StatusReasonStaleStatusVersion))
			}

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(101))))
			Expect(device.Status.Applications).To(BeEmpty())
		})

		It("When a user changes the metadata the agent status version should stay valid", func() {
			h.seed(seededStatus(100))
			Expect(h.store.UpdateAnnotations(h.ctx, h.orgId, statusVersionDevice, map[string]string{"owner": "field-team"}, nil)).To(Succeed())

			code, body := h.putStatus(lo.ToPtr(int64(101)), map[string]any{
				"os": map[string]any{"image": "quay.io/example/os:after-metadata", "imageDigest": statusImageDigest},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(101))))
			Expect(device.Status.Os.Image).To(Equal("quay.io/example/os:after-metadata"))
		})

		It("When the agent omits the version it should keep the stored version", func() {
			h.seed(seededStatus(400))

			code, body := h.putStatus(nil, map[string]any{
				"applications": []map[string]any{applicationStatus("legacy-app")},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(400))))
			Expect(device.Status.Applications).To(HaveLen(1))
		})
	})

	Context("enrollment hook outcomes", func() {
		var transitionTime time.Time
		BeforeEach(func() {
			transitionTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		})

		DescribeTable("When the pending condition receives a terminal outcome it should apply it",
			func(outcome api.EnrollmentHookOutcomeStatus, reason string) {
				h.seed(seededStatus(200, pendingHookCondition(transitionTime)))
				observedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

				code, body := h.putStatus(lo.ToPtr(int64(201)), map[string]any{
					"enrollmentHooks": map[string]any{"outcome": hookOutcomeBody(outcome, observedAt)},
				})
				Expect(code).To(Equal(http.StatusOK), body)

				device := h.getStatus(h.agent)
				condition := hookCondition(device.Status)
				Expect(condition).ToNot(BeNil())
				Expect(condition.Status).To(Equal(domain.ConditionStatusTrue))
				Expect(condition.Reason).To(Equal(reason))
				Expect(condition.LastTransitionTime).To(BeTemporally(">", transitionTime))
				Expect(device.Status.EnrollmentHooks).ToNot(BeNil())
				Expect(device.Status.EnrollmentHooks.Outcome).ToNot(BeNil())
				Expect(device.Status.EnrollmentHooks.Outcome.Status).To(Equal(outcome))
				Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(201))))
			},
			Entry("Succeeded", api.EnrollmentHookOutcomeStatusSucceeded, domain.EnrollmentHooksReasonSucceeded),
			Entry("Continued", api.EnrollmentHookOutcomeStatusContinued, domain.EnrollmentHooksReasonContinued),
		)

		It("When the outcome fails it should keep the transition time and store the failure time", func() {
			h.seed(seededStatus(200, pendingHookCondition(transitionTime)))
			observedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

			code, body := h.putStatus(lo.ToPtr(int64(201)), map[string]any{
				"enrollmentHooks": map[string]any{"outcome": hookOutcomeBody(api.EnrollmentHookOutcomeStatusFailed, observedAt)},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			condition := hookCondition(device.Status)
			Expect(condition.Status).To(Equal(domain.ConditionStatusFalse))
			Expect(condition.Reason).To(Equal(domain.EnrollmentHooksReasonFailed))
			Expect(condition.LastTransitionTime).To(BeTemporally("==", transitionTime))
			Expect(device.Status.EnrollmentHooks.Outcome.ObservedAt).To(BeTemporally("==", observedAt))
		})

		It("When the same outcome is reported again it should stay idempotent", func() {
			h.seed(seededStatus(200, pendingHookCondition(transitionTime)))
			observedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			outcome := map[string]any{"outcome": hookOutcomeBody(api.EnrollmentHookOutcomeStatusSucceeded, observedAt)}

			code, body := h.putStatus(lo.ToPtr(int64(201)), map[string]any{"enrollmentHooks": outcome})
			Expect(code).To(Equal(http.StatusOK), body)
			applied := hookCondition(h.getStatus(h.agent).Status).LastTransitionTime

			code, body = h.putStatus(lo.ToPtr(int64(202)), map[string]any{"enrollmentHooks": outcome})
			Expect(code).To(Equal(http.StatusOK), body)
			device := h.getStatus(h.agent)
			Expect(hookCondition(device.Status).LastTransitionTime).To(BeTemporally("==", applied))
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(202))))
		})

		It("When the stored condition cannot transition it should reject the outcome", func() {
			h.seed(seededStatus(200, api.Condition{
				Type:               domain.ConditionTypeDeviceEnrollmentHooks,
				Status:             domain.ConditionStatusFalse,
				Reason:             domain.EnrollmentHooksReasonNotifyPending,
				LastTransitionTime: transitionTime,
			}))

			code, body := h.putStatus(lo.ToPtr(int64(201)), map[string]any{
				"enrollmentHooks": map[string]any{"outcome": hookOutcomeBody(api.EnrollmentHookOutcomeStatusSucceeded, transitionTime)},
			})
			Expect(code).To(Equal(http.StatusConflict), body)
			Expect(decodeStatus(body).Reason).To(Equal(domain.StatusReasonEnrollmentHookTransitionConflict))

			device := h.getStatus(h.agent)
			Expect(hookCondition(device.Status).Reason).To(Equal(domain.EnrollmentHooksReasonNotifyPending))
			Expect(device.Status.EnrollmentHooks).To(BeNil())
		})

		It("When the manual override wins the agent outcome should conflict", func() {
			h.seed(seededStatus(200, api.Condition{
				Type:               domain.ConditionTypeDeviceEnrollmentHooks,
				Status:             domain.ConditionStatusFalse,
				Reason:             domain.EnrollmentHooksReasonFailed,
				Message:            "hook failed",
				LastTransitionTime: transitionTime,
			}))
			_, status := h.svc.OverrideDeviceEnrollmentHook(h.ctx, h.orgId, statusVersionDevice)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)

			code, body := h.putStatus(lo.ToPtr(int64(501)), map[string]any{
				"enrollmentHooks": map[string]any{"outcome": hookOutcomeBody(api.EnrollmentHookOutcomeStatusFailed, time.Now().UTC())},
			})
			Expect(code).To(Equal(http.StatusConflict), body)
			Expect(decodeStatus(body).Reason).To(Equal(domain.StatusReasonEnrollmentHookTransitionConflict))

			device := h.getStatus(h.agent)
			Expect(hookCondition(device.Status).Status).To(Equal(domain.ConditionStatusTrue))
			Expect(hookCondition(device.Status).Reason).To(Equal(domain.EnrollmentHooksReasonManualOverride))
		})

		It("When the same outcome arrives after a manual override it should stay idempotent", func() {
			h.seed(seededStatus(200, pendingHookCondition(transitionTime)))
			observedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			outcome := hookOutcomeBody(api.EnrollmentHookOutcomeStatusFailed, observedAt)

			code, body := h.putStatus(lo.ToPtr(int64(201)), map[string]any{
				"enrollmentHooks": map[string]any{"outcome": outcome},
			})
			Expect(code).To(Equal(http.StatusOK), body)
			_, status := h.svc.OverrideDeviceEnrollmentHook(h.ctx, h.orgId, statusVersionDevice)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)

			code, body = h.putStatus(lo.ToPtr(int64(202)), map[string]any{
				"enrollmentHooks": map[string]any{"outcome": outcome},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(hookCondition(device.Status).Reason).To(Equal(domain.EnrollmentHooksReasonManualOverride))
			Expect(device.Status.EnrollmentHooks.Outcome.Status).To(Equal(api.EnrollmentHookOutcomeStatusFailed))
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(202))))
		})

		It("When the agent sends a service condition it should not overwrite it", func() {
			h.seed(seededStatus(500, api.Condition{
				Type:               domain.ConditionTypeDeviceSpecValid,
				Status:             domain.ConditionStatusTrue,
				Reason:             "Valid",
				LastTransitionTime: transitionTime,
			}))

			code, body := h.putStatus(lo.ToPtr(int64(501)), map[string]any{
				"conditions": []map[string]any{{
					"type":               string(domain.ConditionTypeDeviceSpecValid),
					"status":             string(domain.ConditionStatusFalse),
					"reason":             "Forged",
					"message":            "forged by the agent",
					"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
				}},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			condition := hookConditionFor(device.Status, domain.ConditionTypeDeviceSpecValid)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Status).To(Equal(domain.ConditionStatusTrue))
			Expect(condition.Reason).To(Equal("Valid"))
		})

		It("When the agent omits service-owned hooks fields it should keep them", func() {
			status := seededStatus(500,
				api.Condition{
					Type:               domain.ConditionTypeDeviceSpecValid,
					Status:             domain.ConditionStatusTrue,
					Reason:             "Valid",
					Message:            "spec is valid",
					LastTransitionTime: transitionTime,
				},
				api.Condition{
					Type:               domain.ConditionTypeDeviceLabelsSynced,
					Status:             domain.ConditionStatusTrue,
					Reason:             "Synced",
					Message:            "labels are synced",
					LastTransitionTime: transitionTime,
				})
			status.EnrollmentHooks = &api.DeviceEnrollmentHooksStatus{Snapshot: &api.EnrollmentHookSnapshot{FailurePolicy: api.FailurePolicyBlock}}
			h.seed(status)

			code, body := h.putStatus(lo.ToPtr(int64(501)), map[string]any{
				"os": map[string]any{"image": "quay.io/example/os:agent-owned", "imageDigest": statusImageDigest},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(hookConditionFor(device.Status, domain.ConditionTypeDeviceSpecValid)).ToNot(BeNil())
			Expect(hookConditionFor(device.Status, domain.ConditionTypeDeviceLabelsSynced)).ToNot(BeNil())
			Expect(device.Status.Os.Image).To(Equal("quay.io/example/os:agent-owned"))
			Expect(device.Status.EnrollmentHooks).ToNot(BeNil())
			Expect(device.Status.EnrollmentHooks.Snapshot).ToNot(BeNil())
			Expect(device.Status.EnrollmentHooks.Snapshot.FailurePolicy).To(Equal(api.FailurePolicyBlock))
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(501))))
		})
	})

	Context("firmware readiness ordering", func() {
		It("When firmware arrives with a higher version it should store it", func() {
			status := seededStatus(300)
			status.Firmware = &api.FirmwareStatus{BootID: "boot-1", ObservedAt: time.Now().UTC(), Components: []api.FirmwareComponentStatus{}}
			h.seed(status)

			code, body := h.putStatus(lo.ToPtr(int64(301)), map[string]any{
				"firmware": map[string]any{
					"bootID":     "boot-2",
					"observedAt": "2026-12-17T12:00:00Z",
					"components": []any{},
				},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(301))))
			Expect(device.Status.Firmware).ToNot(BeNil())
			Expect(device.Status.Firmware.BootID).To(Equal("boot-2"))
		})

		It("When a stale version carries firmware it should reject it before the firmware rules", func() {
			status := seededStatus(300)
			status.Firmware = &api.FirmwareStatus{BootID: "boot-1", ObservedAt: time.Now().UTC(), Components: []api.FirmwareComponentStatus{}}
			h.seed(status)

			code, body := h.putStatus(lo.ToPtr(int64(299)), map[string]any{
				"firmware": map[string]any{
					"bootID":     "boot-2",
					"observedAt": "2026-12-17T12:00:00Z",
					"components": []any{},
				},
			})
			Expect(code).To(Equal(http.StatusConflict), body)
			Expect(decodeStatus(body).Reason).To(Equal(domain.StatusReasonStaleStatusVersion))

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(300))))
			Expect(device.Status.Firmware.BootID).To(Equal("boot-1"))
		})

		It("When a delayed report carries a version below the reboot range it should reject it", func() {
			status := seededStatus(8589934593)
			status.Firmware = &api.FirmwareStatus{BootID: "boot-2", ObservedAt: time.Now().UTC(), Components: []api.FirmwareComponentStatus{}}
			h.seed(status)

			code, body := h.putStatus(lo.ToPtr(int64(4294967397)), map[string]any{
				"firmware": map[string]any{
					"bootID":     "boot-1",
					"observedAt": "2026-12-17T12:00:00Z",
					"components": []any{},
				},
			})
			Expect(code).To(Equal(http.StatusConflict), body)
			Expect(decodeStatus(body).Reason).To(Equal(domain.StatusReasonStaleStatusVersion))

			device := h.getStatus(h.agent)
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(8589934593))))
			Expect(device.Status.Firmware.BootID).To(Equal("boot-2"))
		})

		It("When a write carries the removed reportSequence it should reject the field", func() {
			h.seed(seededStatus(300))

			code, body := h.putStatus(lo.ToPtr(int64(301)), map[string]any{
				"firmware": map[string]any{
					"bootID":         "boot-2",
					"observedAt":     "2026-12-17T12:00:00Z",
					"components":     []any{},
					"reportSequence": 4294967297,
				},
			})
			Expect(code).To(Equal(http.StatusBadRequest), body)
			Expect(body).To(ContainSubstring("reportSequence"))
		})
	})

	Context("1.4 status patch compatibility", func() {
		var transitionTime time.Time
		BeforeEach(func() {
			transitionTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		})

		It("When a 1.4 agent patches the hook condition it should clear the gate", func() {
			h.seed(seededStatus(400, pendingHookCondition(transitionTime)))

			code, body := h.patchStatus(api.PatchRequest{
				{Op: "test", Path: "/status/conditions/0/type", Value: string(domain.ConditionTypeDeviceEnrollmentHooks)},
				{Op: "replace", Path: "/status/conditions/0/status", Value: string(domain.ConditionStatusTrue)},
				{Op: "replace", Path: "/status/conditions/0/reason", Value: domain.EnrollmentHooksReasonSucceeded},
				{Op: "replace", Path: "/status/conditions/0/message", Value: "hooks completed successfully"},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			condition := hookCondition(device.Status)
			Expect(condition.Status).To(Equal(domain.ConditionStatusTrue))
			Expect(condition.Reason).To(Equal(domain.EnrollmentHooksReasonSucceeded))
			Expect(condition.LastTransitionTime).ToNot(BeTemporally("==", transitionTime))
			Expect(device.Status.EnrollmentHooks.Outcome).ToNot(BeNil())
			Expect(device.Status.EnrollmentHooks.Outcome.Status).To(Equal(api.EnrollmentHookOutcomeStatusSucceeded))
			Expect(device.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(400))))
		})

		It("When a 1.4 agent patches a failed outcome it should keep the transition time", func() {
			h.seed(seededStatus(400, pendingHookCondition(transitionTime)))

			code, body := h.patchStatus(api.PatchRequest{
				{Op: "replace", Path: "/status/conditions/0/status", Value: string(domain.ConditionStatusFalse)},
				{Op: "replace", Path: "/status/conditions/0/reason", Value: domain.EnrollmentHooksReasonFailed},
				{Op: "replace", Path: "/status/conditions/0/message", Value: "hook failed"},
			})
			Expect(code).To(Equal(http.StatusOK), body)

			device := h.getStatus(h.agent)
			condition := hookCondition(device.Status)
			Expect(condition.Status).To(Equal(domain.ConditionStatusFalse))
			Expect(condition.Reason).To(Equal(domain.EnrollmentHooksReasonFailed))
			Expect(condition.LastTransitionTime).To(BeTemporally("==", transitionTime))
			Expect(device.Status.EnrollmentHooks.Outcome.ObservedAt).ToNot(BeZero())
		})

		It("When a patch changes the hook reason arbitrarily it should reject it", func() {
			h.seed(seededStatus(400, pendingHookCondition(transitionTime)))

			code, body := h.patchStatus(api.PatchRequest{
				{Op: "replace", Path: "/status/conditions/0/reason", Value: domain.EnrollmentHooksReasonManualOverride},
			})
			Expect(code).To(Equal(http.StatusBadRequest), body)
			Expect(body).To(ContainSubstring("EnrollmentHooks condition cannot be modified via status patch"))

			device := h.getStatus(h.agent)
			Expect(hookCondition(device.Status).Reason).To(Equal(domain.EnrollmentHooksReasonPending))
		})
	})
})

func hookConditionFor(status *api.DeviceStatus, conditionType domain.ConditionType) *api.Condition {
	for index := range status.Conditions {
		if status.Conditions[index].Type == conditionType {
			return &status.Conditions[index]
		}
	}
	return nil
}
