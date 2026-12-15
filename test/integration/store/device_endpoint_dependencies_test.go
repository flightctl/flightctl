package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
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

var _ = Describe("DeviceStore OCI endpoint dependencies", func() {
	const name = "rendered-device"
	var (
		ctx    context.Context
		log    *logrus.Logger
		cfg    *config.Config
		dbName string
		db     *gorm.DB
		orgID  uuid.UUID
		device *devicestore.DeviceStore
		refs   dependencyrefstore.Store
	)

	stored := func() model.Device {
		var d model.Device
		Expect(db.WithContext(ctx).Take(&d, "org_id = ? AND name = ?", orgID, name).Error).To(Succeed())
		return d
	}
	endpoint := func(fingerprint string) model.OCIEndpointDependency {
		return model.OCIEndpointDependency{Endpoint: "quay.io", Fingerprint: fingerprint}
	}
	replace := func(deps []model.OCIEndpointDependency, refsOnly bool, version, image string) error {
		_, _, _, err := device.Mutate(ctx, orgID, name, nil, func(m *devicestore.DeviceMutation) error {
			if err := m.RequireExisting(); err != nil {
				return err
			}
			m.OCIEndpointDependencies = &deps
			m.OCIEndpointDependenciesOnly = refsOnly
			if !refsOnly {
				(*m.Device.Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion] = version
				m.Rendered = &devicestore.DeviceRendered{OsImage: image}
			}
			return nil
		})
		return err
	}
	assertRefs := func(fingerprint string) {
		rows, err := refs.ListByRefType(ctx, orgID, model.DependencyRefTypeOCIEndpoint)
		Expect(err).ToNot(HaveOccurred())
		if fingerprint == "" {
			Expect(rows).To(BeEmpty())
		} else {
			Expect(rows).To(HaveLen(1))
			Expect(rows[0].ResourceKey).To(Equal("oci-endpoint:quay.io"))
			Expect(rows[0].Fingerprint).To(Equal(lo.ToPtr(fingerprint)))
		}
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateEmptyTestDB(ctx, log, "endpoint_dependencies_", store.InitDB)
		Expect(err).ToNot(HaveOccurred())
		Expect(migration.Run(ctx, db, log, false, "test.example/issuer")).To(Succeed())
		orgID = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), orgID)).To(Succeed())
		device = devicestore.NewDeviceStore(db, log)
		refs = dependencyrefstore.NewDependencyRefStore(db, log)
		_, err = device.Create(ctx, orgID, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)}, Spec: &domain.DeviceSpec{}}, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(replace([]model.OCIEndpointDependency{endpoint("previous")}, false, "1", "previous-image")).To(Succeed())
		Expect(refs.ReplaceByStandaloneDevice(ctx, orgID, name, []model.DependencyRef{{RefType: "git", ResourceKey: "git:example.com", DeviceName: lo.ToPtr(name)}})).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("When an unchanged render refreshes or clears endpoints it should leave the device row and config rows untouched", func() {
		before := stored()
		Expect(replace([]model.OCIEndpointDependency{endpoint("refreshed")}, true, "", "")).To(Succeed())
		assertRefs("refreshed")
		Expect(stored()).To(Equal(before))
		Expect(replace([]model.OCIEndpointDependency{}, true, "", "")).To(Succeed())
		assertRefs("")
		Expect(stored()).To(Equal(before))
		configRows, err := refs.ListByRefType(ctx, orgID, "git")
		Expect(err).ToNot(HaveOccurred())
		Expect(configRows).To(HaveLen(1))
		Expect(configRows[0].ResourceKey).To(Equal("git:example.com"))
	})

	DescribeTable("When dependency insertion fails it should roll back the entire mutation",
		func(refsOnly bool) {
			before := stored()
			duplicate := endpoint("uncommitted")
			Expect(replace([]model.OCIEndpointDependency{duplicate, duplicate}, refsOnly, "2", "uncommitted-image")).To(MatchError(flterrors.ErrDuplicateName))
			Expect(stored()).To(Equal(before))
			assertRefs("previous")
			configRows, err := refs.ListByRefType(ctx, orgID, "git")
			Expect(err).ToNot(HaveOccurred())
			Expect(configRows).To(HaveLen(1))
		},
		Entry("during publication", false),
		Entry("during a dependency-only refresh", true),
	)

	It("When another publication wins it should retry the payload comparison before replacing endpoints", func() {
		writer := devicestore.NewDeviceStore(db, log)
		device.SetIntegrationTestCreateOrUpdateCallback(func() {
			_, _, _, err := writer.Mutate(ctx, orgID, name, nil, func(m *devicestore.DeviceMutation) error {
				(*m.Device.Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion] = "2"
				m.Rendered = &devicestore.DeviceRendered{OsImage: "newer-image"}
				m.OCIEndpointDependencies = lo.ToPtr([]model.OCIEndpointDependency{endpoint("newer")})
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
		})
		var attempts int
		_, _, _, err := device.Mutate(ctx, orgID, name, nil, func(m *devicestore.DeviceMutation) error {
			attempts++
			payload, err := m.StoredRendered()
			if err != nil {
				return err
			}
			if payload.OsImage != "previous-image" {
				return store.ErrMutateSkipWrite
			}
			m.OCIEndpointDependencies = lo.ToPtr([]model.OCIEndpointDependency{endpoint("stale")})
			m.OCIEndpointDependenciesOnly = true
			return nil
		}, devicestore.WithStoredRendered())
		Expect(err).ToNot(HaveOccurred())
		Expect(attempts).To(Equal(2))
		Expect(stored().RenderedOs.Data.Image).To(Equal("newer-image"))
		assertRefs("newer")
	})

	It("When the device is deleted it should remove only its OCI rows", func() {
		otherOrg := uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), otherOrg)).To(Succeed())
		for _, control := range []struct {
			orgID uuid.UUID
			name  string
		}{{orgID, "surviving-device"}, {otherOrg, name}} {
			_, err := device.Create(ctx, control.orgID, &domain.Device{Metadata: domain.ObjectMeta{Name: &control.name}, Spec: &domain.DeviceSpec{}}, nil)
			Expect(err).ToNot(HaveOccurred())
			_, _, _, err = device.Mutate(ctx, control.orgID, control.name, nil, func(m *devicestore.DeviceMutation) error {
				m.Rendered = &devicestore.DeviceRendered{OsImage: "control-image"}
				m.OCIEndpointDependencies = lo.ToPtr([]model.OCIEndpointDependency{endpoint("control")})
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
		}
		deleted, err := device.Delete(ctx, orgID, name, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(deleted).To(BeTrue())
		rows, err := refs.ListByRefType(ctx, orgID, model.DependencyRefTypeOCIEndpoint)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(ConsistOf(HaveField("DeviceName", lo.ToPtr("surviving-device"))))
		rows, err = refs.ListByRefType(ctx, otherOrg, model.DependencyRefTypeOCIEndpoint)
		Expect(err).ToNot(HaveOccurred())
		Expect(rows).To(ConsistOf(HaveField("DeviceName", lo.ToPtr(name))))
		configRows, err := refs.ListByRefType(ctx, orgID, "git")
		Expect(err).ToNot(HaveOccurred())
		Expect(configRows).To(ConsistOf(HaveField("DeviceName", lo.ToPtr(name))))
	})

	It("When a hard delete wins before a refresh it should prevent orphan endpoints", func() {
		device.SetIntegrationTestCreateOrUpdateCallback(func() {
			deleted, err := device.Delete(ctx, orgID, name, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(deleted).To(BeTrue())
		})
		Expect(replace([]model.OCIEndpointDependency{endpoint("stale")}, true, "", "")).To(MatchError(flterrors.ErrResourceNotFound))
		assertRefs("")
	})
})
