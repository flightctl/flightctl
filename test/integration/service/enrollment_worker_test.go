package service_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	dependencyservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	policyservice "github.com/flightctl/flightctl/internal/service/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	labelsyncservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	dependencystore "github.com/flightctl/flightctl/internal/store/dependencyref"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	labelsyncstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	fcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
)

func dispatchAdmissionEvent(ctx context.Context, suite *ServiceTestSuite, handler enrollmentrequest.Service, message worker_client.EventWithOrgId) {
	publisher := queues.NewMockQueueProducer(suite.ctrl)
	messages := []worker_client.EventWithOrgId{message}
	publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
		var scheduled worker_client.EventWithOrgId
		if err := json.Unmarshal(payload, &scheduled); err != nil {
			return err
		}
		messages = append(messages, scheduled)
		return nil
	}).AnyTimes()
	dependencies := tasks.TaskConsumer{EnrollmentRequestSvc: handler, QueuePublisher: publisher}
	for len(messages) != 0 {
		next := messages[0]
		messages = messages[1:]
		dispatchEnrollmentTestEvent(ctx, suite, dependencies, next)
	}
}

func dispatchEnrollmentTestEvent(ctx context.Context, suite *ServiceTestSuite, dependencies tasks.TaskConsumer, message worker_client.EventWithOrgId) {
	payload, err := json.Marshal(message)
	Expect(err).NotTo(HaveOccurred())
	provider := queues.NewMockProvider(suite.ctrl)
	consumer := queues.NewMockQueueConsumer(suite.ctrl)
	labels := queues.NewMockQueueConsumer(suite.ctrl)
	provider.EXPECT().NewQueueConsumer(gomock.Any(), consts.TaskQueue).Return(consumer, nil)
	provider.EXPECT().NewQueueConsumer(gomock.Any(), consts.DeviceLabelSyncTaskQueue).Return(labels, nil)
	labels.EXPECT().Consume(gomock.Any(), gomock.Any()).Return(nil)
	consumer.EXPECT().Complete(gomock.Any(), "fixture", payload, nil).Return(nil)
	consumer.EXPECT().Consume(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, dispatch queues.ConsumeHandler) error {
		return dispatch(ctx, payload, "fixture", consumer, suite.Log)
	})
	Expect(tasks.LaunchConsumers(ctx, provider, dependencies, 1, 1)).To(Succeed())
}

func assertEnrollmentFleetRender(ctx context.Context, suite *ServiceTestSuite, eventSvc events.Service, message worker_client.EventWithOrgId) {
	fs := fleetstore.NewFleetStore(suite.DB, suite.Log)
	testutil.CreateTestFleet(ctx, fs, suite.OrgID, "policy-fleet", lo.ToPtr(map[string]string{"site": "trusted"}), nil)
	testutil.CreateTestFleet(ctx, fs, suite.OrgID, "self-selected-fleet", lo.ToPtr(map[string]string{"site": "self-selected"}), nil)
	var inline domain.ConfigProviderSpec
	Expect(inline.FromInlineConfigProviderSpec(domain.InlineConfigProviderSpec{
		Name: "fleet-config", Inline: []domain.FileSpec{{Path: "/etc/fleet-test", Content: "policy fleet config"}},
	})).To(Succeed())
	tv := templateversionstore.NewTemplateVersionStore(suite.DB, suite.Log)
	Expect(testutil.CreateTestTemplateVersion(ctx, tv, suite.OrgID, "policy-fleet", "1.0.0", &domain.TemplateVersionStatus{
		Config: lo.ToPtr([]domain.ConfigProviderSpec{inline}),
	})).To(Succeed())
	labelSync, err := labelsyncservice.NewService(labelsyncstore.NewStore(suite.DB, suite.Log), suite.DeviceStore, eventSvc, suite.Log)
	Expect(err).NotTo(HaveOccurred())
	dispatchEnrollmentTestEvent(ctx, suite, tasks.TaskConsumer{
		FleetSvc: suite.Fleet, DeviceSvc: suite.Device, EventSvc: eventservice.NewServiceHandler(suite.EventStore, eventSvc),
		EnrollmentRequestSvc: suite.EnrollmentRequest,
		TemplateversionSvc:   templateversionservice.NewServiceHandler(tv, suite.kvStore, eventSvc, suite.Log),
		DependencyrefSvc:     dependencyservice.NewServiceHandler(dependencystore.NewDependencyRefStore(suite.DB, suite.Log), suite.Log),
		DeviceRenderer:       tasks.NewDeviceRenderLogic(suite.Log, suite.Device, suite.Repository, suite.Catalog, nil, suite.kvStore, suite.cfg),
		LabelSyncMappingSvc:  labelSync,
	}, message)
	device, status := suite.Device.GetDevice(ctx, suite.OrgID, message.Event.InvolvedObject.Name)
	Expect(status.Code).To(Equal(int32(200)), status.Message)
	Expect(device.Metadata.Owner).To(HaveValue(Equal("Fleet/policy-fleet")))
	rendered, status := suite.Device.GetRenderedDevice(ctx, suite.OrgID, message.Event.InvolvedObject.Name, domain.GetRenderedDeviceParams{})
	Expect(status.Code).To(Equal(int32(200)), status.Message)
	Expect(rendered.Spec.Config).To(HaveValue(HaveLen(1)))
	config, err := (*rendered.Spec.Config)[0].AsInlineConfigProviderSpec()
	Expect(err).NotTo(HaveOccurred())
	Expect(config.Inline).To(HaveLen(1))
	Expect(config.Inline[0].Path).To(Equal("/etc/fleet-test"))
	content, err := base64.StdEncoding.DecodeString(config.Inline[0].Content)
	Expect(err).NotTo(HaveOccurred())
	Expect(string(content)).To(Equal("policy fleet config"))
}

