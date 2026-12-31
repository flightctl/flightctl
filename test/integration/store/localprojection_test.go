package store_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/instance/localprojection"
	"github.com/flightctl/flightctl/internal/instance/projection"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func localProjectionDirtyKeys(ctx context.Context, db *gorm.DB, orgID uuid.UUID) []model.FederatedDeviceDirty {
	var keys []model.FederatedDeviceDirty
	Expect(db.WithContext(ctx).
		Where("org_id = ?", orgID).
		Order("fingerprint ASC").
		Find(&keys).Error).To(Succeed())
	return keys
}

var _ = Describe("Local device projection", func() {
	var (
		log            *logrus.Logger
		ctx            context.Context
		orgID          uuid.UUID
		cfg            *config.Config
		dbName         string
		db             *gorm.DB
		deviceStore    devicestore.Store
		federatedStore *store.FederatedDeviceStore
		worker         *localprojection.Worker
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())

		orgID = uuid.New()
		organizationStore := organizationstore.NewOrganizationStore(db)
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgID)).To(Succeed())

		deviceStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		federatedStore = store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
		ensureFederatedInventorySchema(ctx, db, cfg, log)
		worker, err = localprojection.NewWorker(
			localprojection.NewStore(db),
			federatedStore,
			localprojection.Config{},
			log.WithField("pkg", "local-projection"),
		)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("should project a local device and follow updates and deletion", func() {
		labels := map[string]string{"site": "lab", "version": "one"}
		device := testutil.ReturnTestDevice(orgID, "device-fingerprint", nil, nil, &labels)
		_, err := deviceStore.Create(ctx, orgID, &device, nil)
		Expect(err).NotTo(HaveOccurred())

		dirty := localProjectionDirtyKeys(ctx, db, orgID)
		Expect(dirty).To(HaveLen(1))
		Expect(dirty[0].Fingerprint).To(Equal("device-fingerprint"))
		Expect(dirty[0].Deleted).To(BeFalse())

		result, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))
		Expect(localProjectionDirtyKeys(ctx, db, orgID)).To(BeEmpty())

		projected, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(projected.Name).To(Equal("device-fingerprint"))
		Expect(projected.SourceInstance).To(Equal(projection.LocalInstance))
		Expect(projected.SourceOrg).To(Equal(orgID.String()))
		Expect(projected.IsLocal).To(BeTrue())
		Expect(projected.Labels).To(HaveKeyWithValue("site", "lab"))
		Expect(projected.Status).NotTo(BeNil())

		// An update changes the same projection and marks one dirty key.
		_, _, _, err = deviceStore.Mutate(ctx, orgID, "device-fingerprint", nil, func(mutation *devicestore.DeviceMutation) error {
			mutation.Device.Metadata.Labels = &map[string]string{"site": "lab", "version": "two"}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		dirty = localProjectionDirtyKeys(ctx, db, orgID)
		Expect(dirty).To(HaveLen(1))
		Expect(dirty[0].Deleted).To(BeFalse())

		result, err = worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))
		projected, err = federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(projected.Labels).To(HaveKeyWithValue("version", "two"))

		var count int64
		Expect(db.Model(&model.FederatedDevice{}).
			Where("org_id = ? AND fingerprint = ?", orgID, "device-fingerprint").
			Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(1)))

		deleted, err := deviceStore.Delete(ctx, orgID, "device-fingerprint", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(BeTrue())
		dirty = localProjectionDirtyKeys(ctx, db, orgID)
		Expect(dirty).To(HaveLen(1))
		Expect(dirty[0].Deleted).To(BeTrue())

		result, err = worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Deleted).To(Equal(1))
		_, err = federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).To(HaveOccurred())
		Expect(localProjectionDirtyKeys(ctx, db, orgID)).To(BeEmpty())
	})

	It("should repair a missed dirty key during reconciliation", func() {
		testutil.CreateTestDevice(ctx, deviceStore, orgID, "missed-device", nil, nil, nil)
		Expect(localProjectionDirtyKeys(ctx, db, orgID)).To(HaveLen(1))

		// Simulate a lost trigger: the device exists but its dirty key is gone.
		Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, "missed-device").
			Delete(&model.FederatedDeviceDirty{}).Error).To(Succeed())
		Expect(localProjectionDirtyKeys(ctx, db, orgID)).To(BeEmpty())

		reconcileResult, err := worker.Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(reconcileResult.MissingKeys).To(Equal(int64(1)))
		Expect(reconcileResult.Projection.Projected).To(Equal(1))

		projected, err := federatedStore.Get(ctx, orgID, "missed-device")
		Expect(err).NotTo(HaveOccurred())
		Expect(projected.IsLocal).To(BeTrue())
	})

	It("should remove an orphaned local projection during reconciliation", func() {
		testutil.CreateTestDevice(ctx, deviceStore, orgID, "orphan-device", nil, nil, nil)
		_, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = federatedStore.Get(ctx, orgID, "orphan-device")
		Expect(err).NotTo(HaveOccurred())

		// Delete the device and the delete key to simulate a missed trigger.
		deleted, err := deviceStore.Delete(ctx, orgID, "orphan-device", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(BeTrue())
		Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, "orphan-device").
			Delete(&model.FederatedDeviceDirty{}).Error).To(Succeed())

		reconcileResult, err := worker.Reconcile(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(reconcileResult.OrphanedKeys).To(Equal(int64(1)))
		Expect(reconcileResult.Projection.Deleted).To(Equal(1))
		_, err = federatedStore.Get(ctx, orgID, "orphan-device")
		Expect(err).To(HaveOccurred())
	})

	It("should keep one row per organization and fingerprint and distinct equal names", func() {
		now := time.Now().UTC()
		first := &model.FederatedDevice{
			OrgID: orgID, Fingerprint: "fingerprint-1", Name: "same-name",
			SourceInstance: "child-1", SourceOrg: "child-org",
			Labels: model.MakeJSONMap(map[string]string{"version": "one"}), LastReceivedAt: now,
		}
		Expect(federatedStore.Upsert(ctx, first)).To(Succeed())

		second := &model.FederatedDevice{
			OrgID: orgID, Fingerprint: "fingerprint-1", Name: "same-name",
			SourceInstance: "child-2", SourceOrg: "child-org",
			Labels: model.MakeJSONMap(map[string]string{"version": "two"}), LastReceivedAt: now,
		}
		Expect(federatedStore.Upsert(ctx, second)).To(Succeed())

		var count int64
		Expect(db.Model(&model.FederatedDevice{}).
			Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").
			Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(1)))
		merged, err := federatedStore.Get(ctx, orgID, "fingerprint-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(merged.SourceInstance).To(Equal("child-2"))
		Expect(merged.Labels).To(HaveKeyWithValue("version", "two"))

		other := &model.FederatedDevice{
			OrgID: orgID, Fingerprint: "fingerprint-2", Name: "same-name",
			SourceInstance: "child-3", SourceOrg: "child-org", LastReceivedAt: now,
		}
		Expect(federatedStore.Upsert(ctx, other)).To(Succeed())
		Expect(db.Model(&model.FederatedDevice{}).
			Where("org_id = ? AND name = ?", orgID, "same-name").
			Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(2)))
	})
})
