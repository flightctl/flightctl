package service_test

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/ingest"
	"github.com/flightctl/flightctl/internal/instance/reporter/reportertest"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ingestHarness struct {
	ingestor *ingest.Ingestor
	store    *store.FederatedDeviceStore
	events   eventstore.Store
	db       *gorm.DB
	cfg      *config.Config
	dbName   string
	log      *logrus.Logger
}

func newIngestHarness(t GinkgoTInterface, ctx context.Context, child ingest.Child) *ingestHarness {
	t.Helper()
	log := flightlog.InitLogs()
	cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "instance_ingest_", store.InitDB)
	Expect(err).NotTo(HaveOccurred())

	migrationDB, err := store.InitMigrationDB(cfg, log, store.WithoutMetricsServer())
	Expect(err).NotTo(HaveOccurred())
	Expect(store.NewFederatedDeviceStore(migrationDB, log.WithField("pkg", "federated-device-migration")).InitialMigration(ctx)).To(Succeed())
	testdb.CloseDB(migrationDB)

	federatedStore := store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
	eventsStore := eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
	orgStore := organizationstore.NewOrganizationStore(db)
	seenOrganizations := make(map[uuid.UUID]struct{})
	for _, grant := range child.Grants {
		orgID, err := uuid.Parse(grant.ParentOrganization)
		Expect(err).NotTo(HaveOccurred())
		if _, seen := seenOrganizations[orgID]; seen {
			continue
		}
		seenOrganizations[orgID] = struct{}{}
		Expect(testutilCreateOrganization(ctx, orgStore, orgID)).To(Succeed())
	}

	ingestor, err := ingest.NewIngestor(federatedStore, events.NewServiceHandler(eventsStore, nil, log), log.WithField("pkg", "instance-ingest"))
	Expect(err).NotTo(HaveOccurred())

	return &ingestHarness{
		ingestor: ingestor,
		store:    federatedStore,
		events:   eventsStore,
		db:       db,
		cfg:      cfg,
		dbName:   dbName,
		log:      log,
	}
}

func (h *ingestHarness) cleanup(ctx context.Context) {
	Expect(testdb.DeleteTestDB(ctx, h.log, h.cfg, h.db, h.dbName)).To(Succeed())
}

func (h *ingestHarness) device(ctx context.Context, orgID uuid.UUID, fingerprint string) *model.FederatedDevice {
	device, err := h.store.Find(ctx, orgID, fingerprint)
	Expect(err).NotTo(HaveOccurred())
	return device
}

func (h *ingestHarness) eventCount(ctx context.Context, orgID uuid.UUID) int {
	list, err := h.events.List(ctx, orgID, store.ListParams{})
	Expect(err).NotTo(HaveOccurred())
	return len(list.Items)
}

func testutilCreateOrganization(ctx context.Context, orgStore organizationstore.Store, orgID uuid.UUID) error {
	name := orgID.String()
	_, err := orgStore.Create(ctx, &model.Organization{
		ID:          orgID,
		ExternalID:  "external-" + name,
		DisplayName: "Test Organization " + name,
	})
	return err
}

