package store_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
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

var _ = Describe("Federated device removal", func() {
	var (
		log            *logrus.Logger
		ctx            context.Context
		orgID          uuid.UUID
		otherOrgID     uuid.UUID
		federatedStore *store.FederatedDeviceStore
		cfg            *config.Config
		dbName         string
		db             *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		federatedStore = store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
		organizationStore := organizationstore.NewOrganizationStore(db)
		ensureFederatedInventorySchema(ctx, db, cfg, log)

		orgID = uuid.New()
		otherOrgID = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgID)).To(Succeed())
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, otherOrgID)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	seed := func(orgID uuid.UUID, fingerprint, sourceInstance, sourceOrg string, isLocal bool) {
		now := time.Now().UTC()
		Expect(federatedStore.Upsert(ctx, &model.FederatedDevice{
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

	It("lists every organization that holds inventory for a source instance", func() {
		seed(orgID, "fingerprint-1", "child-1", "child-org-a", false)
		seed(otherOrgID, "fingerprint-2", "child-1", "child-org-b", false)
		seed(orgID, "fingerprint-3", "child-2", "child-org-a", false)

		orgIDs, err := federatedStore.ListOrganizationsBySourceInstance(ctx, "child-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(orgIDs).To(ConsistOf(orgID, otherOrgID))

		orgIDs, err = federatedStore.ListOrganizationsBySourceInstance(ctx, "missing")
		Expect(err).NotTo(HaveOccurred())
		Expect(orgIDs).To(BeEmpty())
	})

	It("deletes an instance inventory in bounded batches", func() {
		for index := 0; index < 5; index++ {
			seed(orgID, "fingerprint-"+string(rune('a'+index)), "child-1", "child-org-a", false)
		}
		seed(orgID, "fingerprint-local", "parent-1", "parent-org", true)
		seed(orgID, "fingerprint-other", "child-2", "child-org-a", false)

		deleted, err := federatedStore.DeleteByInstanceBatch(ctx, orgID, "child-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(Equal(int64(2)))
		deleted, err = federatedStore.DeleteByInstanceBatch(ctx, orgID, "child-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(Equal(int64(2)))
		deleted, err = federatedStore.DeleteByInstanceBatch(ctx, orgID, "child-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(Equal(int64(1)))
		deleted, err = federatedStore.DeleteByInstanceBatch(ctx, orgID, "child-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(BeZero())

		remaining, err := federatedStore.List(ctx, orgID, store.FederatedDeviceListParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining.Items).To(HaveLen(2))
	})

	It("deletes only the requested source organization for a grant", func() {
		seed(orgID, "fingerprint-1", "child-1", "child-org-a", false)
		seed(orgID, "fingerprint-2", "child-1", "child-org-b", false)
		seed(otherOrgID, "fingerprint-3", "child-1", "child-org-a", false)

		deleted, err := federatedStore.DeleteBySourceBatch(ctx, orgID, "child-1", "child-org-a", 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(Equal(int64(1)))

		remaining, err := federatedStore.List(ctx, orgID, store.FederatedDeviceListParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining.Items).To(HaveLen(1))
		Expect(remaining.Items[0].Fingerprint).To(Equal("fingerprint-2"))
		otherOrgRows, err := federatedStore.List(ctx, otherOrgID, store.FederatedDeviceListParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(otherOrgRows.Items).To(HaveLen(1))
	})
})
