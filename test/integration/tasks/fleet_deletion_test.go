package tasks_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/store"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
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
)

var _ = Describe("Devices of a deleted fleet", func() {
	var (
		log         *logrus.Logger
		ctx         context.Context
		orgID       uuid.UUID
		deviceStore devicestore.Store
		fleetStore  fleetstore.Store
		tvStore     templateversionstore.Store
		eventStore  eventstore.Store
		deviceSvc   deviceservice.Service
		fleetSvc    fleetservice.Service
		tvSvc       templateversionservice.Service
		refSvc      dependencyrefservice.Service
	)
	site := map[string]string{"site": "a"}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		orgID = store.NullOrgId
		log = flightlog.InitLogs()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed()) })

		deviceStore = devicestore.NewDeviceStore(db, log)
		fleetStore = fleetstore.NewFleetStore(db, log)
		tvStore = templateversionstore.NewTemplateVersionStore(db, log)
		eventStore = eventstore.NewEventStore(db, log)
		producer := queues.NewMockQueueProducer(gomock.NewController(GinkgoT()))
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		kvStore, err := kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).NotTo(HaveOccurred())
		eventsSvc := events.NewServiceHandler(eventStore, worker_client.NewWorkerClient(producer, log), log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(deviceStore, nil, fleetStore, eventsSvc, kvStore, "", log)
		fleetSvc = fleetservice.NewServiceHandler(fleetStore, nil, eventsSvc, log)
		tvSvc = templateversionservice.NewServiceHandler(tvStore, kvStore, eventsSvc, log)
		refSvc = dependencyrefservice.NewServiceHandler(dependencyrefstore.NewDependencyRefStore(db, log), log)
	})

	createFleet := func(name string, selector map[string]string) *domain.OwnerRef {
		GinkgoHelper()
		testutil.CreateTestFleet(ctx, fleetStore, orgID, name, &selector, nil)
		fleet, err := fleetStore.Get(ctx, orgID, name)
		Expect(err).NotTo(HaveOccurred())
		return &domain.OwnerRef{Kind: domain.FleetKind, Name: name, UID: *fleet.Metadata.Uid}
	}
	deleteFleet := func(name string) {
		GinkgoHelper()
		Expect(fleetSvc.DeleteFleet(ctx, orgID, name, false).Code).To(BeEquivalentTo(200))
	}
	createDevice := func(name string, owner *domain.OwnerRef) {
		GinkgoHelper()
		device := testutil.ReturnTestDevice(orgID, name, nil, nil, &site)
		domain.SetOwner(&device.Metadata, owner)
		_, err := deviceStore.Create(ctx, orgID, &device, nil)
		Expect(err).NotTo(HaveOccurred())
	}
	ownerOf := func(name string) *domain.OwnerRef {
		GinkgoHelper()
		device, err := deviceStore.Get(ctx, orgID, name)
		Expect(err).NotTo(HaveOccurred())
		owner, err := domain.OwnerOf(&device.Metadata)
		Expect(err).NotTo(HaveOccurred())
		return owner
	}
	process := func(fleet string) {
		GinkgoHelper()
		event := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: fleet}}
		logic := tasks.NewFleetSelectorMatchingLogic(log, deviceSvc, fleetSvc, orgID, event)
		logic.SetItemsPerPage(2)
		Expect(logic.FleetSelectorUpdated(ctx)).To(Succeed())
	}
	ownerEvents := func(device string) int {
		GinkgoHelper()
		list, err := eventStore.List(ctx, orgID, store.ListParams{Limit: 1000})
		Expect(err).NotTo(HaveOccurred())
		return lo.CountBy(list.Items, func(event domain.Event) bool {
			if event.InvolvedObject.Name != device || event.Reason != domain.EventReasonResourceUpdated || event.Details == nil {
				return false
			}
			details, err := event.Details.AsResourceUpdatedDetails()
			return err == nil && lo.Contains(details.UpdatedFields, domain.Owner)
		})
	}

	It("When a fleet is deleted its devices should keep only its name until they are processed", func() {
		createDevice("dev", createFleet("f", site))
		deleteFleet("f")
		Expect(ownerOf("dev")).To(Equal(&domain.OwnerRef{Kind: domain.FleetKind, Name: "f"}))
	})

	DescribeTable("When the deletion is processed it should assign the devices to another matching fleet or to none",
		func(others []string, want func(fleets map[string]*domain.OwnerRef) *domain.OwnerRef, events int) {
			deleted := createFleet("f", site)
			for _, name := range []string{"dev-1", "dev-2", "dev-3"} {
				createDevice(name, deleted)
			}
			fleets := map[string]*domain.OwnerRef{}
			for _, name := range others {
				fleets[name] = createFleet(name, site)
			}
			deleteFleet("f")
			process("f")
			for _, name := range []string{"dev-1", "dev-2", "dev-3"} {
				Expect(ownerOf(name)).To(Equal(want(fleets)))
				Expect(ownerEvents(name)).To(Equal(events))
			}
		},
		Entry("no other fleet", nil, func(map[string]*domain.OwnerRef) *domain.OwnerRef { return nil }, 1),
		Entry("one other fleet", []string{"other"}, func(fleets map[string]*domain.OwnerRef) *domain.OwnerRef { return fleets["other"] }, 1),
		Entry("several other fleets", []string{"other", "third"},
			func(map[string]*domain.OwnerRef) *domain.OwnerRef {
				return &domain.OwnerRef{Kind: domain.FleetKind, Name: "f"}
			}, 0),
	)

	It("When the fleet is created again before the deletion is processed its rollout should reach all devices", func() {
		deleted := createFleet("f", site)
		names := []string{"dev-1", "dev-2", "dev-3"}
		for _, name := range names {
			createDevice(name, deleted)
		}
		deleteFleet("f")
		created := createFleet("f", site)
		Expect(created.UID).NotTo(Equal(deleted.UID))
		Expect(testutil.CreateTestTemplateVersion(ctx, tvStore, orgID, "f", "1.0.0", &domain.TemplateVersionStatus{Os: &domain.DeviceOsSpec{Image: "os:new"}})).To(Succeed())

		process("f")
		for _, name := range names {
			Expect(ownerOf(name)).To(Equal(created))
			Expect(ownerEvents(name)).To(Equal(1))
		}
		process("f")
		for _, name := range names {
			Expect(ownerEvents(name)).To(Equal(1), "the second message changes nothing")
		}

		rollout := tasks.NewFleetRolloutsLogic(log, fleetSvc, tvSvc, deviceSvc, refSvc, orgID,
			domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "f"}})
		rollout.SetItemsPerPage(2)
		Expect(rollout.RolloutFleet(ctx)).To(Succeed())
		for _, name := range names {
			device, err := deviceStore.Get(ctx, orgID, name)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Spec.Os.Image).To(Equal("os:new"))
		}
	})

	It("When the fleet is created again with another selector it should remove the owner", func() {
		createDevice("dev", createFleet("f", site))
		deleteFleet("f")
		createFleet("f", map[string]string{"site": "b"})
		process("f")
		Expect(ownerOf("dev")).To(BeNil())
		Expect(ownerEvents("dev")).To(Equal(1))
	})

	DescribeTable("When the fleet is deleted while a device is assigned to it",
		func(createAgain bool) {
			createFleet("f", site)
			createDevice("dev", nil)
			var once bool
			deviceStore.SetIntegrationTestCreateOrUpdateCallback(func() {
				if once {
					return
				}
				once = true
				deleteFleet("f")
				if createAgain {
					createFleet("f", site)
				}
			})
			process("f")
			deviceStore.SetIntegrationTestCreateOrUpdateCallback(func() {})
			Expect(once).To(BeTrue())
			if !createAgain {
				Expect(ownerOf("dev")).To(BeNil())
				return
			}
			fleet, err := fleetStore.Get(ctx, orgID, "f")
			Expect(err).NotTo(HaveOccurred())
			Expect(ownerOf("dev")).To(Equal(&domain.OwnerRef{Kind: domain.FleetKind, Name: "f", UID: *fleet.Metadata.Uid}))
		},
		Entry("it should leave the device without owner", false),
		Entry("and created again it should assign the device to the new fleet", true),
	)

	It("When the fleet is deleted during another change of a device it should repeat the change", func() {
		createDevice("dev", createFleet("f", site))
		attempts := 0
		_, _, _, err := deviceStore.Mutate(ctx, orgID, "dev", nil, func(m *devicestore.DeviceMutation) error {
			if attempts++; attempts == 1 {
				deleteFleet("f")
			}
			m.Device.Metadata.Annotations = &map[string]string{"changed": "yes"}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(attempts).To(Equal(2))
		device, err := deviceStore.Get(ctx, orgID, "dev")
		Expect(err).NotTo(HaveOccurred())
		Expect(*device.Metadata.Annotations).To(HaveKeyWithValue("changed", "yes"))
		Expect(ownerOf("dev")).To(Equal(&domain.OwnerRef{Kind: domain.FleetKind, Name: "f"}))
	})
})