func ingestProjection(orgID uuid.UUID, fingerprint string) *instancev1.DeviceProjection {
	return &instancev1.DeviceProjection{
		Fingerprint:    fingerprint,
		Name:           "device-" + fingerprint,
		SourceInstance: "child-1",
		SourceOrg:      orgID.String(),
		Labels:         map[string]string{"site": "factory-a"},
		StatusJson:     []byte(`{"summary":{"status":"Online"}}`),
		FleetRefJson:   []byte(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"child-1"}`),
		CatalogRefsJson: [][]byte{
			[]byte(`{"catalog":"default","item":"rhel-9-bootc","displayName":"RHEL 9"}`),
		},
		RepositoryRefsJson: [][]byte{
			[]byte(`{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}`),
		},
	}
}

var _ = Describe("Parent device ingestion", func() {
	var (
		ctx         context.Context
		childOrgID  uuid.UUID
		parentOrgID uuid.UUID
		child       ingest.Child
	)

	BeforeEach(func() {
		ctx = context.Background()
		Expect(integrationstack.EnsureRunning(ctx)).To(Succeed())
		childOrgID = uuid.New()
		parentOrgID = uuid.New()
		child = ingest.Child{
			InstanceID: "child-1",
			Approved:   true,
			Grants: []ingest.Grant{{
				ChildOrganization:  childOrgID.String(),
				ParentOrganization: parentOrgID.String(),
				GrantID:            "grant-1",
			}},
			Descendants: []ingest.Descendant{{
				InstanceID:    "grandchild-1",
				Organizations: []string{"grandchild-org"},
			}},
		}
	})

	It("commits valid items of a mixed report and records the refusal", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		valid := ingestProjection(childOrgID, "fingerprint-1")
		valid.Token = 101
		invalid := ingestProjection(childOrgID, "fingerprint-2")
		invalid.Token = 102
		invalid.StatusJson = []byte(`{"summary":{"status":"Online"},"password":"secret"}`)
		ack, err := harness.ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
			ReportId:     "report-mixed",
			Organization: childOrgID.String(),
			Devices:      []*instancev1.DeviceProjection{valid, invalid},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.GetResults()).To(HaveLen(2))
		Expect(ack.GetResults()[0].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_ACCEPTED))
		Expect(ack.GetResults()[0].GetToken()).To(Equal(int64(101)))
		Expect(ack.GetResults()[0].GetName()).To(Equal("device-fingerprint-1"))
		Expect(ack.GetResults()[1].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_REFUSED))
		Expect(ack.GetResults()[1].GetReason()).To(Equal(ingest.ReasonForbiddenField))
		Expect(ack.GetResults()[1].GetToken()).To(Equal(int64(102)))
		Expect(ack.GetResults()[1].GetName()).To(Equal("device-fingerprint-2"))

		Expect(harness.device(ctx, parentOrgID, "fingerprint-1")).NotTo(BeNil())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-2")).To(BeNil())
		Expect(harness.eventCount(ctx, parentOrgID)).To(Equal(1))
	})

	It("maps each child organization to its granted parent organization", func() {
		otherChildOrgID := uuid.New()
		otherParentOrgID := uuid.New()
		mappedChild := child
		mappedChild.Grants = append(mappedChild.Grants, ingest.Grant{
			ChildOrganization:  otherChildOrgID.String(),
			ParentOrganization: otherParentOrgID.String(),
			GrantID:            "grant-2",
		})
		harness := newIngestHarness(GinkgoT(), ctx, mappedChild)
		defer harness.cleanup(ctx)

		for _, item := range []struct {
			childOrgID  uuid.UUID
			parentOrgID uuid.UUID
			fingerprint string
		}{
			{childOrgID: childOrgID, parentOrgID: parentOrgID, fingerprint: "fingerprint-a"},
			{childOrgID: otherChildOrgID, parentOrgID: otherParentOrgID, fingerprint: "fingerprint-b"},
		} {
			ack, err := harness.ingestor.IngestReport(ctx, mappedChild, &instancev1.DeviceReport{
				Organization: item.childOrgID.String(),
				Devices:      []*instancev1.DeviceProjection{ingestProjection(item.childOrgID, item.fingerprint)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(ack.GetResults()[0].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_ACCEPTED))
			stored := harness.device(ctx, item.parentOrgID, item.fingerprint)
			Expect(stored).NotTo(BeNil())
			Expect(stored.SourceOrg).To(Equal(item.childOrgID.String()))
		}
		Expect(harness.device(ctx, parentOrgID, "fingerprint-b")).To(BeNil())
		Expect(harness.device(ctx, otherParentOrgID, "fingerprint-a")).To(BeNil())
	})

	It("is idempotent when a report is retried", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		report := &instancev1.DeviceReport{
			ReportId:     "report-1",
			Organization: childOrgID.String(),
			Devices:      []*instancev1.DeviceProjection{ingestProjection(childOrgID, "fingerprint-1")},
		}
		for attempt := 0; attempt < 2; attempt++ {
			ack, err := harness.ingestor.IngestReport(ctx, child, report)
			Expect(err).NotTo(HaveOccurred())
			Expect(ack.GetResults()[0].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_ACCEPTED))
		}
		Expect(harness.device(ctx, parentOrgID, "fingerprint-1")).NotTo(BeNil())
		list, err := harness.store.List(ctx, parentOrgID, store.FederatedDeviceListParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
	})

	It("stores forwarded devices with their original source", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		forwarded := ingestProjection(childOrgID, "fingerprint-forwarded")
		forwarded.SourceInstance = "grandchild-1"
		forwarded.SourceOrg = "grandchild-org"
		unknown := ingestProjection(childOrgID, "fingerprint-unknown")
		unknown.SourceInstance = "unknown-grandchild"
		unknown.SourceOrg = "grandchild-org"

		ack, err := harness.ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
			Organization: childOrgID.String(),
			Devices:      []*instancev1.DeviceProjection{forwarded, unknown},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.GetResults()[0].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_ACCEPTED))
		Expect(ack.GetResults()[1].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_REFUSED))
		Expect(ack.GetResults()[1].GetReason()).To(Equal(ingest.ReasonSourceInstanceNotAuthorized))

		stored := harness.device(ctx, parentOrgID, "fingerprint-forwarded")
		Expect(stored).NotTo(BeNil())
		Expect(stored.SourceInstance).To(Equal("grandchild-1"))
		Expect(stored.SourceOrg).To(Equal("grandchild-org"))
	})

	It("applies tombstones only to the named device", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		for _, fingerprint := range []string{"fingerprint-1", "fingerprint-2"} {
			_, err := harness.ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
				Organization: childOrgID.String(),
				Devices:      []*instancev1.DeviceProjection{ingestProjection(childOrgID, fingerprint)},
			})
			Expect(err).NotTo(HaveOccurred())
		}

		ack, err := harness.ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
			Organization: childOrgID.String(),
			Tombstones:   []*instancev1.DeviceTombstone{{Fingerprint: "fingerprint-1", Token: 201}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.GetResults()[0].GetStatus()).To(Equal(instancev1.ItemStatus_ITEM_STATUS_ACCEPTED))
		Expect(ack.GetResults()[0].GetDeleted()).To(BeTrue())
		Expect(ack.GetResults()[0].GetToken()).To(Equal(int64(201)))
		Expect(ack.GetResults()[0].GetName()).To(Equal("fingerprint-1"))
		Expect(harness.device(ctx, parentOrgID, "fingerprint-1")).To(BeNil())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-2")).NotTo(BeNil())
	})

	It("removes child and grant inventory in the background without touching local rows", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		otherOrgID := uuid.New()
		Expect(testutilCreateOrganization(ctx, organizationstore.NewOrganizationStore(harness.db), otherOrgID)).To(Succeed())
		seed := func(orgID uuid.UUID, fingerprint, sourceInstance, sourceOrg string, isLocal bool) {
			now := time.Now().UTC()
			Expect(harness.store.Upsert(ctx, &model.FederatedDevice{
				OrgID:          orgID,
				Fingerprint:    fingerprint,
				Name:           fingerprint,
				SourceInstance: sourceInstance,
				SourceOrg:      sourceOrg,
				IsLocal:        isLocal,
				Labels:         model.MakeJSONMap(map[string]string{}),
				LastReceivedAt: now,
			})).To(Succeed())
		}
		seed(parentOrgID, "fingerprint-child-a", "child-1", childOrgID.String(), false)
		seed(parentOrgID, "fingerprint-child-b", "child-1", otherOrgID.String(), false)
		seed(parentOrgID, "fingerprint-local", "parent-1", parentOrgID.String(), true)
		seed(parentOrgID, "fingerprint-other", "child-2", childOrgID.String(), false)

		Expect(harness.ingestor.RemoveGrant(ctx, parentOrgID, "child-1", childOrgID.String())).To(Succeed())
		Expect(harness.ingestor.ProcessRemovals(ctx)).To(Succeed())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-child-a")).To(BeNil())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-child-b")).NotTo(BeNil())

		Expect(harness.ingestor.RemoveChild(ctx, "child-1")).To(Succeed())
		Expect(harness.ingestor.ProcessRemovals(ctx)).To(Succeed())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-child-b")).To(BeNil())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-local")).NotTo(BeNil())
		Expect(harness.device(ctx, parentOrgID, "fingerprint-other")).NotTo(BeNil())
	})

	It("never writes to the local device table", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)

		deviceStore := newLocalDeviceStore(harness.db)
		device := newLocalDevice(parentOrgID, "local-device")
		Expect(deviceStore.Create(ctx, device)).To(Succeed())
		before := localDeviceCount(ctx, harness.db, parentOrgID)

		_, err := harness.ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
			Organization: childOrgID.String(),
			Devices:      []*instancev1.DeviceProjection{ingestProjection(childOrgID, "fingerprint-1")},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(localDeviceCount(ctx, harness.db, parentOrgID)).To(Equal(before))
	})

	It("reports devices from a real child reporter into the parent inventory", func() {
		harness := newIngestHarness(GinkgoT(), ctx, child)
		defer harness.cleanup(ctx)
		childStore, childDB := newInstanceStoreWithDB(GinkgoT(), ctx)

		var childMu sync.RWMutex
		reportingChild := child
		server := reportertest.NewServer(GinkgoT(),
			reportertest.WithGrants(&instancev1.Grant{
				ChildOrgId:  childOrgID.String(),
				ParentOrgId: parentOrgID.String(),
				GrantId:     "grant-1",
			}),
			reportertest.WithReportHandler(func(handlerCtx context.Context, reported reportertest.ReportContext, report *instancev1.DeviceReport) (*instancev1.ReportAck, error) {
				childMu.RLock()
				current := reportingChild
				childMu.RUnlock()
				current.InstanceID = reported.InstanceID
				return harness.ingestor.IngestReport(handlerCtx, current, report)
			}),
		)

		bootstrapCert, bootstrapKey := server.NewClientCertificate(GinkgoT(), "bootstrap:test")
		orgName := childOrgID.String()
		organization := &domain.Organization{Metadata: domain.ObjectMeta{Name: &orgName}}
		reporterUnderTest := newIntegrationReporter(GinkgoT(), childStore, "https://"+server.Addr(), server.CABundle(), bootstrapCert, bootstrapKey, 200*time.Millisecond, organization)
		identity, err := reporterUnderTest.EnsureIdentity(ctx)
		Expect(err).NotTo(HaveOccurred())

		childMu.Lock()
		reportingChild.InstanceID = identity.InstanceID.String()
		childMu.Unlock()

		now := time.Now().UTC()
		Expect(childDB.Create(&model.FederatedDevice{
			OrgID:          childOrgID,
			Fingerprint:    "fingerprint-1",
			Name:           "device-1",
			SourceInstance: identity.InstanceID.String(),
			SourceOrg:      childOrgID.String(),
			IsLocal:        true,
			Labels:         model.MakeJSONMap(map[string]string{"revision": "1"}),
			Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
			LastReceivedAt: now,
			CreatedAt:      now,
			UpdatedAt:      now,
		}).Error).To(Succeed())

		stop := startReporter(GinkgoT(), reporterUnderTest)
		defer stop()
		Eventually(func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond).Should(BeTrue())
		server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")

		var stored *model.FederatedDevice
		Eventually(func() bool {
			stored = harness.device(ctx, parentOrgID, "fingerprint-1")
			return stored != nil
		}, 10*time.Second, 20*time.Millisecond).Should(BeTrue())
		Expect(stored.SourceInstance).To(Equal(identity.InstanceID.String()))
		Expect(stored.SourceOrg).To(Equal(childOrgID.String()))
		Expect(stored.Labels["revision"]).To(Equal("1"))

		var childDevice model.FederatedDevice
		Expect(childDB.Where("org_id = ? AND fingerprint = ?", childOrgID, "fingerprint-1").Take(&childDevice).Error).To(Succeed())
		childDevice.Labels = model.MakeJSONMap(map[string]string{"revision": "2"})
		Expect(childDB.Save(&childDevice).Error).To(Succeed())
		Eventually(func() bool {
			current := harness.device(ctx, parentOrgID, "fingerprint-1")
			return current != nil && current.Labels["revision"] == "2"
		}, 10*time.Second, 20*time.Millisecond).Should(BeTrue())

		Expect(childDB.Delete(&childDevice).Error).To(Succeed())
		Eventually(func() bool {
			return harness.device(ctx, parentOrgID, "fingerprint-1") == nil
		}, 10*time.Second, 20*time.Millisecond).Should(BeTrue())
	})
})

func newLocalDeviceStore(db *gorm.DB) interface {
	Create(ctx context.Context, device *model.Device) error
} {
	return &localDeviceStore{db: db}
}

type localDeviceStore struct {
	db *gorm.DB
}

func (s *localDeviceStore) Create(ctx context.Context, device *model.Device) error {
	return s.db.WithContext(ctx).Omit(clause.Associations).Create(device).Error
}

func newLocalDevice(orgID uuid.UUID, name string) *model.Device {
	return &model.Device{
		OrgID: orgID,
		Name:  name,
	}
}

func localDeviceCount(ctx context.Context, db *gorm.DB, orgID uuid.UUID) int64 {
	var count int64
	Expect(db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ?", orgID).Count(&count).Error).To(Succeed())
	return count
}
