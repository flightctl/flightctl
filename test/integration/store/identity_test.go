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
	csrstore "github.com/flightctl/flightctl/internal/store/certificatesigningrequest"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	updatercatalogstore "github.com/flightctl/flightctl/internal/store/updatercatalog"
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

// credentialUID gives a credential that does not exist a fixed UID.
func credentialUID(name string) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(name))
}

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
	{"enrollment_requests", "uid", "org_id, name"},
	{"certificate_signing_requests", "uid", "org_id, name"},
	{"auth_providers", "uid", "org_id, name"},
	{"label_sync_mappings", "id", "org_id, name"},
	{"image_builds", "uid", "org_id, name"},
	{"image_exports", "uid", "org_id, name"},
	{"image_promotions", "uid", "org_id, name"},
}

// linkedByUID lists the references to these tables.
var linkedByUID = []struct{ table, column, parent, onDelete string }{
	{"fleets", "owner_uid", "resource_syncs", " ON DELETE SET NULL"},
	{"catalogs", "owner_uid", "resource_syncs", " ON DELETE SET NULL"},
	{"catalog_items", "owner_uid", "resource_syncs", " ON DELETE SET NULL"},
	{"catalog_items", "catalog_uid", "catalogs", ""},
	{"template_versions", "fleet_uid", "fleets", " ON DELETE CASCADE"},
	{"fleet_repos", "fleet_uid", "fleets", " ON DELETE CASCADE"},
	{"image_exports", "owner_uid", "image_builds", " ON DELETE SET NULL"},
	{"devices", "owner_uid", "fleets", " ON DELETE SET NULL"},
}

