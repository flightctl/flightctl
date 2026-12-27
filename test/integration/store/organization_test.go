package store_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/store/selector"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

type organizationCreatedPublisherFunc func(context.Context, uuid.UUID) error

func (f organizationCreatedPublisherFunc) PublishOrganizationCreated(ctx context.Context, id uuid.UUID) error {
	return f(ctx, id)
}

var _ = Describe("OrganizationStore Integration Tests", func() {
	var (
		log               *logrus.Logger
		ctx               context.Context
		organizationStore organizationstore.Store
		catalogStore      catalogstore.Store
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
		organizationStore = organizationstore.NewOrganizationStore(db)
		catalogStore = catalogstore.NewCatalogStore(db, log.WithField("pkg", "catalog-store"))
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	Context("Organization Store", func() {
		It("Should create a default organization during initial migration", func() {
			orgs, err := organizationStore.List(ctx, store.ListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(orgs).To(HaveLen(1))
			Expect(orgs[0].ID).To(Equal(store.NullOrgId))
			Expect(orgs[0].ExternalID).To(Equal(org.DefaultExternalID))
			Expect(orgs[0].DisplayName).To(Equal("Default"))
		})

		It("When initial migration runs, it should seed the default catalog for the default organization", func() {
			catalog, err := catalogStore.Get(ctx, store.NullOrgId, domain.DefaultCatalogName)
			Expect(err).ToNot(HaveOccurred())
			Expect(catalog).ToNot(BeNil())
			Expect(*catalog.Metadata.Name).To(Equal(domain.DefaultCatalogName))
			Expect(*catalog.Spec.DisplayName).To(Equal(domain.DefaultCatalogDisplayName))
		})

		It("When initial migration runs again, it should not duplicate the default catalog", func() {
			err := organizationStore.InitialMigration(ctx)
			Expect(err).ToNot(HaveOccurred())

			catalogs, err := catalogStore.List(ctx, store.NullOrgId, store.ListParams{})
			Expect(err).ToNot(HaveOccurred())
			defaultCatalogs := 0
			for _, c := range catalogs.Items {
				if *c.Metadata.Name == domain.DefaultCatalogName {
					defaultCatalogs++
				}
			}
			Expect(defaultCatalogs).To(Equal(1), "Default catalog should not be duplicated on repeated InitialMigration")
		})

		It("Should create a new organization with provided ID", func() {
			orgID := uuid.New()
			externalID := "test-external-id"
			displayName := "Test Organization"

			org := &model.Organization{
				ID:          orgID,
				DisplayName: displayName,
				ExternalID:  externalID,
			}

			createdOrg, err := organizationStore.Create(ctx, org)
			Expect(err).ToNot(HaveOccurred())
			Expect(createdOrg).ToNot(BeNil())
			Expect(createdOrg.ID).To(Equal(orgID))
			Expect(createdOrg.DisplayName).To(Equal(displayName))
			Expect(createdOrg.ExternalID).To(Equal(externalID))
			Expect(createdOrg.CreatedAt).ToNot(BeZero())
			Expect(createdOrg.UpdatedAt).ToNot(BeZero())
		})

		It("Should generate UUID when not provided", func() {
			displayName := "Auto UUID Test Org"
			externalID := "auto-uuid-test"
			org := &model.Organization{
				DisplayName: displayName,
				ExternalID:  externalID,
			}

			createdOrg, err := organizationStore.Create(ctx, org)
			Expect(err).ToNot(HaveOccurred())
			Expect(createdOrg).ToNot(BeNil())
			Expect(createdOrg.ID).ToNot(Equal(uuid.Nil))
			Expect(createdOrg.DisplayName).To(Equal(displayName))
			Expect(createdOrg.ExternalID).To(Equal(externalID))
		})

		It("Should list all organizations", func() {
			externalID1 := "org-1"
			externalID2 := "org-2"
			org1 := &model.Organization{
				ID:          uuid.New(),
				DisplayName: "Organization 1",
				ExternalID:  externalID1,
			}
			org2 := &model.Organization{
				ID:          uuid.New(),
				DisplayName: "Organization 2",
				ExternalID:  externalID2,
			}

			_, err := organizationStore.Create(ctx, org1)
			Expect(err).ToNot(HaveOccurred())

			_, err = organizationStore.Create(ctx, org2)
			Expect(err).ToNot(HaveOccurred())

			orgs, err := organizationStore.List(ctx, store.ListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(orgs).To(HaveLen(3))

			// Ensure the non-default orgs exist as expected
			orgMap := make(map[string]*model.Organization)
			for _, org := range orgs {
				if org.ExternalID != "" {
					orgMap[org.ExternalID] = org
				}
			}

			Expect(orgMap).To(HaveKey("org-1"))
			Expect(orgMap).To(HaveKey("org-2"))
			Expect(orgMap["org-1"].DisplayName).To(Equal("Organization 1"))
			Expect(orgMap["org-2"].DisplayName).To(Equal("Organization 2"))
		})

		It("Should error with empty DisplayName", func() {
			externalID := "no-display-name"
			org := &model.Organization{
				ID:         uuid.New(),
				ExternalID: externalID,
				// DisplayName is intentionally left empty
			}

			createdOrg, err := organizationStore.Create(ctx, org)

			Expect(err).To(HaveOccurred())
			Expect(createdOrg).To(BeNil())
		})

		It("Should support field selector", func() {

			u1 := uuid.MustParse("00000000-0000-0000-0000-000000000011")
			u2 := uuid.MustParse("00000000-0000-0000-0000-000000000022")
			u3 := uuid.MustParse("00000000-0000-0000-0000-000000000033")
			u4 := uuid.MustParse("00000000-0000-0000-0000-000000000044")

			// Insert four orgs
			_, err := organizationStore.Create(ctx, &model.Organization{ID: u1, DisplayName: "Org-11", ExternalID: "ext-11"})
			Expect(err).ToNot(HaveOccurred())
			_, err = organizationStore.Create(ctx, &model.Organization{ID: u2, DisplayName: "Org-22", ExternalID: "ext-22"})
			Expect(err).ToNot(HaveOccurred())
			_, err = organizationStore.Create(ctx, &model.Organization{ID: u3, DisplayName: "Org-33", ExternalID: "ext-33"})
			Expect(err).ToNot(HaveOccurred())
			_, err = organizationStore.Create(ctx, &model.Organization{ID: u4, DisplayName: "Org-44", ExternalID: "ext-44"})
			Expect(err).ToNot(HaveOccurred())

			// Filter to a subset: u2, u3, u4 (3 items)
			fs, err := selector.NewFieldSelector("metadata.name in (\"" + u2.String() + "\",\"" + u3.String() + "\",\"" + u4.String() + "\")")
			Expect(err).ToNot(HaveOccurred())

			// List should return all matching items (no pagination)
			list, err := organizationStore.List(ctx, store.ListParams{FieldSelector: fs})
			Expect(err).ToNot(HaveOccurred())
			Expect(len(list)).To(Equal(3))

			// Verify all expected orgs are present
			orgIDs := make(map[uuid.UUID]bool)
			for _, org := range list {
				orgIDs[org.ID] = true
			}
			Expect(orgIDs).To(HaveKey(u2))
			Expect(orgIDs).To(HaveKey(u3))
			Expect(orgIDs).To(HaveKey(u4))
			Expect(orgIDs).ToNot(HaveKey(u1))
		})

		It("Should upsert organizations with ON CONFLICT DO NOTHING and return existing rows", func() {
			// First call: insert new orgs via UpsertMany
			orgsToUpsert := []*model.Organization{
				{DisplayName: "Upsert Org 1", ExternalID: "upsert-ext-1"},
				{DisplayName: "Upsert Org 2", ExternalID: "upsert-ext-2"},
			}
			result, err := organizationStore.UpsertMany(ctx, orgsToUpsert)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Organizations).To(HaveLen(2))
			byExternalID := make(map[string]*model.Organization)
			for _, o := range result.Organizations {
				byExternalID[o.ExternalID] = o
			}
			Expect(byExternalID).To(HaveKey("upsert-ext-1"))
			Expect(byExternalID).To(HaveKey("upsert-ext-2"))
			Expect(byExternalID["upsert-ext-1"].ID).ToNot(Equal(uuid.Nil))
			Expect(byExternalID["upsert-ext-1"].DisplayName).To(Equal("Upsert Org 1"))
			Expect(byExternalID["upsert-ext-2"].DisplayName).To(Equal("Upsert Org 2"))
			Expect(result.InsertedIDs).To(ConsistOf(byExternalID["upsert-ext-1"].ID, byExternalID["upsert-ext-2"].ID))

			// Second call: same external IDs (conflict). ON CONFLICT DO NOTHING must succeed without SQL error.
			// Returns existing rows from DB, not the new payload.
			orgsAgain := []*model.Organization{
				{DisplayName: "Different Name 1", ExternalID: "upsert-ext-1"},
				{DisplayName: "Different Name 2", ExternalID: "upsert-ext-2"},
			}
			resultAgain, err := organizationStore.UpsertMany(ctx, orgsAgain)
			Expect(err).ToNot(HaveOccurred(), "UpsertMany on conflict must not error (EDM-3438)")
			Expect(resultAgain.Organizations).To(HaveLen(2))
			Expect(resultAgain.InsertedIDs).To(BeEmpty())
			byExternalIDAgain := make(map[string]*model.Organization)
			for _, o := range resultAgain.Organizations {
				byExternalIDAgain[o.ExternalID] = o
			}
			// Still the original display names (DO NOTHING = no update)
			Expect(byExternalIDAgain["upsert-ext-1"].DisplayName).To(Equal("Upsert Org 1"))
			Expect(byExternalIDAgain["upsert-ext-1"].ExternalID).To(Equal("upsert-ext-1"))
			Expect(byExternalIDAgain["upsert-ext-2"].DisplayName).To(Equal("Upsert Org 2"))
			Expect(byExternalIDAgain["upsert-ext-2"].ExternalID).To(Equal("upsert-ext-2"))
			// Same IDs as first result
			Expect(byExternalIDAgain["upsert-ext-1"].ID).To(Equal(byExternalID["upsert-ext-1"].ID))
			Expect(byExternalIDAgain["upsert-ext-2"].ID).To(Equal(byExternalID["upsert-ext-2"].ID))
		})

		It("When an upsert mixes new and existing external IDs it should identify only the inserted row", func() {
			existing, err := organizationStore.Create(ctx, &model.Organization{ExternalID: "existing", DisplayName: "Existing"})
			Expect(err).NotTo(HaveOccurred())
			newID := uuid.New()
			createdAt := time.Now().Add(-time.Hour).Truncate(time.Second)
			result, err := organizationStore.UpsertMany(ctx, []*model.Organization{
				{ExternalID: existing.ExternalID, DisplayName: "Different"},
				{ID: newID, ExternalID: "new", DisplayName: "New", CreatedAt: createdAt},
				{ExternalID: "new", DisplayName: "Duplicate"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.InsertedIDs).To(Equal([]uuid.UUID{newID}))
			Expect(result.Organizations).To(HaveLen(2))
			for _, row := range result.Organizations {
				switch row.ID {
				case existing.ID:
					Expect(row.DisplayName).To(Equal(existing.DisplayName))
					Expect(row.UpdatedAt).To(BeTemporally("~", existing.UpdatedAt, time.Millisecond))
				case newID:
					Expect(row.DisplayName).To(Equal("New"))
					Expect(row.CreatedAt).To(BeTemporally("==", createdAt))
					Expect(row.UpdatedAt).To(BeTemporally(">", createdAt))
				default:
					Fail("batch resolved an unexpected organization")
				}
			}
		})

		It("When concurrent upserts share an external ID it should identify one committed insert", func() {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			type outcome struct {
				result organizationstore.UpsertManyResult
				err    error
			}
			results := make(chan outcome, 2)
			start := make(chan struct{})
			for range 2 {
				go func() {
					<-start
					result, err := organizationStore.UpsertMany(ctx, []*model.Organization{{ExternalID: "race", DisplayName: "Race"}})
					results <- outcome{result: result, err: err}
				}()
			}
			close(start)
			var first, second outcome
			Eventually(results).Should(Receive(&first))
			Eventually(results).Should(Receive(&second))
			Expect(first.err).NotTo(HaveOccurred())
			Expect(second.err).NotTo(HaveOccurred())
			Expect(first.result.Organizations).To(HaveLen(1))
			Expect(second.result.Organizations).To(HaveLen(1))
			winner := first.result.Organizations[0].ID
			Expect(second.result.Organizations[0].ID).To(Equal(winner))
			Expect(append(first.result.InsertedIDs, second.result.InsertedIDs...)).To(Equal([]uuid.UUID{winner}))
			row, err := organizationStore.GetByID(ctx, winner)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.ExternalID).To(Equal("race"))
		})

		It("When the service publishes an insert it should already be visible on another connection", func() {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			Expect(db.WithContext(ctx).Connection(func(observer *gorm.DB) error {
				observed := organizationstore.NewOrganizationStore(observer)
				var notifications []uuid.UUID
				publisher := organizationCreatedPublisherFunc(func(ctx context.Context, id uuid.UUID) error {
					row, err := observed.GetByID(ctx, id)
					Expect(err).NotTo(HaveOccurred())
					Expect(row.ExternalID).To(Equal("visible-on-publish"))
					notifications = append(notifications, id)
					return nil
				})
				svc := organizationservice.NewServiceHandler(organizationStore, organizationservice.WithOrganizationCreatedPublisher(publisher, log))
				input := &model.Organization{ExternalID: "visible-on-publish", DisplayName: "Visible"}
				rows, err := svc.UpsertMany(ctx, []*model.Organization{input})
				Expect(err).NotTo(HaveOccurred())
				Expect(rows).To(HaveLen(1))
				Expect(notifications).To(Equal([]uuid.UUID{rows[0].ID}))
				return nil
			})).To(Succeed())
		})

		It("When an upsert batch fails it should leave no inserted identities or rows", func() {
			id := uuid.New()
			result, err := organizationStore.UpsertMany(ctx, []*model.Organization{
				{ID: id, ExternalID: "batch-first", DisplayName: "First"},
				{ID: id, ExternalID: "batch-second", DisplayName: "Second"},
			})
			Expect(err).To(HaveOccurred())
			Expect(result.Organizations).To(BeEmpty())
			Expect(result.InsertedIDs).To(BeEmpty())
			rows, err := organizationStore.ListByExternalIDs(ctx, []string{"batch-first", "batch-second"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rows).To(BeEmpty())
		})

		It("Should prevent race condition when creating default organization on empty table (EDM-2751)", func() {
			// Create a fresh database with organizations table but NO default organization
			freshCtx := testutil.StartSpecTracerForGinkgo(suiteCtx)
			freshLog := flightlog.InitLogs()

			// Create an empty test database (no template, no migrations)
			freshCfg, freshDbName, freshGormDb, err := testdb.CreateEmptyTestDB(freshCtx, freshLog, "test_org_race_", store.InitDBForTest)
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				Expect(testdb.DeleteTestDB(freshCtx, freshLog, freshCfg, freshGormDb, freshDbName)).To(Succeed())
			}()

			// Manually create the organizations table structure WITHOUT running InitialMigration
			db := freshGormDb.WithContext(freshCtx)
			err = db.AutoMigrate(&model.Organization{})
			Expect(err).ToNot(HaveOccurred())

			// Create the external_id unique index
			err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS org_external_id_idx
			               ON organizations (external_id) WHERE external_id <> ''`).Error
			Expect(err).ToNot(HaveOccurred())

			// Verify table is empty
			var count int64
			err = db.Model(&model.Organization{}).Count(&count).Error
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(int64(0)), "Organizations table should start empty")

			// Now run InitialMigration concurrently from multiple goroutines
			// This is the ACTUAL race condition scenario from EDM-2751
			const numConcurrentCalls = 10
			errChan := make(chan error, numConcurrentCalls)
			start := make(chan struct{})

			orgStore := organizationstore.NewOrganizationStore(freshGormDb)
			for i := 0; i < numConcurrentCalls; i++ {
				go func() {
					<-start
					errChan <- orgStore.InitialMigration(freshCtx)
				}()
			}
			close(start)

			// Collect all errors
			errors := make([]error, 0, numConcurrentCalls)
			for i := 0; i < numConcurrentCalls; i++ {
				err := <-errChan
				if err != nil {
					errors = append(errors, err)
				}
			}

			// Verify no errors occurred (WITHOUT the fix, this would fail with duplicate key errors)
			Expect(errors).To(BeEmpty(), "Race condition should be prevented by ON CONFLICT DO NOTHING")

			// Verify exactly one default organization was created
			var orgs []*model.Organization
			err = freshGormDb.Find(&orgs).Error
			Expect(err).ToNot(HaveOccurred())
			Expect(orgs).To(HaveLen(1), "Exactly one default organization should exist")
			Expect(orgs[0].ID).To(Equal(store.NullOrgId))
			Expect(orgs[0].ExternalID).To(Equal(org.DefaultExternalID))
			Expect(orgs[0].DisplayName).To(Equal("Default"))
		})

		It("When existing rows claim a default organization key, it should reject mismatched mappings", func() {
			freshCtx := testutil.StartSpecTracerForGinkgo(suiteCtx)
			freshLog := flightlog.InitLogs()
			freshCfg, freshDbName, freshGormDb, err := testdb.CreateEmptyTestDB(freshCtx, freshLog, "test_org_mapping_", store.InitDBForTest)
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				Expect(testdb.DeleteTestDB(freshCtx, freshLog, freshCfg, freshGormDb, freshDbName)).To(Succeed())
			}()

			db := freshGormDb.WithContext(freshCtx)
			Expect(db.AutoMigrate(&model.Organization{})).To(Succeed())
			Expect(db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS org_external_id_idx
				ON organizations (external_id) WHERE external_id <> ''`).Error).To(Succeed())

			orgStore := organizationstore.NewOrganizationStore(freshGormDb)
			conflictCases := []struct {
				name string
				orgs []model.Organization
			}{
				{
					name: "reserved ID belongs to another external ID",
					orgs: []model.Organization{{ID: org.DefaultID, ExternalID: "different-external-id", DisplayName: "Other organization"}},
				},
				{
					name: "reserved external ID belongs to another ID",
					orgs: []model.Organization{{ID: uuid.New(), ExternalID: org.DefaultExternalID, DisplayName: "Other organization"}},
				},
				{
					name: "reserved ID and external ID belong to different rows",
					orgs: []model.Organization{
						{ID: org.DefaultID, ExternalID: "different-external-id", DisplayName: "Other organization"},
						{ID: uuid.New(), ExternalID: org.DefaultExternalID, DisplayName: "Other organization"},
					},
				},
			}
			for _, conflictCase := range conflictCases {
				By(conflictCase.name)
				Expect(db.Exec("DELETE FROM organizations").Error).To(Succeed())
				for _, conflictingOrg := range conflictCase.orgs {
					Expect(db.Create(&conflictingOrg).Error).To(Succeed())
				}

				Expect(orgStore.InitialMigration(freshCtx)).To(HaveOccurred())

				var orgs []*model.Organization
				Expect(db.Find(&orgs).Error).To(Succeed())
				Expect(orgs).To(HaveLen(len(conflictCase.orgs)))
				for _, conflictingOrg := range conflictCase.orgs {
					Expect(orgs).To(ContainElement(HaveField("ID", conflictingOrg.ID)))
				}
			}
		})

		// Table-driven test for InitialMigration idempotency on already-initialized database
		DescribeTable("InitialMigration idempotency on initialized database",
			func(parallel bool, runs int) {
				const customizedDisplayName = "Customized default organization"
				Expect(db.Model(&model.Organization{}).Where("id = ?", org.DefaultID).Update("display_name", customizedDisplayName).Error).To(Succeed())

				errChan := make(chan error, runs)
				run := func() {
					errChan <- organizationStore.InitialMigration(ctx)
				}

				if parallel {
					// Execute concurrently
					for i := 0; i < runs; i++ {
						go run()
					}
				} else {
					// Execute sequentially
					for i := 0; i < runs; i++ {
						run()
					}
				}

				// Collect and verify no errors occurred
				for i := 0; i < runs; i++ {
					Expect(<-errChan).ToNot(HaveOccurred(), "InitialMigration should be idempotent")
				}

				// Verify still only one default organization exists
				orgs, err := organizationStore.List(ctx, store.ListParams{})
				Expect(err).ToNot(HaveOccurred())
				Expect(orgs).To(HaveLen(1), "Should still have exactly one default organization")
				Expect(orgs[0].ID).To(Equal(store.NullOrgId))
				Expect(orgs[0].ExternalID).To(Equal(org.DefaultExternalID))
				Expect(orgs[0].DisplayName).To(Equal(customizedDisplayName))
			},
			Entry("concurrent calls", true, 10),
			Entry("sequential calls", false, 1),
		)
	})
})
