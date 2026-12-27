package store_test

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// identifiedByUID lists the tables with their UID column and the names that
// must stay unique.
var identifiedByUID = []struct{ table, uid, names string }{
	{"fleets", "uid", "org_id, name"},
	{"template_versions", "uid", "org_id, fleet_name, name"},
	{"repositories", "uid", "org_id, name"},
	{"resource_syncs", "uid", "org_id, name"},
	{"catalogs", "uid", "org_id, name"},
	{"catalog_items", "uid", "org_id, catalog_name, app_name"},
	{"enrollment_approval_policies", "uid", "org_id, name"},
	{"enrollment_hook_policies", "uid", "org_id, name"},
	{"auth_providers", "uid", "org_id, name"},
	{"label_sync_mappings", "id", "org_id, name"},
	{"image_builds", "uid", "org_id, name"},
	{"image_exports", "uid", "org_id, name"},
	{"image_promotions", "uid", "org_id, name"},
}

var _ = Describe("Identity of resources", func() {
	var (
		log        *logrus.Logger
		ctx        context.Context
		cfg        *config.Config
		db         *gorm.DB
		dbName     string
		orgA, orgB uuid.UUID
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		db = db.WithContext(ctx)
		orgA, orgB = uuid.New(), uuid.New()
		for _, org := range []uuid.UUID{orgA, orgB} {
			Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), org)).To(Succeed())
		}
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	queryStrings := func(sql string, args ...any) []string {
		GinkgoHelper()
		var values []string
		Expect(db.Raw(sql, args...).Scan(&values).Error).To(Succeed())
		return values
	}
	expectKeys := func() {
		GinkgoHelper()
		for _, expected := range identifiedByUID {
			Expect(queryStrings(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = to_regclass(?) AND contype = 'p'`, expected.table)).
				To(Equal([]string{"PRIMARY KEY (" + expected.uid + ")"}), expected.table)
			Expect(queryStrings(`SELECT indexdef FROM pg_indexes WHERE tablename = ? AND indexdef LIKE 'CREATE UNIQUE INDEX %'`, expected.table)).
				To(ContainElement(HaveSuffix("USING btree ("+expected.names+")")), expected.table)
		}
		Expect(queryStrings(`SELECT conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE contype = 'f' AND confrelid = 'fleets'::regclass ORDER BY 1`)).
			To(Equal([]string{
				"fk_fleet_repos_fleet FOREIGN KEY (fleet_org_id, fleet_name) REFERENCES fleets(org_id, name) ON DELETE CASCADE",
				"fk_template_versions_fleet FOREIGN KEY (org_id, fleet_name) REFERENCES fleets(org_id, name) ON DELETE CASCADE",
			}))
	}

	It("When a database is new it should identify each resource by UID and keep names unique", func() {
		expectKeys()
	})

	It("When a database has the previous keys it should keep its rows and give each a UID", func() {
		migrationDB, err := store.InitMigrationDB(cfg, log)
		Expect(err).NotTo(HaveOccurred())
		defer testdb.CloseDB(migrationDB)
		ddl := migrationDB.WithContext(store.WithBypassSpanCheck(ctx))
		exec := func(sql string, args ...any) {
			GinkgoHelper()
			Expect(ddl.Exec(sql, args...).Error).To(Succeed(), sql)
		}
		for _, table := range identifiedByUID {
			exec(fmt.Sprintf(`ALTER TABLE %[1]s DROP CONSTRAINT %[1]s_pkey CASCADE`, table.table))
			if table.uid == "uid" {
				exec(fmt.Sprintf(`ALTER TABLE %s DROP COLUMN uid`, table.table))
			}
			unique := queryStrings(`SELECT indexname FROM pg_indexes WHERE tablename = ? AND indexdef LIKE 'CREATE UNIQUE INDEX %' AND indexdef LIKE ?`, table.table, "%USING btree ("+table.names+")")
			Expect(unique).To(HaveLen(1), table.table)
			exec(fmt.Sprintf(`DROP INDEX %s CASCADE`, unique[0]))
			exec(fmt.Sprintf(`ALTER TABLE %s ADD PRIMARY KEY (%s)`, table.table, table.names))
		}
		exec(`ALTER TABLE fleet_repos ADD CONSTRAINT fk_fleet_repos_fleet FOREIGN KEY (fleet_org_id, fleet_name) REFERENCES fleets (org_id, name) ON DELETE CASCADE`)
		exec(`ALTER TABLE template_versions ADD CONSTRAINT fk_template_versions_fleet FOREIGN KEY (org_id, fleet_name) REFERENCES fleets (org_id, name) ON DELETE CASCADE`)

		exec(`INSERT INTO fleets (org_id, name, spec) SELECT o.id, 'edge-' || n, '{}' FROM organizations o, generate_series(1, 20) n`)
		exec(`INSERT INTO template_versions (org_id, fleet_name, name, spec) SELECT org_id, name, 'v1', '{}' FROM fleets`)
		exec(`INSERT INTO repositories (org_id, name) SELECT id, 'config' FROM organizations`)
		exec(`INSERT INTO fleet_repos (repository_org_id, repository_name, fleet_org_id, fleet_name) SELECT org_id, 'config', org_id, name FROM fleets`)
		rows := queryStrings(`SELECT count(*)::text FROM fleets UNION ALL SELECT count(*)::text FROM template_versions UNION ALL SELECT count(*)::text FROM fleet_repos`)
		uids := `SELECT org_id || name || uid FROM fleets UNION ALL SELECT org_id || fleet_name || uid FROM template_versions UNION ALL SELECT org_id || name || uid FROM repositories ORDER BY 1`

		Expect(migration.Run(ctx, migrationDB, log, false, testEnrollmentSignerName)).To(Succeed())
		expectKeys()
		Expect(queryStrings(`SELECT count(DISTINCT uid)::text FROM fleets UNION ALL SELECT count(DISTINCT uid)::text FROM template_versions UNION ALL SELECT count(*)::text FROM fleet_repos`)).To(Equal(rows))
		before := queryStrings(uids)

		Expect(migration.Run(ctx, migrationDB, log, false, testEnrollmentSignerName)).To(Succeed())
		expectKeys()
		Expect(queryStrings(uids)).To(Equal(before), "a second run must keep the UIDs")
	})

	It("When a fleet is created, updated, and created again it should keep its UID until it is deleted", func() {
		fleets := fleetstore.NewFleetStore(db, log)
		fleet := domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr("edge"), Uid: lo.ToPtr(uuid.NewString())}}
		created, err := fleets.Create(ctx, orgA, &fleet)
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Metadata.Uid).NotTo(BeNil())
		Expect(created.Metadata.Uid).NotTo(Equal(fleet.Metadata.Uid), "a client must not choose the UID")

		updated, _, err := fleets.UpdateAnnotations(ctx, orgA, "edge", map[string]string{"key": "value"}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Metadata.Uid).To(Equal(created.Metadata.Uid))

		_, err = fleets.Create(ctx, orgA, &fleet)
		Expect(err).To(MatchError(flterrors.ErrDuplicateName))

		Expect(fleets.Delete(ctx, orgA, "edge", nil)).To(Succeed())
		recreated, err := fleets.Create(ctx, orgA, &fleet)
		Expect(err).NotTo(HaveOccurred())
		Expect(recreated.Metadata.Uid).NotTo(Equal(created.Metadata.Uid))
	})

	Context("two organizations with the same names", func() {
		row := func(table string, org uuid.UUID) string {
			GinkgoHelper()
			values := queryStrings(`SELECT to_jsonb(t)::text FROM `+table+` t WHERE org_id = ? AND name = 'same'`, org)
			if len(values) == 0 {
				return ""
			}
			return values[0]
		}
		expectOnlyFirstChanges := func(table string, change func() error) {
			GinkgoHelper()
			first, second := row(table, orgA), row(table, orgB)
			Expect(first).NotTo(BeEmpty())
			Expect(second).NotTo(BeEmpty())
			Expect(change()).To(Succeed())
			Expect(row(table, orgA)).NotTo(Equal(first))
			Expect(row(table, orgB)).To(Equal(second))
		}
		create := func(resource func(org uuid.UUID) any) {
			GinkgoHelper()
			for _, org := range []uuid.UUID{orgA, orgB} {
				Expect(db.Create(resource(org)).Error).To(Succeed())
			}
		}
		resource := func(org uuid.UUID) model.Resource {
			return model.Resource{OrgID: org, Name: "same", ResourceVersion: lo.ToPtr(int64(1)), Generation: lo.ToPtr(int64(1))}
		}

		It("When a fleet of one is changed or deleted it should leave the other unchanged", func() {
			create(func(org uuid.UUID) any {
				return &model.Fleet{Resource: resource(org), Spec: model.MakeJSONField(domain.FleetSpec{}), Status: model.MakeJSONField(domain.FleetStatus{})}
			})
			fleets := fleetstore.NewFleetStore(db, log)
			expectOnlyFirstChanges("fleets", func() error {
				_, _, err := fleets.UpdateAnnotations(ctx, orgA, "same", map[string]string{"key": "value"}, nil)
				return err
			})
			expectOnlyFirstChanges("fleets", func() error { return fleets.Delete(ctx, orgA, "same", nil) })
		})

		It("When a repository of one is changed or deleted it should leave the other unchanged", func() {
			create(func(org uuid.UUID) any {
				return &model.Repository{Resource: resource(org), Spec: model.MakeJSONField(domain.RepositorySpec{}), Status: model.MakeJSONField(domain.RepositoryStatus{})}
			})
			repositories := repositorystore.NewRepositoryStore(db, log)
			expectOnlyFirstChanges("repositories", func() error {
				updated, _, err := repositories.UpdateStatus(ctx, orgA, &domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}, Status: &domain.RepositoryStatus{Conditions: []domain.Condition{{Type: "Accessible"}}}})
				Expect(lo.FromPtr(updated.Metadata.Uid)).NotTo(BeEmpty())
				return err
			})
			expectOnlyFirstChanges("repositories", func() error {
				_, err := repositories.Delete(ctx, orgA, "same")
				return err
			})
		})

		It("When a catalog or a resource sync of one is changed or deleted it should leave the other unchanged", func() {
			create(func(org uuid.UUID) any {
				return &model.Catalog{Resource: resource(org), Spec: model.MakeJSONField(domain.CatalogSpec{})}
			})
			create(func(org uuid.UUID) any {
				return &model.ResourceSync{Resource: resource(org), Spec: model.MakeJSONField(domain.ResourceSyncSpec{})}
			})
			catalogs := catalogstore.NewCatalogStore(db, log)
			expectOnlyFirstChanges("catalogs", func() error {
				updated, _, err := catalogs.Update(ctx, orgA, &domain.Catalog{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}, Spec: domain.CatalogSpec{DisplayName: lo.ToPtr("Changed")}})
				Expect(lo.FromPtr(updated.Metadata.Uid)).NotTo(BeEmpty())
				return err
			})
			expectOnlyFirstChanges("catalogs", func() error {
				_, err := catalogs.Delete(ctx, orgA, "same")
				return err
			})
			expectOnlyFirstChanges("resource_syncs", func() error {
				_, err := resourcesyncstore.NewResourceSyncStore(db, log).Delete(ctx, orgA, "same")
				return err
			})
		})
	})
})