// deviceDependents lists the tables with a device_uid and their primary keys.
// The previous version names the columns of the keys with a device name.
var deviceDependents = []struct{ table, key string }{
	{"device_labels", "device_uid, label_key"},
	{"device_timestamps", "device_uid"},
	{"device_repos", "repository_org_id, repository_name, device_org_id, device_name"},
	{"device_endpoints", "org_id, device_name, type, endpoint"},
	{"device_endpoint_discoveries", "org_id, device_name, type"},
	{"updater_policy_targets", "org_id, device_name"},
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
	primaryKey := func(table string) []string {
		GinkgoHelper()
		return queryStrings(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = to_regclass(?) AND contype = 'p'`, table)
	}
	expectKeys := func() {
		GinkgoHelper()
		for _, expected := range identifiedByUID {
			Expect(primaryKey(expected.table)).To(Equal([]string{"PRIMARY KEY (" + expected.uid + ")"}), expected.table)
			Expect(queryStrings(`SELECT indexdef FROM pg_indexes WHERE tablename = ? AND indexdef LIKE 'CREATE UNIQUE INDEX %'`, expected.table)).
				To(ContainElement(HaveSuffix("USING btree ("+expected.names+")")), expected.table)
		}
		keys := []string{}
		for _, link := range linkedByUID {
			keys = append(keys, fmt.Sprintf("%s: FOREIGN KEY (%s) REFERENCES %s(uid) ON UPDATE CASCADE%s", link.table, link.column, link.parent, link.onDelete))
			Expect(queryStrings(`SELECT indexdef FROM pg_indexes WHERE tablename = ?`, link.table)).
				To(ContainElement(HaveSuffix("USING btree ("+link.column+")")), link.table)
			Expect(queryStrings(`SELECT is_nullable::text FROM information_schema.columns WHERE table_name = ? AND column_name = ?`, link.table, link.column)).
				To(Equal([]string{lo.Ternary(link.column == "owner_uid", "YES", "NO")}), link.table)
		}
		Expect(queryStrings(`SELECT conrelid::regclass || ': ' || pg_get_constraintdef(oid) FROM pg_constraint
			WHERE contype = 'f' AND confrelid = ANY(ARRAY['fleets', 'catalogs', 'resource_syncs', 'image_builds']::regclass[])`)).To(ConsistOf(keys))
		Expect(queryStrings(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE contype = 'f' AND conrelid = 'catalog_items'::regclass`)).
			To(ContainElement("FOREIGN KEY (org_id) REFERENCES organizations(id)"))
	}

	It("When a database is new it should identify each resource by UID and keep names unique", func() {
		expectKeys()
	})

	It("When a database is new it should link the rows of a device by UID", func() {
		Expect(primaryKey("devices")).To(Equal([]string{"PRIMARY KEY (uid)"}))
		Expect(queryStrings(`SELECT indexdef FROM pg_indexes WHERE tablename = 'devices' AND indexdef LIKE 'CREATE UNIQUE INDEX %'`)).
			To(ContainElement(HaveSuffix("USING btree (org_id, name)")))
		keys := []string{}
		for _, dependent := range deviceDependents {
			Expect(primaryKey(dependent.table)).To(Equal([]string{"PRIMARY KEY (" + dependent.key + ")"}))
			keys = append(keys, dependent.table+": FOREIGN KEY (device_uid) REFERENCES devices(uid) ON UPDATE CASCADE ON DELETE CASCADE")
			Expect(queryStrings(`SELECT indexdef FROM pg_indexes WHERE tablename = ?`, dependent.table)).
				To(ContainElement(ContainSubstring("USING btree (device_uid")), dependent.table)
			Expect(queryStrings(`SELECT is_nullable::text FROM information_schema.columns WHERE table_name = ? AND column_name = 'device_uid'`, dependent.table)).
				To(Equal([]string{"NO"}), dependent.table)
		}
		Expect(queryStrings(`SELECT conrelid::regclass || ': ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE contype = 'f' AND confrelid = 'devices'::regclass`)).
			To(ConsistOf(keys))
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
		for _, link := range linkedByUID {
			exec(fmt.Sprintf(`DROP FUNCTION set_%[1]s_%[2]s CASCADE`, link.table, link.column))
			exec(fmt.Sprintf(`ALTER TABLE %[1]s DROP COLUMN %[2]s`, link.table, link.column))
		}
		exec(`ALTER TABLE catalog_items DROP CONSTRAINT fk_catalog_items_organization`)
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
		exec(`INSERT INTO resource_syncs (org_id, name, spec) SELECT id, 'sync', '{}' FROM organizations`)
		exec(`UPDATE fleets SET owner = CASE name WHEN 'edge-1' THEN 'ResourceSync/sync' WHEN 'edge-2' THEN 'ResourceSync/deleted' END`)
		exec(`INSERT INTO catalogs (org_id, name, spec, owner) SELECT id, 'apps', '{}', 'ResourceSync/sync' FROM organizations`)
		exec(`INSERT INTO catalog_items (org_id, catalog_name, app_name, spec, owner) SELECT o.id, c, 'item', '{}', 'ResourceSync/sync' FROM organizations o, unnest(ARRAY['apps', 'lost']) c`)
		exec(`INSERT INTO image_builds (org_id, name, spec) SELECT id, 'build', '{}' FROM organizations`)
		exec(`INSERT INTO image_exports (org_id, name, spec, owner) SELECT id, 'export', '{}', 'ImageBuild/build' FROM organizations`)
		rows := queryStrings(`SELECT count(*)::text FROM fleets UNION ALL SELECT count(*)::text FROM template_versions UNION ALL SELECT count(*)::text FROM fleet_repos`)
		uids := `SELECT org_id || name || uid FROM fleets UNION ALL SELECT org_id || fleet_name || uid FROM template_versions UNION ALL SELECT org_id || name || uid FROM repositories ORDER BY 1`

		Expect(migration.Run(ctx, migrationDB, log, false, testEnrollmentSignerName)).To(Succeed())
		expectKeys()
		Expect(queryStrings(`SELECT count(DISTINCT uid)::text FROM fleets UNION ALL SELECT count(DISTINCT uid)::text FROM template_versions UNION ALL SELECT count(*)::text FROM fleet_repos`)).To(Equal(rows))
		before := queryStrings(uids)

		linked := func(sql string) {
			GinkgoHelper()
			organizations := queryStrings(`SELECT id::text FROM organizations ORDER BY id`)
			Expect(queryStrings(sql+` ORDER BY 1`)).To(Equal(organizations), sql)
		}
		linked(`SELECT f.org_id::text FROM fleets f JOIN resource_syncs s ON s.uid = f.owner_uid AND s.org_id = f.org_id WHERE f.name = 'edge-1'`)
		linked(`SELECT org_id::text FROM fleets WHERE name = 'edge-2' AND owner = 'ResourceSync/deleted' AND owner_uid IS NULL`)
		linked(`SELECT c.org_id::text FROM catalogs c JOIN resource_syncs s ON s.uid = c.owner_uid AND s.org_id = c.org_id`)
		linked(`SELECT i.org_id::text FROM catalog_items i JOIN resource_syncs s ON s.uid = i.owner_uid AND s.org_id = i.org_id WHERE i.catalog_name = 'apps'`)
		linked(`SELECT e.org_id::text FROM image_exports e JOIN image_builds b ON b.uid = e.owner_uid AND b.org_id = e.org_id`)
		Expect(queryStrings(`SELECT v.name FROM template_versions v JOIN fleets f ON f.uid = v.fleet_uid AND f.org_id = v.org_id AND f.name = v.fleet_name`)).
			To(HaveLen(len(queryStrings(`SELECT name FROM fleets`))))
		Expect(queryStrings(`SELECT f.name FROM fleet_repos r JOIN fleets f ON f.uid = r.fleet_uid AND f.org_id = r.fleet_org_id AND f.name = r.fleet_name`)).
			To(HaveLen(len(queryStrings(`SELECT name FROM fleets`))))

		By("creating the catalog of an item whose catalog is missing")
		for _, org := range []uuid.UUID{orgA, orgB} {
			item, err := catalogstore.NewCatalogStore(db, log).GetItem(ctx, org, "lost", "item")
			Expect(err).NotTo(HaveOccurred())
			lost, err := catalogstore.NewCatalogStore(db, log).Get(ctx, org, "lost")
			Expect(err).NotTo(HaveOccurred())
			Expect(item.Metadata.CatalogUid).To(Equal(lost.Metadata.Uid))
			Expect(lost.Metadata.Owner).To(BeNil())
		}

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

	It("When a device is created, updated, and created again it should keep its UID until it is deleted", func() {
		devices := devicestore.NewDeviceStore(db, log)
		device := domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("edge"), Uid: lo.ToPtr(uuid.NewString()), Labels: &map[string]string{"site": "a"}}, Spec: &domain.DeviceSpec{}}
		created, err := devices.Create(ctx, orgA, &device, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Metadata.Uid).NotTo(BeNil())
		Expect(created.Metadata.Uid).NotTo(Equal(device.Metadata.Uid), "a client must not choose the UID")

		Expect(devices.UpdateAnnotations(ctx, orgA, "edge", map[string]string{"key": "value"}, nil)).To(Succeed())
		updated, err := devices.GetWithTimestamp(ctx, orgA, "edge")
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Metadata.Uid).To(Equal(created.Metadata.Uid))

		_, err = devices.Create(ctx, orgA, &device, nil)
		Expect(err).To(MatchError(flterrors.ErrDuplicateName))

		snapshot, err := devices.GetLabelSnapshot(ctx, orgA, "edge")
		Expect(err).NotTo(HaveOccurred())
		Expect(snapshot.Device.Metadata.Uid).To(Equal(created.Metadata.Uid))

		deleted, err := devices.Delete(ctx, orgA, "edge", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).NotTo(Equal(uuid.Nil))
		recreated, err := devices.Create(ctx, orgA, &device, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(recreated.Metadata.Uid).NotTo(Equal(created.Metadata.Uid))
		Expect(devices.UpdateAnnotations(ctx, orgA, "edge", map[string]string{"key": "value"}, nil)).To(Succeed())
		same, err := devices.Get(ctx, orgA, "edge")
		Expect(err).NotTo(HaveOccurred())
		Expect(same.Metadata.ResourceVersion).To(Equal(snapshot.Device.Metadata.ResourceVersion))

		By("writing with what was read from the deleted device")
		_, err = devices.ApplyLabels(ctx, orgA, "edge", snapshot, map[string]domain.DesiredDeviceLabel{"site": {Value: "b"}}, nil)
		Expect(err).To(MatchError(flterrors.ErrResourceVersionConflict))
		status := domain.NewDeviceStatus()
		written, _, err := devices.UpdateStatus(ctx, orgA, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("edge")}, Status: &status}, updated)
		Expect(err).NotTo(HaveOccurred())
		Expect(written.Metadata.Uid).To(Equal(recreated.Metadata.Uid))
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

		It("When a device of one is changed or deleted it should leave the other and its rows unchanged", func() {
			create(func(org uuid.UUID) any {
				device := &model.Device{Resource: resource(org), Spec: model.MakeJSONField(domain.DeviceSpec{}), Status: model.MakeJSONField(domain.NewDeviceStatus())}
				device.Labels = map[string]string{"site": "a"}
				return device
			})
			devices := devicestore.NewDeviceStore(db, log)
			endpoints := deviceendpoint.NewStore(db)
			policies, err := updatercatalogstore.NewStore(db)
			Expect(err).NotTo(HaveOccurred())
			Expect(db.Create(&model.UpdaterCatalogRefresh{Revision: 1}).Error).To(Succeed())
			_, err = policies.ExpandPendingRefresh(ctx, 10)
			Expect(err).NotTo(HaveOccurred())
			for _, org := range []uuid.UUID{orgA, orgB} {
				Expect(devices.OverwriteRepositoryRefs(ctx, org, "same", "config")).To(Succeed())
				device, err := devices.Get(ctx, org, "same")
				Expect(err).NotTo(HaveOccurred())
				_, err = endpoints.Begin(ctx, org, device, deviceendpoint.OCI, []string{"registry.example.com"})
				Expect(err).NotTo(HaveOccurred())
				Expect(devices.Healthcheck(ctx, org, []string{"same"})).To(Succeed())
			}
			dependents := func(org uuid.UUID) []string {
				GinkgoHelper()
				var rows []string
				for _, dependent := range deviceDependents {
					rows = append(rows, queryStrings(`SELECT '`+dependent.table+`' || to_jsonb(r)::text FROM `+dependent.table+` r JOIN devices d ON d.uid = r.device_uid WHERE d.org_id = ?`, org)...)
				}
				return rows
			}
			Expect(dependents(orgA)).To(HaveLen(len(deviceDependents)))
			others := dependents(orgB)
			Expect(others).To(HaveLen(len(deviceDependents)))

			for _, change := range []func() error{
				func() error {
					return devices.UpdateAnnotations(ctx, orgA, "same", map[string]string{"key": "value"}, nil)
				},
				func() error {
					snapshot, err := devices.GetLabelSnapshot(ctx, orgA, "same")
					Expect(err).NotTo(HaveOccurred())
					_, err = devices.ApplyLabels(ctx, orgA, "same", snapshot, map[string]domain.DesiredDeviceLabel{"site": {Value: "b"}}, nil)
					return err
				},
				func() error {
					status := domain.NewDeviceStatus()
					_, _, err := devices.UpdateStatus(ctx, orgA, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("same")}, Status: &status}, nil)
					return err
				},
				func() error { return devices.MarkRolloutSelection(ctx, orgA, store.ListParams{}, lo.ToPtr(1)) },
				func() error { return devices.OverwriteRepositoryRefs(ctx, orgA, "same", "other") },
				func() error {
					_, err := devices.Delete(ctx, orgA, "same", nil)
					return err
				},
			} {
				second := row("devices", orgB)
				Expect(change()).To(Succeed())
				Expect(row("devices", orgB)).To(Equal(second))
				Expect(dependents(orgB)).To(Equal(others))
			}
			Expect(row("devices", orgA)).To(BeEmpty())
			for _, dependent := range deviceDependents {
				Expect(queryStrings(`SELECT device_uid::text FROM `+dependent.table)).To(HaveLen(1), dependent.table)
			}
		})

		It("When an enrollment request of one is changed or deleted it should leave the other unchanged", func() {
			create(func(org uuid.UUID) any {
				return &model.EnrollmentRequest{
					Resource:                 resource(org),
					Spec:                     model.MakeJSONField(domain.EnrollmentRequestSpec{Csr: "csr"}),
					Status:                   model.MakeJSONField(domain.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr("credential")}),
					EnrollmentCertificateUID: lo.ToPtr(credentialUID("credential")),
				}
			})
			requests := enrollmentrequeststore.NewEnrollmentRequestStore(db, log)
			expectOnlyFirstChanges("enrollment_requests", func() error {
				updated, _, _, err := requests.Mutate(ctx, orgA, "same", nil, func(mutation *enrollmentrequeststore.EnrollmentRequestMutation) error {
					mutation.EnrollmentRequest.Metadata.Labels = &map[string]string{"site": "a"}
					return nil
				})
				Expect(lo.FromPtr(updated.Metadata.Uid)).NotTo(BeEmpty())
				return err
			})
			expectOnlyFirstChanges("enrollment_requests", func() error {
				_, err := requests.DenyEnrollmentRequestsForRevokedCredential(ctx, orgA, credentialUID("credential"), "credential", 10)
				return err
			})
			expectOnlyFirstChanges("enrollment_requests", func() error {
				_, err := requests.Delete(ctx, orgA, "same")
				return err
			})
		})

		It("When a certificate signing request of one is changed or deleted it should leave the other unchanged", func() {
			create(func(org uuid.UUID) any {
				return &model.CertificateSigningRequest{
					Resource: resource(org),
					Spec:     model.MakeJSONField(domain.CertificateSigningRequestSpec{SignerName: "example.org/signer"}),
					Status:   model.MakeJSONField(domain.CertificateSigningRequestStatus{Conditions: []domain.Condition{}}),
				}
			})
			requests := csrstore.NewCertificateSigningRequestStore(db, log, testEnrollmentSignerName)
			expectOnlyFirstChanges("certificate_signing_requests", func() error {
				updated, _, _, err := requests.Mutate(ctx, orgA, "same", nil, func(mutation *csrstore.CertificateSigningRequestMutation) error {
					mutation.CertificateSigningRequest.Metadata.Labels = &map[string]string{"site": "a"}
					return nil
				})
				Expect(lo.FromPtr(updated.Metadata.Uid)).NotTo(BeEmpty())
				return err
			})
			expectOnlyFirstChanges("certificate_signing_requests", func() error {
				return requests.UpdateConditions(ctx, orgA, "same", []domain.Condition{{Type: domain.ConditionTypeCertificateSigningRequestDenied, Status: domain.ConditionStatusTrue}})
			})
			expectOnlyFirstChanges("certificate_signing_requests", func() error {
				_, err := requests.Delete(ctx, orgA, "same")
				return err
			})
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
