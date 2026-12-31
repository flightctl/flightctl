package store_test

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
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

type schemaColumn struct {
	TableName  string
	ColumnName string
	DataType   string
	IsNullable string
}

type schemaIndex struct {
	TableName string
	IndexName string
	IndexDef  string
}

func newFederatedDevice(orgID uuid.UUID, fingerprint, name, instance, sourceOrg string, labels map[string]string, lastReceived time.Time) *model.FederatedDevice {
	return &model.FederatedDevice{
		OrgID:          orgID,
		Fingerprint:    fingerprint,
		Name:           name,
		SourceInstance: instance,
		SourceOrg:      sourceOrg,
		Labels:         model.MakeJSONMap(labels),
		Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
		FleetRef:       model.MakeJSONField(json.RawMessage(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"` + instance + `"}`)),
		CatalogRefs:    model.MakeJSONField(json.RawMessage(`[{"catalog":"default","item":"rhel-9-bootc"}]`)),
		RepositoryRefs: model.MakeJSONField(json.RawMessage(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}]`)),
		LastReceivedAt: lastReceived,
	}
}

func readExistingColumns(ctx context.Context, db *gorm.DB) []schemaColumn {
	var columns []schemaColumn
	Expect(db.WithContext(ctx).Raw(`
		SELECT table_name, column_name, data_type, is_nullable
		FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND table_name NOT IN ('all_devices', 'device_report_state', 'federated_device_dirty')
		ORDER BY table_name, ordinal_position`).Scan(&columns).Error).To(Succeed())
	return columns
}

func readExistingIndexes(ctx context.Context, db *gorm.DB) []schemaIndex {
	var indexes []schemaIndex
	Expect(db.WithContext(ctx).Raw(`
		SELECT tablename AS table_name, indexname AS index_name, indexdef AS index_def
		FROM pg_indexes
		WHERE schemaname = 'public'
		  AND tablename NOT IN ('all_devices', 'device_report_state', 'federated_device_dirty')
		ORDER BY tablename, indexname`).Scan(&indexes).Error).To(Succeed())
	return indexes
}

func primaryKeyColumns(ctx context.Context, db *gorm.DB, table string) []string {
	var columns []string
	Expect(db.WithContext(ctx).Raw(`
		SELECT a.attname
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = ?::regclass AND i.indisprimary
		ORDER BY a.attnum`, table).Scan(&columns).Error).To(Succeed())
	return columns
}