var _ = Describe("Worker auto-admission", func() {
	DescribeTable("When a software CSR reaches the worker it should use the fully passing policy set", func(otherExpression string, otherLimit int32, pendingReason string) {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		ctx := util.WithOrganizationID(suite.Ctx, suite.OrgID)
		credential, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(ctx, suite.OrgID, CreateTestCSR())
		Expect(status.Code).To(Equal(int32(201)), status.Message)
		leaf, err := fcrypto.ParseCertificatePEM(*credential.Status.Certificate)
		Expect(err).NotTo(HaveOccurred())

		producer := queues.NewMockQueueProducer(suite.ctrl)
		var messages []worker_client.EventWithOrgId
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
			var message worker_client.EventWithOrgId
			if err := json.Unmarshal(payload, &message); err != nil {
				return err
			}
			messages = append(messages, message)
			return nil
		}).AnyTimes()
		eventSvc := events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
		requests := enrollmentstore.NewEnrollmentRequestStore(suite.DB, suite.Log)
		handler, err := enrollmentrequest.NewServiceHandler(requests, suite.DeviceStore, suite.CertificateSigningRequest, suite.caClient, suite.kvStore, eventSvc, suite.Log, nil, "", "", suite.EnrollmentHookPolicy, suite.NotifySecretsStore)
		Expect(err).NotTo(HaveOccurred())

		store, err := policystore.NewStore(suite.DB, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		validator, err := policyservice.NewCELExpressionValidator()
		Expect(err).NotTo(HaveOccurred())
		policies, err := policyservice.NewServiceHandler(store, validator, suite.caClient.Cfg.DeviceEnrollmentSignerName, eventSvc, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		for _, candidate := range []struct {
			name, expression string
			limit            int32
		}{{"eligible", "true", 1}, {"other", otherExpression, otherLimit}} {
			_, status := policies.CreateEnrollmentApprovalPolicy(ctx, suite.OrgID, domain.EnrollmentApprovalPolicy{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(candidate.name)},
				Spec: domain.EnrollmentApprovalPolicySpec{
					CertificateName: *credential.Metadata.Name, Enabled: true, MatchExpression: candidate.expression,
					DeviceLabels: map[string]string{"site": "trusted"}, AllowedIncomingLabels: lo.ToPtr([]string{"site", "rack"}),
					ApprovalLimit: lo.ToPtr(candidate.limit),
				},
			})
			Expect(status.Code).To(Equal(int32(201)), status.Message)
		}

		cache, err := middleware.NewRedisEnrollmentCSRStatusCache(suite.kvStore, time.Minute)
		Expect(err).NotTo(HaveOccurred())
		auth, err := middleware.NewEnrollmentAuthMiddleware(suite.caClient, suite.CertificateSigningRequest, cache, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		request := CreateTestER()
		request.Spec.Labels = &map[string]string{"site": "self-selected", "rack": "R1", "private": "unlisted"}
		recorder := httptest.NewRecorder()
		httpRequest := httptest.NewRequestWithContext(context.WithValue(ctx, consts.TLSPeerCertificateCtxKey, leaf), http.MethodPost, "/", nil)
		httpRequest.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		auth.AuthenticateEnrollment(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			created, status := enrollmentrequest.CreateEnrollmentRequestFromUntrusted(r.Context(), handler, suite.OrgID, request)
			Expect(status.Code).To(Equal(int32(201)), status.Message)
			Expect(created.Status.Certificate).To(BeNil())
			w.WriteHeader(int(status.Code))
		})).ServeHTTP(recorder, httpRequest)
		Expect(recorder.Code).To(Equal(http.StatusCreated), recorder.Body.String())
		name := *request.Metadata.Name
		current := messages[len(messages)-1]
		Expect(current.Event.Reason).To(Equal(domain.EventReasonResourceCreated))
		dispatchAdmissionEvent(ctx, suite, handler, current)
		dispatchAdmissionEvent(ctx, suite, handler, current)

		admitted, status := handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(current.Event.InvolvedObject).To(Equal(domain.ReferenceTo(domain.EnrollmentRequestKind, &admitted.Metadata)))
		if pendingReason != "" {
			Expect(admitted.Status.Certificate).To(BeNil())
			Expect(domain.FindStatusCondition(admitted.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved)).To(BeNil())
			diagnostic := domain.FindStatusCondition(admitted.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)
			Expect(diagnostic).NotTo(BeNil())
			Expect(diagnostic.Reason).To(Equal(pendingReason))
			other, status := policies.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "other")
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			other.Spec.Enabled = false
			other.Status = nil
			_, status = policies.ReplaceEnrollmentApprovalPolicy(ctx, suite.OrgID, "other", *other)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			changed := messages[len(messages)-1]
			Expect(changed.Event.Reason).To(Equal(domain.EventReasonResourceUpdated))
			Expect(changed.Event.InvolvedObject).To(Equal(domain.ReferenceTo(domain.EnrollmentApprovalPolicyKind, &other.Metadata)))
			dispatchAdmissionEvent(ctx, suite, handler, changed)
			admitted, status = handler.GetEnrollmentRequest(ctx, suite.OrgID, name)
			Expect(status.Code).To(Equal(int32(200)), status.Message)
			Expect(domain.FindStatusCondition(admitted.Status.Conditions, domain.ConditionTypeEnrollmentRequestAutoApprovalPending)).To(BeNil())
		}
		Expect(admitted.Status.Certificate).NotTo(BeNil())
		Expect(admitted.Status.Approval.ApprovedBy).To(Equal("service:enrollment-approval-policy"))
		Expect(admitted.Status.EnrollmentPolicyName).To(HaveValue(Equal("eligible")))
		Expect(admitted.Status.EnrollmentPolicyResourceVersion).To(HaveValue(Equal("1")))
		Expect(domain.FindStatusCondition(admitted.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved).Reason).To(Equal("AutomaticallyApproved"))
		device, status := suite.Device.GetDevice(ctx, suite.OrgID, name)
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(*device.Metadata.Labels).To(Equal(map[string]string{"site": "trusted", "rack": "R1"}))
		saved, status := policies.GetEnrollmentApprovalPolicy(ctx, suite.OrgID, "eligible")
		Expect(status.Code).To(Equal(int32(200)), status.Message)
		Expect(saved.Status.EnrollmentCount).To(Equal(int64(1)))
		if otherExpression != "true" {
			created, found := lo.Find(messages, func(message worker_client.EventWithOrgId) bool {
				return message.Event.Reason == domain.EventReasonResourceCreated &&
					message.Event.InvolvedObject.Kind == domain.DeviceKind && message.Event.InvolvedObject.Name == name
			})
			Expect(found).To(BeTrue())
			Expect(created.Event.InvolvedObject.Uid).To(Equal(device.Metadata.Uid))
			assertEnrollmentFleetRender(ctx, suite, eventSvc, created)
		}
	}, Entry("when a second candidate errors", "systemInfo.productSerial == 'not-reported'", int32(1), ""),
		Entry("when a second matching candidate has exhausted quota", "true", int32(0), ""),
		Entry("when two candidates pass it should wait until a policy change resolves ambiguity", "true", int32(1), "AmbiguousPolicyMatch"))
})
