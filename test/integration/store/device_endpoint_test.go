package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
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

var _ = Describe("Device endpoint index", func() {
	const name = "endpoint-device"
	var (
		ctx       context.Context
		log       *logrus.Logger
		cfg       *config.Config
		db        *gorm.DB
		dbName    string
		org       uuid.UUID
		devices   devicestore.Store
		endpoints *deviceendpoint.Store
	)

	createDevice := func(orgID uuid.UUID, deviceName string) *domain.Device {
		testutil.CreateTestDevice(ctx, devices, orgID, deviceName, nil, nil, nil)
		device, err := devices.Get(ctx, orgID, deviceName)
		Expect(err).NotTo(HaveOccurred())
		return device
	}
	readEndpoints := func(orgID uuid.UUID, kind string) []string {
		var result []string
		Expect(db.Table("device_endpoints").Where("org_id = ? AND device_name = ? AND type = ?", orgID, name, kind).
			Pluck("endpoint", &result).Error).To(Succeed())
		return result
	}
	begin := func(orgID uuid.UUID, device *domain.Device, kind string, seeds ...string) uuid.UUID {
		attempt, err := endpoints.Begin(ctx, orgID, device, kind, seeds)
		Expect(err).NotTo(HaveOccurred())
		Expect(attempt).NotTo(Equal(uuid.Nil))
		return attempt
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateEmptyTestDB(ctx, log, "test_device_endpoint_", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed()) })
		Expect(migration.Run(ctx, db, log, false, testEnrollmentSignerName)).To(Succeed())
		devices = devicestore.NewDeviceStore(db, log)
		endpoints = deviceendpoint.NewStore(db)
		Expect(endpoints.InitialMigration(ctx)).To(Succeed())
		org = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), org)).To(Succeed())
	})

	It("When discovery completes it should replace only that device's endpoints of the same type", func() {
		device := createDevice(org, name)
		otherOrg := uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), otherOrg)).To(Succeed())
		begin(otherOrg, createDevice(otherOrg, name), deviceendpoint.OCI, "other.example")
		begin(org, device, "test-type", "same.example")
		begin(org, device, deviceendpoint.OCI, "old.example", "old.example")
		attempt := begin(org, device, deviceendpoint.OCI, "direct.example")
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, attempt, []string{"delta.example:5000"}, false)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("old.example", "direct.example", "delta.example:5000"))
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, attempt, []string{"delta.example:5000"}, true)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("delta.example:5000"))
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, attempt, nil, true)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(BeEmpty())
		Expect(readEndpoints(org, "test-type")).To(ConsistOf("same.example"))
		Expect(readEndpoints(otherOrg, deviceendpoint.OCI)).To(ConsistOf("other.example"))
	})

	It("When paging the union it should find each matching device once in its organization", func() {
		device := func(name string) domain.ObjectReference {
			GinkgoHelper()
			device, err := devices.Get(ctx, org, name)
			Expect(err).NotTo(HaveOccurred())
			return domain.ReferenceTo(domain.DeviceKind, &device.Metadata)
		}
		otherOrg := uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), otherOrg)).To(Succeed())
		begin(org, createDevice(org, "alpha"), deviceendpoint.OCI, "old.example:5000", "new.example")
		begin(org, createDevice(org, "bravo"), deviceendpoint.OCI, "new.example")
		begin(org, createDevice(org, "wrong-port"), deviceendpoint.OCI, "old.example:5001")
		begin(org, createDevice(org, "wrong-type"), "test-type", "new.example")
		begin(otherOrg, createDevice(otherOrg, "other-tenant"), deviceendpoint.OCI, "old.example:5000")

		keys := []string{"old.example:5000", "new.example"}
		first, err := endpoints.ListDevices(ctx, org, deviceendpoint.OCI, keys, "", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(Equal([]domain.ObjectReference{device("alpha")}))
		second, err := endpoints.ListDevices(ctx, org, deviceendpoint.OCI, keys, "alpha", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(Equal([]domain.ObjectReference{device("bravo")}))
		rest, err := endpoints.ListDevices(ctx, org, deviceendpoint.OCI, keys, "bravo", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(rest).To(BeEmpty())
		empty, err := endpoints.ListDevices(ctx, org, deviceendpoint.OCI, nil, "", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(empty).To(BeEmpty())
		_, err = endpoints.ListDevices(ctx, org, deviceendpoint.OCI, keys, "", 0)
		Expect(err).To(HaveOccurred())
	})

	It("When replacing endpoints fails it should keep the previous set", func() {
		device := createDevice(org, name)
		attempt := begin(org, device, deviceendpoint.OCI, "old.example")
		Expect(db.Exec(`ALTER TABLE device_endpoints ADD CHECK (endpoint <> 'blocked.example')`).Error).To(Succeed())
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, attempt, []string{"blocked.example"}, true)).NotTo(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("old.example"))
	})

	It("When discovery is superseded or the device is replaced it should leave newer rows intact", func() {
		device := createDevice(org, name)
		oldAttempt := begin(org, device, deviceendpoint.OCI, "old.example")
		newAttempt := begin(org, device, deviceendpoint.OCI)
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, newAttempt, []string{"new.example"}, true)).To(Succeed())
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, oldAttempt, nil, true)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("new.example"))

		Expect(db.Exec("UPDATE devices SET generation = generation + 1 WHERE org_id = ? AND name = ?", org, name).Error).To(Succeed())
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, newAttempt, nil, true)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("new.example"))

		deleted, err := devices.Delete(ctx, org, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).NotTo(Equal(uuid.Nil))
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(BeEmpty())
		recreated := createDevice(org, name)
		begin(org, recreated, deviceendpoint.OCI, "recreated.example")
		stale, err := endpoints.Begin(ctx, org, device, deviceendpoint.OCI, []string{"stale.example"})
		Expect(err).NotTo(HaveOccurred())
		Expect(stale).To(Equal(uuid.Nil))
		Expect(endpoints.Record(ctx, org, device, deviceendpoint.OCI, newAttempt, nil, true)).To(Succeed())
		Expect(readEndpoints(org, deviceendpoint.OCI)).To(ConsistOf("recreated.example"))
	})
})
