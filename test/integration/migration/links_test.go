package migration_test

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const firstOrganization = "(SELECT id FROM organizations WHERE external_id = 'first')"

var _ = Describe("Rows of release-1.5 that name another object", func() {
	var (
		log *logrus.Logger
		ctx context.Context
		db  *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, created, dbName)).To(Succeed()) })
		db = created.WithContext(ctx)
		loadRelease15(db)
	})

	exec := func(sql string) {
		GinkgoHelper()
		Expect(db.Exec(sql).Error).To(Succeed(), sql)
	}
	count := func(rows string) int {
		GinkgoHelper()
		var number int
		Expect(db.Raw("SELECT count(*) FROM "+rows).Scan(&number).Error).To(Succeed(), rows)
		return number
	}

	// Each link gives the UID that a row must have.
	links := []struct{ table, column, uid string }{
		{"dependency_refs", "fleet_uid", "(SELECT f.uid FROM fleets f WHERE f.org_id = r.org_id AND f.name = r.fleet_name)"},
		{"enrollment_requests", "enrollment_policy_uid", "(SELECT p.uid FROM enrollment_approval_policies p WHERE p.org_id = r.org_id AND p.name = r.status->>'enrollmentPolicyName')"},
		{"enrollment_requests", "enrollment_certificate_uid", "(SELECT c.uid FROM certificate_signing_requests c WHERE c.org_id = r.org_id AND c.name = r.status->>'enrollmentCertificateName')"},
		{"enrollment_approval_policies", "certificate_uid", "(SELECT c.uid FROM certificate_signing_requests c WHERE c.org_id = r.org_id AND c.name = r.certificate_name)"},
		{"certificate_signing_requests", "owner_uid", `CASE split_part(r.owner, '/', 1)
			WHEN 'Device' THEN (SELECT d.uid FROM devices d WHERE d.org_id = r.org_id AND 'Device/' || d.name = r.owner)
			WHEN 'ImageBuild' THEN (SELECT b.uid FROM image_builds b WHERE b.org_id = r.org_id AND 'ImageBuild/' || b.name = r.owner) END`},
		{"delta_prepares", "object_uid", `CASE r.kind
			WHEN 'Fleet' THEN (SELECT f.uid FROM fleets f WHERE f.org_id = r.org_id AND f.name = r.name)
			WHEN 'Device' THEN (SELECT d.uid FROM devices d WHERE d.org_id = r.org_id AND d.name = r.name) END`},
	}
	expectLinked := func() {
		GinkgoHelper()
		for _, link := range links {
			Expect(count(fmt.Sprintf("%s r WHERE r.%s IS NOT NULL", link.table, link.column))).NotTo(BeZero(), link.table)
			Expect(count(fmt.Sprintf("%s r WHERE r.%s IS DISTINCT FROM %s", link.table, link.column, link.uid))).To(BeZero(), link.table)
		}
	}

	It("When the migration runs it should give them the UID of the object in their organization", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		expectLinked()
		Expect(count("dependency_refs WHERE fleet_name = '' AND fleet_uid IS NULL")).NotTo(BeZero())
		Expect(count("delta_prepares WHERE name = 'deleted' AND object_uid IS NULL")).NotTo(BeZero())
		Expect(count("certificate_signing_requests WHERE owner = 'Device/deleted' AND owner_uid IS NULL")).NotTo(BeZero())
		Expect(count("certificate_signing_requests WHERE owner = 'ImageBuild/os' AND owner_uid IS NOT NULL")).NotTo(BeZero())
	})

	It("When the migration runs it should index every UID reference", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		for _, index := range []struct{ table, name string }{
			{"dependency_refs", "idx_dependency_refs_fleet_uid"},
			{"delta_prepares", "idx_delta_prepares_object_uid"},
			{"certificate_signing_requests", "idx_certificate_signing_requests_owner_uid"},
			{"enrollment_requests", "idx_enrollment_requests_enrollment_policy_uid"},
		} {
			Expect(db.Migrator().HasIndex(index.table, index.name)).To(BeTrue(), index.name)
		}
	})

	It("When release-1.5 writes after the migration it should link the new rows", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		exec(`DELETE FROM dependency_refs`)
		exec(`DELETE FROM delta_prepare_generations`)
		exec(`DELETE FROM delta_prepares`)
		exec(`INSERT INTO dependency_refs (org_id, resource_key, fleet_name, device_name, ref_type, repository_name, revision) VALUES
			(` + firstOrganization + `, 'git:config/v2', 'edge', '', 'git', 'config', 'v2'),
			(` + firstOrganization + `, 'git:config/v2', '', 'standalone', 'git', 'config', 'v2')`)
		exec(`INSERT INTO delta_prepares (id, org_id, kind, name, source_resource_version, created_at, status, resource_version) VALUES
			(gen_random_uuid(), ` + firstOrganization + `, 'Fleet', 'edge', 1, now(), 'Completed', 1),
			(gen_random_uuid(), ` + firstOrganization + `, 'Device', 'standalone', 1, now(), 'Completed', 1)`)
		expectLinked()
		Expect(count("delta_prepares WHERE object_uid IS NOT NULL")).To(Equal(2))
	})

	It("When a named object is deleted it should keep the row and its UID", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		linked := count("dependency_refs WHERE fleet_uid IS NOT NULL")
		exec(`DELETE FROM fleets WHERE name = 'edge'`)
		Expect(count("dependency_refs WHERE fleet_uid IS NOT NULL")).To(Equal(linked))
	})

	It("When release-1.5 stored an event it should leave the object without a UID", func() {
		event := `INSERT INTO events (org_id, name, reason, type, involved_object_kind, involved_object_name) VALUES (` + firstOrganization + `, '%s', 'ResourceUpdated', 'Normal', 'Fleet', 'edge')`
		exec(fmt.Sprintf(event, "before"))
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		exec(fmt.Sprintf(event, "after"))
		Expect(count("events WHERE involved_object_uid IS NULL AND name IN ('before', 'after')")).To(Equal(2))
		Expect(count("pg_indexes WHERE indexname = 'idx_events_involved_object_uid'")).To(Equal(1))
	})

	It("When a policy uses a certificate signing request it should still refuse to delete the request", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		err := db.Exec(`DELETE FROM certificate_signing_requests WHERE name = 'installer'`).Error
		Expect(store.IsEnrollmentPolicyCredentialFKViolation(err)).To(BeTrue(), "%v", err)
	})
})