var _ = Describe("Federated device inventory", func() {
	var (
		log               *logrus.Logger
		ctx               context.Context
		orgID             uuid.UUID
		otherOrgID        uuid.UUID
		federatedStore    *store.FederatedDeviceStore
		organizationStore organizationstore.Store
		cfg               *config.Config
		dbName            string
		db                *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		federatedStore = store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
		organizationStore = organizationstore.NewOrganizationStore(db)
		ensureFederatedInventorySchema(ctx, db, cfg, log)

		orgID = uuid.New()
		otherOrgID = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgID)).To(Succeed())
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, otherOrgID)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	Context("When applying the additive migration", func() {
		It("should create the three tables, primary keys, and indexes", func() {
			Expect(federatedStore.InitialMigration(ctx)).To(Succeed())

			for _, table := range []string{"all_devices", "device_report_state", "federated_device_dirty"} {
				Expect(db.Migrator().HasTable(table)).To(BeTrue(), table)
			}

			for _, column := range []string{
				"org_id", "fingerprint", "name", "source_instance", "source_org", "is_local",
				"labels", "status", "fleet_ref", "catalog_refs", "repository_refs",
				"last_received_at", "created_at", "updated_at",
			} {
				Expect(db.Migrator().HasColumn(&model.FederatedDevice{}, column)).To(BeTrue(), column)
			}
			for _, column := range []string{"org_id", "fingerprint", "current_token", "acked_token", "deleted"} {
				Expect(db.Migrator().HasColumn(&model.DeviceReportState{}, column)).To(BeTrue(), column)
			}
			for _, column := range []string{"org_id", "fingerprint", "deleted"} {
				Expect(db.Migrator().HasColumn(&model.FederatedDeviceDirty{}, column)).To(BeTrue(), column)
			}

			Expect(primaryKeyColumns(ctx, db, "all_devices")).To(Equal([]string{"org_id", "fingerprint"}))
			Expect(primaryKeyColumns(ctx, db, "device_report_state")).To(Equal([]string{"org_id", "fingerprint"}))
			Expect(primaryKeyColumns(ctx, db, "federated_device_dirty")).To(Equal([]string{"org_id", "fingerprint"}))

			var indexes []string
			Expect(db.WithContext(ctx).Raw(`SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'all_devices'`).Scan(&indexes).Error).To(Succeed())
			Expect(indexes).To(ContainElements(
				"idx_all_devices_org_source_instance",
				"idx_all_devices_org_name",
				"idx_all_devices_labels",
			))

			var accessMethod string
			Expect(db.WithContext(ctx).Raw(`
				SELECT am.amname
				FROM pg_class idx
				JOIN pg_am am ON am.oid = idx.relam
				WHERE idx.relname = 'idx_all_devices_labels'`).Scan(&accessMethod).Error).To(Succeed())
			Expect(accessMethod).To(Equal("gin"))

			// The projection is self-contained: no foreign keys to local
			// devices, fleets, catalogs, repositories, or organizations.
			for _, table := range []string{"all_devices", "device_report_state", "federated_device_dirty"} {
				var foreignKeys int64
				Expect(db.WithContext(ctx).Raw(`
					SELECT COUNT(*) FROM pg_constraint
					WHERE conrelid = ?::regclass AND contype = 'f'`, table).Scan(&foreignKeys).Error).To(Succeed())
				Expect(foreignKeys).To(BeZero(), table)
			}
		})

		It("should leave every existing table, column, primary key, and index unchanged", func() {
			deviceStore := devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
			testutil.CreateTestDevice(ctx, deviceStore, orgID, "before-migration", nil, nil, nil)

			// Remove the new tables to reproduce a previous-version schema,
			// then apply only the additive federated migration. The tables are
			// owned by the migration user, so DDL must use that connection.
			migrationDB, err := store.InitMigrationDB(cfg, log, store.WithoutMetricsServer())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(testdb.CloseDB, migrationDB)
			migrationStore := store.NewFederatedDeviceStore(migrationDB, log.WithField("pkg", "federated-device-migration"))
			Expect(migrationDB.Migrator().DropTable(&model.FederatedDeviceDirty{}, &model.DeviceReportState{}, &model.FederatedDevice{})).To(Succeed())
			columnsBefore := readExistingColumns(ctx, db)
			indexesBefore := readExistingIndexes(ctx, db)
			devicesPKBefore := primaryKeyColumns(ctx, db, "devices")

			Expect(migrationStore.InitialMigration(ctx)).To(Succeed())

			Expect(readExistingColumns(ctx, db)).To(Equal(columnsBefore))
			Expect(readExistingIndexes(ctx, db)).To(Equal(indexesBefore))
			Expect(primaryKeyColumns(ctx, db, "devices")).To(Equal(devicesPKBefore))
			Expect(devicesPKBefore).To(Equal([]string{"org_id", "name"}))
			Expect(db.Migrator().HasColumn(&model.Device{}, "fingerprint")).To(BeFalse())
			Expect(db.Migrator().HasColumn(&model.Device{}, "source_instance")).To(BeFalse())

			// The previous device store keeps working after the migration.
			testutil.CreateTestDevice(ctx, deviceStore, orgID, "after-migration", nil, nil, nil)
			device, err := deviceStore.Get(ctx, orgID, "before-migration")
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Metadata.Name).ToNot(BeNil())
			Expect(*device.Metadata.Name).To(Equal("before-migration"))
			device, err = deviceStore.Get(ctx, orgID, "after-migration")
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Metadata.Name).ToNot(BeNil())
			Expect(*device.Metadata.Name).To(Equal("after-migration"))
		})
	})

	Context("When reading and writing the inventory", func() {
		BeforeEach(func() {
			Expect(federatedStore.InitialMigration(ctx)).To(Succeed())
		})

		It("should keep one row per organization and fingerprint while allowing equal names", func() {
			first := newFederatedDevice(orgID, "fingerprint-1", "same-name", "child-1", "child-org", nil, time.Now().UTC())
			Expect(federatedStore.Upsert(ctx, first)).To(Succeed())

			// A different fingerprint with the same name is a distinct device.
			second := newFederatedDevice(orgID, "fingerprint-2", "same-name", "child-2", "child-org", nil, time.Now().UTC())
			Expect(federatedStore.Upsert(ctx, second)).To(Succeed())

			// The same fingerprint in another organization is independent.
			otherOrg := newFederatedDevice(otherOrgID, "fingerprint-1", "other-org-device", "child-3", "other-child-org", nil, time.Now().UTC())
			Expect(federatedStore.Upsert(ctx, otherOrg)).To(Succeed())

			byName, err := federatedStore.ListByName(ctx, orgID, "same-name")
			Expect(err).NotTo(HaveOccurred())
			Expect(byName).To(HaveLen(2))

			got, err := federatedStore.Get(ctx, orgID, "fingerprint-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Name).To(Equal("same-name"))
			Expect(got.SourceInstance).To(Equal("child-1"))

			missing, err := federatedStore.Find(ctx, otherOrgID, "does-not-exist")
			Expect(err).NotTo(HaveOccurred())
			Expect(missing).To(BeNil())
			_, err = federatedStore.Get(ctx, otherOrgID, "does-not-exist")
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		})

		It("should update the existing row when a device is reported by another instance", func() {
			device := newFederatedDevice(orgID, "fingerprint-1", "device-1", "child-1", "child-org", map[string]string{"version": "one"}, time.Now().UTC())
			Expect(federatedStore.Upsert(ctx, device)).To(Succeed())

			updated := newFederatedDevice(orgID, "fingerprint-1", "device-1-renamed", "child-2", "child-org", map[string]string{"version": "two"}, time.Now().UTC())
			Expect(federatedStore.Upsert(ctx, updated)).To(Succeed())

			var count int64
			Expect(db.Model(&model.FederatedDevice{}).Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").Count(&count).Error).To(Succeed())
			Expect(count).To(Equal(int64(1)))

			got, err := federatedStore.Get(ctx, orgID, "fingerprint-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Name).To(Equal("device-1-renamed"))
			Expect(got.SourceInstance).To(Equal("child-2"))
			Expect(got.Labels).To(Equal(model.JSONMap[string, string]{"version": "two"}))
		})

		It("should delete by fingerprint and by instance", func() {
			Expect(federatedStore.Upsert(ctx, newFederatedDevice(orgID, "fp-1", "device-1", "child-1", "child-org", nil, time.Now().UTC()))).To(Succeed())
			Expect(federatedStore.Upsert(ctx, newFederatedDevice(orgID, "fp-2", "device-2", "child-1", "child-org", nil, time.Now().UTC()))).To(Succeed())
			Expect(federatedStore.Upsert(ctx, newFederatedDevice(orgID, "fp-3", "device-3", "child-2", "child-org", nil, time.Now().UTC()))).To(Succeed())

			deleted, err := federatedStore.Delete(ctx, orgID, "fp-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(deleted).To(BeTrue())
			deleted, err = federatedStore.Delete(ctx, orgID, "fp-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(deleted).To(BeFalse())

			removed, err := federatedStore.DeleteByInstance(ctx, orgID, "child-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(removed).To(Equal(int64(1)))

			remaining, err := federatedStore.List(ctx, orgID, store.FederatedDeviceListParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(remaining.Items).To(HaveLen(1))
			Expect(remaining.Items[0].Fingerprint).To(Equal("fp-3"))
		})
	})

	Context("When listing and filtering the inventory", func() {
		var base time.Time

		BeforeEach(func() {
			Expect(federatedStore.InitialMigration(ctx)).To(Succeed())
			base = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
			devices := []*model.FederatedDevice{
				newFederatedDevice(orgID, "fp-01", "alpha", "child-b", "child-org", map[string]string{"site": "factory-a", "env": "prod"}, base),
				newFederatedDevice(orgID, "fp-02", "beta", "child-a", "child-org", map[string]string{"site": "factory-a", "env": "dev"}, base.Add(2*time.Hour)),
				newFederatedDevice(orgID, "fp-03", "gamma", "child-b", "child-org", map[string]string{"site": "factory-b", "env": "prod"}, base.Add(time.Hour)),
				newFederatedDevice(orgID, "fp-04", "alpha", "child-a", "child-org", map[string]string{"site": "factory-b", "env": "prod"}, base.Add(3*time.Hour)),
				newFederatedDevice(orgID, "fp-05", "delta", "child-c", "child-org", map[string]string{"site": "factory-a", "env": "prod"}, base.Add(4*time.Hour)),
				newFederatedDevice(orgID, "fp-06", "epsilon", "child-a", "child-org", map[string]string{"site": "factory-c", "env": "dev"}, base.Add(5*time.Hour)),
				newFederatedDevice(otherOrgID, "fp-07", "alpha", "child-a", "other-child-org", map[string]string{"site": "factory-a", "env": "prod"}, base.Add(6*time.Hour)),
			}
			for _, device := range devices {
				Expect(federatedStore.Upsert(ctx, device)).To(Succeed())
			}
		})

		listFingerprints := func(params store.FederatedDeviceListParams) []string {
			result, err := federatedStore.List(ctx, orgID, params)
			Expect(err).NotTo(HaveOccurred())
			fingerprints := make([]string, len(result.Items))
			for i, item := range result.Items {
				fingerprints[i] = item.Fingerprint
			}
			return fingerprints
		}

		It("should scope every list to the requested organization", func() {
			result, err := federatedStore.List(ctx, orgID, store.FederatedDeviceListParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Items).To(HaveLen(6))

			other, err := federatedStore.List(ctx, otherOrgID, store.FederatedDeviceListParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(other.Items).To(HaveLen(1))
			Expect(other.Items[0].Fingerprint).To(Equal("fp-07"))
		})

		It("should filter by instance", func() {
			instance := "child-a"
			Expect(listFingerprints(store.FederatedDeviceListParams{Instance: &instance})).To(Equal([]string{"fp-04", "fp-02", "fp-06"}))

			// SourceInstance is an alias for Instance.
			Expect(listFingerprints(store.FederatedDeviceListParams{SourceInstance: &instance})).To(Equal([]string{"fp-04", "fp-02", "fp-06"}))
		})

		It("should filter by label selector", func() {
			labelSelector := selector.NewLabelSelectorOrDie("site=factory-a")
			Expect(listFingerprints(store.FederatedDeviceListParams{ListParams: store.ListParams{LabelSelector: labelSelector}})).To(Equal([]string{"fp-01", "fp-02", "fp-05"}))

			both := selector.NewLabelSelectorOrDie("site=factory-b,env=prod")
			Expect(listFingerprints(store.FederatedDeviceListParams{ListParams: store.ListParams{LabelSelector: both}})).To(Equal([]string{"fp-04", "fp-03"}))
		})

		It("should filter by field selector", func() {
			fieldSelector := selector.NewFieldSelectorOrDie("metadata.name=alpha")
			Expect(listFingerprints(store.FederatedDeviceListParams{ListParams: store.ListParams{FieldSelector: fieldSelector}})).To(Equal([]string{"fp-01", "fp-04"}))
		})

		It("should sort by name, instance, and last received time", func() {
			Expect(listFingerprints(store.FederatedDeviceListParams{})).To(Equal([]string{"fp-01", "fp-04", "fp-02", "fp-05", "fp-06", "fp-03"}))

			desc := store.SortDesc
			Expect(listFingerprints(store.FederatedDeviceListParams{ListParams: store.ListParams{SortOrder: &desc}})).To(Equal([]string{"fp-03", "fp-06", "fp-05", "fp-02", "fp-04", "fp-01"}))

			instanceSort := store.FederatedDeviceListParams{ListParams: store.ListParams{SortColumns: []store.SortColumn{store.SortByInstance}}}
			Expect(listFingerprints(instanceSort)).To(Equal([]string{"fp-02", "fp-04", "fp-06", "fp-01", "fp-03", "fp-05"}))

			receivedSort := store.FederatedDeviceListParams{ListParams: store.ListParams{SortColumns: []store.SortColumn{store.SortByLastReceivedAt}}}
			Expect(listFingerprints(receivedSort)).To(Equal([]string{"fp-01", "fp-03", "fp-02", "fp-04", "fp-05", "fp-06"}))
		})

		It("should paginate with stable continue tokens", func() {
			all := listFingerprints(store.FederatedDeviceListParams{})
			Expect(all).To(HaveLen(6))

			params := store.FederatedDeviceListParams{ListParams: store.ListParams{Limit: 2}}
			var paged []string
			var remainingCounts []int64
			for {
				result, err := federatedStore.List(ctx, orgID, params)
				Expect(err).NotTo(HaveOccurred())
				for _, item := range result.Items {
					paged = append(paged, item.Fingerprint)
				}
				Expect(result.Metadata.Continue).To(Equal(result.Continue))
				Expect(result.Metadata.RemainingItemCount).To(Equal(result.RemainingItemCount))
				if result.Continue == nil {
					Expect(result.RemainingItemCount).To(BeNil())
					break
				}
				Expect(result.RemainingItemCount).NotTo(BeNil())
				remainingCounts = append(remainingCounts, *result.RemainingItemCount)
				cont, err := store.ParseContinueString(result.Continue)
				Expect(err).NotTo(HaveOccurred())
				params.Continue = cont
			}
			Expect(paged).To(Equal(all))
			Expect(remainingCounts).To(Equal([]int64{4, 2}))
		})
	})

	Context("When using the report-state and dirty-key models", func() {
		BeforeEach(func() {
			Expect(federatedStore.InitialMigration(ctx)).To(Succeed())
		})

		It("should persist report state and compute dirtiness", func() {
			state := &model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-1", CurrentToken: 1, Deleted: false}
			Expect(db.Create(state).Error).To(Succeed())

			var stored model.DeviceReportState
			Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, "fp-1").Take(&stored).Error).To(Succeed())
			Expect(stored.IsDirty()).To(BeTrue())

			acked := int64(1)
			Expect(db.Model(&model.DeviceReportState{}).Where("org_id = ? AND fingerprint = ?", orgID, "fp-1").Update("acked_token", acked).Error).To(Succeed())
			Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, "fp-1").Take(&stored).Error).To(Succeed())
			Expect(stored.IsDirty()).To(BeFalse())
		})

		It("should persist local dirty keys", func() {
			dirty := &model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "fp-1", Deleted: true}
			Expect(dirty.Validate()).To(Succeed())
			Expect(db.Create(dirty).Error).To(Succeed())

			var stored model.FederatedDeviceDirty
			Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, "fp-1").Take(&stored).Error).To(Succeed())
			Expect(stored.Deleted).To(BeTrue())
		})
	})
})

