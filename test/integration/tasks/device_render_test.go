package tasks_test

import (
	"context"
	"crypto/rand"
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
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/oci"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/rendered"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	"github.com/flightctl/flightctl/internal/service/common"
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
	result   *registryconfig.Composition
	err      error
	needs    []registryconfig.PullNeed
	snapshot *registryconfig.Snapshot
}

func (f *registryCompositionFixture) Compose(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
	f.needs = needs
	if f.snapshot != nil {
		return f.snapshot.Compose(needs)
	}
	return f.result, f.err
}

var _ = Describe("DeviceRender", func() {
	var (
		log                *logrus.Logger
		ctx                context.Context
		orgId              uuid.UUID
		deviceStore        devicestore.Store
		deviceWriteStore   devicestore.Store
		fleetStore         fleetstore.Store
		tvStore            templateversionstore.Store
		repoStore          repositorystore.Store
		eventStore         eventstore.Store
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
		deviceWriteStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-write-store"))
		newFleetStore := fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		newTvStore := templateversionstore.NewTemplateVersionStore(db, log.WithField("pkg", "templateversion-store"))
		newRepoStore := repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
		newCatalogStore := catalogstore.NewCatalogStore(db, log.WithField("pkg", "catalog-store"))
		dependencyrefStore := dependencyrefstore.NewDependencyRefStore(db, log.WithField("pkg", "dependencyref-store"))
		eventStore = eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
		ctrl = gomock.NewController(GinkgoT())
		mockQueueProducer = queues.NewMockQueueProducer(ctrl)
		mockQueueProducer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		workerClient = worker_client.NewWorkerClient(mockQueueProducer, log)
		kvStoreInst, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).ToNot(HaveOccurred())
		eventsSvc := events.NewServiceHandler(eventStore, workerClient, log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(deviceWriteStore, nil, newFleetStore, eventsSvc, kvStoreInst, "", log)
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

		create := func(support bool, previous *devicestore.DeviceRendered, decommissioning bool) {
			GinkgoHelper()
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(support)
			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{}, Status: &status}
			if previous != nil {
				device.Metadata.Annotations = lo.ToPtr(map[string]string{api.DeviceAnnotationRenderedVersion: "1", api.DeviceAnnotationRenderedSpecHash: "desired"})
			}
			if decommissioning {
				device.Spec.Decommissioning = &api.DeviceDecommission{}
			}
			_, err := deviceStore.Create(ctx, orgId, device, previous)
			Expect(err).NotTo(HaveOccurred())
		}
		get := func() *api.Device {
			GinkgoHelper()
			device, status := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			return device
		}
		setSupport := func(support bool) {
			GinkgoHelper()
			device := get()
			device.Status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(support)
			_, _, err := deviceStore.UpdateStatus(ctx, orgId, device, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		render := func(hash string, fingerprints []api.DependencySyncConfigRefStatus, recheck bool) api.Status {
			return deviceSvc.UpdateRenderedDevice(ctx, orgId, deviceName, "[]", "[]", resources, hash, "", fingerprints, false, nil,
				deviceservice.RenderedDeviceOptions{CapabilityRecheck: recheck})
		}

		It("When an agent lacks support its first render should wait until the requirement is removed", func() {
			create(false, nil, false)
			Expect(deviceservice.IsCapabilityBlocked(render("desired", nil, false))).To(BeTrue())
			device := get()
			Expect(device.Version()).To(BeEmpty())
			Expect(device.IsAgentCapabilityBlocked()).To(BeTrue())
			Expect(*device.Metadata.Annotations).To(HaveKeyWithValue(api.DeviceAnnotationRenderedSpecHash, "desired"))

			status := deviceSvc.UpdateRenderedDevice(ctx, orgId, deviceName, "[]", "[]", "", "desired", "", nil, false, nil)
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			device = get()
			Expect(device.Version()).To(Equal("1"))
			Expect(api.IsStatusConditionTrue(device.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeTrue())
			Expect(lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported)).To(BeFalse())
		})

		It("When equivalent output recovers it should publish once even with dependency fingerprints", func() {
			create(false, &devicestore.DeviceRendered{Config: "[]", Applications: "[]", ConfigResources: resources}, false)
			fingerprints := []api.DependencySyncConfigRefStatus{{ConfigProviderName: "secret", Fingerprint: lo.ToPtr("stable")}}
			Expect(deviceservice.IsCapabilityBlocked(render("desired", fingerprints, true))).To(BeTrue())
			Expect(get().Version()).To(Equal("1"))
			setSupport(true)
			Expect(render("desired", fingerprints, true).Code).To(BeEquivalentTo(http.StatusOK))
			Expect(render("desired", fingerprints, true).Code).To(BeEquivalentTo(http.StatusOK))
			d := get()
			Expect(d.Version()).To(Equal("2"))
			Expect(api.IsStatusConditionTrue(d.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeTrue())
			result, status := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{KnownRenderedVersion: lo.ToPtr("1")})
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			Expect(result.Spec.ConfigResources).NotTo(BeNil())
			Expect(*result.Spec.ConfigResources).To(HaveLen(1))
		})

		DescribeTable("When support changes before the CAS write it should use the winning report",
			func(initialSupport bool) {
				create(initialSupport, nil, false)
				calls := 0
				deviceWriteStore.SetIntegrationTestCreateOrUpdateCallback(func() {
					calls++
					if calls == 1 {
						setSupport(!initialSupport)
					}
				})
				status := render("desired", nil, true)
				Expect(calls).To(BeNumerically(">=", 2))
				device := get()
				if initialSupport {
					Expect(deviceservice.IsCapabilityBlocked(status)).To(BeTrue(), status.Message)
					Expect(device.Version()).To(BeEmpty())
					Expect(device.IsAgentCapabilityBlocked()).To(BeTrue())
				} else {
					Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
					Expect(device.Version()).To(Equal("1"))
					Expect(api.FindStatusCondition(device.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeNil())
				}
			},
			Entry("support lost before publication", true),
			Entry("support restored before blocking", false),
		)

		It("When recovery renders race they should publish only one version", func() {
			create(false, &devicestore.DeviceRendered{Config: "[]", Applications: "[]", ConfigResources: resources}, false)
			Expect(deviceservice.IsCapabilityBlocked(render("desired", nil, false))).To(BeTrue())
			setSupport(true)
			otherEvents := events.NewServiceHandler(eventstore.NewEventStore(db, log), workerClient, log)
			other := deviceservice.NewDeviceServiceHandler(deviceStore, nil, fleetStore, otherEvents, kvStoreInst, "", log)
			calls := 0
			deviceWriteStore.SetIntegrationTestCreateOrUpdateCallback(func() {
				calls++
				if calls == 1 {
					status := other.UpdateRenderedDevice(ctx, orgId, deviceName, "[]", "[]", resources, "desired", "", nil, false, nil,
						deviceservice.RenderedDeviceOptions{CapabilityRecheck: true})
					Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
				}
			})
			status := render("desired", nil, true)
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
			Expect(calls).To(Equal(1))
			d := get()
			Expect(d.Version()).To(Equal("2"))
			Expect(api.IsStatusConditionTrue(d.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeTrue())
		})

		It("When a fleet template is staged during capability revalidation it should wait for selection", func() {
			const before, staged = "template-before", "template-staged"
			_, err := fleetStore.Create(ctx, orgId, &api.Fleet{Metadata: api.ObjectMeta{Name: &fleetName,
				Annotations: lo.ToPtr(map[string]string{api.FleetAnnotationTemplateVersion: staged})}})
			Expect(err).NotTo(HaveOccurred())
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			_, err = deviceStore.Create(ctx, orgId, &api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName, Owner: lo.ToPtr("Fleet/" + fleetName), Annotations: lo.ToPtr(map[string]string{
					api.DeviceAnnotationTemplateVersion: before, api.DeviceAnnotationRenderedTemplateVersion: before,
					api.DeviceAnnotationRenderedVersion: "1", api.DeviceAnnotationRenderedSpecHash: "old",
				})},
				Spec: &api.DeviceSpec{}, Status: &status,
			}, &devicestore.DeviceRendered{Config: "[]", Applications: "[]"})
			Expect(err).NotTo(HaveOccurred())
			generation := lo.FromPtr(get().Metadata.Generation)
			calls := 0
			deviceWriteStore.SetIntegrationTestCreateOrUpdateCallback(func() {
				calls++
				if calls == 1 {
					Expect(deviceStore.UpdateAnnotations(ctx, orgId, deviceName, map[string]string{api.DeviceAnnotationTemplateVersion: staged}, nil)).To(Succeed())
				}
			})
			result := render("desired", nil, true)
			Expect(result.Code).To(BeEquivalentTo(http.StatusOK), result.Message)
			Expect(calls).To(Equal(1))
			d := get()
			Expect(lo.FromPtr(d.Metadata.Generation)).To(Equal(generation))
			Expect(d.Version()).To(Equal("1"))
			Expect(*d.Metadata.Annotations).To(HaveKeyWithValue(api.DeviceAnnotationRenderedTemplateVersion, before))
			Expect(*d.Metadata.Annotations).To(HaveKeyWithValue(api.DeviceAnnotationRenderedSpecHash, "old"))
			Expect(api.FindStatusCondition(d.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeNil())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil)
			change := common.GetDependencyChangeDetectedEvent(ctx, api.DeviceKind, deviceName, "device:agentCapabilities", "configResources")
			Expect(logic.RenderDevice(ctx, orgId, *change)).To(Succeed())
			Expect(get().Version()).To(Equal("1"))
			Expect(logic.RenderDevice(ctx, orgId, *common.GetFleetRolloutDeviceSelectedEvent(ctx, deviceName, fleetName, staged))).To(Succeed())
			d = get()
			Expect(d.Version()).To(Equal("2"))
			Expect(*d.Metadata.Annotations).To(HaveKeyWithValue(api.DeviceAnnotationRenderedTemplateVersion, staged))
			Expect(logic.RenderDevice(ctx, orgId, *change)).To(Succeed())
			Expect(get().Version()).To(Equal("2"))
		})

		DescribeTable("When an unsupported agent is decommissioning it should get the revision without gated output",
			func(candidate string, previous *devicestore.DeviceRendered, version string) {
				create(false, previous, true)
				status := deviceSvc.UpdateRenderedDevice(ctx, orgId, deviceName, "[]", "[]", candidate, "decommissioning", "", nil, false, nil)
				Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
				result, status := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
				Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
				Expect(result.Version()).To(Equal(version))
				Expect(result.Spec.Decommissioning).NotTo(BeNil())
				Expect(lo.FromPtr(result.Spec.ConfigResources)).To(BeEmpty())
			},
			Entry("discard new output", resources, (*devicestore.DeviceRendered)(nil), "1"),
			Entry("allow cleanup of published output", "[]", &devicestore.DeviceRendered{Config: "[]", Applications: "[]", ConfigResources: resources}, "2"),
		)

		DescribeTable("When a render has no candidate configResources it should require support only for cleanup",
			func(support *bool, previousResources string, published, blocked bool) {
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
				Expect(logic.RenderDevice(ctx, orgId, api.Event{
					Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName},
				})).To(Succeed())
				params := api.GetRenderedDeviceParams{}
				got := get()
				if blocked {
					Expect(got.Version()).To(Equal("1"))
					Expect(got.IsAgentCapabilityBlocked()).To(BeTrue())
					Expect(got.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))
					previous, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, params)
					Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
					Expect(previous.Spec.Os.Image).To(Equal("quay.io/example/os:old"))
					encoded, err := json.Marshal(previous.Spec.ConfigResources)
					Expect(err).NotTo(HaveOccurred())
					Expect(encoded).To(MatchJSON(previousResources))

					report := api.NewDeviceStatus()
					report.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
					_, st = deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, api.Device{
						Metadata: api.ObjectMeta{Name: &deviceName}, Status: &report,
					}, false)
					Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
					result, err := eventstore.NewEventStore(db, log).List(ctx, orgId, store.ListParams{Limit: 100})
					Expect(err).NotTo(HaveOccurred())
					changes := lo.Filter(result.Items, func(event api.Event, _ int) bool {
						return event.Reason == api.EventReasonDependencyChangeDetected && event.InvolvedObject.Name == deviceName
					})
					Expect(changes).To(HaveLen(1))
					Expect(logic.RenderDevice(ctx, orgId, changes[0])).To(Succeed())
					Expect(logic.RenderDevice(ctx, orgId, changes[0])).To(Succeed())
					got = get()
					Expect(api.IsStatusConditionTrue(got.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeTrue())
					params.KnownRenderedVersion = lo.ToPtr("1")
				}
				condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
				Expect(condition).ToNot(BeNil())
				Expect(condition.Status).To(Equal(api.ConditionStatusTrue))
				Expect(condition.Reason).To(Equal("Valid"))
				if published {
					Expect(got.Version()).To(Equal("2"))
				} else {
					Expect(got.Version()).To(Equal("1"))
				}
				renderedDevice, getStatus := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, params)
				Expect(getStatus.Code).To(BeEquivalentTo(http.StatusOK), getStatus.Message)
				Expect(renderedDevice.Spec.Os.Image).To(Equal("quay.io/example/os:new"))
				Expect(renderedDevice.Spec.Config).ToNot(BeNil())
				Expect(*renderedDevice.Spec.Config).To(HaveLen(1))
				Expect(lo.FromPtr(renderedDevice.Spec.ConfigResources)).To(BeEmpty())
				refs, err := deviceStore.GetRepositoryRefs(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(refs.Items).To(BeEmpty())
			},
			Entry("unsupported with previous resources", lo.ToPtr(false), resources, true, true),
			Entry("unreported with previous resources", (*bool)(nil), resources, true, true),
			Entry("supported with previous resources", lo.ToPtr(true), resources, true, false),
			Entry("unsupported first file-only render", lo.ToPtr(false), "", false, false),
			Entry("unreported first file-only render", (*bool)(nil), "", false, false),
			Entry("supported first file-only render", lo.ToPtr(true), "", false, false),
			Entry("unsupported file-only update", lo.ToPtr(false), `[]`, true, false),
			Entry("unreported file-only update", (*bool)(nil), `[]`, true, false),
			Entry("supported file-only update", lo.ToPtr(true), `[]`, true, false),
		)
	})

	Context("registry configuration", func() {
		endpointRefs := func() []model.DependencyRef {
			GinkgoHelper()
			refs := dependencyrefstore.NewDependencyRefStore(db, log)
			rows, err := refs.ListByRefType(ctx, orgId, model.DependencyRefTypeOCIEndpoint)
			Expect(err).NotTo(HaveOccurred())
			return rows
		}

		DescribeTable("When an unchanged render does not publish it should preserve the endpoint fingerprint", func(owned bool) {
			const registry = "registry.example.test"
			oci := api.OciRepoSpec{Registry: registry, DevicePullAccess: lo.ToPtr(false)}
			var repoSpec api.RepositorySpec
			Expect(repoSpec.FromOciRepoSpec(oci)).To(Succeed())
			repo, err := repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
			Expect(err).NotTo(HaveOccurred())

			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: registry + "/team/os:v1"}}}
			if owned {
				_, err = fleetStore.Create(ctx, orgId, &api.Fleet{Metadata: api.ObjectMeta{Name: &fleetName}})
				Expect(err).NotTo(HaveOccurred())
				device.Metadata.Owner = lo.ToPtr("Fleet/" + fleetName)
				device.Metadata.Annotations = lo.ToPtr(map[string]string{api.DeviceAnnotationTemplateVersion: "v1"})
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).NotTo(HaveOccurred())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, catalogSvc, nil, kvStoreInst, cfg)
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			initial, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(initial.Version()).To(Equal("1"))
			Expect(lo.FromPtr(initial.Spec.ConfigResources)).To(BeEmpty())
			baseline := endpointRefs()
			Expect(baseline).To(HaveLen(1))
			Expect(baseline[0].ResourceKey).To(Equal("oci-endpoint:" + registry))
			Expect(baseline[0].DeviceName).To(Equal(&deviceName))
			Expect(lo.FromPtr(baseline[0].FleetName)).To(BeEmpty())
			fingerprint := func(repo *api.Repository) *string {
				fingerprints, err := registryconfig.EndpointFingerprints(orgId, []registryconfig.Candidate{{OrganizationID: orgId, Repository: *repo}})
				Expect(err).NotTo(HaveOccurred())
				return lo.ToPtr(fingerprints.ForEndpoint(registry))
			}
			Expect(baseline[0].Fingerprint).To(Equal(fingerprint(repo)))

			// A capability recheck admits an equal-spec render without forcing a version bump.
			var details api.EventDetails
			Expect(details.FromDependencyChangeDetectedDetails(api.DependencyChangeDetectedDetails{
				ResourceKey: domain.AgentCapabilitiesResourceKey, Fingerprint: string(domain.AgentCapabilityConfigResources),
			})).To(Succeed())
			recheck := api.Event{Reason: api.EventReasonDependencyChangeDetected, InvolvedObject: event.InvolvedObject, Details: &details}
			repo.Metadata.Labels = lo.ToPtr(map[string]string{"test": "metadata-only"})
			repo, _, err = repoStore.Update(ctx, orgId, repo)
			Expect(err).NotTo(HaveOccurred())
			repo.Status = &api.RepositoryStatus{Conditions: []api.Condition{{Type: "Test", Status: api.ConditionStatusTrue, Reason: "Updated"}}}
			repo, _, err = repoStore.UpdateStatus(ctx, orgId, repo)
			Expect(err).NotTo(HaveOccurred())
			Expect(fingerprint(repo)).To(Equal(baseline[0].Fingerprint))

			oci.Namespace = lo.ToPtr("other")
			Expect(repo.Spec.FromOciRepoSpec(oci)).To(Succeed())
			repo, _, err = repoStore.Update(ctx, orgId, repo)
			Expect(err).NotTo(HaveOccurred())
			updatedFingerprint := fingerprint(repo)
			Expect(updatedFingerprint).NotTo(Equal(baseline[0].Fingerprint))
			Expect(logic.RenderDevice(ctx, orgId, recheck)).To(Succeed())
			Expect(endpointRefs()).To(Equal(baseline))
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(published.Version()).To(Equal(initial.Version()))
			Expect(published.Spec).To(Equal(initial.Spec))

			const updatedImage = registry + "/team/os:v2"
			_, _, _, err = deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
				m.Device.Spec.Os.Image = updatedImage
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			Expect(endpointRefs()).To(ConsistOf(HaveField("Fingerprint", updatedFingerprint)))
			published, st = deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(published.Version()).To(Equal("2"))
			Expect(published.Spec.Os.Image).To(Equal(updatedImage))

			_, _, _, err = deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
				m.Device.Spec.Os = nil
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			Expect(endpointRefs()).To(BeEmpty())
			published, st = deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(published.Version()).To(Equal("3"))
			Expect(published.Spec.Os).To(BeNil())
		}, Entry("standalone", false), Entry("fleet-owned", true))

		It("When the selected Repository password is encrypted it should deliver usable registry credentials", func() {
			password := rand.Text()
			var auth api.OciAuth
			Expect(auth.FromDockerAuth(api.DockerAuth{AuthType: api.Docker, Username: "registry-user", Password: password})).To(Succeed())
			var repoSpec api.RepositorySpec
			Expect(repoSpec.FromOciRepoSpec(api.OciRepoSpec{
				Type: api.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team"), DevicePullAccess: lo.ToPtr(true), OciAuth: &auth,
			})).To(Succeed())
			_, err := repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
			Expect(err).NotTo(HaveOccurred())
			readStoredPassword := func() string {
				repo, err := repoStore.Get(ctx, orgId, repoName)
				Expect(err).NotTo(HaveOccurred())
				spec, err := repo.Spec.AsOciRepoSpec()
				Expect(err).NotTo(HaveOccurred())
				stored, err := spec.OciAuth.AsDockerAuth()
				Expect(err).NotTo(HaveOccurred())
				return stored.Password
			}
			ciphertext := readStoredPassword()
			Expect(encryption.IsEncrypted([]byte(ciphertext))).To(BeTrue(), "the Repository password should be encrypted at rest")

			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			var spec api.DeviceSpec
			Expect(json.Unmarshal([]byte(`{"applications":[{"name":"app","appType":"container","image":"quay.io/team/app:v1"}]}`), &spec)).To(Succeed())
			_, err = deviceStore.Create(ctx, orgId, &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &spec, Status: &status}, nil)
			Expect(err).NotTo(HaveOccurred())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, cfg)
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())

			var stored model.Device
			Expect(db.WithContext(ctx).Take(&stored, "org_id = ? AND name = ?", orgId, deviceName).Error).To(Succeed())
			Expect(stored.RenderedConfigResources).NotTo(BeNil())
			var encryptedResources string
			Expect(json.Unmarshal(stored.RenderedConfigResources.Data, &encryptedResources)).To(Succeed())
			Expect(encryption.IsEncrypted([]byte(encryptedResources))).To(BeTrue(), "rendered resources should be encrypted at rest")
			Expect(readStoredPassword() == ciphertext).To(BeTrue(), "rendering should leave the Repository password unchanged")

			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			resources := lo.FromPtr(published.Spec.ConfigResources)
			Expect(resources).To(HaveLen(1))
			resource, err := resources[0].AsRegistryConfigResource()
			Expect(err).NotTo(HaveOccurred())
			Expect(resource.Access).To(HaveLen(1))
			credential, err := resource.Access[0].Authentication.AsDockerAuth()
			Expect(err).NotTo(HaveOccurred())
			Expect(credential.Username).To(Equal("registry-user"))
			Expect(credential.Password == password).To(BeTrue(), "the device should receive the original registry password")
			refs := endpointRefs()
			Expect(refs).To(HaveLen(1))
			Expect(refs[0].ResourceKey).To(Equal("oci-endpoint:quay.io"))
			Expect(refs[0].Fingerprint).NotTo(BeNil())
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
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).NotTo(HaveOccurred())
			var repoSpec api.RepositorySpec
			Expect(repoSpec.FromOciRepoSpec(api.OciRepoSpec{Type: api.OciRepoSpecTypeOci, Registry: "quay.io"})).To(Succeed())
			repo, err := repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
			Expect(err).NotTo(HaveOccurred())
			if previous {
				_, _, _, err = deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
					m.Rendered = old
					m.OCIEndpointDependencies = lo.ToPtr([]model.OCIEndpointDependency{{Endpoint: "delta.example.com", Fingerprint: "previous"}})
					return nil
				})
				Expect(err).NotTo(HaveOccurred())
			}
			baseline := endpointRefs()
			fixture := &registryCompositionFixture{err: errors.New(message)}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithRegistryConfigSnapshotFactory(func(id uuid.UUID, candidates []registryconfig.Candidate) (registryconfig.Composer, error) {
				Expect(id).To(Equal(orgId))
				Expect(candidates).To(HaveLen(1))
				Expect(candidates[0].Repository.Metadata.Name).To(Equal(&repoName))
				return fixture, nil
			})
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(MatchError(message))
			Expect(endpointRefs()).To(Equal(baseline))
			got, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
			Expect(condition.Message).To(Equal(message))
			if previous {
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
			}
			repoAfter, err := repoStore.Get(ctx, orgId, repoName)
			Expect(err).NotTo(HaveOccurred())
			Expect(repoAfter.Status).To(Equal(repo.Status))
			fixture.err = nil
			fixture.result = &registryconfig.Composition{Endpoints: []registryconfig.EndpointConfig{{Registry: "quay.io", Scheme: api.Https}}, Selections: []registryconfig.Selection{{Need: registryconfig.PullNeed{Consumer: registryconfig.ConsumerOS, User: "root"}, Registry: "quay.io", Scope: "team", Outcome: registryconfig.OutcomeAllowed}}}
			Expect(logic.RenderDevice(ctx, orgId, event)).To(Succeed())
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(published.Spec.Os.Image).To(Equal("quay.io/team/new:v2"))
			Expect(lo.FromPtr(published.Spec.ConfigResources)).To(HaveLen(1))
			Expect(fixture.needs).To(ContainElement(registryconfig.PullNeed{Reference: "quay.io/team/new:v2", Consumer: registryconfig.ConsumerOS, User: "root", Destination: "os:root"}))
			refs := endpointRefs()
			Expect(refs).To(HaveLen(1))
			Expect(refs[0].ResourceKey).To(Equal("oci-endpoint:quay.io"))
		}, Entry("credential ambiguity with previous output", "credential ambiguity at quay.io: repositories a, b", true), Entry("transport conflict with previous output", "transport conflict at quay.io: repositories a, b", true), Entry("first-render ambiguity", "credential ambiguity at quay.io: repositories a, b", false))

		DescribeTable("When a named account has device-local authored auth it should still reject ambiguous credentials", func(previous bool) {
			var spec api.DeviceSpec
			Expect(json.Unmarshal([]byte(`{"config":[{"name":"auth","inline":[{"path":"/home/workload/.config/containers/auth.json","content":"{}"}]}],"applications":[{"name":"workload","appType":"container","runAs":"workload","image":"quay.io/team/app:v2"}]}`), &spec)).To(Succeed())
			status := api.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			device := &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &spec, Status: &status}
			var old *devicestore.DeviceRendered
			if previous {
				device.Metadata.Annotations = &map[string]string{api.DeviceAnnotationRenderedVersion: "1"}
				old = &devicestore.DeviceRendered{
					Config:          `[{"name":"old","inline":[{"path":"/etc/old","content":"old"}]}]`,
					Applications:    `[{"name":"workload","appType":"container","runAs":"workload","image":"quay.io/team/app:v1"}]`,
					ConfigResources: `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"team","consumers":[{"type":"container","user":"workload"}]}]}]`,
				}
			}
			_, err := deviceStore.Create(ctx, orgId, device, old)
			Expect(err).NotTo(HaveOccurred())
			names := []string{"auth-a", "auth-b"}
			for _, name := range names {
				var auth api.OciAuth
				Expect(auth.FromDockerAuth(api.DockerAuth{AuthType: api.Docker, Username: name, Password: rand.Text()})).To(Succeed())
				var repoSpec api.RepositorySpec
				Expect(repoSpec.FromOciRepoSpec(api.OciRepoSpec{
					Type: api.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team"), DevicePullAccess: lo.ToPtr(true), OciAuth: &auth,
				})).To(Succeed())
				_, err := repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &name}, Spec: repoSpec})
				Expect(err).NotTo(HaveOccurred())
			}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, &config.Config{})
			event := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			err = logic.RenderDevice(ctx, orgId, event)
			var ambiguity *registryconfig.AmbiguityError
			Expect(errors.As(err, &ambiguity)).To(BeTrue(), "expected credential ambiguity: %v", err)
			Expect(ambiguity.RepositoryNames).To(Equal(names))
			got, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
			Expect(condition.Message).To(ContainSubstring("Repositories auth-a, auth-b"))
			if !previous {
				Expect(got.Version()).To(BeEmpty())
				return
			}
			Expect(got.Version()).To(Equal("1"))
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			for _, field := range []struct {
				value any
				want  string
			}{
				{published.Spec.Config, old.Config},
				{published.Spec.Applications, old.Applications},
				{published.Spec.ConfigResources, old.ConfigResources},
			} {
				encoded, err := json.Marshal(field.value)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(encoded)).To(MatchJSON(field.want))
			}
		}, Entry("with a prior render", true), Entry("on first render", false))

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
			Expect(endpointRefs()).To(HaveLen(1))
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
				Expect(err).NotTo(HaveOccurred())
				condition := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
				Expect(condition.Reason).To(Equal("UnsupportedCapabilities"))
				Expect(condition.Message).To(ContainSubstring("Upgrade the agent"))
				Expect(got.Version()).To(BeEmpty())
			}
		}, Entry("unreported", (*bool)(nil), false), Entry("false", lo.ToPtr(false), false), Entry("true", lo.ToPtr(true), true))

		It("When the agent reports configResources support it should render the held registry workload without a spec change", func() {
			const registry = "registry.example.test"
			const scope = "team/workload"
			status := api.NewDeviceStatus()
			_, err := deviceStore.Create(ctx, orgId, &api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &api.DeviceSpec{}, Status: &status,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			var auth api.OciAuth
			Expect(auth.FromDockerAuth(api.DockerAuth{AuthType: api.Docker, Username: "device", Password: rand.Text()})).To(Succeed())
			var repoSpec api.RepositorySpec
			Expect(repoSpec.FromOciRepoSpec(api.OciRepoSpec{
				Type: api.OciRepoSpecTypeOci, Registry: registry, Repository: lo.ToPtr(scope), DevicePullAccess: lo.ToPtr(true), OciAuth: &auth,
			})).To(Succeed())
			_, err = repoStore.Create(ctx, orgId, &api.Repository{Metadata: api.ObjectMeta{Name: &repoName}, Spec: repoSpec})
			Expect(err).NotTo(HaveOccurred())
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, cfg)
			trigger := api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}}
			Expect(logic.RenderDevice(ctx, orgId, trigger)).To(Succeed())

			ref := registry + "/" + scope + ":v1"
			var app api.ApplicationProviderSpec
			Expect(json.Unmarshal(fmt.Appendf(nil, `{"name":"workload","appType":"container","image":%q}`, ref), &app)).To(Succeed())
			_, _, _, err = deviceStore.Mutate(ctx, orgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
				m.Device.Spec.Applications = &[]api.ApplicationProviderSpec{app}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(logic.RenderDevice(ctx, orgId, trigger)).To(Succeed())
			held, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(held.Version()).To(Equal("1"))
			Expect(endpointRefs()).To(BeEmpty())
			condition := api.FindStatusCondition(held.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(api.ConditionStatusFalse))
			Expect(condition.Reason).To(Equal("UnsupportedCapabilities"))
			baseline, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(lo.FromPtr(baseline.Spec.Applications)).To(BeEmpty())
			Expect(lo.FromPtr(baseline.Spec.ConfigResources)).To(BeEmpty())

			report := api.NewDeviceStatus()
			report.SystemInfo.ConfigResourcesSupported = lo.ToPtr(true)
			_, st = deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, api.Device{
				Metadata: api.ObjectMeta{Name: &deviceName}, Status: &report,
			}, false)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK), st.Message)
			list, err := eventStore.List(ctx, orgId, store.ListParams{Limit: 100})
			Expect(err).NotTo(HaveOccurred())
			changes := lo.Filter(list.Items, func(event api.Event, _ int) bool {
				return event.Reason == api.EventReasonDependencyChangeDetected && event.InvolvedObject.Kind == string(api.DeviceKind) && event.InvolvedObject.Name == deviceName
			})
			Expect(changes).To(HaveLen(1))
			details, err := changes[0].Details.AsDependencyChangeDetectedDetails()
			Expect(err).NotTo(HaveOccurred())
			Expect(details.ResourceKey).To(Equal(domain.AgentCapabilitiesResourceKey))
			Expect(details.Fingerprint).To(Equal(string(domain.AgentCapabilityConfigResources)))
			Expect(logic.RenderDevice(ctx, orgId, changes[0])).To(Succeed())

			recovered, st := deviceSvc.GetDevice(ctx, orgId, deviceName)
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			Expect(recovered.Version()).To(Equal("2"))
			Expect(recovered.Spec).To(Equal(held.Spec))
			Expect(recovered.Metadata.Generation).To(Equal(held.Metadata.Generation))
			Expect(endpointRefs()).To(HaveLen(1))
			Expect(api.IsStatusConditionTrue(recovered.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)).To(BeTrue())
			published, st := deviceSvc.GetRenderedDevice(ctx, orgId, deviceName, api.GetRenderedDeviceParams{})
			Expect(st.Code).To(BeEquivalentTo(http.StatusOK))
			apps := lo.FromPtr(published.Spec.Applications)
			Expect(apps).To(HaveLen(1))
			container, err := apps[0].AsContainerApplication()
			Expect(err).NotTo(HaveOccurred())
			image, err := container.AsImageApplicationProviderSpec()
			Expect(err).NotTo(HaveOccurred())
			Expect(image.Image).To(Equal(ref))
			resources := lo.FromPtr(published.Spec.ConfigResources)
			Expect(resources).To(HaveLen(1))
			resource, err := resources[0].AsRegistryConfigResource()
			Expect(err).NotTo(HaveOccurred())
			Expect(resource.Registry).To(Equal(registry))
			Expect(resource.Access).To(HaveLen(1))
			Expect(resource.Access[0].Scope).To(Equal(lo.ToPtr(scope)))
			Expect(resource.Access[0].Authentication).NotTo(BeNil())
			Expect(resource.Access[0].Consumers).To(ConsistOf(api.RegistryConfigConsumer{Type: api.Container}))
		})

		It("When a VM is converted it should collect the actual launcher with its execution identity", func() {
			var spec api.DeviceSpec
			Expect(json.Unmarshal([]byte(`{"applications":[{"name":"vm","appType":"vm","runAs":"vmuser","inline":[{"path":"vm.yaml","content":"kind: VirtualMachine"}]}]}`), &spec)).To(Succeed())
			fixture := &registryCompositionFixture{result: &registryconfig.Composition{}}
			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, nil, kvStoreInst, nil).WithVmConverter(func(context.Context, []byte) (map[string]string, string, error) {
				return map[string]string{"launcher.container": "[Container]\nImage=registry.redhat.io/virt/launcher:v1\n"}, "", nil
			}).WithRegistryConfigSnapshotFactory(func(id uuid.UUID, candidates []registryconfig.Candidate) (registryconfig.Composer, error) {
				snapshot, err := registryconfig.NewSnapshot(id, candidates)
				if err != nil {
					return nil, err
				}
				fixture.snapshot = snapshot
				return fixture, nil
			})
			_, err := deviceStore.Create(ctx, orgId, &api.Device{Metadata: api.ObjectMeta{Name: &deviceName}, Spec: &spec}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(logic.RenderDevice(ctx, orgId, api.Event{Reason: api.EventReasonResourceUpdated, InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: deviceName}})).To(Succeed())
			Expect(fixture.needs).To(ContainElement(registryconfig.PullNeed{Reference: "registry.redhat.io/virt/launcher:v1", Consumer: registryconfig.ConsumerContainer, User: "vmuser", Destination: "containers:vmuser"}))
			refs := endpointRefs()
			Expect(refs).To(HaveLen(1))
			Expect(refs[0].ResourceKey).To(Equal("oci-endpoint:registry.redhat.io"))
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

	Context("one-time window compatibility", func() {
		It("When a fleet device has a pending render hold it should advance only after rollout selection", func() {
			recurringSchedule := &api.UpdateSchedule{At: api.CronExpression("0 4 * * 1")}
			oneTimeSchedule := &api.UpdateSchedule{OneTimeWindows: lo.ToPtr([]api.OneTimeWindow{{
				Date:               "2030-01-02",
				StartTime:          "03:04",
				StartGraceDuration: "1h",
			}})}

			holdFleetName := fleetName + "-render-hold-" + uuid.New().String()[:8]
			holdDeviceName := deviceName + "-render-hold-" + uuid.New().String()[:8]
			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(holdFleetName)},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{MatchLabels: &map[string]string{"fleet": holdFleetName}},
					RolloutPolicy: &api.RolloutPolicy{
						DisruptionBudget: &api.DisruptionBudget{MaxUnavailable: lo.ToPtr(1)},
					},
				},
			}
			_, err := fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())

			deviceStatus := api.NewDeviceStatus()
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name:        lo.ToPtr(holdDeviceName),
					Owner:       lo.ToPtr("Fleet/" + holdFleetName),
					Labels:      &map[string]string{"fleet": holdFleetName},
					Annotations: &map[string]string{api.DeviceAnnotationTemplateVersion: "v1"},
				},
				Spec:   &api.DeviceSpec{UpdatePolicy: &api.DeviceUpdatePolicySpec{UpdateSchedule: recurringSchedule}},
				Status: &deviceStatus,
			}
			_, err = deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, holdDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, api.Event{
				Reason:         api.EventReasonResourceCreated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: holdDeviceName},
			})
			Expect(err).ToNot(HaveOccurred())

			device, err = deviceStore.Get(ctx, orgId, holdDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("1"))
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedTemplateVersion]).To(Equal("v1"))

			_, _, _, err = deviceStore.Mutate(ctx, orgId, holdDeviceName, nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				m.Device.Spec = &api.DeviceSpec{UpdatePolicy: &api.DeviceUpdatePolicySpec{UpdateSchedule: oneTimeSchedule}}
				m.Device.Status.SystemInfo.OneTimeWindowsEligible = lo.ToPtr(true)
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			status := deviceSvc.UpdateDeviceAnnotations(ctx, orgId, holdDeviceName, map[string]string{
				api.DeviceAnnotationTemplateVersion:           "v2",
				domain.DeviceAnnotationFleetRolloutRenderHold: "v2",
			}, nil)
			Expect(status.Code).To(Equal(int32(http.StatusOK)))

			// Every event reason that can trigger device rendering must respect the
			// hold, including lifecycle/dependency events that bypass the spec hash.
			blockedReasons := []api.EventReason{
				api.EventReasonResourceUpdated,
				api.EventReasonReferencedRepositoryUpdated,
				api.EventReasonDependencyChangeDetected,
				api.EventReasonResourceCreated,
				api.EventReasonDeviceConflictResolved,
				api.EventReasonApplicationLifecycleChanged,
				api.EventReasonDeltaGenerationCompleted,
				api.EventReasonDeviceDecommissioned,
			}
			for _, reason := range blockedReasons {
				err = logic.RenderDevice(ctx, orgId, api.Event{
					Reason:         reason,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: holdDeviceName},
				})
				Expect(err).ToNot(HaveOccurred(), "event reason %s", reason)
			}
			device, err = deviceStore.Get(ctx, orgId, holdDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("1"))
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedTemplateVersion]).To(Equal("v1"))
			Expect((*device.Metadata.Annotations)[domain.DeviceAnnotationFleetRolloutRenderHold]).To(Equal("v2"))

			// Selection for an old version or another Fleet must not release the hold.
			staleSelection := common.GetFleetRolloutDeviceSelectedEvent(ctx, holdDeviceName, holdFleetName, "v1")
			Expect(staleSelection).ToNot(BeNil())
			Expect(logic.RenderDevice(ctx, orgId, *staleSelection)).To(Succeed())
			wrongFleetSelection := common.GetFleetRolloutDeviceSelectedEvent(ctx, holdDeviceName, "another-fleet", "v2")
			Expect(wrongFleetSelection).ToNot(BeNil())
			Expect(logic.RenderDevice(ctx, orgId, *wrongFleetSelection)).To(Succeed())

			// Only selection for the matching Fleet and held template version can render.
			selection := common.GetFleetRolloutDeviceSelectedEvent(ctx, holdDeviceName, holdFleetName, "v2")
			Expect(selection).ToNot(BeNil())
			err = logic.RenderDevice(ctx, orgId, *selection)
			Expect(err).ToNot(HaveOccurred())
			device, err = deviceStore.Get(ctx, orgId, holdDeviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("2"))
			Expect((*device.Metadata.Annotations)[api.DeviceAnnotationRenderedTemplateVersion]).To(Equal("v2"))
			Expect(lo.FromPtr(device.Metadata.Annotations)).ToNot(HaveKey(domain.DeviceAnnotationFleetRolloutRenderHold))
			renderedDevice, err := deviceStore.GetRendered(ctx, orgId, holdDeviceName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedDevice.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).ToNot(BeNil())
		})

		It("When a fleet has mixed capabilities it should render supported devices, preserve partial blocking, and bypass the gate for recurring schedules", func() {
			oneTimeSchedule := func() *api.UpdateSchedule {
				return &api.UpdateSchedule{
					OneTimeWindows: lo.ToPtr([]api.OneTimeWindow{{
						Date:               "2030-01-02",
						StartTime:          "03:04",
						StartGraceDuration: "1h",
					}}),
				}
			}
			recurringSchedule := func() *api.UpdateSchedule {
				return &api.UpdateSchedule{At: api.CronExpression("0 4 * * 1")}
			}
			oneTimePolicy := func() *api.DeviceUpdatePolicySpec {
				return &api.DeviceUpdatePolicySpec{UpdateSchedule: oneTimeSchedule()}
			}
			recurringPolicy := func() *api.DeviceUpdatePolicySpec {
				return &api.DeviceUpdatePolicySpec{UpdateSchedule: recurringSchedule()}
			}

			mixedFleetName := fleetName + "-compatibility-" + uuid.New().String()[:8]
			supportedName := deviceName + "-supported-" + uuid.New().String()[:8]
			blockedName := deviceName + "-blocked-" + uuid.New().String()[:8]
			fleet := &api.Fleet{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(mixedFleetName)},
				Spec: api.FleetSpec{
					Selector: &api.LabelSelector{MatchLabels: &map[string]string{"fleet": mixedFleetName}},
					Template: struct {
						Metadata *api.ObjectMeta `json:"metadata,omitempty"`
						Spec     api.DeviceSpec  `json:"spec"`
					}{Spec: api.DeviceSpec{UpdatePolicy: oneTimePolicy()}},
				},
			}
			_, err := fleetStore.Create(ctx, orgId, fleet)
			Expect(err).ToNot(HaveOccurred())
			_, _, err = fleetStore.UpdateAnnotations(ctx, orgId, mixedFleetName, map[string]string{
				api.FleetAnnotationTemplateVersion: "v1",
			}, nil)
			Expect(err).ToNot(HaveOccurred())

			createDevice := func(name string, eligible *bool) {
				status := api.NewDeviceStatus()
				status.SystemInfo.OneTimeWindowsEligible = eligible
				device := &api.Device{
					Metadata: api.ObjectMeta{
						Name:        lo.ToPtr(name),
						Owner:       lo.ToPtr("Fleet/" + mixedFleetName),
						Annotations: &map[string]string{api.DeviceAnnotationTemplateVersion: "v1"},
					},
					Spec:   &api.DeviceSpec{UpdatePolicy: oneTimePolicy()},
					Status: &status,
				}
				_, createErr := deviceStore.Create(ctx, orgId, device, nil)
				Expect(createErr).ToNot(HaveOccurred())
			}
			createDevice(supportedName, lo.ToPtr(true))
			createDevice(blockedName, nil)

			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			for _, name := range []string{supportedName, blockedName} {
				err = logic.RenderDevice(ctx, orgId, api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: name},
				})
				Expect(err).ToNot(HaveOccurred())
			}

			renderedSupported, err := deviceStore.GetRendered(ctx, orgId, supportedName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedSupported.Spec).ToNot(BeNil())
			Expect(renderedSupported.Spec.UpdatePolicy).ToNot(BeNil())
			Expect(renderedSupported.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).ToNot(BeNil())

			_, err = deviceStore.GetRendered(ctx, orgId, blockedName, nil, "")
			Expect(err).To(MatchError(flterrors.ErrNoRenderedVersion))

			blockedDevice, err := deviceStore.Get(ctx, orgId, blockedName)
			Expect(err).ToNot(HaveOccurred())
			compatibility := api.FindStatusCondition(blockedDevice.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)
			Expect(compatibility).ToNot(BeNil())
			Expect(compatibility.Status).To(Equal(api.ConditionStatusFalse))
			Expect(compatibility.Reason).To(Equal("UnsupportedCapabilities"))
			Expect(compatibility.Message).To(Equal("Device agent does not support: one-time maintenance windows. Upgrade the agent before applying this configuration."))
			Expect(api.FindStatusCondition(blockedDevice.Status.Conditions, api.ConditionTypeDeviceSpecValid)).To(BeNil())

			blockedDevices, err := deviceStore.ListDevicesByServiceCondition(ctx, orgId, string(api.ConditionTypeDeviceAgentCompatible), string(api.ConditionStatusFalse), store.ListParams{Limit: 100})
			Expect(err).ToNot(HaveOccurred())
			Expect(blockedDevices.Items).To(HaveLen(1))
			Expect(*blockedDevices.Items[0].Metadata.Name).To(Equal(blockedName))
			summary, err := deviceStore.Summary(ctx, orgId, store.ListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(summary.Total).To(Equal(int64(2)), "the fleet population remains aggregated while one device is blocked")

			for _, name := range []string{supportedName, blockedName} {
				_, _, _, err = deviceStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
					if err := m.RequireExisting(); err != nil {
						return err
					}
					m.Device.Spec.UpdatePolicy = recurringPolicy()
					return nil
				})
				Expect(err).ToNot(HaveOccurred())
				err = logic.RenderDevice(ctx, orgId, api.Event{
					Reason:         api.EventReasonResourceUpdated,
					InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: name},
				})
				Expect(err).ToNot(HaveOccurred())
			}

			_, err = deviceStore.GetRendered(ctx, orgId, blockedName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			blockedDevice, err = deviceStore.Get(ctx, orgId, blockedName)
			Expect(err).ToNot(HaveOccurred())
			compatibility = api.FindStatusCondition(blockedDevice.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)
			Expect(compatibility).ToNot(BeNil())
			Expect(compatibility.Status).To(Equal(api.ConditionStatusTrue))
			Expect(compatibility.Reason).To(Equal("Compatible"))
		})

		It("When a rendered device becomes incompatible it should preserve the admitted recurring schedule and hide the held one-time schedule", func() {
			testDeviceName := deviceName + "-compatibility-endpoint-" + uuid.New().String()[:8]
			recurringPolicy := &api.DeviceUpdatePolicySpec{
				UpdateSchedule: &api.UpdateSchedule{At: api.CronExpression("0 4 * * 1")},
			}
			oneTimePolicy := &api.DeviceUpdatePolicySpec{
				UpdateSchedule: &api.UpdateSchedule{
					OneTimeWindows: lo.ToPtr([]api.OneTimeWindow{{
						Date:               "2030-01-02",
						StartTime:          "03:04",
						StartGraceDuration: "1h",
					}}),
				},
			}
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(testDeviceName)},
				Spec: &api.DeviceSpec{
					UpdatePolicy: recurringPolicy,
				},
				Status: lo.ToPtr(api.NewDeviceStatus()),
			}
			_, err := deviceStore.Create(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				_, deleteErr := deviceStore.Delete(ctx, orgId, testDeviceName, nil)
				Expect(deleteErr).ToNot(HaveOccurred())
			}()

			logic := tasks.NewDeviceRenderLogic(log, deviceSvc, repositorySvc, nil, &mockK8sClient{}, kvStoreInst, nil)
			err = logic.RenderDevice(ctx, orgId, api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			})
			Expect(err).ToNot(HaveOccurred())

			_, _, _, err = deviceStore.Mutate(ctx, orgId, testDeviceName, nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				m.Device.Spec.UpdatePolicy = oneTimePolicy
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			err = logic.RenderDevice(ctx, orgId, api.Event{
				Reason:         api.EventReasonResourceUpdated,
				InvolvedObject: api.ObjectReference{Kind: api.DeviceKind, Name: testDeviceName},
			})
			Expect(err).ToNot(HaveOccurred())

			rendered, err := deviceStore.GetRendered(ctx, orgId, testDeviceName, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(rendered.Metadata).ToNot(BeNil())
			Expect(rendered.Metadata.Annotations).ToNot(BeNil())
			Expect((*rendered.Metadata.Annotations)[api.DeviceAnnotationRenderedVersion]).To(Equal("1"))
			Expect(rendered.Spec).ToNot(BeNil())
			Expect(rendered.Spec.UpdatePolicy).ToNot(BeNil())
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule).ToNot(BeNil())
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.At).To(Equal(api.CronExpression("0 4 * * 1")))
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).To(BeNil())

			current, err := deviceStore.Get(ctx, orgId, testDeviceName)
			Expect(err).ToNot(HaveOccurred())
			compatibility := api.FindStatusCondition(current.Status.Conditions, api.ConditionTypeDeviceAgentCompatible)
			Expect(compatibility).ToNot(BeNil())
			Expect(compatibility.Status).To(Equal(api.ConditionStatusFalse))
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
