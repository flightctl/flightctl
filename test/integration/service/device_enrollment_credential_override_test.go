package service_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	server "github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/auth"
	"github.com/flightctl/flightctl/internal/auth/authz"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/tasks"
	transport "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	oapimiddleware "github.com/oapi-codegen/nethttp-middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
	"github.com/samber/lo"
)

var _ = Describe("Device enrollment credential override API", func() {
	var suite *ServiceTestSuite
	var handler http.Handler

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		authorizer := authz.NewStaticAuthZ(suite.Log)
		eventSvc := event.NewServiceHandler(suite.EventStore, events.NewServiceHandler(suite.EventStore, nil, suite.Log))
		transportHandler := transport.NewTransportHandler(nil, suite.CertificateSigningRequest, suite.Device, nil, nil, nil, nil, suite.EnrollmentRequest, nil, eventSvc, nil, nil, nil, nil, nil, convert.NewConverter(), nil, nil, nil, authorizer)
		router := chi.NewRouter()
		router.Use(auth.CreateAuthZMiddleware(authorizer, suite.Log))
		spec, err := api.GetSpec()
		Expect(err).NotTo(HaveOccurred())
		router.Use(oapimiddleware.OapiRequestValidatorWithOptions(spec, &oapimiddleware.Options{SilenceServersWarning: true}))
		handler = server.HandlerWithOptions(transportHandler, server.ChiServerOptions{BaseURL: "/api/v1", BaseRouter: router})
	})

	request := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body)).WithContext(util.WithOrganizationID(ctx, suite.OrgID))
		req.Header.Set("Content-Type", "application/json")
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/json-patch+json")
		}
		handler.ServeHTTP(resp, req)
		return resp
	}
	readDevice := func(resp *httptest.ResponseRecorder) api.Device {
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var device api.Device
		Expect(json.Unmarshal(resp.Body.Bytes(), &device)).To(Succeed())
		Expect(device.Status).NotTo(BeNil())
		return device
	}
	listDeviceEvents := func(name string) []api.Event {
		GinkgoHelper()
		query := url.Values{"fieldSelector": {"involvedObject.kind=Device,involvedObject.name=" + name}}
		response := request(suite.Ctx, http.MethodGet, "/events?"+query.Encode(), "")
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var list api.EventList
		Expect(json.Unmarshal(response.Body.Bytes(), &list)).To(Succeed())
		return list.Items
	}

	seedDevice := func(name string, status domain.DeviceStatus) {
		_, err := suite.DeviceStore.Create(suite.Ctx, suite.OrgID, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Status:   &status,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
	}
	seedFlaggedDevice := func(name string) {
		status := domain.NewDeviceStatus()
		status.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: true}
		status.Conditions = []domain.Condition{{
			Type:               domain.ConditionTypeDeviceEnrollmentCredentialRevoked,
			Status:             domain.ConditionStatusTrue,
			Reason:             domain.EnrollmentCredentialRevokedReason,
			LastTransitionTime: time.Now().UTC(),
		}}
		seedDevice(name, status)
	}

	It("When an admin dismisses a revoked credential flag it should persist the original attribution", func() {
		const name = "reviewed-device"
		seedFlaggedDevice(name)
		path := "/devices/" + name
		Expect(listDeviceEvents(name)).To(BeEmpty())
		before := time.Now()
		response := request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", `{"reason":" Reviewed device enrollment "}`+"\n")
		dismissed := readDevice(response)
		Expect(api.FindStatusCondition(dismissed.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())
		credential := dismissed.Status.EnrollmentCredential
		Expect(credential).NotTo(BeNil())
		Expect(credential.Revoked).To(BeTrue())
		Expect(credential.Override).NotTo(BeNil())
		Expect(credential.Override.OverriddenBy).To(Equal("test-admin"))
		Expect(credential.Override.OverriddenAt).To(BeTemporally(">=", before))
		Expect(credential.Override.OverriddenAt).To(BeTemporally("<=", time.Now()))
		Expect(credential.Override.Reason).To(Equal("Reviewed device enrollment"))
		dismissalEvents := listDeviceEvents(name)
		Expect(dismissalEvents).To(HaveLen(1))
		Expect(dismissalEvents[0].Reason).To(Equal(api.EventReasonResourceUpdated))
		Expect(dismissalEvents[0].Message).To(Equal("Revoked enrollment credential flag dismissed."))
		Expect(dismissalEvents[0].Type).To(Equal(api.Normal))
		Expect(dismissalEvents[0].Actor).To(Equal("user:test-admin"))

		secondAdmin := identity.NewMappedIdentity("second-admin", "second-admin", nil, nil, true, nil)
		secondCtx := context.WithValue(suite.Ctx, consts.MappedIdentityCtxKey, secondAdmin)
		retry := request(secondCtx, http.MethodPost, path+"/enrollmentcredential/override", `{"reason":"Changed reason"}`)
		Expect(readDevice(retry).Status.EnrollmentCredential).To(Equal(credential))
		Expect(listDeviceEvents(name)).To(Equal(dismissalEvents))
		patch := request(suite.Ctx, http.MethodPatch, path+"/status", `[{"op":"remove","path":"/status/enrollmentCredential/override"}]`)
		Expect(patch.Code).To(Equal(http.StatusBadRequest), patch.Body.String())
		Expect(readDevice(request(suite.Ctx, http.MethodGet, path, "")).Status.EnrollmentCredential).To(Equal(credential))
	})

	It("When the dismissal event cannot be saved it should leave the Device flagged", func() {
		const name = "reviewed-device"
		seedFlaggedDevice(name)
		path := "/devices/" + name
		migrationDB, err := store.InitMigrationDB(suite.cfg, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(testdb.CloseDB, migrationDB)
		ddl := migrationDB.WithContext(store.WithBypassSpanCheck(suite.Ctx))
		Expect(ddl.Exec(`ALTER TABLE events ADD CONSTRAINT test_dismissal_event
			CHECK (reason <> 'ResourceUpdated' OR involved_object_name <> 'reviewed-device')`).Error).To(Succeed())

		const body = `{"reason":"Reviewed device enrollment"}`
		response := request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", body)
		Expect(response.Code).To(Equal(http.StatusInternalServerError), response.Body.String())
		flagged := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		Expect(flagged.Status.EnrollmentCredential.Override).To(BeNil())
		Expect(api.IsStatusConditionTrue(flagged.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeTrue())
		Expect(listDeviceEvents(name)).To(BeEmpty())

		Expect(ddl.Exec(`ALTER TABLE events DROP CONSTRAINT test_dismissal_event`).Error).To(Succeed())
		dismissed := readDevice(request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", body))
		Expect(dismissed.Status.EnrollmentCredential.Override).NotTo(BeNil())
		Expect(listDeviceEvents(name)).To(HaveLen(1))
	})

	It("When an operator can update Devices it should still require override permission", func() {
		seedFlaggedDevice("reviewed-device")
		operator := identity.NewMappedIdentity("test-operator", "test-operator", nil,
			map[string][]string{suite.OrgID.String(): {string(api.RoleOperator)}}, false, nil)
		ctx := context.WithValue(suite.Ctx, consts.MappedIdentityCtxKey, operator)
		override := request(ctx, http.MethodPost, "/devices/reviewed-device/enrollmentcredential/override", `{"reason":"Reviewed device enrollment"}`)
		Expect(override.Code).To(Equal(http.StatusForbidden), override.Body.String())
		device := readDevice(request(ctx, http.MethodGet, "/devices/reviewed-device", ""))
		Expect(api.IsStatusConditionTrue(device.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeTrue())
	})

	DescribeTable("When the override request has trailing data it should leave the flag active", func(body string) {
		seedFlaggedDevice("reviewed-device")
		path := "/devices/reviewed-device"
		response := request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", body)
		Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
		device := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		Expect(device.Status.EnrollmentCredential.Override).To(BeNil())
		Expect(api.IsStatusConditionTrue(device.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeTrue())
	},
		Entry("with a second JSON document", `{"reason":"Reviewed device enrollment"} {}`),
		Entry("with malformed trailing text", `{"reason":"Reviewed device enrollment"} invalid`),
	)

	It("When a status patch changes the revocation condition it should reject the patch", func() {
		seedFlaggedDevice("reviewed-device")
		path := "/devices/reviewed-device"
		flagged := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		checkRejectedConditions := func(conditions []api.Condition) {
			patch, err := json.Marshal(api.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: conditions}})
			Expect(err).NotTo(HaveOccurred())
			response := request(suite.Ctx, http.MethodPatch, path+"/status", string(patch))
			Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
		}
		checkRejectedConditions([]api.Condition{})
		checkRejectedConditions(slices.Concat(flagged.Status.Conditions, flagged.Status.Conditions))

		dismissed := readDevice(request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", `{"reason":"Reviewed device enrollment"}`))
		checkRejectedConditions(flagged.Status.Conditions)

		update := request(suite.Ctx, http.MethodPatch, path+"/status", `[{"op":"add","path":"/status/systemInfo/agentVersion","value":"2.0"}]`)
		Expect(readDevice(update).Status.SystemInfo.AgentVersion).To(Equal("2.0"))
		stored := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		Expect(stored.Status.EnrollmentCredential).To(Equal(dismissed.Status.EnrollmentCredential))
		Expect(api.FindStatusCondition(stored.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())
	})

	It("When a stored revocation condition uses a UTC offset it should allow an unrelated status patch", func() {
		const name = "flagged-device"
		const transitionTime = "2026-01-02T03:04:05+00:00"
		seedFlaggedDevice(name)
		result := suite.DB.WithContext(suite.Ctx).Exec(`
			UPDATE devices
			SET service_conditions = jsonb_set(service_conditions, '{conditions,0,lastTransitionTime}', to_jsonb(CAST(? AS text)))
			WHERE org_id = ? AND name = ?
		`, transitionTime, suite.OrgID, name)
		Expect(result.Error).To(Succeed())
		Expect(result.RowsAffected).To(Equal(int64(1)))

		path := "/devices/" + name
		before := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		revocation := api.FindStatusCondition(before.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)
		Expect(revocation).NotTo(BeNil())
		expectedTime, err := time.Parse(time.RFC3339, transitionTime)
		Expect(err).NotTo(HaveOccurred())
		Expect(revocation.LastTransitionTime).To(BeTemporally("==", expectedTime))

		patched := readDevice(request(suite.Ctx, http.MethodPatch, path+"/status", `[{"op":"add","path":"/status/systemInfo/agentVersion","value":"2.0"}]`))
		Expect(patched.Status.SystemInfo.AgentVersion).To(Equal("2.0"))
		Expect(api.FindStatusCondition(patched.Status.Conditions, revocation.Type)).To(Equal(revocation))

		changed := *revocation
		changed.LastTransitionTime = expectedTime.Add(time.Second)
		patch, err := json.Marshal(api.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []api.Condition{changed}}})
		Expect(err).NotTo(HaveOccurred())
		response := request(suite.Ctx, http.MethodPatch, path+"/status", string(patch))
		Expect(response.Code).To(Equal(http.StatusBadRequest), response.Body.String())
		stored := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		Expect(api.FindStatusCondition(stored.Status.Conditions, revocation.Type)).To(Equal(revocation))
	})

	It("When an agent replaces its conditions it should preserve the active credential flag", func() {
		const name = "flagged-device"
		seedFlaggedDevice(name)
		conditions := []domain.Condition{{
			Type:               domain.ConditionTypeDeviceUpdating,
			Status:             domain.ConditionStatusTrue,
			Reason:             string(domain.UpdateStatePreparing),
			LastTransitionTime: time.Now().UTC(),
		}}
		patch := domain.PatchRequest{
			{Op: domain.PatchOpReplace, Path: "/status/conditions", Value: conditions},
			{Op: domain.PatchOpAdd, Path: "/status/systemInfo/agentVersion", Value: "2.0"},
		}
		_, result := suite.Device.PatchDeviceStatus(suite.Ctx, suite.OrgID, name, patch, true)
		Expect(result.Code).To(Equal(int32(http.StatusOK)), result.Message)

		stored := readDevice(request(suite.Ctx, http.MethodGet, "/devices/"+name, ""))
		Expect(stored.Status.SystemInfo.AgentVersion).To(Equal("2.0"))
		Expect(api.IsStatusConditionTrue(stored.Status.Conditions, api.ConditionTypeDeviceUpdating)).To(BeTrue())
		Expect(api.IsStatusConditionTrue(stored.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeTrue())
		Expect(stored.Status.EnrollmentCredential.Revoked).To(BeTrue())
		Expect(stored.Status.EnrollmentCredential.Override).To(BeNil())
	})

	It("When a status replacement races with a dismissal it should retain the dismissal", func() {
		const name = "flagged-device"
		seedFlaggedDevice(name)
		path := "/devices/" + name
		var dismissed api.Device
		suite.DeviceStore.SetIntegrationTestCreateOrUpdateCallback(func() {
			suite.DeviceStore.SetIntegrationTestCreateOrUpdateCallback(func() {})
			dismissed = readDevice(request(suite.Ctx, http.MethodPost, path+"/enrollmentcredential/override", `{"reason":"Reviewed device enrollment"}`))
		})
		DeferCleanup(func() { suite.DeviceStore.SetIntegrationTestCreateOrUpdateCallback(func() {}) })

		reported := domain.NewDeviceStatus()
		reported.SystemInfo.AgentVersion = "2.0"
		_, result := suite.Device.ReplaceDeviceStatus(suite.Ctx, suite.OrgID, name, domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Status:   &reported,
		}, true)
		Expect(result.Code).To(Equal(int32(http.StatusOK)), result.Message)
		Expect(dismissed.Status).NotTo(BeNil())
		Expect(dismissed.Status.EnrollmentCredential.Override).NotTo(BeNil())

		stored := readDevice(request(suite.Ctx, http.MethodGet, path, ""))
		Expect(stored.Status.SystemInfo.AgentVersion).To(Equal("2.0"))
		Expect(stored.Status.EnrollmentCredential).To(Equal(dismissed.Status.EnrollmentCredential))
		Expect(api.FindStatusCondition(stored.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())
	})

	It("When a Device flag is dismissed it should move from the active filter to the audit filter", func() {
		seedFlaggedDevice("reviewed-device")
		seedFlaggedDevice("other-device")
		unrevoked := domain.NewDeviceStatus()
		unrevoked.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: false}
		seedDevice("unrevoked-device", unrevoked)
		seedDevice("device-without-credential-status", domain.NewDeviceStatus())
		dismissed := request(suite.Ctx, http.MethodPost, "/devices/reviewed-device/enrollmentcredential/override", `{"reason":"Reviewed device enrollment"}`)
		Expect(dismissed.Code).To(Equal(http.StatusOK), dismissed.Body.String())

		listDeviceNames := func(selector string) []string {
			response := request(suite.Ctx, http.MethodGet, "/devices?fieldSelector="+url.QueryEscape(selector), "")
			Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
			var devices api.DeviceList
			Expect(json.Unmarshal(response.Body.Bytes(), &devices)).To(Succeed())
			return lo.Map(devices.Items, func(device api.Device, _ int) string { return lo.FromPtr(device.Metadata.Name) })
		}
		Expect(listDeviceNames("status.enrollmentCredential.revoked=true")).To(ConsistOf("other-device"))
		Expect(listDeviceNames("status.enrollmentCredential.revoked=false")).To(ConsistOf("reviewed-device", "unrevoked-device"))
		Expect(listDeviceNames("status.enrollmentCredential.revoked!=true")).To(ConsistOf("reviewed-device", "unrevoked-device", "device-without-credential-status"))
		Expect(listDeviceNames("status.enrollmentCredential.override")).To(ConsistOf("reviewed-device"))
	})

	It("When revocation is reconciled again it should keep the dismissal and enforce revocation", func() {
		csr, status := suite.CertificateSigningRequest.CreateCertificateSigningRequest(suite.Ctx, suite.OrgID, CreateTestCSR())
		Expect(status).To(Equal(domain.StatusCreated()))
		Expect(csr.Status.Certificate).NotTo(BeNil())
		credentialName := lo.FromPtr(csr.Metadata.Name)
		certificatePEM, _ := pem.Decode(*csr.Status.Certificate)
		Expect(certificatePEM).NotTo(BeNil())
		certificate, err := x509.ParseCertificate(certificatePEM.Bytes)
		Expect(err).NotTo(HaveOccurred())

		cache, err := middleware.NewRedisEnrollmentCSRStatusCache(suite.kvStore, time.Minute)
		Expect(err).NotTo(HaveOccurred())
		enrollmentAuth, err := middleware.NewEnrollmentAuthMiddleware(suite.caClient, suite.CertificateSigningRequest, cache, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		authenticate := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "https://enrollment.example/api/v1/enrollmentrequests", nil)
			req.TLS.PeerCertificates = []*x509.Certificate{certificate}
			req = req.WithContext(context.WithValue(suite.Ctx, consts.TLSPeerCertificateCtxKey, certificate))
			resp := httptest.NewRecorder()
			enrollmentAuth.AuthenticateEnrollment(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(resp, req)
			return resp
		}
		Expect(authenticate().Code).To(Equal(http.StatusNoContent))

		erStore := enrollmentrequeststore.NewEnrollmentRequestStore(suite.DB, suite.Log)
		bind := func(name string, admitted bool) {
			er := CreateTestER()
			er.Metadata.Name = &name
			er.Status = &domain.EnrollmentRequestStatus{EnrollmentCertificateName: &credentialName}
			if admitted {
				domain.SetStatusCondition(&er.Status.Conditions, domain.Condition{
					Type:   domain.ConditionTypeEnrollmentRequestApproved,
					Status: domain.ConditionStatusTrue,
					Reason: "ManuallyApproved",
				})
			}
			_, err := erStore.Create(suite.Ctx, suite.OrgID, &er)
			Expect(err).NotTo(HaveOccurred())
		}
		admit := func(name string) {
			bind(name, true)
			_, err := suite.DeviceStore.Create(suite.Ctx, suite.OrgID, &domain.Device{Metadata: domain.ObjectMeta{Name: &name}}, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		admit("reviewed-device")
		bind("pending-device", false)
		revocation := request(suite.Ctx, http.MethodPost, "/certificatesigningrequests/"+credentialName+"/revocation", `{"reason":"Credential compromised"}`)
		Expect(revocation.Code).To(Equal(http.StatusOK), revocation.Body.String())

		ctx, cancel := context.WithCancel(suite.Ctx)
		DeferCleanup(cancel)
		// LaunchConsumers subscribes to the process-global queue names
		// (consts.TaskQueue, consts.DeviceLabelSyncTaskQueue), and the Redis consumer
		// group is created at offset "0", so a consumer also receives whatever the
		// stream already holds. The suite-wide Redis is shared by every spec in this
		// Ginkgo worker process, and other specs publish real events onto those same
		// queues. The consumer below is deliberately wired only for the enrollment
		// credential tasks under test, so a foreign Fleet event reaching it would
		// dispatch fleetSelectorMatching against an unset FleetSvc and take the whole
		// worker process down with a nil dereference. Give these queues their own
		// Redis so this consumer only ever sees the events this spec enqueues.
		taskHost, taskPort, taskPassword, taskRedisCleanup, err := testdb.CreateTestRedis(ctx, suite.Log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(taskRedisCleanup)
		broker, err := queues.NewRedisProvider(ctx, suite.Log, uuid.NewString(), taskHost, taskPort, taskPassword, queues.DefaultRetryConfig())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			cancel()
			broker.Stop()
			broker.Wait()
		})
		producer, err := worker_client.QueuePublisher(ctx, broker)
		Expect(err).NotTo(HaveOccurred())

		// Regression guard for that isolation: publish a Fleet creation event onto the
		// shared suite queue before the consumer starts. While the consumer read the
		// shared Redis this event was dispatched to fleetSelectorMatching with a nil
		// FleetSvc and panicked the worker process; it must now stay unseen.
		sharedBroker, err := queues.NewRedisProvider(ctx, suite.Log, uuid.NewString(), redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			sharedBroker.Stop()
			sharedBroker.Wait()
		})
		sharedProducer, err := worker_client.QueuePublisher(ctx, sharedBroker)
		Expect(err).NotTo(HaveOccurred())
		foreignFleetName := "foreign-fleet-" + uuid.NewString()
		foreignFleetEvent, err := json.Marshal(worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: domain.Event{
			Reason:         domain.EventReasonResourceCreated,
			InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: foreignFleetName},
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(sharedProducer.Enqueue(ctx, foreignFleetEvent, time.Now().UnixMicro())).To(Succeed())
		// The guard event must not outlive this spec. The suite Redis serves every
		// later spec in this Ginkgo worker process, so a Fleet event left queued here
		// would hand the next fixture that consumes these queues exactly the crash
		// this spec guards against. Drop precisely this entry, matched on its unique
		// fleet name, whether the assertions below pass or fail.
		DeferCleanup(func() {
			client := redis.NewClient(&redis.Options{
				Addr:     fmt.Sprintf("%s:%d", redisHost, redisPort),
				Password: string(redisPassword),
				DB:       0,
			})
			defer client.Close()
			entries, err := client.XRange(suite.Ctx, consts.TaskQueue, "-", "+").Result()
			Expect(err).NotTo(HaveOccurred())
			var guardIDs []string
			for _, entry := range entries {
				if body, ok := entry.Values["body"].(string); ok && strings.Contains(body, foreignFleetName) {
					guardIDs = append(guardIDs, entry.ID)
				}
			}
			Expect(guardIDs).To(HaveLen(1), "the guard event should still be queued and removable")
			Expect(client.XDel(suite.Ctx, consts.TaskQueue, guardIDs...).Err()).NotTo(HaveOccurred())
			remaining, err := client.XRange(suite.Ctx, consts.TaskQueue, "-", "+").Result()
			Expect(err).NotTo(HaveOccurred())
			for _, entry := range remaining {
				body, _ := entry.Values["body"].(string)
				Expect(body).NotTo(ContainSubstring(foreignFleetName), "the guard event must leave no residue on the shared queue")
			}
		})
		eventSvc := event.NewServiceHandler(suite.EventStore, events.NewServiceHandler(suite.EventStore, suite.workerClient, suite.Log))
		Expect(tasks.LaunchConsumers(ctx, broker, tasks.TaskConsumer{
			DeviceSvc: suite.Device, EnrollmentRequestSvc: suite.EnrollmentRequest, CSRService: suite.CertificateSigningRequest, EventSvc: eventSvc,
		}, 1, 1)).To(Succeed())
		eventList, status := eventSvc.ListEvents(ctx, suite.OrgID, domain.ListEventsParams{})
		Expect(status).To(Equal(domain.StatusOK()))
		revoked, found := lo.Find(eventList.Items, func(e domain.Event) bool {
			return e.Reason == domain.EventReasonEnrollmentCredentialRevoked && e.InvolvedObject.Name == credentialName
		})
		Expect(found).To(BeTrue())
		payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: suite.OrgID, Event: revoked})
		Expect(err).NotTo(HaveOccurred())

		getDevice := func(name string) api.Device {
			return readDevice(request(suite.Ctx, http.MethodGet, "/devices/"+name, ""))
		}
		waitForFlag := func(name string) {
			Eventually(func() bool {
				return api.IsStatusConditionTrue(getDevice(name).Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)
			}, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
		}
		Expect(producer.Enqueue(ctx, payload, time.Now().UnixMicro())).To(Succeed())
		waitForFlag("reviewed-device")
		const reviewedPath = "/devices/reviewed-device/enrollmentcredential/override"
		dismissal := request(suite.Ctx, http.MethodPost, reviewedPath, `{"reason":"Reviewed device enrollment"}`)
		Expect(dismissal.Code).To(Equal(http.StatusOK), dismissal.Body.String())
		original := getDevice("reviewed-device").Status.EnrollmentCredential.Override
		Expect(original).NotTo(BeNil())

		// A racing admission gives the replay another eligible device to flag.
		admit("second-device")
		Expect(producer.Enqueue(ctx, payload, time.Now().UnixMicro())).To(Succeed())
		waitForFlag("second-device")
		reviewed := getDevice("reviewed-device")
		Expect(api.FindStatusCondition(reviewed.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())
		Expect(reviewed.Status.EnrollmentCredential.Override).To(Equal(original))

		pending := request(suite.Ctx, http.MethodGet, "/enrollmentrequests/pending-device", "")
		Expect(pending.Code).To(Equal(http.StatusOK), pending.Body.String())
		var denied api.EnrollmentRequest
		Expect(json.Unmarshal(pending.Body.Bytes(), &denied)).To(Succeed())
		Expect(api.IsStatusConditionTrue(denied.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied)).To(BeTrue())
		Expect(api.IsStatusConditionTrue(denied.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved)).To(BeFalse())
		blocked := authenticate()
		Expect(blocked.Code).To(Equal(http.StatusUnauthorized), blocked.Body.String())
		Expect(blocked.Body.String()).To(ContainSubstring("Enrollment certificate is revoked"))
	})
})