var _ = Describe("Device report state tracking", func() {
	var (
		log            *logrus.Logger
		ctx            context.Context
		orgID          uuid.UUID
		federatedStore *store.FederatedDeviceStore
		cfg            *config.Config
		dbName         string
		db             *gorm.DB
		migrationDB    *gorm.DB
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		migrationDB, err = store.InitMigrationDB(cfg, log, store.WithoutMetricsServer())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(testdb.CloseDB, migrationDB)
		Expect(store.NewFederatedDeviceStore(migrationDB, log.WithField("pkg", "federated-device-migration")).InitialMigration(ctx)).To(Succeed())
		federatedStore = store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
		orgID = uuid.New()
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	readState := func(fingerprint string) model.DeviceReportState {
		var state model.DeviceReportState
		Expect(db.Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).Take(&state).Error).To(Succeed())
		return state
	}

	It("should advance the token on insert, update, and delete and keep a tombstone", func() {
		device := newFederatedDevice(orgID, "fp-1", "device-1", "child-1", "child-org", map[string]string{"revision": "1"}, time.Now().UTC())
		Expect(federatedStore.Upsert(ctx, device)).To(Succeed())

		state := readState("fp-1")
		Expect(state.CurrentToken).To(Equal(int64(1)))
		Expect(state.AckedToken).To(BeNil())
		Expect(state.Deleted).To(BeFalse())

		device.Labels = model.MakeJSONMap(map[string]string{"revision": "2"})
		Expect(federatedStore.Upsert(ctx, device)).To(Succeed())
		state = readState("fp-1")
		Expect(state.CurrentToken).To(Equal(int64(2)))

		acked := int64(2)
		Expect(db.Model(&model.DeviceReportState{}).Where("org_id = ? AND fingerprint = ?", orgID, "fp-1").Update("acked_token", acked).Error).To(Succeed())
		state = readState("fp-1")
		Expect(state.IsDirty()).To(BeFalse())

		device.Labels = model.MakeJSONMap(map[string]string{"revision": "3"})
		Expect(federatedStore.Upsert(ctx, device)).To(Succeed())
		state = readState("fp-1")
		Expect(state.CurrentToken).To(Equal(int64(3)))
		Expect(state.IsDirty()).To(BeTrue())

		deleted, err := federatedStore.Delete(ctx, orgID, "fp-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(BeTrue())
		state = readState("fp-1")
		Expect(state.CurrentToken).To(Equal(int64(4)))
		Expect(state.Deleted).To(BeTrue())
		Expect(state.AckedToken).ToNot(BeNil())
		Expect(*state.AckedToken).To(Equal(int64(2)))
		Expect(state.IsDirty()).To(BeTrue())

		recreated := newFederatedDevice(orgID, "fp-1", "device-1", "child-1", "child-org", map[string]string{"revision": "4"}, time.Now().UTC())
		Expect(federatedStore.Upsert(ctx, recreated)).To(Succeed())
		state = readState("fp-1")
		Expect(state.CurrentToken).To(Equal(int64(5)))
		Expect(state.Deleted).To(BeFalse())
	})
})
