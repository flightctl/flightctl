package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	imagebuilderdomain "github.com/flightctl/flightctl/internal/imagebuilder_api/domain"
	imagebuilderstore "github.com/flightctl/flightctl/internal/imagebuilder_api/store"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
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

var _ = Describe("References between resources", func() {
	var (
		log          *logrus.Logger
		ctx          context.Context
		cfg          *config.Config
		db           *gorm.DB
		dbName       string
		orgA, orgB   uuid.UUID
		syncA, syncB uuid.UUID
		fleets       *fleetstore.FleetStore
		catalogs     catalogstore.Store
		syncs        resourcesyncstore.Store
	)

	exec := func(sql string, args ...any) {
		GinkgoHelper()
		Expect(db.Exec(sql, args...).Error).To(Succeed(), sql)
	}
	value := func(sql string, args ...any) string {
		GinkgoHelper()
		var values []string
		Expect(db.Raw(sql, args...).Scan(&values).Error).To(Succeed(), sql)
		Expect(values).To(HaveLen(1), sql)
		return values[0]
	}
	createSync := func(org uuid.UUID) uuid.UUID {
		GinkgoHelper()
		created, err := syncs.Create(ctx, org, &domain.ResourceSync{Metadata: domain.ObjectMeta{Name: lo.ToPtr("config")}})
		Expect(err).NotTo(HaveOccurred())
		return uuid.MustParse(*created.Metadata.Uid)
	}
	ownedBy := func(uid uuid.UUID, name string) domain.ObjectMeta {
		meta := domain.ObjectMeta{Name: lo.ToPtr(name)}
		domain.SetOwner(&meta, &domain.OwnerRef{Kind: domain.ResourceSyncKind, Name: "config", UID: uid.String()})
		return meta
	}
	createOwned := func(org, owner uuid.UUID) {
		GinkgoHelper()
		_, err := fleets.Create(ctx, org, &domain.Fleet{Metadata: ownedBy(owner, "same")})
		Expect(err).NotTo(HaveOccurred())
		_, err = catalogs.Create(ctx, org, &domain.Catalog{Metadata: ownedBy(owner, "same")})
		Expect(err).NotTo(HaveOccurred())
		item := &domain.CatalogItem{Metadata: domain.CatalogItemMeta{Name: lo.ToPtr("item"), Catalog: "same"}}
		domain.SetCatalogItemOwner(&item.Metadata, &domain.OwnerRef{Kind: domain.ResourceSyncKind, Name: "config", UID: owner.String()})
		_, err = catalogs.CreateItem(ctx, org, "same", item)
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		db = db.WithContext(ctx)
		fleets = fleetstore.NewFleetStore(db, log)
		catalogs = catalogstore.NewCatalogStore(db, log)
		syncs = resourcesyncstore.NewResourceSyncStore(db, log)
		orgA, orgB = uuid.New(), uuid.New()
		for _, org := range []uuid.UUID{orgA, orgB} {
			Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), org)).To(Succeed())
		}
		syncA, syncB = createSync(orgA), createSync(orgB)
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("When objects have an owner it should return its UID until the owner is cleared, in one organization", func() {
		createOwned(orgA, syncA)
		createOwned(orgB, syncB)
		owners := func(org uuid.UUID) []domain.ObjectMeta {
			GinkgoHelper()
			fleet, err := fleets.Get(ctx, org, "same")
			Expect(err).NotTo(HaveOccurred())
			catalog, err := catalogs.Get(ctx, org, "same")
			Expect(err).NotTo(HaveOccurred())
			item, err := catalogs.GetItem(ctx, org, "same", "item")
			Expect(err).NotTo(HaveOccurred())
			Expect(item.Metadata.CatalogUid).To(Equal(catalog.Metadata.Uid))
			return lo.Map([]domain.ObjectMeta{fleet.Metadata, catalog.Metadata, {Owner: item.Metadata.Owner, OwnerUid: item.Metadata.OwnerUid}},
				func(meta domain.ObjectMeta, _ int) domain.ObjectMeta {
					return domain.ObjectMeta{Owner: meta.Owner, OwnerUid: meta.OwnerUid}
				})
		}
		owner := func(uid uuid.UUID) domain.ObjectMeta {
			return domain.ObjectMeta{Owner: lo.ToPtr("ResourceSync/config"), OwnerUid: lo.ToPtr(uid.String())}
		}
		Expect(owners(orgA)).To(HaveEach(owner(syncA)))
		Expect(owners(orgB)).To(HaveEach(owner(syncB)))

		By("using the UID of another organization")
		Expect(fleets.UnsetOwner(ctx, nil, orgA, syncB)).To(Succeed())
		Expect(catalogs.UnsetOwner(ctx, nil, orgA, syncB)).To(Succeed())
		Expect(catalogs.UnsetItemOwner(ctx, nil, orgA, syncB)).To(Succeed())
		Expect(owners(orgA)).To(HaveEach(owner(syncA)))
		Expect(owners(orgB)).To(HaveEach(owner(syncB)))

		By("using the UID of the owner")
		Expect(fleets.UnsetOwner(ctx, nil, orgA, syncA)).To(Succeed())
		Expect(catalogs.UnsetOwner(ctx, nil, orgA, syncA)).To(Succeed())
		Expect(catalogs.UnsetItemOwner(ctx, nil, orgA, syncA)).To(Succeed())
		Expect(owners(orgA)).To(HaveEach(domain.ObjectMeta{}))
		Expect(owners(orgB)).To(HaveEach(owner(syncB)))
	})

	It("When the owner of a catalog item changes it should store its name and UID", func() {
		_, err := catalogs.Create(ctx, orgA, &domain.Catalog{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}})
		Expect(err).NotTo(HaveOccurred())
		item := &domain.CatalogItem{Metadata: domain.CatalogItemMeta{Name: lo.ToPtr("item"), Catalog: "same"}}
		_, _, err = catalogs.CreateOrUpdateItem(ctx, orgA, "same", item)
		Expect(err).NotTo(HaveOccurred())
		domain.SetCatalogItemOwner(&item.Metadata, &domain.OwnerRef{Kind: domain.ResourceSyncKind, Name: "config", UID: syncA.String()})
		updated, _, err := catalogs.CreateOrUpdateItem(ctx, orgA, "same", item)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Metadata.Owner).To(Equal(lo.ToPtr("ResourceSync/config")))
		Expect(updated.Metadata.OwnerUid).To(Equal(lo.ToPtr(syncA.String())))
	})

	It("When a catalog is updated without an owner it should keep the owner and its UID", func() {
		_, err := catalogs.Create(ctx, orgA, &domain.Catalog{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}})
		Expect(err).NotTo(HaveOccurred())
		updated, _, err := catalogs.Update(ctx, orgA, &domain.Catalog{Metadata: ownedBy(syncA, "same")})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Metadata.OwnerUid).To(Equal(lo.ToPtr(syncA.String())))
		updated, _, err = catalogs.Update(ctx, orgA, &domain.Catalog{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}, Spec: domain.CatalogSpec{DisplayName: lo.ToPtr("Changed")}})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Metadata.Owner).To(Equal(lo.ToPtr("ResourceSync/config")))
		Expect(updated.Metadata.OwnerUid).To(Equal(lo.ToPtr(syncA.String())))
		Expect(value(`SELECT owner_uid::text FROM catalogs WHERE org_id = ? AND name = 'same'`, orgA)).To(Equal(syncA.String()))
	})

	It("When an object names an owner that does not exist it should refuse the UID", func() {
		_, err := fleets.Create(ctx, orgA, &domain.Fleet{Metadata: ownedBy(uuid.New(), "same")})
		Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
	})

	It("When a resource sync is locked for its deletion it should refuse new objects with this owner", func() {
		started, created := make(chan struct{}), make(chan error, 1)
		Expect(syncs.WithTransaction(ctx, func(txCtx context.Context) error {
			uid, err := syncs.LockForDelete(txCtx, orgA, "config")
			Expect(err).NotTo(HaveOccurred())
			Expect(uid).To(Equal(syncA))
			go func() {
				close(started)
				_, err := fleets.Create(ctx, orgA, &domain.Fleet{Metadata: ownedBy(syncA, "late")})
				created <- err
			}()
			<-started
			Consistently(created, "300ms").ShouldNot(Receive())
			deleted, err := syncs.Delete(txCtx, orgA, "config")
			Expect(deleted).NotTo(Equal(uuid.Nil))
			return err
		})).To(Succeed())
		Eventually(created).Should(Receive(MatchError(flterrors.ErrResourceNotFound)))

		_, err := syncs.LockForDelete(ctx, orgA, "config")
		Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
	})

	It("When a statement of the previous version sets only names it should add the UIDs of its organization", func() {
		exec(`INSERT INTO fleets (org_id, name, spec, owner) VALUES (?, 'old', '{}', 'ResourceSync/config')`, orgA)
		exec(`INSERT INTO catalogs (org_id, name, spec, owner) VALUES (?, 'old', '{}', 'ResourceSync/config')`, orgA)
		exec(`INSERT INTO catalog_items (org_id, catalog_name, app_name, spec, owner) VALUES (?, 'old', 'item', '{}', 'ResourceSync/config')`, orgA)
		exec(`INSERT INTO template_versions (org_id, fleet_name, name, spec) VALUES (?, 'old', 'v1', '{}')`, orgA)
		exec(`INSERT INTO fleet_repos (repository_org_id, repository_name, fleet_org_id, fleet_name) VALUES (?, 'repo', ?, 'old')`, orgA, orgA)
		exec(`INSERT INTO image_builds (org_id, name, spec) VALUES (?, 'build', '{}'), (?, 'build', '{}')`, orgA, orgB)
		exec(`INSERT INTO image_exports (org_id, name, spec, owner) VALUES (?, 'export', '{}', 'ImageBuild/build')`, orgA)

		for _, table := range []string{"fleets", "catalogs", "catalog_items"} {
			Expect(value(`SELECT owner_uid::text FROM `+table+` WHERE owner IS NOT NULL`)).To(Equal(syncA.String()), table)
		}
		fleet := value(`SELECT uid::text FROM fleets`)
		Expect(value(`SELECT fleet_uid::text FROM template_versions`)).To(Equal(fleet))
		Expect(value(`SELECT fleet_uid::text FROM fleet_repos`)).To(Equal(fleet))
		Expect(value(`SELECT catalog_uid::text FROM catalog_items`)).To(Equal(value(`SELECT uid::text FROM catalogs WHERE name = 'old'`)))
		Expect(value(`SELECT owner_uid::text FROM image_exports`)).To(Equal(value(`SELECT uid::text FROM image_builds WHERE org_id = ?`, orgA)))

		By("naming a parent that exists only in the other organization")
		Expect(db.Exec(`INSERT INTO template_versions (org_id, fleet_name, name, spec) VALUES (?, 'old', 'v1', '{}')`, orgB).Error).To(MatchError(gorm.ErrForeignKeyViolated))
		Expect(db.Exec(`INSERT INTO fleet_repos (repository_org_id, repository_name, fleet_org_id, fleet_name) VALUES (?, 'repo', ?, 'old')`, orgB, orgB).Error).To(MatchError(gorm.ErrForeignKeyViolated))
		Expect(db.Exec(`INSERT INTO catalog_items (org_id, catalog_name, app_name, spec) VALUES (?, 'old', 'item', '{}')`, orgB).Error).To(MatchError(gorm.ErrForeignKeyViolated))
	})

	It("When the previous version deletes a resource sync before it clears the owners it should succeed", func() {
		createOwned(orgA, syncA)
		Expect(db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`DELETE FROM resource_syncs WHERE org_id = ? AND name = 'config'`, orgA).Error; err != nil {
				return err
			}
			for _, table := range []string{"catalog_items", "catalogs", "fleets"} {
				if err := tx.Exec(`UPDATE `+table+` SET owner = NULL WHERE org_id = ? AND owner = 'ResourceSync/config'`, orgA).Error; err != nil {
					return err
				}
			}
			return nil
		})).To(Succeed())
		for _, table := range []string{"catalog_items", "catalogs", "fleets"} {
			Expect(value(`SELECT count(*)::text FROM `+table+` WHERE org_id = ? AND (owner IS NOT NULL OR owner_uid IS NOT NULL)`, orgA)).To(Equal("0"), table)
		}
	})

	It("When a catalog has items it should refuse the deletion, also in the database", func() {
		createOwned(orgA, syncA)
		_, err := catalogs.Delete(ctx, orgA, "same")
		Expect(err).To(MatchError(flterrors.ErrResourceNotEmpty))
		Expect(db.Exec(`DELETE FROM catalogs WHERE org_id = ? AND name = 'same'`, orgA).Error).To(MatchError(gorm.ErrForeignKeyViolated))

		Expect(catalogs.DeleteItem(ctx, orgA, "same", "item")).To(Succeed())
		deleted, err := catalogs.Delete(ctx, orgA, "same")
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).NotTo(Equal(uuid.Nil))
	})

	It("When a fleet is deleted it should delete its template versions and repository links only", func() {
		versions := templateversionstore.NewTemplateVersionStore(db, log)
		uids := map[uuid.UUID]string{}
		for _, org := range []uuid.UUID{orgA, orgB} {
			fleet, err := fleets.Create(ctx, org, &domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same"), Generation: lo.ToPtr(int64(1))}})
			Expect(err).NotTo(HaveOccurred())
			uids[org] = *fleet.Metadata.Uid
			meta := domain.ObjectMeta{Name: lo.ToPtr("v1")}
			domain.SetOwner(&meta, &domain.OwnerRef{Kind: domain.FleetKind, Name: "same", UID: uids[org]})
			version, err := versions.Create(ctx, org, &domain.TemplateVersion{Metadata: meta, Spec: domain.TemplateVersionSpec{Fleet: "same"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(version.Metadata.OwnerUid).To(Equal(fleet.Metadata.Uid))
			Expect(fleets.OverwriteRepositoryRefs(ctx, org, "same", "one", "two")).To(Succeed())
			applied, err := fleets.ReplaceRepositoryRefsIfCurrent(ctx, org, "same", 1, "two")
			Expect(err).NotTo(HaveOccurred())
			Expect(applied).To(BeTrue())
		}
		links := func(org uuid.UUID) string {
			return value(`SELECT COALESCE(string_agg(repository_name, ','), '') FROM fleet_repos WHERE fleet_uid = ?`, uids[org])
		}
		Expect(links(orgA)).To(Equal("two"))
		Expect(links(orgB)).To(Equal("two"))
		repositories, err := fleets.GetRepositoryRefs(ctx, orgA, "same")
		Expect(err).NotTo(HaveOccurred())
		Expect(repositories.Items).To(HaveLen(1))
		referring, err := repositorystore.NewRepositoryStore(db, log).GetFleetRefs(ctx, orgA, "two")
		Expect(err).NotTo(HaveOccurred())
		Expect(lo.Map(referring.Items, func(f domain.Fleet, _ int) string { return *f.Metadata.Uid })).To(Equal([]string{uids[orgA]}))

		Expect(fleets.Delete(ctx, orgA, "same", nil)).To(Succeed())
		Expect(links(orgA)).To(BeEmpty())
		Expect(links(orgB)).To(Equal("two"))
		_, err = versions.Get(ctx, orgA, "same", "v1")
		Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		_, err = versions.Get(ctx, orgB, "same", "v1")
		Expect(err).NotTo(HaveOccurred())
	})

	It("When an image build is deleted it should delete the exports that it owns only", func() {
		images := imagebuilderstore.NewStore(db, log)
		for _, org := range []uuid.UUID{orgA, orgB} {
			build, err := images.ImageBuild().Create(ctx, org, &imagebuilderdomain.ImageBuild{Metadata: domain.ObjectMeta{Name: lo.ToPtr("build")}})
			Expect(err).NotTo(HaveOccurred())
			meta := domain.ObjectMeta{Name: lo.ToPtr("export")}
			domain.SetOwner(&meta, &domain.OwnerRef{Kind: string(imagebuilderdomain.ResourceKindImageBuild), Name: "build", UID: *build.Metadata.Uid})
			export, err := images.ImageExport().Create(ctx, org, &imagebuilderdomain.ImageExport{Metadata: meta})
			Expect(err).NotTo(HaveOccurred())
			Expect(export.Metadata.OwnerUid).To(Equal(build.Metadata.Uid))
		}
		_, err := images.ImageBuild().Delete(ctx, orgA, "build")
		Expect(err).NotTo(HaveOccurred())
		_, err = images.ImageExport().Get(ctx, orgA, "export")
		Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		export, err := images.ImageExport().Get(ctx, orgB, "export")
		Expect(err).NotTo(HaveOccurred())
		Expect(export.Metadata.OwnerUid).NotTo(BeNil())
	})
})
