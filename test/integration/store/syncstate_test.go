package store_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	syncstatestore "github.com/flightctl/flightctl/internal/store/syncstate"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var _ = Describe("SyncStateStore", func() {
	var (
		log               *logrus.Logger
		ctx               context.Context
		orgId             uuid.UUID
		syncStateStore    syncstatestore.Store
		organizationStore organizationstore.Store
		cfg               *config.Config
		dbName            string
		db                *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDBForTest)
		Expect(err).NotTo(HaveOccurred())
		syncStateStore = syncstatestore.NewSyncStateStore(db, log.WithField("pkg", "syncstate-store"))
		organizationStore = organizationstore.NewOrganizationStore(db)

		orgId = uuid.New()
		err = testutil.CreateTestOrganization(ctx, organizationStore, orgId)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	Context("When running initial migration", func() {
		It("should create the sync_state table without error", func() {
			Expect(syncStateStore).ToNot(BeNil())
		})
	})

	Context("When getting a non-existent sync state", func() {
		It("should return nil without error", func() {
			result, err := syncStateStore.Get(ctx, orgId, "git:nonexistent/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(BeNil())
		})
	})

	Context("When setting and getting a sync state", func() {
		It("should round-trip the full record", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         orgId,
				ResourceKey:   "git:my-repo/main",
				Fingerprint:   "abc123def456",
				LastCheckedAt: now,
				LastChangeAt:  &now,
			}
			err := syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, orgId, "git:my-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).ToNot(BeNil())
			Expect(result.OrgID).To(Equal(orgId))
			Expect(result.ResourceKey).To(Equal("git:my-repo/main"))
			Expect(result.Fingerprint).To(Equal("abc123def456"))
			Expect(result.LastCheckedAt.UTC()).To(BeTemporally("~", now, time.Millisecond))
			Expect(result.LastChangeAt).ToNot(BeNil())
			Expect(result.LastChangeAt.UTC()).To(BeTemporally("~", now, time.Millisecond))
		})
	})

	Context("When upserting a sync state", func() {
		It("should update the existing record", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         orgId,
				ResourceKey:   "git:my-repo/main",
				Fingerprint:   "abc123",
				LastCheckedAt: now,
			}
			err := syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			later := now.Add(5 * time.Minute)
			state.Fingerprint = "def456"
			state.LastCheckedAt = later
			state.LastChangeAt = &later
			err = syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, orgId, "git:my-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Fingerprint).To(Equal("def456"))
			Expect(result.LastCheckedAt.UTC()).To(BeTemporally("~", later, time.Millisecond))
		})
	})

	Context("When updating last_checked_at only", func() {
		It("should update the timestamp without changing fingerprint", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         orgId,
				ResourceKey:   "git:my-repo/main",
				Fingerprint:   "abc123",
				LastCheckedAt: now,
			}
			err := syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			later := now.Add(10 * time.Minute)
			err = syncStateStore.SetLastCheckedAt(ctx, orgId, "git:my-repo/main", later)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, orgId, "git:my-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Fingerprint).To(Equal("abc123"))
			Expect(result.LastCheckedAt.UTC()).To(BeTemporally("~", later, time.Millisecond))
		})
	})

	Context("When upserting with uuid.Nil org_id as sentinel org_id", func() {
		It("should update the existing record instead of failing on duplicate insert", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         uuid.Nil,
				ResourceKey:   "secret:prod/db-creds",
				Fingerprint:   "rv1000",
				LastCheckedAt: now,
			}
			err := syncStateStore.Set(ctx, uuid.Nil, state)
			Expect(err).ToNot(HaveOccurred())

			later := now.Add(5 * time.Minute)
			state.Fingerprint = "rv1001"
			state.LastCheckedAt = later
			state.LastChangeAt = &later
			err = syncStateStore.Set(ctx, uuid.Nil, state)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, uuid.Nil, "secret:prod/db-creds")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).ToNot(BeNil())
			Expect(result.Fingerprint).To(Equal("rv1001"))
			Expect(result.LastCheckedAt.UTC()).To(BeTemporally("~", later, time.Millisecond))
		})
	})

	Context("When setting and getting ProbeStatus and ProbeMessage", func() {
		It("should round-trip probe status fields", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         orgId,
				ResourceKey:   "git:probe-repo/main",
				Fingerprint:   "abc123",
				LastCheckedAt: now,
				ProbeStatus:   "ProbeFailed",
				ProbeMessage:  "connection refused",
			}
			err := syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, orgId, "git:probe-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).ToNot(BeNil())
			Expect(result.ProbeStatus).To(Equal("ProbeFailed"))
			Expect(result.ProbeMessage).To(Equal("connection refused"))
		})

		It("should persist ProbeStatus and ProbeMessage via BulkUpsert", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			states := []model.SyncState{
				{
					ResourceKey:   "git:bulk-repo/main",
					Fingerprint:   "aaa",
					LastCheckedAt: now,
					ProbeStatus:   "Synced",
					ProbeMessage:  "",
				},
				{
					ResourceKey:   "http:bulk-repo/config",
					Fingerprint:   "bbb",
					LastCheckedAt: now,
					ProbeStatus:   "ProbeFailed",
					ProbeMessage:  "timeout",
				},
			}
			err := syncStateStore.BulkUpsert(ctx, orgId, states)
			Expect(err).ToNot(HaveOccurred())

			r1, err := syncStateStore.Get(ctx, orgId, "git:bulk-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(r1.ProbeStatus).To(Equal("Synced"))

			r2, err := syncStateStore.Get(ctx, orgId, "http:bulk-repo/config")
			Expect(err).ToNot(HaveOccurred())
			Expect(r2.ProbeStatus).To(Equal("ProbeFailed"))
			Expect(r2.ProbeMessage).To(Equal("timeout"))
		})
	})

	Context("When bulk upserting failed probes", func() {
		It("should preserve the stored fingerprint and change time while updating failure status", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			changedAt := now.Add(-time.Hour)
			key := "git:failed-probe/main"
			Expect(syncStateStore.Set(ctx, orgId, &model.SyncState{
				ResourceKey: key, Fingerprint: "previous-sha", LastCheckedAt: now, LastChangeAt: &changedAt, ProbeStatus: "Synced",
			})).To(Succeed())
			later := now.Add(time.Minute)
			Expect(syncStateStore.BulkUpsert(ctx, orgId, []model.SyncState{{
				ResourceKey: key, Fingerprint: "stale-probe-sha", LastCheckedAt: later, LastChangeAt: &later,
				ProbeStatus: "ProbeFailed", ProbeMessage: "invalid CA bundle",
			}})).To(Succeed())
			state, err := syncStateStore.Get(ctx, orgId, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(state).ToNot(BeNil())
			Expect(state.Fingerprint).To(Equal("previous-sha"))
			Expect(state.LastChangeAt).ToNot(BeNil())
			Expect(state.LastChangeAt.UTC()).To(BeTemporally("~", changedAt, time.Millisecond))
			Expect(state.LastCheckedAt.UTC()).To(BeTemporally("~", later, time.Millisecond))
			Expect(state.ProbeStatus).To(Equal("ProbeFailed"))
			Expect(state.ProbeMessage).To(Equal("invalid CA bundle"))
		})

		It("should insert an initial failure without a known fingerprint or change time", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			key := "git:initial-failure/main"
			Expect(syncStateStore.BulkUpsert(ctx, orgId, []model.SyncState{{
				ResourceKey: key, LastCheckedAt: now, ProbeStatus: "ProbeFailed", ProbeMessage: "invalid CA bundle",
			}})).To(Succeed())
			state, err := syncStateStore.Get(ctx, orgId, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(state).ToNot(BeNil())
			Expect(state.Fingerprint).To(BeEmpty())
			Expect(state.LastChangeAt).To(BeNil())
			Expect(state.ProbeStatus).To(Equal("ProbeFailed"))
		})

		It("should recover unchanged probes and still update successful changed probes in a mixed batch", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			changedAt := now.Add(-time.Hour)
			failedKey := "git:mixed-failure/main"
			successKey := "git:mixed-success/main"
			for _, key := range []string{failedKey, successKey} {
				Expect(syncStateStore.Set(ctx, orgId, &model.SyncState{
					ResourceKey: key, Fingerprint: "previous-sha", LastCheckedAt: now, LastChangeAt: &changedAt, ProbeStatus: "Synced",
				})).To(Succeed())
			}
			later := now.Add(time.Minute)
			Expect(syncStateStore.BulkUpsert(ctx, orgId, []model.SyncState{
				{ResourceKey: failedKey, LastCheckedAt: later, ProbeStatus: "ProbeFailed", ProbeMessage: "invalid CA bundle"},
				{ResourceKey: successKey, Fingerprint: "updated-sha", LastCheckedAt: later, LastChangeAt: &later, ProbeStatus: "Synced"},
			})).To(Succeed())
			success, err := syncStateStore.Get(ctx, orgId, successKey)
			Expect(err).ToNot(HaveOccurred())
			Expect(success).ToNot(BeNil())
			Expect(success.Fingerprint).To(Equal("updated-sha"))
			Expect(success.LastChangeAt).ToNot(BeNil())
			Expect(success.LastChangeAt.UTC()).To(BeTemporally("~", later, time.Millisecond))
			recoveredAt := later.Add(time.Minute)
			Expect(syncStateStore.BulkUpdateLastCheckedAt(ctx, orgId, []string{failedKey}, recoveredAt)).To(Succeed())
			recovered, err := syncStateStore.Get(ctx, orgId, failedKey)
			Expect(err).ToNot(HaveOccurred())
			Expect(recovered).ToNot(BeNil())
			Expect(recovered.Fingerprint).To(Equal("previous-sha"))
			Expect(recovered.LastChangeAt).ToNot(BeNil())
			Expect(recovered.LastChangeAt.UTC()).To(BeTemporally("~", changedAt, time.Millisecond))
			Expect(recovered.LastCheckedAt.UTC()).To(BeTemporally("~", recoveredAt, time.Millisecond))
			Expect(recovered.ProbeStatus).To(Equal("Synced"))
			Expect(recovered.ProbeMessage).To(BeEmpty())
		})
	})

	Context("When querying with org isolation", func() {
		It("should not return records from a different org", func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			state := &model.SyncState{
				OrgID:         orgId,
				ResourceKey:   "git:my-repo/main",
				Fingerprint:   "abc123",
				LastCheckedAt: now,
			}
			err := syncStateStore.Set(ctx, orgId, state)
			Expect(err).ToNot(HaveOccurred())

			otherOrg := uuid.New()
			err = testutil.CreateTestOrganization(ctx, organizationStore, otherOrg)
			Expect(err).ToNot(HaveOccurred())

			result, err := syncStateStore.Get(ctx, otherOrg, "git:my-repo/main")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(BeNil())
		})
	})
})
