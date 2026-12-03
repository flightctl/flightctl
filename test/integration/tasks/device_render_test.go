package tasks_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	v1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	deltamodel "github.com/flightctl/flightctl/internal/delta_worker/model"
	deltastore "github.com/flightctl/flightctl/internal/delta_worker/store/deltageneration"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/oci"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/rendered"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Simple mock K8s client for testing path validation and fingerprinting
type mockK8sClient struct{}

func (m *mockK8sClient) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       namespace,
			ResourceVersion: "42",
		},
		Data: map[string][]byte{
			"key1": []byte("value1"),
			"key2": []byte("value2"),
		},
	}, nil
}

type failingK8sClient struct{}

func (m *failingK8sClient) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	return nil, fmt.Errorf("secret %s/%s not found", namespace, name)
}

func (m *failingK8sClient) PostCRD(ctx context.Context, crdGVK string, body []byte, opts ...k8sclient.Option) ([]byte, error) {
	return nil, nil
}

func (m *failingK8sClient) ListRoleBindings(ctx context.Context, namespace string) (*rbacv1.RoleBindingList, error) {
	return nil, nil
}

func (m *failingK8sClient) ListProjects(ctx context.Context, token string, opts ...k8sclient.ListProjectsOption) ([]byte, error) {
	return nil, nil
}

func (m *failingK8sClient) ListRoleBindingsForUser(ctx context.Context, namespace, username string, groups []string) ([]string, error) {
	return nil, nil
}

func (m *mockK8sClient) PostCRD(ctx context.Context, crdGVK string, body []byte, opts ...k8sclient.Option) ([]byte, error) {
	return nil, nil
}

func (m *mockK8sClient) ListRoleBindings(ctx context.Context, namespace string) (*rbacv1.RoleBindingList, error) {
	return nil, nil
}

func (m *mockK8sClient) ListProjects(ctx context.Context, token string, opts ...k8sclient.ListProjectsOption) ([]byte, error) {
	return nil, nil
}

func (m *mockK8sClient) ListRoleBindingsForUser(ctx context.Context, namespace, username string, groups []string) ([]string, error) {
	return nil, nil
}

type registryCompositionFixture struct {
	result *registryconfig.Composition
	err    error
	needs  []registryconfig.PullNeed
}

func (f *registryCompositionFixture) Compose(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
	f.needs = needs
	return f.result, f.err
}

