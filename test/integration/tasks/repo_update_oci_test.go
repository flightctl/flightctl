package tasks_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"sync/atomic"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	deltamodel "github.com/flightctl/flightctl/internal/delta_worker/model"
	deltastore "github.com/flightctl/flightctl/internal/delta_worker/store/deltageneration"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/oci"
	"github.com/flightctl/flightctl/internal/rendered"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	deviceendpointservice "github.com/flightctl/flightctl/internal/service/deviceendpoint"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/store"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	orgstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var _ = Describe("OCI Repository reconciliation", func() {
	const (
		registry = "registry.example.test:5000"
		newHost  = "registry.example.test:5001"
		third    = "registry.example.test:5002"
	)
	var (
		ctx           context.Context
		log           *logrus.Logger
		orgID         uuid.UUID
		db            *gorm.DB
		cfg           *config.Config
		deviceStore   *devicestore.DeviceStore
		deviceSvc     deviceservice.Service
		kv            kvstore.KVStore
		repoStore     repositorystore.Store
		repoSvc       repositoryservice.Service
		eventStore    eventstore.Store
		eventDelivery events.Service
		index         *deviceendpoint.Store
		dispatcher    tasks.TaskConsumer
		ctrl          *gomock.Controller
		busReady      bool
	)

	BeforeEach(func() {
		ctx = suiteCtx
		orgID = store.NullOrgId
		log = logrus.New()
		var name string
		var err error
		cfg, name, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, name)).To(Succeed()) })
		kv, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).NotTo(HaveOccurred())
		if !busReady {
			provider, err := queues.NewRedisProvider(ctx, log, "oci-reconciliation-bus", redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
			Expect(err).NotTo(HaveOccurred())
			Expect(rendered.Bus.Initialize(ctx, kv, provider, time.Second, log)).To(Succeed())
			busReady = true
		} else {
			DeferCleanup(kv.Close)
		}
		deviceStore = devicestore.NewDeviceStore(db, log)
		repoStore = repositorystore.NewRepositoryStore(db, log)
		eventStore = eventstore.NewEventStore(db, log)
		ctrl = gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(nil)
		eventDelivery = events.NewServiceHandler(eventStore, worker_client.NewWorkerClient(producer, log), log)
		repoSvc = repositoryservice.NewServiceHandler(repoStore, eventDelivery, log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(deviceStore, nil, fleetstore.NewFleetStore(db, log), eventDelivery, kv, "", log)
		index = deviceendpoint.NewStore(db)
		indexSvc, err := deviceendpointservice.NewServiceHandler(index)
		Expect(err).NotTo(HaveOccurred())
		dispatcher = tasks.TaskConsumer{
			DeviceSvc: deviceSvc, RepositorySvc: repoSvc, DeviceEndpointSvc: indexSvc,
			EventSvc:             eventservice.NewServiceHandler(eventStore, eventDelivery),
			EnrollmentRequestSvc: enrollmentrequestservice.NewMockService(ctrl),
			DeviceRenderer:       tasks.NewDeviceRenderLogic(log, deviceSvc, repoSvc, nil, nil, kv, cfg).WithDeviceEndpointRecorder(index),
		}
	})

	registered := func(name, host, namespace, password string, allowed bool) api.Repository {
		GinkgoHelper()
		spec := api.OciRepoSpec{
			Type: api.OciRepoSpecTypeOci, Registry: host, Namespace: lo.ToPtr(namespace), DevicePullAccess: lo.ToPtr(allowed),
		}
		if password != "" {
			var auth api.OciAuth
			Expect(auth.FromDockerAuth(api.DockerAuth{AuthType: api.Docker, Username: "registry-user", Password: password})).To(Succeed())
			spec.OciAuth = &auth
		}
		var repo api.RepositorySpec
		Expect(repo.FromOciRepoSpec(spec)).To(Succeed())
		return api.Repository{Metadata: api.ObjectMeta{Name: &name}, Spec: repo}
	}
	createRepo := func(repo api.Repository) {
		GinkgoHelper()
		_, status := repoSvc.CreateRepository(ctx, orgID, repo)
		Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
	}
	replaceRepo := func(repo api.Repository) {
		GinkgoHelper()
		_, status := repoSvc.ReplaceRepository(ctx, orgID, *repo.Metadata.Name, repo)
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
	}
	dispatch := func(event api.Event) {
		GinkgoHelper()
		runDeviceTaskEvent(ctx, orgID, event, dispatcher, ctrl)
	}
	listEvents := func(kind, name string, reason api.EventReason) []api.Event {
		GinkgoHelper()
		list, err := eventStore.List(ctx, orgID, store.ListParams{
			Limit: 100, SortOrder: lo.ToPtr(store.SortDesc), SortColumns: []store.SortColumn{store.SortByCreatedAt, store.SortByName},
		})
		Expect(err).NotTo(HaveOccurred())
		return lo.Filter(list.Items, func(e api.Event, _ int) bool {
			return e.InvolvedObject.Kind == kind && (name == "" || e.InvolvedObject.Name == name) && e.Reason == reason
		})
	}
	fanOut := func(name string, reason api.EventReason, previous, next string, want ...string) []api.Event {
		GinkgoHelper()
		event, found := lo.First(listEvents(api.RepositoryKind, name, reason))
		Expect(found).To(BeTrue())
		Expect(event.Details).NotTo(BeNil())
		if reason == api.EventReasonResourceUpdated && previous == "" && next == "" {
			details, err := event.Details.AsResourceUpdatedDetails()
			Expect(err).NotTo(HaveOccurred())
			Expect(details.DetailType).To(Equal(api.ResourceUpdated))
			Expect(details.UpdatedFields).To(Equal([]api.ResourceUpdatedDetailsUpdatedFields{api.Labels}))
		} else {
			details, err := event.Details.AsRepositoryChangeDetails()
			Expect(err).NotTo(HaveOccurred())
			Expect(details.DetailType).To(Equal(api.RepositoryChange))
			Expect(lo.FromPtr(details.PreviousOCIScope)).To(Equal(previous))
			Expect(lo.FromPtr(details.NewOCIScope)).To(Equal(next))
			if reason == api.EventReasonResourceUpdated {
				Expect(details.UpdatedFields).To(ContainElement(api.Spec))
			} else {
				Expect(details.UpdatedFields).To(BeNil())
			}
		}
		data, err := json.Marshal(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).NotTo(ContainSubstring("password-canary"))
		before := listEvents(api.DeviceKind, "", api.EventReasonDependencyChangeDetected)
		dispatch(event)
		children := lo.Reject(listEvents(api.DeviceKind, "", api.EventReasonDependencyChangeDetected), func(e api.Event, _ int) bool {
			return lo.ContainsBy(before, func(old api.Event) bool { return *old.Metadata.Name == *e.Metadata.Name })
		})
		Expect(lo.Map(children, func(e api.Event, _ int) string { return e.InvolvedObject.Name })).To(ConsistOf(want))
		for _, child := range children {
			details, err := child.Details.AsDependencyChangeDetectedDetails()
			Expect(err).NotTo(HaveOccurred())
			Expect(details.ResourceKey).To(Equal(domain.OCIRepositoryChangeResourceKey))
			Expect(details.Fingerprint).To(BeEmpty())
		}
		return children
	}
	get := func(name string) *api.Device {
		GinkgoHelper()
		d, err := deviceStore.Get(ctx, orgID, name)
		Expect(err).NotTo(HaveOccurred())
		return d
	}
	createDevice := func(name, host, path string, owner *string) {
		GinkgoHelper()
		status := api.NewDeviceStatus()
		status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		device := &api.Device{Metadata: api.ObjectMeta{Name: &name, Owner: owner}, Status: &status,
			Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: host + "/" + path + ":v1"}}}
		if owner != nil {
			device.Metadata.Annotations = lo.ToPtr(map[string]string{api.DeviceAnnotationTemplateVersion: "v1"})
		}
		_, err := deviceStore.Create(ctx, orgID, device, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, api.Event{
			Reason: api.EventReasonResourceCreated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: name},
		})).To(Succeed())
		Expect(get(name).Version()).To(Equal("1"))
	}
	published := func(name string) *api.Device {
		GinkgoHelper()
		d, err := deviceStore.GetRendered(ctx, orgID, name, nil, "")
		Expect(err).NotTo(HaveOccurred())
		return d
	}
	delivered := func(name string) *api.Device {
		GinkgoHelper()
		d, status := deviceSvc.GetRenderedDevice(ctx, orgID, name, api.GetRenderedDeviceParams{})
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		return d
	}
	passwordOf := func(d *api.Device) string {
		GinkgoHelper()
		for _, resource := range lo.FromPtr(d.Spec.ConfigResources) {
			reg, err := resource.AsRegistryConfigResource()
			if err != nil || reg.Type != api.Registry {
				continue
			}
			for _, access := range reg.Access {
				if access.Authentication != nil {
					auth, err := access.Authentication.AsDockerAuth()
					Expect(err).NotTo(HaveOccurred())
					return auth.Password
				}
			}
		}
		return ""
	}
	verify := func(name, version, password string) {
		GinkgoHelper()
		d := published(name)
		Expect(d.Version()).To(Equal(version))
		Expect(passwordOf(d) == password).To(BeTrue(), "published credential should match the current admitted selection")
	}

	runBackfillTick := func(targetOrg uuid.UUID) {
		GinkgoHelper()
		checkpoints := checkpointservice.NewServiceHandler(checkpointstore.NewCheckpointStore(db, log))
		Expect(tasks.RegisterDeviceEndpointBackfillWorker(ctx, checkpoints)).To(Succeed())
		backfill, err := tasks.NewDeviceEndpointBackfill(deviceSvc, checkpoints, eventDelivery, index.CheckReady, cfg.GetDeviceEndpointBackfillConfig())
		Expect(err).NotTo(HaveOccurred())
		Expect(backfill.RunBatch(ctx, targetOrg)).To(Succeed())
	}
	backfillEvents := func() []api.Event {
		GinkgoHelper()
		runBackfillTick(orgID)
		return listEvents(api.DeviceKind, "", api.EventReasonDependencyChangeDetected)
	}
	indexed := func(org uuid.UUID, endpoint string) []string {
		GinkgoHelper()
		devices, err := index.ListDevices(ctx, org, deviceendpoint.OCI, []string{endpoint}, "", 100)
		Expect(err).NotTo(HaveOccurred())
		return lo.Map(devices, func(device api.ObjectReference, _ int) string { return device.Name })
	}

	It("backfills legacy standalone and fleet devices without publishing and targets them on Repository creation, rotation, and scope movement", func() {
		const repo, fleet = "registry-access", "fleet"
		upgraded := dispatcher.DeviceRenderer
		dispatcher.DeviceRenderer = tasks.NewDeviceRenderLogic(log, deviceSvc, repoSvc, nil, nil, kv, cfg)
		_, err := fleetstore.NewFleetStore(db, log).Create(ctx, orgID, &api.Fleet{Metadata: api.ObjectMeta{Name: lo.ToPtr(fleet)}})
		Expect(err).NotTo(HaveOccurred())
		createDevice("standalone", registry, "team/app", nil)
		createDevice("fleet-device", registry, "team/app", lo.ToPtr("Fleet/"+fleet))
		createDevice("new-only", newHost, "team/app", nil)
		createDevice("other-port", third, "team/app", nil)

		var spec api.DeviceSpec
		Expect(json.Unmarshal([]byte(`{"applications":[{"name":"app","appType":"container","image":"`+newHost+`/team/app:v1"}]}`), &spec)).To(Succeed())
		spec.Os = &api.DeviceOsSpec{Image: registry + "/team/os:v1"}
		status := api.NewDeviceStatus()
		status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		_, err = deviceStore.Create(ctx, orgID, &api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr("both")}, Spec: &spec, Status: &status}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, api.Event{
			Reason: api.EventReasonResourceCreated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: "both"},
		})).To(Succeed())

		otherOrg := uuid.New()
		_, err = orgstore.NewOrganizationStore(db).Create(ctx, &model.Organization{ID: otherOrg, ExternalID: otherOrg.String(), DisplayName: "Other org"})
		Expect(err).NotTo(HaveOccurred())
		_, err = deviceStore.Create(ctx, otherOrg, &api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr("other-org")}, Spec: &spec, Status: &status}, nil)
		Expect(err).NotTo(HaveOccurred())
		created := api.Event{Reason: api.EventReasonResourceCreated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: "other-org"}}
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, otherOrg, created)).To(Succeed())
		generations := map[string]*int64{}
		for _, name := range []string{"standalone", "fleet-device", "new-only", "other-port", "both"} {
			verify(name, "1", "")
			generations[name] = get(name).Metadata.Generation
		}
		Expect(indexed(orgID, registry)).To(BeEmpty())
		Expect(indexed(orgID, newHost)).To(BeEmpty())
		Expect(indexed(otherOrg, registry)).To(BeEmpty())

		dispatcher.DeviceRenderer = upgraded
		children := backfillEvents()
		Expect(lo.Map(children, func(e api.Event, _ int) string { return e.InvolvedObject.Name })).To(ConsistOf("standalone", "fleet-device", "new-only", "other-port", "both"))
		for _, child := range children {
			dispatch(child)
			verify(child.InvolvedObject.Name, "1", "")
		}
		runBackfillTick(otherOrg)
		otherEvents, err := eventStore.List(ctx, otherOrg, store.ListParams{Limit: 10})
		Expect(err).NotTo(HaveOccurred())
		otherBackfill := lo.Filter(otherEvents.Items, func(event api.Event, _ int) bool { return event.Reason == api.EventReasonDependencyChangeDetected })
		Expect(otherBackfill).To(HaveLen(1))
		runDeviceTaskEvent(ctx, otherOrg, otherBackfill[0], dispatcher, ctrl)
		Expect(indexed(orgID, registry)).To(ConsistOf("both", "fleet-device", "standalone"))
		Expect(indexed(orgID, newHost)).To(ConsistOf("both", "new-only"))
		Expect(indexed(otherOrg, registry)).To(Equal([]string{"other-org"}))

		createRepo(registered(repo, registry, "team", "password-canary-first", true))
		for _, child := range fanOut(repo, api.EventReasonResourceCreated, "", registry+"/team", "both", "fleet-device", "standalone") {
			dispatch(child)
			verify(child.InvolvedObject.Name, "2", "password-canary-first")
		}
		replaceRepo(registered(repo, registry, "team", "password-canary-rotated", true))
		for _, child := range fanOut(repo, api.EventReasonResourceUpdated, registry+"/team", registry+"/team", "both", "fleet-device", "standalone") {
			dispatch(child)
			verify(child.InvolvedObject.Name, "3", "password-canary-rotated")
		}
		replaceRepo(registered(repo, newHost, "team", "password-canary-moved", true))
		for _, child := range fanOut(repo, api.EventReasonResourceUpdated, registry+"/team", newHost+"/team", "both", "fleet-device", "new-only", "standalone") {
			dispatch(child)
		}
		verify("standalone", "4", "")
		verify("fleet-device", "4", "")
		verify("new-only", "2", "password-canary-moved")
		verify("both", "4", "password-canary-moved")
		verify("other-port", "1", "")
		other, err := deviceStore.Get(ctx, otherOrg, "other-org")
		Expect(err).NotTo(HaveOccurred())
		Expect(other.Version()).To(Equal("1"))
		Expect(other.Metadata.Generation).To(HaveValue(BeEquivalentTo(1)))
		for name, generation := range generations {
			Expect(get(name).Metadata.Generation).To(Equal(generation))
		}
	})

	It("discovers the previously published OS delta endpoint without changing the rendered version", func() {
		const (
			name      = "delta-consumer"
			source    = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			target    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			deltaHost = "delta.example.test:5000"
			image     = registry + "/team/os@" + target
			deltaRef  = deltaHost + "/team/os@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		)
		status := api.NewDeviceStatus()
		status.Os.ImageDigest = source
		status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		_, err := deviceStore.Create(ctx, orgID, &api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: image}}, Status: &status,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		deltas := deltastore.NewStore(db, log)
		_, err = deltas.InsertDeltaGenerations(ctx, []*deltamodel.DeltaGeneration{{
			OrgID: orgID, ImageRepository: registry + "/team/os", SourceDigest: source, TargetDigest: target,
			Status: deltamodel.DeltaGenerationSucceeded, DeltaRef: lo.ToPtr(deltaRef), SizeBytes: lo.ToPtr(int64(1024)),
		}})
		Expect(err).NotTo(HaveOccurred())
		_, err = oci.CachedImageDigestPair(ctx, log, kv, orgID, image, source, nil, cfg.EffectiveImageDigestCacheTTL(), nil,
			func(context.Context, string) (oci.ImageDigestPair, error) {
				return oci.ImageDigestPair{SourceDigest: source, TargetDigest: target}, nil
			})
		Expect(err).NotTo(HaveOccurred())
		renderer, err := tasks.NewDeviceRenderLogicWithDeltaStore(log, deviceSvc, repoSvc, nil, nil, kv, deltas, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(renderer.RenderDevice(ctx, orgID, api.Event{
			Reason: api.EventReasonResourceCreated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: name},
		})).To(Succeed())
		original := get(name)
		Expect(original.Version()).To(Equal("1"))
		Expect(published(name).Spec.Os.DeltaImage).To(HaveValue(Equal(deltaRef)))
		Expect(indexed(orgID, deltaHost)).To(BeEmpty())
		_, err = index.Begin(ctx, orgID, original, deviceendpoint.OCI, []string{third})
		Expect(err).NotTo(HaveOccurred())
		Expect(indexed(orgID, third)).To(Equal([]string{name}))

		dispatcher.DeviceRenderer = renderer.WithDeviceEndpointRecorder(index)
		children := backfillEvents()
		Expect(children).To(HaveLen(1))
		dispatch(children[0])
		Expect(indexed(orgID, registry)).To(Equal([]string{name}))
		Expect(indexed(orgID, deltaHost)).To(Equal([]string{name}))
		Expect(indexed(orgID, third)).To(BeEmpty(), "complete discovery prunes stale endpoints without publishing")
		Expect(published(name).Spec.Os.DeltaImage).To(HaveValue(Equal(deltaRef)))
		Expect(get(name).Version()).To(Equal(original.Version()))
		Expect(get(name).Metadata.Generation).To(Equal(original.Metadata.Generation))
	})

	It("retains known endpoints and last-success output when backfill rendering fails and discovers a corrected device normally", func() {
		const known, unknown = "known", "unknown"
		upgraded := dispatcher.DeviceRenderer
		dispatcher.DeviceRenderer = tasks.NewDeviceRenderLogic(log, deviceSvc, repoSvc, nil, nil, kv, cfg)
		createDevice(known, registry, "team/app", nil)
		original := published(known)
		before := get(known)
		_, err := index.Begin(ctx, orgID, before, deviceendpoint.OCI, []string{registry})
		Expect(err).NotTo(HaveOccurred())

		var invalid api.ApplicationProviderSpec
		Expect(json.Unmarshal([]byte(`{"name":"app","appType":"container","image":{}}`), &invalid)).To(Succeed())
		broken := *before
		broken.Spec = &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: newHost + "/team/app:v2"}, Applications: &[]api.ApplicationProviderSpec{invalid}}
		retry, err := deviceStore.Update(ctx, orgID, before, &broken, nil, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(retry).To(BeFalse())
		status := api.NewDeviceStatus()
		status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		_, err = deviceStore.Create(ctx, orgID, &api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(unknown)}, Spec: &api.DeviceSpec{Applications: &[]api.ApplicationProviderSpec{invalid}}, Status: &status,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		updatedEvent := func(name string) api.Event {
			return api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: name}}
		}
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, updatedEvent(unknown))).To(MatchError("decoding registry image provider"))
		Expect(get(unknown).Version()).To(BeEmpty())
		generations := map[string]*int64{known: get(known).Metadata.Generation, unknown: get(unknown).Metadata.Generation}

		dispatcher.DeviceRenderer = upgraded
		children := backfillEvents()
		Expect(lo.Map(children, func(e api.Event, _ int) string { return e.InvolvedObject.Name })).To(ConsistOf(known, unknown))
		for _, child := range children {
			Expect(upgraded.RenderDevice(ctx, orgID, child)).To(MatchError("decoding registry image provider"))
			Expect(get(child.InvolvedObject.Name).Metadata.Generation).To(Equal(generations[child.InvolvedObject.Name]))
		}
		Expect(indexed(orgID, registry)).To(Equal([]string{known}))
		Expect(published(known).Spec).To(Equal(original.Spec))
		Expect(get(known).Version()).To(Equal(original.Version()))
		Expect(get(unknown).Version()).To(BeEmpty())
		Expect(indexed(orgID, third)).To(BeEmpty())

		before = get(unknown)
		corrected := *before
		corrected.Spec = &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: third + "/team/app:v1"}}
		retry, err = deviceStore.Update(ctx, orgID, before, &corrected, nil, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(retry).To(BeFalse())
		generation := get(unknown).Metadata.Generation
		Expect(upgraded.RenderDevice(ctx, orgID, updatedEvent(unknown))).To(Succeed())
		Expect(indexed(orgID, third)).To(Equal([]string{unknown}))
		Expect(get(unknown).Version()).To(Equal("1"))
		Expect(get(unknown).Metadata.Generation).To(Equal(generation))
	})

	It("retains indexed endpoints on a late backfill render failure and prunes them after recovery", func() {
		const device, supplier, trust = "consumer", "new-credentials", "conflicting-ca"
		createDevice(device, registry, "team/app", nil)
		original := published(device)
		Expect(indexed(orgID, registry)).To(Equal([]string{device}))

		createRepo(registered(supplier, newHost, "team", "password-canary-new", true))
		ca := registered(trust, newHost, "", "", true)
		spec, err := ca.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		spec.CaCrt = lo.ToPtr(testOCICABundle(1))
		spec.SkipServerVerification = lo.ToPtr(true)
		Expect(ca.Spec.FromOciRepoSpec(spec)).To(Succeed())
		createRepo(ca)

		before := get(device)
		desired := *before
		desired.Spec = &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: newHost + "/team/app:v1"}}
		retry, err := deviceStore.Update(ctx, orgID, before, &desired, nil, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(retry).To(BeFalse())
		generation := get(device).Metadata.Generation

		children := backfillEvents()
		Expect(children).To(HaveLen(1))
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, children[0])).To(MatchError(ContainSubstring("transport")))
		Expect(published(device).Spec).To(Equal(original.Spec))
		Expect(get(device).Version()).To(Equal(original.Version()))
		Expect(indexed(orgID, registry)).To(Equal([]string{device}))
		Expect(indexed(orgID, newHost)).To(Equal([]string{device}))

		Expect(repoSvc.DeleteRepository(ctx, orgID, trust).Code).To(BeEquivalentTo(http.StatusOK))
		dispatch(fanOut(trust, api.EventReasonResourceDeleted, newHost, "", device)[0])
		verify(device, "2", "password-canary-new")
		Expect(get(device).Metadata.Generation).To(Equal(generation))
		Expect(indexed(orgID, registry)).To(BeEmpty())
		Expect(indexed(orgID, newHost)).To(Equal([]string{device}))
	})

	It("rotates credentials, enables and withdraws scoped access, and reselects a fallback without editing devices", func() {
		const primary, fallback = "primary", "fallback"
		createDevice("consumer", registry, "team/app", nil)
		createDevice("peer", registry, "other/app", nil)
		createDevice("other-port", newHost, "team/app", nil)
		original := get("consumer")
		originalHash := delivered("consumer").SpecHash()
		Expect(originalHash).NotTo(BeEmpty())
		createRepo(registered(fallback, registry, "", "password-canary-fallback", true))
		for _, child := range fanOut(fallback, api.EventReasonResourceCreated, "", registry, "consumer", "peer") {
			dispatch(child)
		}
		verify("consumer", "2", "password-canary-fallback")
		verify("peer", "2", "password-canary-fallback")
		fallbackHash := delivered("consumer").SpecHash()
		Expect(fallbackHash).NotTo(Equal(originalHash), "the agent must admit the credential-bearing render after the original hash failed")

		createRepo(registered(primary, registry, "team", "password-canary-initial", true))
		for _, child := range fanOut(primary, api.EventReasonResourceCreated, "", registry+"/team", "consumer", "peer") {
			dispatch(child)
		}
		verify("consumer", "3", "password-canary-initial")
		verify("peer", "2", "password-canary-fallback")
		initialHash := delivered("consumer").SpecHash()
		peerHash := delivered("peer").SpecHash()
		Expect(initialHash).NotTo(Equal(fallbackHash))

		_, status := repoSvc.PatchRepository(ctx, orgID, primary, api.PatchRequest{{Op: "add", Path: "/metadata/labels", Value: map[string]string{"label": "value"}}})
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		fanOut(primary, api.EventReasonResourceUpdated, "", "")

		replaceRepo(registered(primary, registry, "team", "password-canary-rotated", true))
		for _, child := range fanOut(primary, api.EventReasonResourceUpdated, registry+"/team", registry+"/team", "consumer", "peer") {
			dispatch(child)
			dispatch(child)
		}
		verify("consumer", "4", "password-canary-rotated")
		verify("peer", "2", "password-canary-fallback")
		verify("other-port", "1", "")
		Expect(delivered("consumer").SpecHash()).NotTo(Equal(initialHash), "credential rotation must change the delivered hash")
		Expect(delivered("peer").SpecHash()).To(Equal(peerHash))

		replaceRepo(registered(primary, registry, "team", "password-canary-rotated", false))
		for _, child := range fanOut(primary, api.EventReasonResourceUpdated, registry+"/team", registry+"/team", "consumer", "peer") {
			dispatch(child)
		}
		verify("consumer", "5", "")
		verify("peer", "2", "password-canary-fallback")

		Expect(repoSvc.DeleteRepository(ctx, orgID, primary).Code).To(BeEquivalentTo(http.StatusOK))
		for _, child := range fanOut(primary, api.EventReasonResourceDeleted, registry+"/team", "", "consumer", "peer") {
			dispatch(child)
		}
		verify("consumer", "6", "password-canary-fallback")
		verify("peer", "2", "password-canary-fallback")

		Expect(repoSvc.DeleteRepository(ctx, orgID, fallback).Code).To(BeEquivalentTo(http.StatusOK))
		for _, child := range fanOut(fallback, api.EventReasonResourceDeleted, registry, "", "consumer", "peer") {
			dispatch(child)
		}
		verify("consumer", "7", "")
		verify("peer", "3", "")
		current := get("consumer")
		Expect(current.SpecHash()).To(Equal(original.SpecHash()), "the server's authored-spec skip key stays unchanged")
		Expect(current.Metadata.Generation).To(Equal(original.Metadata.Generation))
		Expect(delivered("consumer").SpecHash()).To(Equal(originalHash), "withdrawing all registry resources restores the original identity")
	})

	It("refreshes endpoint trust independently of credentials and retains published settings on a transport conflict", func() {
		const supplier, trust, device = "credentials", "ca-only", "consumer"
		createRepo(registered(supplier, registry, "team", "password-canary-auth", true))
		createDevice(device, registry, "team/app", nil)
		verify(device, "1", "password-canary-auth")

		withTrust := func(bundle string, skip bool) api.Repository {
			GinkgoHelper()
			repo := registered(trust, registry, "", "", true)
			spec, err := repo.Spec.AsOciRepoSpec()
			Expect(err).NotTo(HaveOccurred())
			spec.CaCrt = &bundle
			spec.SkipServerVerification = lo.ToPtr(skip)
			Expect(repo.Spec.FromOciRepoSpec(spec)).To(Succeed())
			return repo
		}
		verifyTrust := func(version, bundle string) {
			GinkgoHelper()
			verify(device, version, "password-canary-auth")
			resources := lo.FromPtr(published(device).Spec.ConfigResources)
			Expect(resources).To(HaveLen(1))
			resource, err := resources[0].AsRegistryConfigResource()
			Expect(err).NotTo(HaveOccurred())
			Expect(resource.CaCrt).To(HaveValue(Equal(bundle)))
			Expect(resource.Scheme).To(Equal(api.RegistrySchemeHTTPS))
			Expect(resource.SkipServerVerification).To(HaveValue(BeFalse()))
		}
		firstCA := testOCICABundle(1)
		createRepo(withTrust(firstCA, false))
		dispatch(fanOut(trust, api.EventReasonResourceCreated, "", registry, device)[0])
		verifyTrust("2", firstCA)
		firstHash := delivered(device).SpecHash()

		rotatedCA := testOCICABundle(2)
		replaceRepo(withTrust(rotatedCA, true))
		child := fanOut(trust, api.EventReasonResourceUpdated, registry, registry, device)[0]
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, child)).To(MatchError(ContainSubstring("transport")))
		verifyTrust("2", firstCA)

		replaceRepo(withTrust(rotatedCA, false))
		dispatch(fanOut(trust, api.EventReasonResourceUpdated, registry, registry, device)[0])
		verifyTrust("3", rotatedCA)
		Expect(delivered(device).SpecHash()).NotTo(Equal(firstHash), "a CA-only change must change the delivered hash")
	})

	It("reconciles a failed first Helm render from its backfilled chart path and follows a scope move", func() {
		const repo, helm, scoped = "charts", "helm", "team/chart"
		createRepo(registered("credentials", registry, "", "password-canary-chart", true))
		bundle := testOCICABundle(1)
		chartRepo := func(path string, skip bool) api.Repository {
			GinkgoHelper()
			r := registered(repo, registry, "", "", true)
			spec, err := r.Spec.AsOciRepoSpec()
			Expect(err).NotTo(HaveOccurred())
			spec.Namespace = nil
			spec.Repository = &path
			spec.CaCrt = &bundle
			spec.SkipServerVerification = lo.ToPtr(skip)
			Expect(r.Spec.FromOciRepoSpec(spec)).To(Succeed())
			return r
		}
		createRepo(chartRepo(scoped, true))
		var spec api.DeviceSpec
		Expect(json.Unmarshal([]byte(`{"applications":[{"name":"chart","appType":"helm","image":"oci://`+registry+`/`+scoped+`:1.0.0"}]}`), &spec)).To(Succeed())
		status := api.NewDeviceStatus()
		status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
		_, err := deviceStore.Create(ctx, orgID, &api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr(helm)}, Spec: &spec, Status: &status}, nil)
		Expect(err).NotTo(HaveOccurred())
		legacy := tasks.NewDeviceRenderLogic(log, deviceSvc, repoSvc, nil, nil, kv, cfg)
		Expect(legacy.RenderDevice(ctx, orgID, api.Event{
			Reason: api.EventReasonResourceCreated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: helm},
		})).To(MatchError(ContainSubstring("transport")))
		Expect(get(helm).Version()).To(BeEmpty())
		generation := get(helm).Metadata.Generation
		Expect(indexed(orgID, registry)).To(BeEmpty())
		children := backfillEvents()
		Expect(children).To(HaveLen(1))
		Expect(dispatcher.DeviceRenderer.RenderDevice(ctx, orgID, children[0])).To(MatchError(ContainSubstring("transport")))
		Expect(get(helm).Version()).To(BeEmpty())
		Expect(indexed(orgID, registry)).To(Equal([]string{helm}))

		replaceRepo(chartRepo(scoped, false))
		child := fanOut(repo, api.EventReasonResourceUpdated, registry+"/"+scoped, registry+"/"+scoped, helm)[0]
		dispatch(child)
		dispatch(child)
		verify(helm, "1", "password-canary-chart")
		resource, err := lo.FromPtr(published(helm).Spec.ConfigResources)[0].AsRegistryConfigResource()
		Expect(err).NotTo(HaveOccurred())
		Expect(resource.CaCrt).To(HaveValue(Equal(bundle)))
		Expect(resource.Access).To(HaveLen(1))
		Expect(resource.Access[0].Scope).To(HaveValue(BeEmpty()))

		replaceRepo(chartRepo("team/other", false))
		dispatch(fanOut(repo, api.EventReasonResourceUpdated, registry+"/"+scoped, registry+"/team/other", helm)[0])
		verify(helm, "2", "password-canary-chart")
		resource, err = lo.FromPtr(published(helm).Spec.ConfigResources)[0].AsRegistryConfigResource()
		Expect(err).NotTo(HaveOccurred())
		Expect(resource.CaCrt).To(BeNil())
		Expect(get(helm).Metadata.Generation).To(Equal(generation))
	})

	It("queues a fleet-held consumer and delivers the rotation on rollout selection", func() {
		const repo, device, fleet = "primary", "fleet-device", "fleet"
		createRepo(registered(repo, registry, "team", "password-canary-v1", true))
		_, err := fleetstore.NewFleetStore(db, log).Create(ctx, orgID, &api.Fleet{Metadata: api.ObjectMeta{Name: lo.ToPtr(fleet)}})
		Expect(err).NotTo(HaveOccurred())
		createDevice(device, registry, "team/app", lo.ToPtr("Fleet/"+fleet))
		verify(device, "1", "password-canary-v1")
		Expect(deviceStore.UpdateAnnotations(ctx, orgID, device, map[string]string{
			api.DeviceAnnotationTemplateVersion: "v2", domain.DeviceAnnotationFleetRolloutRenderHold: "v2",
		}, nil)).To(Succeed())

		replaceRepo(registered(repo, registry, "team", "password-canary-v2", true))
		child := fanOut(repo, api.EventReasonResourceUpdated, registry+"/team", registry+"/team", device)[0]
		dispatch(child)
		verify(device, "1", "password-canary-v1")
		By("checking the hold at the write boundary if it arrives during rendering")
		status := deviceSvc.UpdateRenderedDevice(ctx, orgID, device, "[]", "[]", "", "sampled-before-hold", registry+"/team/app:v1", nil, false, nil,
			deviceservice.RenderedDeviceOptions{CompareRenderedPayload: true, ExpectedGeneration: get(device).Metadata.Generation})
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		verify(device, "1", "password-canary-v1")
		Expect(lo.FromPtr(get(device).Metadata.Annotations)).To(HaveKeyWithValue(domain.DeviceAnnotationFleetRolloutRenderHold, "v2"))
		dispatch(*common.GetFleetRolloutDeviceSelectedEvent(ctx, api.ObjectReference{Kind: api.DeviceKind, Name: device}, fleet, "v2"))
		verify(device, "2", "password-canary-v2")
		dispatch(child)
		verify(device, "2", "password-canary-v2")
	})

	It("revokes only firmware HTTP access while held and delivers the OCI rotation on a firmware status report", func() {
		const repo, device = "primary", "firmware-device"
		createRepo(registered(repo, registry, "team", "password-canary-v1", true))
		createDevice(device, registry, "team/app", nil)
		verify(device, "1", "password-canary-v1")
		original := get(device)
		firmwareHTTP, err := firmwaretransport.ConfigResources(firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{{
			Repository: "payload", URL: "https://firmware.example/", Auth: &firmwaretransport.Auth{Token: "revoked-firmware-token"},
		}}}, &api.FirmwareSpec{}, firmwarepolicy.Hash([]byte("descriptor")))
		Expect(err).NotTo(HaveOccurred())
		_, _, _, err = deviceStore.Mutate(ctx, orgID, device, nil, func(m *devicestore.DeviceMutation) error {
			previous, err := m.StoredRendered()
			if err != nil {
				return err
			}
			var existing []api.ConfigResource
			if err := json.Unmarshal([]byte(previous.ConfigResources), &existing); err != nil {
				return err
			}
			data, err := json.Marshal(append(existing, firmwareHTTP...))
			if err != nil {
				return err
			}
			previous.ConfigResources = string(data)
			m.Rendered = previous
			m.Device.Status.Firmware = holdFirmwareStatus(api.FirmwareAttemptPhaseStaging)
			m.Device.Status.AgentStatusVersion = lo.ToPtr(int64(1))
			return nil
		}, devicestore.WithStoredRendered())
		Expect(err).NotTo(HaveOccurred())
		Expect(lo.FromPtr(published(device).Spec.ConfigResources)).To(HaveLen(2))

		replaceRepo(registered(repo, registry, "team", "password-canary-v2", true))
		child := fanOut(repo, api.EventReasonResourceUpdated, registry+"/team", registry+"/team", device)[0]
		dispatch(child)
		verify(device, "2", "password-canary-v1")
		Expect(lo.FromPtr(published(device).Spec.ConfigResources)).To(HaveLen(1))
		Expect(domain.DeviceRequiresFirmwareHold(get(device))).To(BeTrue())
		dispatch(child)
		verify(device, "2", "password-canary-v1")

		report := *get(device).Status
		report.Conditions = lo.Filter(report.Conditions, func(c api.Condition, _ int) bool { return !c.Type.IsServiceConditionType() })
		report.Firmware = holdFirmwareStatus(api.FirmwareAttemptPhaseSucceeded)
		report.AgentStatusVersion = lo.ToPtr(int64(2))
		_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgID, device, api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr(device)}, Status: &report}, false)
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		updates := listEvents(api.DeviceKind, device, api.EventReasonResourceUpdated)
		trigger, found := lo.Find(updates, func(e api.Event) bool {
			if e.Details == nil {
				return false
			}
			details, err := e.Details.AsResourceUpdatedDetails()
			return err == nil && lo.Contains(details.UpdatedFields, domain.UpdatedFieldStatusFirmware)
		})
		Expect(found).To(BeTrue())
		dispatch(trigger)
		verify(device, "3", "password-canary-v2")
		Expect(get(device).Metadata.Generation).To(Equal(original.Metadata.Generation))
	})

	DescribeTable("retries the original move against current Repository selection", func(after string) {
		const repo, backing = "moving", "backing"
		createRepo(registered(repo, registry, "team", "password-canary-old", true))
		createDevice("old", registry, "team/app", nil)
		createDevice("new", newHost, "team/app", nil)
		createDevice("outside", third, "team/app", nil)
		if after != "" {
			createDevice(after, registry, "team/app", nil)
		}

		retry := queues.RetryConfig{BaseDelay: 10 * time.Millisecond, MaxDelay: 100 * time.Millisecond, MaxRetries: 3}
		host, port, password, cleanup, err := testdb.CreateTestRedis(ctx, log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cleanup)
		provider, err := queues.NewRedisProvider(ctx, log, "oci-reconciliation-retry", host, port, password, retry)
		Expect(err).NotTo(HaveOccurred())
		workerCtx, stop := context.WithCancel(ctx)
		DeferCleanup(func() {
			stop()
			provider.Stop()
			provider.Wait()
		})
		producer, err := provider.NewQueueProducer(ctx, consts.TaskQueue)
		Expect(err).NotTo(HaveOccurred())
		delivery := events.NewServiceHandler(eventStore, worker_client.NewWorkerClient(producer, log), log)
		failOnce := &failFirstOCIEndpointLookup{Service: dispatcher.DeviceEndpointSvc}
		dispatcher.DeviceEndpointSvc = failOnce
		dispatcher.DeviceSvc = deviceservice.NewDeviceServiceHandler(deviceStore, nil, fleetstore.NewFleetStore(db, log), delivery, kv, "", log)
		dispatcher.QueuePublisher = producer
		Expect(tasks.LaunchConsumers(workerCtx, provider, dispatcher, 1, 1)).To(Succeed())

		moveSvc := repoSvc
		if after == "" {
			moveSvc = repositoryservice.NewServiceHandler(repoStore, delivery, log)
		}
		_, status := moveSvc.ReplaceRepository(ctx, orgID, repo, registered(repo, newHost, "team", "password-canary-move", true))
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		moved, found := lo.Find(listEvents(api.RepositoryKind, repo, api.EventReasonResourceUpdated), func(e api.Event) bool {
			if e.Details == nil {
				return false
			}
			details, err := e.Details.AsRepositoryChangeDetails()
			return err == nil && details.DetailType == api.RepositoryChange &&
				lo.FromPtr(details.PreviousOCIScope) == registry+"/team" && lo.FromPtr(details.NewOCIScope) == newHost+"/team"
		})
		Expect(found).To(BeTrue())
		if after != "" {
			payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: moved, OCIRepositoryAfter: after})
			Expect(err).NotTo(HaveOccurred())
			Expect(producer.Enqueue(ctx, payload, moved.Metadata.CreationTimestamp.UnixMicro())).To(Succeed())
		}
		Eventually(failOnce.failed.Load, 5*time.Second).Should(BeTrue())
		Expect(listEvents(api.DeviceKind, "", api.EventReasonDependencyChangeDetected)).To(BeEmpty())

		By("changing live state without delivering another Repository event")
		replaceRepo(registered(repo, third, "team", "password-canary-unrelated", true))
		createRepo(registered(backing, newHost, "team", "password-canary-current", true))
		Eventually(func(g Gomega) {
			n, err := provider.RetryFailedMessages(ctx, consts.TaskQueue, retry, nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n).To(Equal(1))
		}, 5*time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			for _, name := range []string{"old", "new"} {
				d, err := deviceStore.Get(ctx, orgID, name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(d.Version()).To(Equal("2"))
			}
		}, 5*time.Second).Should(Succeed())
		children := listEvents(api.DeviceKind, "", api.EventReasonDependencyChangeDetected)
		Expect(lo.Map(children, func(e api.Event, _ int) string { return e.InvolvedObject.Name })).To(ConsistOf("old", "new"))
		verify("old", "2", "")
		verify("new", "2", "password-canary-current")
		verify("outside", "1", "")
		if after != "" {
			verify(after, "1", "password-canary-old")
		}
		for _, child := range children {
			dispatch(child)
		}
		verify("old", "2", "")
		verify("new", "2", "password-canary-current")
	},
		Entry("from the initial event", ""),
		Entry("from a continuation cursor", "already-queued"),
	)
})

func testOCICABundle(serial int64) string {
	GinkgoHelper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	Expect(err).NotTo(HaveOccurred())
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type failFirstOCIEndpointLookup struct {
	deviceendpointservice.Service
	failed atomic.Bool
}

func (s *failFirstOCIEndpointLookup) ListOCIDevices(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, limit int) ([]api.ObjectReference, error) {
	if s.failed.CompareAndSwap(false, true) {
		return nil, errors.New("simulated index lookup failure")
	}
	return s.Service.ListOCIDevices(ctx, orgID, endpoints, after, limit)
}
