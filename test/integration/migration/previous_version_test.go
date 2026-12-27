package migration_test

import (
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
)

var _ = Describe("Release-1.5 on the migrated schema", func() {
	var db *gorm.DB

	BeforeEach(func() {
		ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
		log := flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, created, dbName)).To(Succeed()) })
		db = created.WithContext(ctx)
		loadRelease15(db)
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
	})

	// runInBoth runs statements of release-1.5 in both organizations, so that all names exist twice.
	runInBoth := func(statements ...string) {
		GinkgoHelper()
		for _, statement := range statements {
			for _, organization := range []string{"first", "second"} {
				sql := strings.ReplaceAll(statement, "@org", "(SELECT id FROM organizations WHERE external_id = '"+organization+"')")
				Expect(db.Exec(sql).Error).To(Succeed(), sql)
			}
		}
	}
	count := func(rows string) int {
		GinkgoHelper()
		var number int
		Expect(db.Raw("SELECT count(*) FROM "+rows).Scan(&number).Error).To(Succeed(), rows)
		return number
	}
	// resource creates an object with the columns that all resources have.
	resource := func(table, name, spec string) string {
		return fmt.Sprintf(`INSERT INTO %s (org_id, name, owner, labels, annotations, generation, resource_version, created_at, updated_at, deleted_at, spec)
			VALUES (@org, '%s', NULL, '{}', '{}', 1, 1, now(), now(), NULL, '%s') RETURNING *`, table, name, spec)
	}
	owned := func(table, name, owner, spec string) string {
		return strings.Replace(resource(table, name, spec), "NULL, '{}'", "'"+owner+"', '{}'", 1)
	}

	// references gives the UID that each reference by name must have.
	references := []struct{ table, org, column, uid string }{
		{"fleets", "org_id", "owner_uid", "SELECT uid FROM resource_syncs o WHERE o.org_id = r.org_id AND 'ResourceSync/' || o.name = r.owner"},
		{"catalogs", "org_id", "owner_uid", "SELECT uid FROM resource_syncs o WHERE o.org_id = r.org_id AND 'ResourceSync/' || o.name = r.owner"},
		{"catalog_items", "org_id", "owner_uid", "SELECT uid FROM resource_syncs o WHERE o.org_id = r.org_id AND 'ResourceSync/' || o.name = r.owner"},
		{"catalog_items", "org_id", "catalog_uid", "SELECT uid FROM catalogs c WHERE c.org_id = r.org_id AND c.name = r.catalog_name"},
		{"template_versions", "org_id", "fleet_uid", "SELECT uid FROM fleets f WHERE f.org_id = r.org_id AND f.name = r.fleet_name"},
		{"fleet_repos", "fleet_org_id", "fleet_uid", "SELECT uid FROM fleets f WHERE f.org_id = r.fleet_org_id AND f.name = r.fleet_name"},
		{"image_exports", "org_id", "owner_uid", "SELECT uid FROM image_builds b WHERE b.org_id = r.org_id AND 'ImageBuild/' || b.name = r.owner"},
		{"devices", "org_id", "owner_uid", "SELECT uid FROM fleets f WHERE f.org_id = r.org_id AND 'Fleet/' || f.name = r.owner"},
		{"device_repos", "device_org_id", "device_uid", "SELECT uid FROM devices d WHERE d.org_id = r.device_org_id AND d.name = r.device_name"},
	}
	expectLinked := func() {
		GinkgoHelper()
		for _, reference := range references {
			linked := fmt.Sprintf("%s r JOIN organizations o ON o.id = r.%s AND o.external_id = ", reference.table, reference.org)
			for _, organization := range []string{"'first'", "'second'"} {
				Expect(count(linked+organization+" WHERE r."+reference.column+" IS NOT NULL")).NotTo(BeZero(), reference.table)
				Expect(count(fmt.Sprintf("%s%s WHERE r.%s IS DISTINCT FROM (%s)", linked, organization, reference.column, reference.uid))).
					To(BeZero(), "%s.%s", reference.table, reference.column)
			}
		}
	}

	resourceTables := []string{
		"repositories", "resource_syncs", "fleets", "devices", "catalogs", "certificate_signing_requests", "enrollment_requests",
		"enrollment_approval_policies", "enrollment_hook_policies", "auth_providers", "image_builds", "image_exports", "image_promotions",
	}

	It("When it writes objects of each type it should give them a UID and link them", func() {
		statements := []string{
			resource("repositories", "new", `{"type":"git","url":"https://git.example.com/new.git"}`),
			resource("resource_syncs", "new", `{"repository":"new"}`),
			owned("fleets", "new", "ResourceSync/new", `{"template":{"spec":{}}}`),
			owned("devices", "new", "Fleet/new", `{}`),
			owned("catalogs", "new", "ResourceSync/new", `{}`),
			owned("certificate_signing_requests", "new", "Device/new", `{}`),
			resource("enrollment_requests", "new", `{}`),
			resource("enrollment_hook_policies", "new", `{}`),
			`INSERT INTO enrollment_approval_policies (org_id, name, certificate_name, spec, generation, resource_version) VALUES (@org, 'new', 'new', '{"certificateName":"new"}', 1, 1)`,
			`INSERT INTO auth_providers (org_id, name, spec, generation, resource_version) VALUES (@org, 'new', jsonb_build_object('providerType', 'oidc', 'issuer', @org, 'clientId', 'new'), 1, 1)`,
			`INSERT INTO label_sync_mappings (org_id, name, spec, generation, resource_version) VALUES (@org, 'new', '{"resourceType":"Device","key":"new"}', 1, 1)`,
			resource("image_builds", "new", `{}`),
			owned("image_exports", "new", "ImageBuild/new", `{"source":{"imageBuildRef":"new"}}`),
			resource("image_promotions", "new", `{"source":{"imageBuildRef":"new"}}`),
			`INSERT INTO template_versions (org_id, name, fleet_name, spec, generation, resource_version) VALUES (@org, 'new', 'new', '{"fleet":"new"}', 1, 1)`,
			`INSERT INTO catalog_items (org_id, catalog_name, app_name, owner, spec) VALUES (@org, 'new', 'new', 'ResourceSync/new', '{}')`,
			`INSERT INTO fleet_repos (repository_org_id, repository_name, fleet_org_id, fleet_name) VALUES (@org, 'new', @org, 'new') ON CONFLICT DO NOTHING`,
			`INSERT INTO device_repos (repository_org_id, repository_name, device_org_id, device_name) VALUES (@org, 'new', @org, 'new') ON CONFLICT DO NOTHING`,
			`INSERT INTO device_open_cve_events (org_id, device_name, cve_id, severity) VALUES (@org, 'new', 'CVE-2026-0002', 'Critical')`,
			`INSERT INTO enrollment_hook_notify_secrets (org_id, device_name, action_index, bearer_token) VALUES (@org, 'new', 0, 'token')`,
			`INSERT INTO sync_states (org_id, resource_key, fingerprint) VALUES (@org, 'git:new/main', 'abc') ON CONFLICT (org_id, resource_key) DO UPDATE SET fingerprint = EXCLUDED.fingerprint`,
			`INSERT INTO events (org_id, name, reason, type, involved_object_kind, involved_object_name) VALUES (@org, 'new-' || @org, 'ResourceCreated', 'Normal', 'Fleet', 'new')`,
		}
		runInBoth(statements...)
		expectLinked()
		for _, table := range resourceTables {
			Expect(count(table+" WHERE name = 'new' AND uid IS NOT NULL")).To(Equal(2), table)
			Expect(count("(SELECT DISTINCT uid FROM "+table+") u")).To(Equal(count(table)), table)
		}
		Expect(count("catalog_items WHERE app_name = 'new' AND uid IS NOT NULL")).To(Equal(2))
		Expect(count("template_versions WHERE name = 'new' AND uid IS NOT NULL")).To(Equal(2))
	})

	It("When it changes objects of each type it should keep their UIDs", func() {
		uids := func(table string) []string {
			GinkgoHelper()
			var uids []string
			Expect(db.Raw("SELECT uid::text FROM " + table + " ORDER BY 1").Scan(&uids).Error).To(Succeed())
			return uids
		}
		before := map[string][]string{}
		tables := append([]string{"template_versions"}, resourceTables...)
		for _, table := range tables {
			before[table] = uids(table)
			Expect(before[table]).NotTo(BeEmpty(), table)
			runInBoth(
				`UPDATE `+table+` SET spec = spec || '{"changed":true}', generation = 2, resource_version = resource_version + 1, updated_at = now() WHERE org_id = @org AND name = (SELECT min(name) FROM `+table+` WHERE org_id = @org) RETURNING *`,
				`UPDATE `+table+` SET labels = '{"changed":"true"}', annotations = '{"changed":"true"}' WHERE org_id = @org`)
			Expect(uids(table)).To(Equal(before[table]), table)
		}
		runInBoth(`UPDATE catalog_items SET spec = '{"changed":true}', updated_at = now() WHERE org_id = @org AND catalog_name = 'own' AND app_name = 'web'`)
		expectLinked()
	})

	It("When it changes the owner of an object it should link the new owner", func() {
		runInBoth(
			resource("resource_syncs", "other", `{"repository":"config"}`),
			resource("image_builds", "other", `{}`),
			`UPDATE fleets SET owner = 'ResourceSync/other' WHERE org_id = @org AND name IN ('edge', 'orphan')`,
			`UPDATE catalogs SET owner = 'ResourceSync/other' WHERE org_id = @org AND name = 'own'`,
			`UPDATE catalog_items SET owner = 'ResourceSync/other' WHERE org_id = @org AND catalog_name = 'own'`,
			`UPDATE image_exports SET owner = 'ImageBuild/other' WHERE org_id = @org AND name = 'orphan'`,
			`UPDATE devices SET owner = 'Fleet/orphan' WHERE org_id = @org AND name = 'standalone'`,
		)
		expectLinked()
		runInBoth(`UPDATE fleets SET owner = NULL WHERE org_id = @org AND name = 'edge'`)
		Expect(count("fleets WHERE name = 'edge' AND owner_uid IS NULL")).To(Equal(2))
		expectLinked()
	})

	It("When it deletes objects of each type it should keep the objects that name them, except for their own rows", func() {
		runInBoth(
			`DELETE FROM template_versions WHERE org_id = @org AND name = 'v1' AND fleet_name = 'standalone'`,
			`DELETE FROM resource_syncs WHERE org_id = @org AND name = 'sync' RETURNING *`,
			`DELETE FROM fleets WHERE org_id = @org AND name = 'edge'`,
			`DELETE FROM repositories WHERE org_id = @org AND name = 'config' RETURNING *`,
			`DELETE FROM catalog_items WHERE org_id = @org AND catalog_name = 'own' AND app_name = 'web'`,
			`DELETE FROM catalogs WHERE org_id = @org AND name = 'own'`,
			`DELETE FROM image_builds WHERE org_id = @org AND name = 'os'`,
			`DELETE FROM image_promotions WHERE org_id = @org AND name = 'release'`,
			`DELETE FROM enrollment_requests WHERE org_id = @org AND name = 'member'`,
			`DELETE FROM enrollment_approval_policies WHERE org_id = @org AND name = 'berlin'`,
			`DELETE FROM certificate_signing_requests WHERE org_id = @org AND name = 'installer' RETURNING *`,
			`DELETE FROM enrollment_hook_policies WHERE org_id = @org AND name = 'default'`,
			`DELETE FROM auth_providers WHERE org_id = @org AND name = 'oidc'`,
			`UPDATE device_labels SET label_sync_mapping_id = NULL WHERE org_id = @org`,
			`DELETE FROM label_sync_mappings WHERE org_id = @org AND name = 'region'`,
			`DELETE FROM devices WHERE org_id = @org AND name = 'standalone'`,
		)
		Expect(count("template_versions WHERE fleet_name = 'edge'")).To(BeZero())
		Expect(count("fleet_repos WHERE fleet_name = 'edge'")).To(BeZero())
		Expect(count("devices WHERE name = 'member' AND owner = 'Fleet/edge' AND owner_uid IS NULL")).To(Equal(2))
		Expect(count("catalogs WHERE name = 'apps' AND owner = 'ResourceSync/sync' AND owner_uid IS NULL")).To(Equal(2))
		Expect(count("catalog_items WHERE catalog_name = 'apps' AND owner = 'ResourceSync/sync' AND owner_uid IS NULL")).To(Equal(2))
		Expect(count("image_exports WHERE name = 'disk' AND owner = 'ImageBuild/os' AND owner_uid IS NULL")).To(Equal(2))
		Expect(count("device_repos WHERE device_name = 'member' AND repository_name = 'config'")).To(Equal(2))
		Expect(count("device_labels WHERE device_name = 'standalone'")).To(BeZero())
	})

	It("When it deletes and creates a fleet again it should link only the devices that it assigns again", func() {
		runInBoth(
			`UPDATE devices SET owner = 'Fleet/edge' WHERE org_id = @org AND name = 'standalone'`,
			`DELETE FROM fleets WHERE org_id = @org AND name = 'edge'`,
			resource("fleets", "edge", `{}`),
			`UPDATE devices SET status = '{}', resource_version = resource_version + 1 WHERE org_id = @org AND name = 'member'`,
		)
		Expect(count("devices WHERE owner = 'Fleet/edge' AND owner_uid IS NULL")).To(Equal(4))
		runInBoth(`UPDATE devices SET owner = NULL WHERE org_id = @org AND name = 'member'`, `UPDATE devices SET owner = 'Fleet/edge' WHERE org_id = @org AND name = 'member'`)
		Expect(count("devices d JOIN fleets f ON f.uid = d.owner_uid AND f.org_id = d.org_id AND f.name = 'edge'")).To(Equal(2))
		Expect(count("devices WHERE name = 'standalone' AND owner_uid IS NULL")).To(Equal(2))
	})
})