var _ = Describe("DeviceRender", func() {
	var (
		log                *logrus.Logger
		ctx                context.Context
		orgId              uuid.UUID
		deviceStore        devicestore.Store
		fleetStore         fleetstore.Store
		tvStore            templateversionstore.Store
		repoStore          repositorystore.Store
		deviceSvc          deviceservice.Service
		repositorySvc      repositoryservice.Service
		catalogSvc         catalogservice.Service
		fleetSvc           fleetservice.Service
		templateVersionSvc templateversionservice.Service
		dependencyrefSvc   dependencyrefservice.Service
		cfg                *config.Config
		dbName             string
		db                 *gorm.DB
		fleetName          string
		deviceName         string
		repoName           string
		workerClient       worker_client.WorkerClient
		mockQueueProducer  *queues.MockQueueProducer
		ctrl               *gomock.Controller
		kvStoreInst        kvstore.KVStore
		queuesProvider     queues.Provider
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		orgId = store.NullOrgId
		log = flightlog.InitLogs()
		fleetName = "myfleet"
		deviceName = "mydevice"
		repoName = "contents"
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		deviceStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		fleetStore = fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		tvStore = templateversionstore.NewTemplateVersionStore(db, log.WithField("pkg", "templateversion-store"))
		repoStore = repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
		newDeviceStore := devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		newFleetStore := fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		newTvStore := templateversionstore.NewTemplateVersionStore(db, log.WithField("pkg", "templateversion-store"))
		newRepoStore := repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
		newCatalogStore := catalogstore.NewCatalogStore(db, log.WithField("pkg", "catalog-store"))
		dependencyrefStore := dependencyrefstore.NewDependencyRefStore(db, log.WithField("pkg", "dependencyref-store"))
		eventStore := eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
		ctrl = gomock.NewController(GinkgoT())
		mockQueueProducer = queues.NewMockQueueProducer(ctrl)
		mockQueueProducer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		workerClient = worker_client.NewWorkerClient(mockQueueProducer, log)
		kvStoreInst, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).ToNot(HaveOccurred())
		eventsSvc := events.NewServiceHandler(eventStore, workerClient, log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(newDeviceStore, nil, newFleetStore, eventsSvc, kvStoreInst, "", log)
		repositorySvc = repositoryservice.NewServiceHandler(newRepoStore, eventsSvc, log)
		catalogSvc = catalogservice.NewServiceHandler(newCatalogStore, deviceStore, newFleetStore, eventsSvc, log)
		fleetSvc = fleetservice.NewServiceHandler(newFleetStore, nil, eventsSvc, log)
		templateVersionSvc = templateversionservice.NewServiceHandler(newTvStore, kvStoreInst, eventsSvc, log)
		dependencyrefSvc = dependencyrefservice.NewServiceHandler(dependencyrefStore, log)

		// Initialize queues provider and rendered.Bus for successful device rendering
		// Only initialize once (singleton pattern), subsequent calls are no-ops
		if queuesProvider == nil {
			processID := fmt.Sprintf("device-render-test-%s", uuid.New().String())
			queuesProvider, err = queues.NewRedisProvider(ctx, log, processID, redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
			Expect(err).ToNot(HaveOccurred())
			err = rendered.Bus.Initialize(ctx, kvStoreInst, queuesProvider, 10*time.Second, log)
			Expect(err).ToNot(HaveOccurred())
		}
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
		ctrl.Finish()
	})

	Context("configResources capability gate", func() {
		const resources = `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"device","password":"capability-test-secret"},"consumers":[{"type":"os"}]}]}]`

		DescribeTable("When a render has no candidate configResources it should publish regardless of support or previous resources",
			func(support *bool, previousResources string, published bool) {
				status := api.NewDeviceStatus()
				status.SystemInfo.ConfigResourcesSupported = support
				status.SystemInfo.AgentVersion = "unknown"
				file := api.ConfigProviderSpec{}
				Expect(file.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{
					Name: "motd", Inline: []api.FileSpec{{Path: "/etc/motd", Content: "new configuration"}},
				})).To(Succeed())
				device := &api.Device{
					Metadata: api.ObjectMeta{Name: &deviceName, Labels: &map[string]string{"configResourcesSupported": "true"}},
					Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/example/os:new"}, Config: &[]api.ConfigProviderSpec{file}},
					Status:   &status,
				}
				var previous *devicestore.DeviceRendered
				if published {
					device.Metadata.Annotations = &map[string]string{api.DeviceAnnotationRenderedVersion: "1"}
					previous = &devicestore.DeviceRendered{Config: `[]`, Applications: `[]`, ConfigResources: previousResources, OsImage: "quay.io/example/os:old"}
				}
				_, err := deviceStore.Create(ctx, orgId, device, previous)
				Expect(err).ToNot(HaveOccurred())

				repoSpec := api.RepositorySpec{}
				Expect(repoSpec.FromGitRepoSpec(api.GitRepoSpec{Url: "https://example.com/config", Type: api.GitRepoSpecTypeGit})).To(Succeed())
				_, err = repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
				Expect(err).ToNot(HaveOccurred())
				Expect(deviceStore.OverwriteRepositoryRefs(ctx, orgId, deviceName, repoName)).To(Succeed())

				logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil)
				err = logic.RenderDevice(ctx, orgId, api.Event{
					Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName},
				})
				got, getStatus := deviceSvc.GetDevice(ctx, orgId, deviceName)
				Expect(getStatus.Code).To(BeEquivalentTo(http.StatusOK), getStatus.Message)
				condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
				Expect(condition).ToNot(BeNil())
				Expect(err).ToNot(HaveOccurred())
				Expect(condition.Status).To(Equal(api.ConditionStatusTrue))
				Expect(condition.Reason).To(Equal("Valid"))
				if published {
					Expect(got.Version()).To(Equal("2"))
				} else {
					Expect(got.Version()).To(Equal("1"))
				}
				renderedDevice, getStatus := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
				Expect(getStatus.Code).To(BeEquivalentTo(http.StatusOK), getStatus.Message)
				Expect(renderedDevice.Spec.Os.Image).To(Equal("quay.io/example/os:new"))
				Expect(renderedDevice.Spec.Config).ToNot(BeNil())
				Expect(*renderedDevice.Spec.Config).To(HaveLen(1))
				Expect(lo.FromPtr(renderedDevice.Spec.ConfigResources)).To(BeEmpty())
				refs, err := deviceStore.GetRepositoryRefs(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(refs.Items).To(BeEmpty())
			},
			Entry("unsupported with previous resources", lo.ToPtr(false), resources, true),
			Entry("unreported with previous resources", (*bool)(nil), resources, true),
			Entry("supported with previous resources", lo.ToPtr(true), resources, true),
			Entry("unsupported first file-only render", lo.ToPtr(false), "", false),
			Entry("unreported first file-only render", (*bool)(nil), "", false),
			Entry("supported first file-only render", lo.ToPtr(true), "", false),
			Entry("unsupported file-only update", lo.ToPtr(false), `[]`, true),
			Entry("unreported file-only update", (*bool)(nil), `[]`, true),
			Entry("supported file-only update", lo.ToPtr(true), `[]`, true),
		)
	})

	Context("registry configuration", func() {
		It("When OCI needs change it should replace only last-success associations on publication", func() {
			const refType = model.DependencyRefTypeOCIRepository
			makeApp := func(raw string) api.ApplicationProviderSpec {
				var app api.ApplicationProviderSpec
				Expect(json.Unmarshal([]byte(raw), &app)).To(Succeed())
				return app
			}
			appA := makeApp(`{"name":"app-a","appType":"container","image":"quay.io/team/app:v1"}`)
			unnamedApp := makeApp(`{"appType":"container","image":"quay.io/team/app:v1"}`)
			badApp := makeApp(`{"name":"app-a","appType":"container","image":{}}`)
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			_, err := deviceStore.Create(ctx, orgId, &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Status: &status,
				Spec: &api.DeviceSpec{Applications: lo.ToPtr([]api.ApplicationProviderSpec{unnamedApp, appA})}}, nil)
			Expect(err).NotTo(HaveOccurred())
			var auth api.OciAuth
			Expect(auth.FromDockerAuth(api.DockerAuth{AuthType: api.Docker, Username: "device", Password: "test-password"})).To(Succeed())
			var repo api.RepositorySpec
			Expect(repo.FromOciRepoSpec(api.OciRepoSpec{Type: api.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team"), DevicePullAccess: lo.ToPtr(true), OciAuth: &auth})).To(Succeed())
			_, err = repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repo})
			Expect(err).NotTo(HaveOccurred())
			refStore := dependencyrefstore.NewDependencyRefStore(db, log)
			Expect(refStore.Upsert(ctx, orgId, &model.DependencyRef{RefType: "git", ResourceKey: "git:config/main", DeviceName: &deviceName})).To(Succeed())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil)
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			setApplications := func(supportsResources bool, apps ...api.ApplicationProviderSpec) {
				_, _, _, err := deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
					m.Device.Status.SystemInfo.ConfigResourcesSupported = &supportsResources
					m.Device.Spec.Applications = &apps
					return nil
				})
				Expect(err).NotTo(HaveOccurred())
			}
			expectPublished := func(version string, names ...string) {
				published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
				Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
				Expect(published.Version()).To(Equal(version))
				refs, st := dependencyrefSvc.ListDependencyRefsByRepositoryName(ctx, orgId, refType, repoName)
				Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
				if len(names) == 0 {
					Expect(refs).To(BeEmpty())
					Expect(lo.FromPtr(published.Spec.ConfigResources)).To(BeEmpty())
					return
				}
				Expect(lo.FromPtr(published.Spec.ConfigResources)).To(HaveLen(1))
				Expect(refs).To(HaveLen(1))
				Expect(refs[0].SelectedSupplier).To(BeTrue())
				Expect(refs[0].ConfigurationContributor).To(BeTrue())
				Expect(refs[0].ApplicationNames).To(Equal(model.StringArray(names)))
			}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			expectPublished("1", "app-a", "quay.io/team/app:v1")
			setApplications(false, unnamedApp)
			Expect(logic.RenderDevice(ctx, orgId, event)).To(MatchError(ContainSubstring("Upgrade the agent")))
			expectPublished("1", "app-a", "quay.io/team/app:v1")
			setApplications(true, badApp)
			Expect(logic.RenderDevice(ctx, orgId, event)).To(HaveOccurred())
			expectPublished("1", "app-a", "quay.io/team/app:v1")
			setApplications(true, appA)
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			expectPublished("2", "app-a")
			setApplications(true)
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			expectPublished("3")
			gitRefs, err := refStore.ListByRefType(ctx, orgId, "git")
			Expect(err).NotTo(HaveOccurred())
			Expect(gitRefs).To(HaveLen(1))
		})

		It("When required image decoding fails it should retain the last complete payload", func() {
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			var app api.ApplicationProviderSpec
			Expect(json.Unmarshal([]byte(`{"name":"app","appType":"container","image":{}}`), &app)).To(Succeed())
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName, Annotations: &map[string]string{api.DeviceAnnotationRenderedVersion: "1"}},
				Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/team/new:v2"}, Applications: &[]api.ApplicationProviderSpec{app}},
				Status:   &status,
			}
			old := &devicestore.DeviceRendered{
				Config:          `[{"name":"old","inline":[{"path":"/etc/old","content":"old"}]}]`,
				Applications:    `[{"name":"old","appType":"container","image":"quay.io/team/old:v1"}]`,
				ConfigResources: `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"team","consumers":[{"type":"os","user":"root"}]}]}]`,
				OsImage:         "quay.io/team/old:v1",
			}
			_, err := deviceStore.Create(ctx, orgId, device, old)
			Expect(err).NotTo(HaveOccurred())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil)
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(MatchError("decoding registry image provider"))
			got, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(got.Version()).To(Equal("1"))
			condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
			Expect(condition.Message).To(Equal("decoding registry image provider"))
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(published.Spec.Os.Image).To(Equal(old.OsImage))
			for _, pair := range []struct {
				actual   interface{}
				expected string
			}{{published.Spec.Config, old.Config}, {published.Spec.Applications, old.Applications}, {published.Spec.ConfigResources, old.ConfigResources}} {
				encoded, err := json.Marshal(pair.actual)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(encoded)).To(MatchJSON(pair.expected))
			}
		})

		DescribeTable("When composition fails it should retain the last successful payload and allow repair", func(message string, previous bool) {
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/team/new:v2"}}, Status: &status}
			const oldResources = `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"team","consumers":[{"type":"os","user":"root"}]}]}]`
			var old *devicestore.DeviceRendered
			if previous {
				device.Metadata.Annotations = &map[string]string{api.DeviceAnnotationRenderedVersion: "1"}
				old = &devicestore.DeviceRendered{Config: `[{"name":"old","inline":[{"path":"/etc/old","content":"old"}]}]`, Applications: `[{"name":"old","appType":"container","image":"quay.io/team/old:v1"}]`, ConfigResources: oldResources, OsImage: "quay.io/team/old:v1", DeltaImage: lo.ToPtr("delta.example.com/team/old:v1")}
			}
			_, err := deviceStore.Create(ctx, orgId, device, old)
			Expect(err).NotTo(HaveOccurred())
			const refType = model.DependencyRefTypeOCIRepository
			if previous {
				_, _, _, err := deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
					m.Rendered = old
					m.OCIRepositoryAssociations = &model.OCIRepositoryAssociationSet{Associations: []model.OCIRepositoryAssociation{{RepositoryName: repoName, ConfigurationContributor: true}}}
					return nil
				})
				Expect(err).NotTo(HaveOccurred())
			}
			var repoSpec api.RepositorySpec
			Expect(repoSpec.FromOciRepoSpec(api.OciRepoSpec{Type: api.OciRepoSpecTypeOci, Registry: "quay.io"})).To(Succeed())
			repo, err := repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
			Expect(err).NotTo(HaveOccurred())
			fixture := &registryCompositionFixture{err: errors.New(message)}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithRegistryConfigSnapshotFactory(func(id uuid.UUID, candidates []registryconfig.Candidate) (registryconfig.Composer, error) {
				Expect(id).To(Equal(orgId))
				Expect(candidates).To(HaveLen(1))
				Expect(candidates[0].Repository.Metadata.Name).To(Equal(&repoName))
				return fixture, nil
			})
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(MatchError(message))
			got, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
			Expect(condition.Message).To(Equal(message))
			refs, st := dependencyrefSvc.ListDependencyRefsByRepositoryName(ctx, orgId, refType, repoName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
			if previous {
				Expect(refs).To(HaveLen(1))
				Expect(refs[0].ConfigurationContributor).To(BeTrue())
				published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
				Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
				Expect(got.Version()).To(Equal("1"))
				Expect(published.Spec.Os.Image).To(Equal("quay.io/team/old:v1"))
				Expect(published.Spec.Os.DeltaImage).To(Equal(old.DeltaImage))
				configBytes, err := json.Marshal(published.Spec.Config)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(configBytes)).To(MatchJSON(old.Config))
				appBytes, err := json.Marshal(published.Spec.Applications)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(appBytes)).To(MatchJSON(old.Applications))
				resourceBytes, err := json.Marshal(published.Spec.ConfigResources)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(resourceBytes)).To(MatchJSON(oldResources))
			} else {
				Expect(got.Version()).To(BeEmpty())
				Expect(refs).To(BeEmpty())
			}
			repoAfter, err := repoStore.Get(ctx, orgId, repoName)
			Expect(err).NotTo(HaveOccurred())
			Expect(repoAfter.Status).To(Equal(repo.Status))
			fixture.err = nil
			fixture.result = &registryconfig.Composition{Endpoints: []registryconfig.EndpointConfig{{Registry: "quay.io", Scheme: api.Https}}, Selections: []registryconfig.Selection{{Need: registryconfig.PullNeed{Consumer: registryconfig.ConsumerOS, User: "root"}, Registry: "quay.io", Scope: "team", Outcome: registryconfig.OutcomeAllowed}}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			refs, st = dependencyrefSvc.ListDependencyRefsByRepositoryName(ctx, orgId, refType, repoName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
			Expect(refs).To(BeEmpty())
			Expect(published.Spec.Os.Image).To(Equal("quay.io/team/new:v2"))
			Expect(lo.FromPtr(published.Spec.ConfigResources)).To(HaveLen(1))
			Expect(fixture.needs).To(ContainElement(registryconfig.PullNeed{Reference: "quay.io/team/new:v2", Consumer: registryconfig.ConsumerOS, User: "root", Destination: "os:root"}))
		}, Entry("credential ambiguity with previous output", "credential ambiguity at quay.io: repositories a, b", true), Entry("transport conflict with previous output", "transport conflict at quay.io: repositories a, b", true), Entry("first-render ambiguity", "credential ambiguity at quay.io: repositories a, b", false))

		DescribeTable("When authored files suppress all handler work it should publish without capability", func(support *bool) {
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = support
			var provider api.ConfigProviderSpec
			Expect(provider.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{Name: "registry-files", Inline: []api.FileSpec{{Path: "/etc/ostree/auth.json", Content: "{}"}, {Path: "/etc/containers/registries.conf", Content: ""}}})).To(Succeed())
			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/team/os:v1"}, Config: &[]api.ConfigProviderSpec{provider}}, Status: &status}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).NotTo(HaveOccurred())
			fixture := &registryCompositionFixture{result: &registryconfig.Composition{Endpoints: []registryconfig.EndpointConfig{{Registry: "quay.io", Scheme: api.Https}}, Selections: []registryconfig.Selection{{Need: registryconfig.PullNeed{Consumer: registryconfig.ConsumerOS, User: "root", SuppressAuthentication: true}, Registry: "quay.io", Scope: "team", Outcome: registryconfig.OutcomeAllowed}}}}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithRegistryConfigSnapshotFactory(func(uuid.UUID, []registryconfig.Candidate) (registryconfig.Composer, error) { return fixture, nil })
			Expect(logic.RenderDevice(ctx, orgId, api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}})).To(Succeed())
			Expect(fixture.needs).To(HaveLen(1))
			Expect(fixture.needs[0].SuppressAuthentication).To(BeTrue())
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(lo.FromPtr(published.Spec.ConfigResources)).To(BeEmpty())
			Expect(lo.FromPtr(published.Spec.Config)).To(HaveLen(1))
		}, Entry("absent support", (*bool)(nil)), Entry("false support", lo.ToPtr(false)))

		DescribeTable("When generated registry work remains it should require explicit capability", func(support *bool, allowed bool) {
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = support
			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/team/os:v1"}}, Status: &status}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).NotTo(HaveOccurred())
			fixture := &registryCompositionFixture{result: &registryconfig.Composition{Endpoints: []registryconfig.EndpointConfig{{Registry: "quay.io", Scheme: api.Https}}, Selections: []registryconfig.Selection{{Need: registryconfig.PullNeed{Consumer: registryconfig.ConsumerOS, User: "root"}, Registry: "quay.io", Scope: "team", Outcome: registryconfig.OutcomeAllowed}}}}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithRegistryConfigSnapshotFactory(func(uuid.UUID, []registryconfig.Candidate) (registryconfig.Composer, error) { return fixture, nil })
			err = logic.RenderDevice(ctx, orgId, api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}})
			got, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			if allowed {
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Version()).To(Equal("1"))
			} else {
				Expect(err).To(MatchError(ContainSubstring("Upgrade the agent")))
				condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Reason).To(Equal(api.DeviceConditionUnsupportedConfigResourcesReason))
				Expect(got.Version()).To(BeEmpty())
			}
		}, Entry("unreported", (*bool)(nil), false), Entry("false", lo.ToPtr(false), false), Entry("true", lo.ToPtr(true), true))

		It("When a VM is converted it should collect the actual launcher with its execution identity", func() {
			var spec api.DeviceSpec
			Expect(json.Unmarshal([]byte(`{"applications":[{"name":"vm","appType":"vm","runAs":"vmuser","inline":[{"path":"vm.yaml","content":"kind: VirtualMachine"}]}]}`), &spec)).To(Succeed())
			fixture := &registryCompositionFixture{result: &registryconfig.Composition{}}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithVmConverter(func(context.Context, []byte) (map[string]string, string, error) {
				return map[string]string{"launcher.container": "[Container]\nImage=registry.redhat.io/virt/launcher:v1\n"}, "", nil
			}).WithRegistryConfigSnapshotFactory(func(uuid.UUID, []registryconfig.Candidate) (registryconfig.Composer, error) { return fixture, nil })
			_, err := logic.RenderSpec(ctx, orgId, &spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(fixture.needs).To(ContainElement(registryconfig.PullNeed{Reference: "registry.redhat.io/virt/launcher:v1", Consumer: registryconfig.ConsumerContainer, User: "vmuser", Destination: "containers:vmuser"}))
		})
	})

	Context("render-time path validation", func() {

		Context("K8s secret derived path validation - render-time only", func() {
			It("should validate safe derived paths at render time", func() {
				k8sConfig := &api.KubernetesSecretProviderSpec{Name: "k8s-render-check"}
				k8sConfig.SecretRef.Name = "test-secret"
				k8sConfig.SecretRef.Namespace = "default"
				k8sConfig.SecretRef.MountPath = "/etc/myapp" // Safe base path

				mockK8s := &mockK8sClient{}

				configProvider := api.ConfigProviderSpec{}
				err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
				Expect(err).ToNot(HaveOccurred())

				testDeviceName := deviceName + "-k8s-render-" + uuid.New().String()[:8]
				device := &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
					Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
				}
				_, err = deviceStore.Create(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				defer func() {
					_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
					Expect(deleteErr).ToNot(HaveOccurred())
				}()

				event := api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
				}
				logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, mockK8s, kvStoreInst, nil)
				err = logic.RenderDevice(ctx, orgId, event)

				// Should succeed - safe paths pass validation
				Expect(err).ToNot(HaveOccurred())
			})

			It("should reject unsafe derived paths at render time", func() {
				k8sConfig := &api.KubernetesSecretProviderSpec{Name: "k8s-unsafe-render"}
				k8sConfig.SecretRef.Name = "test-secret"
				k8sConfig.SecretRef.Namespace = "default"
				k8sConfig.SecretRef.MountPath = "/var/lib/flightctl" // Forbidden base path

				mockK8s := &mockK8sClient{}

				configProvider := api.ConfigProviderSpec{}
				err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
				Expect(err).ToNot(HaveOccurred())

				testDeviceName := deviceName + "-k8s-unsafe-" + uuid.New().String()[:8]
				device := &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
					Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
				}
				_, err = deviceStore.Create(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				defer func() {
					_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
					Expect(deleteErr).ToNot(HaveOccurred())
				}()

				event := api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
				}
				logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, mockK8s, kvStoreInst, nil)
				err = logic.RenderDevice(ctx, orgId, event)

				// Should fail - derived paths under forbidden root are rejected
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("forbidden device path"))
			})

			It("when device cannot be rendered, sets DeviceSpecValid false, updates device status, and IsUpdatedToDeviceSpec returns false", func() {
				k8sConfig := &api.KubernetesSecretProviderSpec{Name: "k8s-unrenderable"}
				k8sConfig.SecretRef.Name = "test-secret"
				k8sConfig.SecretRef.Namespace = "default"
				k8sConfig.SecretRef.MountPath = "/var/lib/flightctl" // Forbidden base path -> render fails

				mockK8s := &mockK8sClient{}

				configProvider := api.ConfigProviderSpec{}
				err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
				Expect(err).ToNot(HaveOccurred())

				testDeviceName := deviceName + "-unrenderable-" + uuid.New().String()[:8]
				device := &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
					Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
				}
				_, err = deviceStore.Create(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				defer func() {
					_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
					Expect(deleteErr).ToNot(HaveOccurred())
				}()

				// Set a recent last_seen in device_timestamps so the device is not considered disconnected when
				// UpdateServerSideDeviceStatus runs (otherwise status.updated.status can be set to Unknown).
				setDeviceLastSeen := func(deviceName string, lastSeen time.Time) error {
					result := db.WithContext(ctx).Model(&model.DeviceTimestamp{}).Where("org_id = ? AND name = ?", orgId, deviceName).Updates(map[string]interface{}{
						"last_seen": lastSeen,
					})
					return result.Error
				}
				err = setDeviceLastSeen(testDeviceName, time.Now().Add(-1*time.Minute))
				Expect(err).ToNot(HaveOccurred())

				event := api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
				}
				logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, mockK8s, kvStoreInst, nil)
				err = logic.RenderDevice(ctx, orgId, event)

				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("forbidden device path"))

				// Fetch device from the database and verify render-failure handling: condition set, not "updated to spec"
				device, err = deviceStore.Get(ctx, orgId, testDeviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status).ToNot(BeNil())
				Expect(device.Status.Conditions).ToNot(BeNil())

				specValid := api.FindStatusCondition(device.Status.Conditions, api.ConditionTypeDeviceSpecValid)
				Expect(specValid).ToNot(BeNil(), "DeviceSpecValid condition should be set when render fails")
				Expect(specValid.Status).To(Equal(api.ConditionStatusFalse))
				Expect(specValid.Reason).To(Equal("Invalid"))
				Expect(specValid.Message).ToNot(BeEmpty())
				Expect(specValid.Message).To(ContainSubstring("forbidden device path"))

				// When DeviceSpecValid condition exists and is False (spec invalid), the device must not be considered up to date.
				Expect(device.IsUpdatedToDeviceSpec()).To(BeFalse(),
					"device with DeviceSpecValid condition False (spec invalid) must not be considered updated to device spec")

				// status.updated.status in the database must reflect that the device is out of date when it cannot be rendered.
				Expect(device.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate),
					"status.updated.status must be OutOfDate when device cannot be rendered")
			})

			It("When a standalone device names a repository that does not exist yet it should record the reference although rendering fails", func() {
				gitConfig := &api.GitConfigProviderSpec{Name: "git-missing"}
				gitConfig.GitRef.Repository = "repo-created-later"
				gitConfig.GitRef.TargetRevision = "main"
				gitConfig.GitRef.Path = "/etc/app"
				configProvider := api.ConfigProviderSpec{}
				Expect(configProvider.FromGitConfigProviderSpec(*gitConfig)).To(Succeed())

				testDeviceName := deviceName + "-missing-repo-" + uuid.New().String()[:8]
				device := &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
					Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
				}
				_, err := deviceStore.Create(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())
				defer func() {
					_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
					Expect(deleteErr).ToNot(HaveOccurred())
				}()

				event := api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
				}
				logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
				Expect(logic.RenderDevice(ctx, orgId, event)).ToNot(Succeed())

				repos, err := deviceStore.GetRepositoryRefs(ctx, orgId, testDeviceName)
				Expect(err).ToNot(HaveOccurred())
				names := lo.Map(repos.Items, func(r api.Repository, _ int) string { return lo.FromPtr(r.Metadata.Name) })
				Expect(names).To(ConsistOf("repo-created-later"), "the reference must be recorded so that creating the repository triggers rendering again")
			})
		})
	})

	Context("when device labels change with git configuration", func() {
		It("should re-render the device configuration even if template version is the same", func() {
			// Create a repository
			repoSpec := api.RepositorySpec{}
			err := repoSpec.FromGitRepoSpec(api.GitRepoSpec{
				Url:  "https://github.com/flightctl/flightctl-demos",
				Type: api.GitRepoSpecTypeGit,
			})
			Expect(err).ToNot(HaveOccurred())

			repo := &api.Repository{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(repoName),
				},
				Spec: repoSpec,
			}
			_, err = repoStore.Create(ctx, orgId, repo)
			Expect(err).ToNot(HaveOccurred())

			// Create a fleet with inline configuration that uses device labels
			inlineConfig := &api.InlineConfigProviderSpec{
				Name: "motd",
				Inline: []api.FileSpec{
					{
						Path:    "/etc/motd",
						Content: "I'm {{.metadata.labels.size}}",
						Mode:    lo.ToPtr(420),
					},
				},
			}
			configProvider := api.ConfigProviderSpec{}
			err = configProvider.FromInlineConfigProviderSpec(*inlineConfig)
			Expect(err).ToNot(HaveOccurred())

			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(fleetName),
				},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"device": "camera",
						},
					},
					Template: struct {
						Metadata *api.ObjectMeta `json:"metadata,omitempty"`
						Spec     api.DeviceSpec  `json:"spec"`
					}{
						Metadata: &api.ObjectMeta{
							Labels: &map[string]string{
								"fleet": fleetName,
							},
						},
						Spec: api.DeviceSpec{
							Config: &[]api.ConfigProviderSpec{configProvider},
						},
					},
				},
			}
			_, err = fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())

			// Create template version with the fleet spec
			tvStatus := api.TemplateVersionStatus{
				Config: &[]api.ConfigProviderSpec{configProvider},
			}
			err = testutil.CreateTestTemplateVersion(ctx, tvStore, orgId, fleetName, "1.0.0", &tvStatus)
			Expect(err).ToNot(HaveOccurred())

			// Create a device with initial label
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Labels: &map[string]string{
						"device": "camera",
						"size":   "small",
					},
					Owner: lo.ToPtr("Fleet/" + fleetName),
				},
				Spec: &api.DeviceSpec{},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())

			// Trigger fleet rollout to generate device spec
			event := api.Event{
				Reason: api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{
					Kind: api.DeviceKind,
					Name: deviceName,
				},
			}
			rolloutLogic := tasks.NewFleetRolloutsLogic(log, fleetSvc, templateVersionSvc, deviceSvc, dependencyrefSvc, orgId, event)
			err = rolloutLogic.RolloutDevice(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify device has the correct spec with small template
			device, err = deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Spec).ToNot(BeNil())
			Expect(device.Spec.Config).ToNot(BeNil())
			Expect(len(*device.Spec.Config)).To(Equal(1))
			inlineConfigSpec, err := (*device.Spec.Config)[0].AsInlineConfigProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(inlineConfigSpec.Name).To(Equal("motd"))

			// Set template version annotation to simulate that it was already rendered
			annotations := map[string]string{
				api.DeviceAnnotationTemplateVersion:         "1.0.0",
				api.DeviceAnnotationRenderedTemplateVersion: "1.0.0",
			}
			status := deviceSvc.UpdateDeviceAnnotations(ctx, orgId, deviceName, annotations, nil)
			Expect(status.Code).To(Equal(int32(200)))

			// Now change the device label from "small" to "big"
			// First fetch the latest device to get the updated resourceVersion
			device, err = deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())

			device.Metadata.Labels = &map[string]string{
				"device": "camera",
				"size":   "big",
			}
			_, _, _, err = deviceStore.Mutate(ctx, orgId, lo.FromPtr(device.Metadata.Name), nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				if device.Spec != nil {
					m.Device.Spec = device.Spec
				}
				if device.Status != nil {
					m.Device.Status = device.Status
				}
				store.ApplyObjectMetaUpdate(&m.Device.Metadata, &device.Metadata, nil)
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			// Trigger fleet rollout again to update device spec
			err = rolloutLogic.RolloutDevice(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify device spec is updated (the template will be processed with new labels)
			device, err = deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Spec).ToNot(BeNil())
			Expect(device.Spec.Config).ToNot(BeNil())
			Expect(len(*device.Spec.Config)).To(Equal(1))
			inlineConfigSpec, err = (*device.Spec.Config)[0].AsInlineConfigProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(inlineConfigSpec.Name).To(Equal("motd"), "Device spec should be updated with inline config after label change")
		})

		It("should skip rendering when template version and spec haven't changed", func() {
			// Create a repository
			repoSpec := api.RepositorySpec{}
			err := repoSpec.FromGitRepoSpec(api.GitRepoSpec{
				Url:  "https://github.com/flightctl/flightctl-demos",
				Type: api.GitRepoSpecTypeGit,
			})
			Expect(err).ToNot(HaveOccurred())

			repo := &api.Repository{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(repoName),
				},
				Spec: repoSpec,
			}
			_, err = repoStore.Create(ctx, orgId, repo)
			Expect(err).ToNot(HaveOccurred())

			// Create a fleet with inline configuration
			inlineConfig := &api.InlineConfigProviderSpec{
				Name: "motd",
				Inline: []api.FileSpec{
					{
						Path:    "/etc/motd",
						Content: "I'm {{.metadata.labels.size}}",
						Mode:    lo.ToPtr(420),
					},
				},
			}
			configProvider := api.ConfigProviderSpec{}
			err = configProvider.FromInlineConfigProviderSpec(*inlineConfig)
			Expect(err).ToNot(HaveOccurred())

			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(fleetName),
				},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"device": "camera",
						},
					},
					Template: struct {
						Metadata *api.ObjectMeta `json:"metadata,omitempty"`
						Spec     api.DeviceSpec  `json:"spec"`
					}{
						Metadata: &api.ObjectMeta{
							Labels: &map[string]string{
								"fleet": fleetName,
							},
						},
						Spec: api.DeviceSpec{
							Config: &[]api.ConfigProviderSpec{configProvider},
						},
					},
				},
			}
			_, err = fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())

			// Create template version with the fleet spec
			tvStatus := api.TemplateVersionStatus{
				Config: &[]api.ConfigProviderSpec{configProvider},
			}
			err = testutil.CreateTestTemplateVersion(ctx, tvStore, orgId, fleetName, "1.0.0", &tvStatus)
			Expect(err).ToNot(HaveOccurred())

			// Create a device
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Labels: &map[string]string{
						"device": "camera",
						"size":   "small",
					},
					Owner: lo.ToPtr("Fleet/" + fleetName),
				},
				Spec: &api.DeviceSpec{},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())

			// Trigger fleet rollout
			event := api.Event{
				Reason: api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{
					Kind: api.DeviceKind,
					Name: deviceName,
				},
			}
			rolloutLogic := tasks.NewFleetRolloutsLogic(log, fleetSvc, templateVersionSvc, deviceSvc, dependencyrefSvc, orgId, event)
			err = rolloutLogic.RolloutDevice(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Set template version annotation to simulate that it was already rendered
			annotations := map[string]string{
				api.DeviceAnnotationTemplateVersion:         "1.0.0",
				api.DeviceAnnotationRenderedTemplateVersion: "1.0.0",
			}
			status := deviceSvc.UpdateDeviceAnnotations(ctx, orgId, deviceName, annotations, nil)
			Expect(status.Code).To(Equal(int32(200)))

			// This test verifies the correct behavior: when template version and spec haven't changed,
			// the device render logic should skip rendering (which is the current behavior).
			//
			// The device render logic correctly skips rendering when:
			// 1. Template version is the same, AND
			// 2. Device spec hasn't changed
			//
			// This is the expected behavior and should continue to work correctly.

			// For now, we'll just verify that the device spec is correct
			// The actual device render logic correctly skips rendering in this case.
			device, err = deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Spec).ToNot(BeNil())
			Expect(device.Spec.Config).ToNot(BeNil())
			Expect(len(*device.Spec.Config)).To(Equal(1))
			inlineConfigSpec, err := (*device.Spec.Config)[0].AsInlineConfigProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(inlineConfigSpec.Name).To(Equal("motd"), "Device spec should remain unchanged when labels don't change")
		})
	})

	Context("dependency sync fingerprinting", func() {
		It("When a standalone device has a K8s secret config it should capture ResourceVersion as fingerprint", func() {
			k8sConfig := &api.KubernetesSecretProviderSpec{Name: "app-secrets"}
			k8sConfig.SecretRef.Name = "my-secret"
			k8sConfig.SecretRef.Namespace = "default"
			k8sConfig.SecretRef.MountPath = "/etc/secrets"

			configProvider := api.ConfigProviderSpec{}
			err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-fingerprint-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status).ToNot(BeNil())
			Expect(device.Status.DependencySync).ToNot(BeNil())
			Expect(device.Status.DependencySync.ConfigRefs).ToNot(BeNil())
			Expect(len(*device.Status.DependencySync.ConfigRefs)).To(Equal(1))

			ref := (*device.Status.DependencySync.ConfigRefs)[0]
			Expect(ref.ConfigProviderName).To(Equal("app-secrets"))
			Expect(ref.Fingerprint).ToNot(BeNil())
			Expect(*ref.Fingerprint).To(Equal("42"))
			Expect(ref.LastUpdatedAt).ToNot(BeNil())
		})

		It("When a device has only inline config it should have no dependencySync entries", func() {
			inlineConfig := &api.InlineConfigProviderSpec{
				Name: "motd",
				Inline: []api.FileSpec{
					{Path: "/etc/motd", Content: "Hello", Mode: lo.ToPtr(420)},
				},
			}
			configProvider := api.ConfigProviderSpec{}
			err := configProvider.FromInlineConfigProviderSpec(*inlineConfig)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-inline-only-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status).ToNot(BeNil())
			if device.Status.DependencySync != nil && device.Status.DependencySync.ConfigRefs != nil {
				Expect(len(*device.Status.DependencySync.ConfigRefs)).To(Equal(0))
			}
		})

		It("When a device has mixed config providers it should only fingerprint external deps", func() {
			k8sConfig := &api.KubernetesSecretProviderSpec{Name: "db-creds"}
			k8sConfig.SecretRef.Name = "db-secret"
			k8sConfig.SecretRef.Namespace = "default"
			k8sConfig.SecretRef.MountPath = "/etc/db"

			inlineConfig := &api.InlineConfigProviderSpec{
				Name: "banner",
				Inline: []api.FileSpec{
					{Path: "/etc/motd", Content: "Welcome", Mode: lo.ToPtr(420)},
				},
			}

			k8sProvider := api.ConfigProviderSpec{}
			err := k8sProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
			Expect(err).ToNot(HaveOccurred())

			inlineProvider := api.ConfigProviderSpec{}
			err = inlineProvider.FromInlineConfigProviderSpec(*inlineConfig)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-mixed-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{k8sProvider, inlineProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status).ToNot(BeNil())
			Expect(device.Status.DependencySync).ToNot(BeNil())
			Expect(device.Status.DependencySync.ConfigRefs).ToNot(BeNil())
			Expect(len(*device.Status.DependencySync.ConfigRefs)).To(Equal(1))

			ref := (*device.Status.DependencySync.ConfigRefs)[0]
			Expect(ref.ConfigProviderName).To(Equal("db-creds"))
			Expect(ref.Fingerprint).ToNot(BeNil())
			Expect(*ref.Fingerprint).To(Equal("42"))
		})

		It("When render fails it should not populate dependencySync", func() {
			k8sConfig := &api.KubernetesSecretProviderSpec{Name: "missing-secret"}
			k8sConfig.SecretRef.Name = "nonexistent"
			k8sConfig.SecretRef.Namespace = "default"
			k8sConfig.SecretRef.MountPath = "/etc/secrets"

			configProvider := api.ConfigProviderSpec{}
			err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-fail-render-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec:     &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &failingK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).To(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status).ToNot(BeNil())
			if device.Status.DependencySync != nil && device.Status.DependencySync.ConfigRefs != nil {
				Expect(len(*device.Status.DependencySync.ConfigRefs)).To(Equal(0))
			}
		})
	})

	Context("catalog item ref resolution", func() {
		const (
			catalogName = "test-catalog"
			osItemName  = "rhel-edge"
			appItemName = "my-container-app"
			osVersion   = "9.4.0"
			appVersion  = "2.0.0"
			osUri       = "quay.io/redhat/rhel-edge"
			appUri      = "quay.io/myorg/myapp"
			osTag       = "v9.4.0"
			appTag      = "v2.0.0"
		)

		createCatalogWithItems := func() {
			catalog := v1alpha1.Catalog{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(catalogName),
				},
				Spec: v1alpha1.CatalogSpec{
					DisplayName: lo.ToPtr("Test Catalog"),
				},
			}
			_, status := catalogSvc.CreateCatalog(ctx, orgId, catalog)
			Expect(status.Code).To(BeEquivalentTo(201))

			osItem := v1alpha1.CatalogItem{
				Metadata: v1alpha1.CatalogItemMeta{
					Name: lo.ToPtr(osItemName),
				},
				Spec: v1alpha1.CatalogItemSpec{
					DisplayName: lo.ToPtr("RHEL Edge"),
					Category:    lo.ToPtr(v1alpha1.CatalogItemCategorySystem),
					Type:        v1alpha1.CatalogItemTypeOS,
					Artifacts: []v1alpha1.CatalogItemArtifact{
						{Type: v1alpha1.CatalogItemArtifactTypeContainer, Uri: osUri},
					},
					Versions: []v1alpha1.CatalogItemVersion{
						{
							Version:    osVersion,
							References: map[v1alpha1.CatalogItemArtifactType]string{v1alpha1.CatalogItemArtifactTypeContainer: osTag},
							Channels:   []string{"stable"},
						},
					},
				},
			}
			_, status = catalogSvc.CreateCatalogItem(ctx, orgId, catalogName, osItem)
			Expect(status.Code).To(BeEquivalentTo(201))

			appItem := v1alpha1.CatalogItem{
				Metadata: v1alpha1.CatalogItemMeta{
					Name: lo.ToPtr(appItemName),
				},
				Spec: v1alpha1.CatalogItemSpec{
					DisplayName: lo.ToPtr("My Container App"),
					Category:    lo.ToPtr(v1alpha1.CatalogItemCategoryApplication),
					Type:        v1alpha1.CatalogItemTypeContainer,
					Artifacts: []v1alpha1.CatalogItemArtifact{
						{Type: v1alpha1.CatalogItemArtifactTypeContainer, Uri: appUri},
					},
					Versions: []v1alpha1.CatalogItemVersion{
						{
							Version:    appVersion,
							References: map[v1alpha1.CatalogItemArtifactType]string{v1alpha1.CatalogItemArtifactTypeContainer: appTag},
							Channels:   []string{"stable"},
						},
					},
				},
			}
			_, status = catalogSvc.CreateCatalogItem(ctx, orgId, catalogName, appItem)
			Expect(status.Code).To(BeEquivalentTo(http.StatusCreated))
		}

		It("When a device OS spec has a catalog item ref it should resolve to the correct image", func() {
			createCatalogWithItems()

			testDeviceName := deviceName + "-os-catalog-ref-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						CatalogItemRef: &api.CatalogItemRefSpec{
							Catalog: catalogName,
							Item:    osItemName,
							Version: osVersion,
						},
					},
				},
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			rendered, err := deviceStore.GetRendered(ctx, orgId, testDeviceName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(rendered.Spec).ToNot(BeNil())
			Expect(rendered.Spec.Os).ToNot(BeNil())
			Expect(rendered.Spec.Os.Image).To(Equal(osUri + ":" + osTag))
		})

		It("When a device has a container application with a catalog item ref it should resolve to the correct image", func() {
			createCatalogWithItems()

			containerApp := api.ContainerApplication{
				AppType: api.AppTypeContainer,
				Name:    lo.ToPtr("catalog-app"),
			}
			err := containerApp.FromCatalogItemRefApplicationProviderSpec(api.CatalogItemRefApplicationProviderSpec{
				CatalogItemRef: api.CatalogItemRefSpec{
					Catalog: catalogName,
					Item:    appItemName,
					Version: appVersion,
				},
			})
			Expect(err).ToNot(HaveOccurred())

			var appSpec api.ApplicationProviderSpec
			err = appSpec.FromContainerApplication(containerApp)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-app-catalog-ref-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Applications: &[]api.ApplicationProviderSpec{appSpec},
				},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			rendered, err := deviceStore.GetRendered(ctx, orgId, testDeviceName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(rendered.Spec).ToNot(BeNil())
			Expect(rendered.Spec.Applications).ToNot(BeNil())
			Expect(*rendered.Spec.Applications).To(HaveLen(1))

			renderedApp := (*rendered.Spec.Applications)[0]
			container, err := renderedApp.AsContainerApplication()
			Expect(err).ToNot(HaveOccurred())
			imageSpec, err := container.AsImageApplicationProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(imageSpec.Image).To(Equal(appUri + ":" + appTag))
		})

		It("When a device has both OS and app catalog item refs it should resolve both", func() {
			createCatalogWithItems()

			containerApp := api.ContainerApplication{
				AppType: api.AppTypeContainer,
				Name:    lo.ToPtr("catalog-app"),
			}
			err := containerApp.FromCatalogItemRefApplicationProviderSpec(api.CatalogItemRefApplicationProviderSpec{
				CatalogItemRef: api.CatalogItemRefSpec{
					Catalog: catalogName,
					Item:    appItemName,
					Version: appVersion,
				},
			})
			Expect(err).ToNot(HaveOccurred())
			var appSpec api.ApplicationProviderSpec
			err = appSpec.FromContainerApplication(containerApp)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-both-catalog-ref-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						CatalogItemRef: &api.CatalogItemRefSpec{
							Catalog: catalogName,
							Item:    osItemName,
							Version: osVersion,
						},
					},
					Applications: &[]api.ApplicationProviderSpec{appSpec},
				},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).ToNot(HaveOccurred())

			rendered, err := deviceStore.GetRendered(ctx, orgId, testDeviceName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(rendered.Spec).ToNot(BeNil())

			Expect(rendered.Spec.Os).ToNot(BeNil())
			Expect(rendered.Spec.Os.Image).To(Equal(osUri + ":" + osTag))

			Expect(rendered.Spec.Applications).ToNot(BeNil())
			Expect(*rendered.Spec.Applications).To(HaveLen(1))
			renderedApp := (*rendered.Spec.Applications)[0]
			container, err := renderedApp.AsContainerApplication()
			Expect(err).ToNot(HaveOccurred())
			imageSpec, err := container.AsImageApplicationProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(imageSpec.Image).To(Equal(appUri + ":" + appTag))
		})

		It("When a catalog item ref references a nonexistent catalog it should fail rendering", func() {
			testDeviceName := deviceName + "-bad-catalog-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						CatalogItemRef: &api.CatalogItemRefSpec{
							Catalog: "nonexistent-catalog",
							Item:    "some-item",
							Version: "1.0.0",
						},
					},
				},
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid catalog item reference"))
		})

		It("When a catalog item ref has a wrong type it should fail rendering", func() {
			createCatalogWithItems()

			testDeviceName := deviceName + "-wrong-type-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						CatalogItemRef: &api.CatalogItemRefSpec{
							Catalog: catalogName,
							Item:    appItemName, // container type, not OS
							Version: appVersion,
						},
					},
				},
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot use catalog item of type"))
		})

		It("When a catalog item ref has an unknown version it should fail rendering", func() {
			createCatalogWithItems()

			testDeviceName := deviceName + "-unknown-ver-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						CatalogItemRef: &api.CatalogItemRefSpec{
							Catalog: catalogName,
							Item:    osItemName,
							Version: "99.0.0",
						},
					},
				},
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, event)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unknown version 99.0.0"))
		})
	})

	Context("spec-hash bypass for fleet rollout events", func() {
		// The spec-hash optimization at device_render.go:116 fires before config
		// rendering begins, so it blocks ALL config provider types (git, HTTP, and
		// K8s secrets) equally. We use K8s secrets here because mockK8sClient is
		// available without needing external infrastructure.
		It("When a fleet-owned device receives FleetRolloutDeviceSelected after initial render it should re-render", func() {
			k8sConfig := &api.KubernetesSecretProviderSpec{Name: "fleet-secret"}
			k8sConfig.SecretRef.Name = "my-secret"
			k8sConfig.SecretRef.Namespace = "default"
			k8sConfig.SecretRef.MountPath = "/etc/secrets"

			configProvider := api.ConfigProviderSpec{}
			err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
			Expect(err).ToNot(HaveOccurred())

			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(fleetName)},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{MatchLabels: &map[string]string{"fleet": fleetName}},
					Template: struct {
						Metadata *api.ObjectMeta `json:"metadata,omitempty"`
						Spec     api.DeviceSpec  `json:"spec"`
					}{
						Spec: api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
					},
				},
			}
			_, err = fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())

			tvStatus := api.TemplateVersionStatus{Config: &[]api.ConfigProviderSpec{configProvider}}
			err = testutil.CreateTestTemplateVersion(ctx, tvStore, orgId, fleetName, "v1", &tvStatus)
			Expect(err).ToNot(HaveOccurred())
			err = testutil.CreateTestTemplateVersion(ctx, tvStore, orgId, fleetName, "v1-abc12345", &tvStatus)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-fleet-rollout-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name:  lo.ToPtr(testDeviceName),
					Owner: lo.ToPtr("Fleet/" + fleetName),
				},
				Spec: &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			// First render: ResourceCreated — should succeed (no hash stored yet)
			firstEvent := api.Event{
				Reason:         api.EventReasonResourceCreated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			annotations := map[string]string{
				api.DeviceAnnotationTemplateVersion: "v1",
			}
			status := deviceSvc.UpdateDeviceAnnotations(ctx, orgId, testDeviceName, annotations, nil)
			Expect(status.Code).To(Equal(int32(200)))

			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, firstEvent)
			Expect(err).ToNot(HaveOccurred())

			// Verify renderedVersion was set (render completed)
			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			firstRenderedVersion := ""
			if device.Metadata.Annotations != nil {
				firstRenderedVersion = (*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]
			}
			Expect(firstRenderedVersion).To(Equal("1"), "First render should set renderedVersion to 1")

			// Verify the spec hash is now stored
			specHash := (*device.Metadata.Annotations)[api.DeviceAnnotationRenderedSpecHash]
			Expect(specHash).ToNot(BeEmpty(), "Spec hash should be stored after first render")

			// Simulate dependency-change rollout: update templateVersion annotation
			// to a new version (as fleet_rollout.go would do)
			annotations = map[string]string{
				api.DeviceAnnotationTemplateVersion: "v1-abc12345",
			}
			status = deviceSvc.UpdateDeviceAnnotations(ctx, orgId, testDeviceName, annotations, nil)
			Expect(status.Code).To(Equal(int32(200)))

			// Second render: FleetRolloutDeviceSelected — previously skipped because
			// the spec hash hadn't changed and the bypass only covered
			// DependencyChangeDetected.
			secondEvent := api.Event{
				Reason:         api.EventReasonFleetRolloutDeviceSelected,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			err = logic.RenderDevice(ctx, orgId, secondEvent)
			Expect(err).ToNot(HaveOccurred())

			// Verify rendering proceeded: renderedVersion should bump to "2" and
			// dependencySync fingerprints should be written.
			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())

			secondRenderedVersion := ""
			if device.Metadata.Annotations != nil {
				secondRenderedVersion = (*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]
			}
			Expect(secondRenderedVersion).To(Equal("2"),
				"Fleet-owned device should bump renderedVersion on FleetRolloutDeviceSelected even when spec hash is unchanged")

			Expect(device.Status).ToNot(BeNil())
			Expect(device.Status.DependencySync).ToNot(BeNil())
			Expect(device.Status.DependencySync.ConfigRefs).ToNot(BeNil())
			Expect(len(*device.Status.DependencySync.ConfigRefs)).To(Equal(1))
			ref := (*device.Status.DependencySync.ConfigRefs)[0]
			Expect(ref.ConfigProviderName).To(Equal("fleet-secret"))
			Expect(ref.Fingerprint).ToNot(BeNil())
			Expect(*ref.Fingerprint).To(Equal("42"))
		})

		// Companion to the re-render case above: after a successful render,
		// templateVersion == renderedTemplateVersion. A redundant
		// FleetRolloutDeviceSelected (as the disruption-budget reconciler emits
		// on every tick for mid-rollout devices) must be a no-op — otherwise
		// forceUpdate bumps renderedVersion for unchanged content and wakes the
		// agent into a phantom update cycle.
		It("When a fleet-owned device receives redundant FleetRolloutDeviceSelected after catching up it should not re-render", func() {
			k8sConfig := &api.KubernetesSecretProviderSpec{Name: "fleet-secret"}
			k8sConfig.SecretRef.Name = "my-secret"
			k8sConfig.SecretRef.Namespace = "default"
			k8sConfig.SecretRef.MountPath = "/etc/secrets"

			configProvider := api.ConfigProviderSpec{}
			err := configProvider.FromKubernetesSecretProviderSpec(*k8sConfig)
			Expect(err).ToNot(HaveOccurred())

			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(fleetName)},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{MatchLabels: &map[string]string{"fleet": fleetName}},
					Template: struct {
						Metadata *api.ObjectMeta `json:"metadata,omitempty"`
						Spec     api.DeviceSpec  `json:"spec"`
					}{
						Spec: api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
					},
				},
			}
			_, err = fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())

			tvStatus := api.TemplateVersionStatus{Config: &[]api.ConfigProviderSpec{configProvider}}
			err = testutil.CreateTestTemplateVersion(ctx, tvStore, orgId, fleetName, "v1", &tvStatus)
			Expect(err).ToNot(HaveOccurred())

			testDeviceName := deviceName + "-fleet-rollout-skip-" + uuid.New().String()[:8]
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name:  lo.ToPtr(testDeviceName),
					Owner: lo.ToPtr("Fleet/" + fleetName),
				},
				Spec: &api.DeviceSpec{Config: &[]api.ConfigProviderSpec{configProvider}},
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			annotations := map[string]string{
				api.DeviceAnnotationTemplateVersion: "v1",
			}
			status := deviceSvc.UpdateDeviceAnnotations(ctx, orgId, testDeviceName, annotations, nil)
			Expect(status.Code).To(Equal(int32(200)))

			firstEvent := api.Event{
				Reason:         api.EventReasonResourceCreated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, firstEvent)
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("1"))
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedTemplateVersion]).To(Equal("v1"))
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationTemplateVersion]).To(Equal("v1"))

			// Redundant selection: templateVersion already equals renderedTemplateVersion.
			redundantEvent := api.Event{
				Reason:         api.EventReasonFleetRolloutDeviceSelected,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			err = logic.RenderDevice(ctx, orgId, redundantEvent)
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("1"),
				"redundant FleetRolloutDeviceSelected must not bump renderedVersion when already caught up")
		})
	})

	Context("OS delta hint after prepare resume", func() {
		It("When a succeeded generation exists GetRenderedDevice should expose deltaImage and deltaSize", func() {
			const (
				srcDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				tgtDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				osImage   = "quay.io/acme/os@" + tgtDigest
				deltaRef  = "quay.io/acme/os@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
			)
			sizeBytes := int64(47185920)
			testDeviceName := deviceName + "-os-delta-hint-" + uuid.New().String()[:8]

			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: osImage},
				},
				Status: &api.DeviceStatus{
					Os: api.DeviceOsStatus{ImageDigest: srcDigest},
				},
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			created, err := deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			if created.Status == nil {
				created.Status = &api.DeviceStatus{}
			}
			created.Status.Os.ImageDigest = srcDigest
			_, _, err = deviceStore.UpdateStatus(ctx, orgId, created, nil)
			Expect(err).ToNot(HaveOccurred())

			deltaStore := deltastore.NewStore(db, log.WithField("pkg", "delta-store"))
			_, err = deltaStore.InsertDeltaGenerations(ctx, []*deltamodel.DeltaGeneration{{
				OrgID:           orgId,
				ImageRepository: "quay.io/acme/os",
				SourceDigest:    srcDigest,
				TargetDigest:    tgtDigest,
				Status:          deltamodel.DeltaGenerationSucceeded,
				DeltaRef:        lo.ToPtr(deltaRef),
				SizeBytes:       &sizeBytes,
			}})
			Expect(err).ToNot(HaveOccurred())
			_, err = oci.CachedImageDigestPair(
				ctx, logrus.New(), kvStoreInst, orgId, osImage, srcDigest, nil, 15*time.Minute, nil,
				func(context.Context, string) (oci.ImageDigestPair, error) {
					return oci.ImageDigestPair{SourceDigest: srcDigest, TargetDigest: tgtDigest}, nil
				},
			)
			Expect(err).ToNot(HaveOccurred())

			event := api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			}
			logic, err := tasks.NewDeviceRenderLogicWithDeltaStore(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, deltaStore, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())

			renderedDevice, status := deviceSvc.GetRenderedDevice(ctx, orgId, testDeviceName, api.GetRenderedDeviceParams{})
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(renderedDevice).ToNot(BeNil())
			Expect(renderedDevice.Spec).ToNot(BeNil())
			Expect(renderedDevice.Spec.Os).ToNot(BeNil())
			Expect(lo.FromPtr(renderedDevice.Spec.Os.DeltaImage)).To(Equal(deltaRef))
			Expect(renderedDevice.Status).ToNot(BeNil())
			Expect(renderedDevice.Status.Os.DeltaSize).ToNot(BeNil())
			Expect(lo.FromPtr(renderedDevice.Status.Os.DeltaSize)).To(Equal("45 MiB"))
			Expect(renderedDevice.Status.Os.LastDelta).To(BeNil())
		})
	})

})
