package migration_test

import (
	"context"
	"fmt"
	"strings"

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

// deviceRows lists the tables with rows of devices and their columns with the
// organization and the name of the device.
var deviceRows = []struct{ table, org, name string }{
	{"device_labels", "org_id", "device_name"},
	{"device_timestamps", "org_id", "name"},
	{"device_repos", "device_org_id", "device_name"},
	{"device_endpoints", "org_id", "device_name"},
	{"device_endpoint_discoveries", "org_id", "device_name"},
	{"updater_policy_targets", "org_id", "device_name"},
}

var _ = Describe("Devices written by release-1.5 during an upgrade", func() {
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

	exec := func(sql string, args ...any) {
		GinkgoHelper()
		Expect(db.Exec(sql, args...).Error).To(Succeed(), sql)
	}
	count := func(rows string) int {
		GinkgoHelper()
		var number int
		Expect(db.Raw("SELECT count(*) FROM "+rows).Scan(&number).Error).To(Succeed(), rows)
		return number
	}
	// writeAsRelease15 runs the statements of release-1.5 that write devices and their rows, in the first organization.
	writeAsRelease15 := func(created, changed, deleted string) error {
		replace := strings.NewReplacer("@org", "(SELECT id FROM organizations WHERE external_id = 'first')", "@created", created, "@changed", changed, "@deleted", deleted)
		for _, statement := range []string{
			`INSERT INTO devices (org_id, name, labels, spec, status, generation, resource_version) VALUES (@org, '@created', '{"site":"a","region":"x"}', '{}', '{}', 1, 1)`,
			`UPDATE devices SET labels = '{"site":"b","added":"y"}', resource_version = resource_version + 1 WHERE org_id = @org AND name = '@changed'`,
			`UPDATE device_labels SET label_sync_mapping_id = (SELECT id FROM label_sync_mappings WHERE org_id = @org LIMIT 1) WHERE org_id = @org AND device_name = '@created' AND label_key = 'region' AND label_sync_mapping_id IS NULL`,
			`UPDATE device_timestamps SET last_seen = now() WHERE org_id = @org AND name IN ('@created', '@changed')`,
			`INSERT INTO device_repos (repository_org_id, repository_name, device_org_id, device_name) VALUES (@org, 'config', @org, '@created') ON CONFLICT DO NOTHING`,
			`INSERT INTO device_endpoint_discoveries (org_id, device_name, type, attempt) VALUES (@org, '@changed', 'oci', gen_random_uuid()) ON CONFLICT (org_id, device_name, type) DO UPDATE SET attempt = EXCLUDED.attempt`,
			`INSERT INTO device_endpoints (org_id, device_name, type, endpoint) VALUES (@org, '@changed', 'oci', 'quay.io') ON CONFLICT DO NOTHING`,
			`INSERT INTO updater_policy_targets (org_id, device_name, revision) VALUES (@org, '@created', 1), (@org, '@changed', 1) ON CONFLICT (org_id, device_name) DO UPDATE SET revision = GREATEST(updater_policy_targets.revision, EXCLUDED.revision)`,
			`DELETE FROM devices WHERE org_id = @org AND name = '@deleted'`,
			`INSERT INTO enrollment_requests (org_id, name, spec, status, generation, resource_version) VALUES (@org, '@created', '{}', '{"conditions":[]}', 1, 1)`,
			`UPDATE enrollment_requests SET status = '{"conditions":[],"enrollmentCertificateName":"installer","enrollmentPolicyName":"berlin"}', resource_version = 2 WHERE org_id = @org AND name = '@created'`,
			`INSERT INTO certificate_signing_requests (org_id, name, owner, spec, status, generation, resource_version) VALUES (@org, '@created', 'Device/@created', '{}', '{"conditions":[]}', 1, 1)`,
			`UPDATE certificate_signing_requests SET status = '{"conditions":[],"certificate":"YQ=="}', resource_version = 2 WHERE org_id = @org AND name = '@created'`,
			`INSERT INTO enrollment_approval_policies (org_id, name, certificate_name, spec, status, generation, resource_version) VALUES (@org, '@created', '@created', '{"enabled":false,"certificateName":"@created"}', '{}', 1, 1)`,
			`INSERT INTO fleets (org_id, name, spec, status, generation, resource_version) VALUES (@org, 'fleet-@created', '{}', '{}', 1, 1), (@org, 'gone-@created', '{}', '{}', 1, 1)`,
			`UPDATE devices SET owner = 'Fleet/gone-@created', resource_version = resource_version + 1 WHERE org_id = @org AND name = '@changed'`,
			`DELETE FROM fleets WHERE org_id = @org AND name = 'gone-@created'`,
			`UPDATE devices SET owner = 'Fleet/fleet-@created', resource_version = resource_version + 1 WHERE org_id = @org AND name = '@created'`,
		} {
			if err := db.Exec(replace.Replace(statement)).Error; err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	}
	expectWritten := func(created, changed, deleted string) {
		GinkgoHelper()
		first := "org_id = (SELECT id FROM organizations WHERE external_id = 'first')"
		Expect(count(fmt.Sprintf("device_labels WHERE %s AND device_name = '%s' AND label_key IN ('site', 'region') AND (label_key = 'site') = (label_sync_mapping_id IS NULL)", first, created))).To(Equal(2))
		Expect(count(fmt.Sprintf("device_labels WHERE %s AND device_name = '%s'", first, changed))).To(Equal(2))
		Expect(count(fmt.Sprintf("device_labels WHERE %s AND device_name = '%s' AND label_key || label_value IN ('siteb', 'addedy')", first, changed))).To(Equal(2))
		Expect(count(fmt.Sprintf("device_timestamps WHERE %s AND name IN ('%s', '%s') AND last_seen IS NOT NULL", first, created, changed))).To(Equal(2))
		Expect(count(fmt.Sprintf("device_endpoints WHERE %s AND device_name = '%s' AND type = 'oci'", first, changed))).To(Equal(1))
		Expect(count(fmt.Sprintf("devices WHERE %s AND name = '%s' AND owner = 'Fleet/fleet-%s'", first, created, created))).To(Equal(1))
		Expect(count(fmt.Sprintf("devices WHERE %s AND name = '%s' AND owner LIKE 'Fleet/gone-%%'", first, changed))).To(Equal(1))
		for _, rows := range deviceRows {
			Expect(count(fmt.Sprintf("%s WHERE %s = (SELECT id FROM organizations WHERE external_id = 'first') AND %s = '%s'", rows.table, rows.org, rows.name, deleted))).To(BeZero(), rows.table)
		}
	}
	expectLinked := func() {
		GinkgoHelper()
		Expect(count("enrollment_requests WHERE uid IS NULL")).To(BeZero())
		Expect(count("enrollment_requests WHERE enrollment_policy_uid IS NOT NULL")).NotTo(BeZero())
		Expect(count("enrollment_requests r WHERE r.enrollment_policy_uid IS DISTINCT FROM (SELECT p.uid FROM enrollment_approval_policies p WHERE p.org_id = r.org_id AND p.name = r.status->>'enrollmentPolicyName')")).To(BeZero())
		Expect(count("enrollment_requests r WHERE r.enrollment_certificate_uid IS DISTINCT FROM (SELECT c.uid FROM certificate_signing_requests c WHERE c.org_id = r.org_id AND c.name = r.status->>'enrollmentCertificateName')")).To(BeZero())
		Expect(count("enrollment_approval_policies p WHERE NOT EXISTS (SELECT 1 FROM certificate_signing_requests c WHERE c.uid = p.certificate_uid AND c.org_id = p.org_id AND c.name = p.certificate_name)")).To(BeZero())
		Expect(count("certificate_signing_requests WHERE uid IS NULL")).To(BeZero())
		Expect(count("certificate_signing_requests WHERE owner_uid IS NOT NULL")).NotTo(BeZero())
		Expect(count("certificate_signing_requests r WHERE r.owner LIKE 'Device/%' AND r.owner_uid IS DISTINCT FROM (SELECT d.uid FROM devices d WHERE d.org_id = r.org_id AND 'Device/' || d.name = r.owner)")).To(BeZero())
		Expect(count("devices WHERE uid IS NULL")).To(BeZero())
		for _, rows := range deviceRows {
			Expect(count(rows.table)).NotTo(BeZero(), rows.table)
			Expect(count(fmt.Sprintf("%[1]s r WHERE NOT EXISTS (SELECT 1 FROM devices d WHERE d.uid = r.device_uid AND d.org_id = r.%[2]s AND d.name = r.%[3]s)", rows.table, rows.org, rows.name))).
				To(BeZero(), rows.table)
		}
		Expect(count("devices WHERE owner_uid IS NOT NULL")).NotTo(BeZero())
		Expect(count("devices d WHERE d.owner_uid IS DISTINCT FROM (SELECT f.uid FROM fleets f WHERE f.org_id = d.org_id AND 'Fleet/' || f.name = d.owner)")).To(BeZero())
		Expect(count("devices d WHERE NOT EXISTS (SELECT 1 FROM device_timestamps t WHERE t.device_uid = d.uid)")).To(BeZero())
		Expect(count(`(SELECT d.uid, l.key, l.value FROM devices d, jsonb_each_text(d.labels) l
			EXCEPT SELECT device_uid, label_key, label_value FROM device_labels) missing`)).To(BeZero())
		Expect(count(`(SELECT device_uid, label_key, label_value FROM device_labels
			EXCEPT SELECT d.uid, l.key, l.value FROM devices d, jsonb_each_text(d.labels) l) surplus`)).To(BeZero())
	}
	addDevices := func(prefix string, number int) {
		GinkgoHelper()
		exec(`INSERT INTO devices (org_id, name, labels, spec, status, generation, resource_version)
			SELECT o.id, ? || n, '{"site":"a","region":"x"}', '{}', '{}', 1, 1 FROM organizations o, generate_series(0, ? - 1) n WHERE o.external_id IN ('first', 'second')`, prefix, number)
	}

	DescribeTable("When the upgrade stops in step 2 it should accept writes of release-1.5 and finish with the next run",
		func(table, column string) {
			addDevices("old-", 4)
			exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s uuid`, table, column))
			exec(`CREATE FUNCTION interrupt() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'interrupted'; END; $$ LANGUAGE plpgsql`)
			exec(fmt.Sprintf(`CREATE TRIGGER interrupt BEFORE UPDATE OF %s ON %s FOR EACH ROW EXECUTE FUNCTION interrupt()`, column, table))
			Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(MatchError(ContainSubstring("interrupted")))

			exec(fmt.Sprintf(`DROP TRIGGER interrupt ON %s`, table))
			exec(`DROP FUNCTION interrupt`)
			Expect(writeAsRelease15("between", "old-0", "old-1")).To(Succeed())
			expectWritten("between", "old-0", "old-1")

			Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
			expectWritten("between", "old-0", "old-1")
			expectLinked()

			Expect(writeAsRelease15("after", "old-2", "old-3")).To(Succeed())
			expectWritten("after", "old-2", "old-3")
			expectLinked()

			Expect(schemaOf(db)).To(Equal(schemaOf(newInstallation(ctx, log))))
		},
		Entry("before the first device has a UID", "devices", "uid"),
		Entry("before the first device is linked to its fleet", "devices", "owner_uid"),
		Entry("before the first label has a UID", "device_labels", "device_uid"),
		Entry("before the last table of devices has UIDs", "updater_policy_targets", "device_uid"),
		Entry("before the first certificate signing request has a UID", "certificate_signing_requests", "uid"),
		Entry("before the first certificate signing request is linked to its owner", "certificate_signing_requests", "owner_uid"),
		Entry("before the first enrollment request has a UID", "enrollment_requests", "uid"),
		Entry("before the first policy is linked to its certificate", "enrollment_approval_policies", "certificate_uid"),
		Entry("before the first enrollment request is linked to its certificate", "enrollment_requests", "enrollment_certificate_uid"),
		Entry("before the first enrollment request is linked to its policy", "enrollment_requests", "enrollment_policy_uid"),
	)

	It("When release-1.5 writes during step 2 it should lose no write", func() {
		addDevices("old-", 1500)
		stop, stopped := make(chan struct{}), make(chan struct{})
		var writeErr error
		rounds := 0
		go func() {
			defer close(stopped)
			for writeErr == nil {
				select {
				case <-stop:
					return
				default:
				}
				var started bool
				if writeErr = db.Raw(`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'devices' AND column_name = 'uid')`).Scan(&started).Error; writeErr == nil && started {
					writeErr = writeAsRelease15(fmt.Sprintf("new-%d", rounds), fmt.Sprintf("old-%d", 1499-rounds%700), fmt.Sprintf("old-%d", min(rounds, 700)))
					rounds++
				}
			}
		}()
		err := migration.Run(ctx, db, log, false, enrollmentSignerName)
		close(stop)
		Eventually(stopped, "10s").Should(BeClosed())
		Expect(err).NotTo(HaveOccurred())
		Expect(writeErr).NotTo(HaveOccurred())
		Expect(rounds).To(BeNumerically(">", 1))
		Expect(count("devices WHERE name LIKE 'new-%'")).To(Equal(rounds))
		expectWritten(fmt.Sprintf("new-%d", rounds-1), "old-1499", "old-0")
		expectLinked()
	})

	It("When a fleet of the same name exists in another organization it should link each device to its own fleet", func() {
		exec(`INSERT INTO fleets (org_id, name, spec, status, generation, resource_version)
			SELECT id, 'same', '{}', '{}', 1, 1 FROM organizations WHERE external_id IN ('first', 'second')`)
		addDevices("old-", 2)
		exec(`UPDATE devices SET owner = 'Fleet/same' WHERE name LIKE 'old-%'`)
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		Expect(count("devices d JOIN fleets f ON f.uid = d.owner_uid AND f.org_id = d.org_id WHERE d.name LIKE 'old-%'")).To(Equal(4))
	})

	It("When no device exists it should change the tables in the schema transaction", func() {
		exec(`DELETE FROM devices`)
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		Expect(schemaOf(db)).To(Equal(schemaOf(newInstallation(ctx, log))))
	})

	It("When a device does not exist it should refuse a row for its name", func() {
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
		Expect(db.Exec(`INSERT INTO updater_policy_targets (org_id, device_name, revision) SELECT id, 'missing', 1 FROM organizations WHERE external_id = 'first'`).Error).
			To(MatchError(gorm.ErrForeignKeyViolated))
	})
})
