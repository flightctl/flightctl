package store_test

import (
	"context"
	"fmt"
	"strings"

	imagebuilderstore "github.com/flightctl/flightctl/internal/imagebuilder_api/store"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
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

var _ = Describe("Filters by UID", func() {
	var (
		ctx        context.Context
		log        *logrus.Logger
		db         *gorm.DB
		orgA, orgB uuid.UUID
	)

	// Each organization gets one object of each type, with the same names.
	objects := []string{
		`INSERT INTO repositories (org_id, name, spec) VALUES (@org, 'repo', '{}')`,
		`INSERT INTO resource_syncs (org_id, name, spec) VALUES (@org, 'sync', '{"repository": "repo"}')`,
		`INSERT INTO fleets (org_id, name, owner, spec) VALUES (@org, 'fleet', 'ResourceSync/sync', '{"template": {"spec": {"os": {"catalogItemRef": {"catalog": "catalog", "item": "item"}}}}}')`,
		`INSERT INTO devices (org_id, name, owner, spec, labels, annotations) VALUES (@org, 'device', 'Fleet/fleet', '{}', '{"site": "a"}', '{"device-controller/conflictPaused": "true"}')`,
		`INSERT INTO template_versions (org_id, name, fleet_name) VALUES (@org, 'v1', 'fleet')`,
		`INSERT INTO catalogs (org_id, name, spec) VALUES (@org, 'catalog', '{}')`,
		`INSERT INTO catalog_items (org_id, catalog_name, app_name, owner, spec) VALUES (@org, 'catalog', 'item', 'ResourceSync/sync', '{}')`,
		`INSERT INTO certificate_signing_requests (org_id, name, spec) VALUES (@org, 'credential', '{}')`,
		`INSERT INTO enrollment_requests (org_id, name, spec, status) VALUES (@org, 'device', '{}', '{"enrollmentCertificateName": "credential"}')`,
		`INSERT INTO enrollment_approval_policies (org_id, name, certificate_name, spec) VALUES (@org, 'policy', 'credential', '{}')`,
		`INSERT INTO enrollment_hook_policies (org_id, name, spec) VALUES (@org, 'hooks', '{}')`,
		`INSERT INTO auth_providers (org_id, name, spec) VALUES (@org, 'provider', '{}')`,
		`INSERT INTO label_sync_mappings (org_id, name, spec) VALUES (@org, 'mapping', '{}')`,
		`INSERT INTO image_builds (org_id, name, spec) VALUES (@org, 'build', '{}')`,
		`INSERT INTO image_exports (org_id, name, spec) VALUES (@org, 'export', '{"source": {"imageBuildRef": "build"}}')`,
		`INSERT INTO image_promotions (org_id, name, spec) VALUES (@org, 'promotion', '{"source": {"imageBuildRef": "build"}}')`,
		`INSERT INTO events (org_id, name, involved_object_kind, involved_object_name, involved_object_uid)
			SELECT org_id, gen_random_uuid()::text, 'Device', name, uid FROM devices WHERE org_id = @org`,
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, created, dbName)).To(Succeed()) })
		db = created.WithContext(ctx)
		orgA, orgB = uuid.New(), uuid.New()
		for _, org := range []uuid.UUID{orgA, orgB} {
			Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), org)).To(Succeed())
			for _, object := range objects {
				Expect(db.Exec(object, map[string]any{"org": org}).Error).To(Succeed(), object)
			}
		}
	})

	uidIn := func(column string, org uuid.UUID) string {
		GinkgoHelper()
		table, name, _ := strings.Cut(column, ".")
		var uids []string
		Expect(db.Raw(fmt.Sprintf("SELECT %s FROM %s WHERE org_id = ?", name, table), org).Scan(&uids).Error).To(Succeed())
		Expect(uids).To(HaveLen(1))
		return uids[0]
	}
	selecting := func(filter, uid string) store.ListParams {
		GinkgoHelper()
		fieldSelector, err := selector.NewFieldSelector(fmt.Sprintf(filter, uid))
		Expect(err).NotTo(HaveOccurred())
		return store.ListParams{FieldSelector: fieldSelector}
	}

	DescribeTable("When objects are selected by UID it should return only those of the organization", func(filter, column string, list func(org uuid.UUID) any) {
		count := func(uid string) int64 {
			GinkgoHelper()
			query, err := store.ListQuery(list(orgA)).BuildNoOrder(ctx, db, orgA, selecting(filter, uid))
			Expect(err).NotTo(HaveOccurred())
			var number int64
			Expect(query.Count(&number).Error).To(Succeed())
			return number
		}
		Expect(count(uidIn(column, orgA))).To(BeEquivalentTo(1))
		Expect(count(uidIn(column, orgB))).To(BeZero(), "the object belongs to another organization")
		Expect(count(uuid.NewString())).To(BeZero())
	},
		Entry("fleets", "metadata.uid=%s", "fleets.uid", func(uuid.UUID) any { return &model.Fleet{} }),
		Entry("devices", "metadata.uid=%s", "devices.uid", func(uuid.UUID) any { return &model.Device{} }),
		Entry("repositories", "metadata.uid=%s", "repositories.uid", func(uuid.UUID) any { return &model.Repository{} }),
		Entry("resource syncs", "metadata.uid=%s", "resource_syncs.uid", func(uuid.UUID) any { return &model.ResourceSync{} }),
		Entry("template versions", "metadata.uid=%s", "template_versions.uid", func(uuid.UUID) any { return &model.TemplateVersion{} }),
		Entry("catalogs", "metadata.uid=%s", "catalogs.uid", func(uuid.UUID) any { return &model.Catalog{} }),
		Entry("catalog items", "metadata.uid=%s", "catalog_items.uid", func(org uuid.UUID) any { return &model.CatalogItem{OrgID: org} }),
		Entry("certificate signing requests", "metadata.uid=%s", "certificate_signing_requests.uid", func(uuid.UUID) any { return &model.CertificateSigningRequest{} }),
		Entry("enrollment requests", "metadata.uid=%s", "enrollment_requests.uid", func(uuid.UUID) any { return &model.EnrollmentRequest{} }),
		Entry("enrollment approval policies", "metadata.uid=%s", "enrollment_approval_policies.uid", func(uuid.UUID) any { return &model.EnrollmentApprovalPolicy{} }),
		Entry("enrollment hook policies", "metadata.uid=%s", "enrollment_hook_policies.uid", func(uuid.UUID) any { return &model.EnrollmentHookPolicy{} }),
		Entry("authentication providers", "metadata.uid=%s", "auth_providers.uid", func(uuid.UUID) any { return &model.AuthProvider{} }),
		Entry("label sync mappings", "metadata.uid=%s", "label_sync_mappings.id", func(uuid.UUID) any { return &model.LabelSyncMapping{} }),
		Entry("image builds", "metadata.uid=%s", "image_builds.uid", func(uuid.UUID) any { return &imagebuilderstore.ImageBuild{} }),
		Entry("image exports", "metadata.uid=%s", "image_exports.uid", func(uuid.UUID) any { return &imagebuilderstore.ImageExport{} }),
		Entry("image promotions", "metadata.uid=%s", "image_promotions.uid", func(uuid.UUID) any { return &imagebuilderstore.ImagePromotion{} }),
		Entry("events", "metadata.uid=%s", "events.name", func(uuid.UUID) any { return &model.Event{} }),
		Entry("fleets of a resource sync", "metadata.ownerUid=%s", "resource_syncs.uid", func(uuid.UUID) any { return &model.Fleet{} }),
		Entry("devices of a fleet", "metadata.ownerUid=%s", "fleets.uid", func(uuid.UUID) any { return &model.Device{} }),
		Entry("template versions of a fleet", "metadata.ownerUid=%s", "fleets.uid", func(uuid.UUID) any { return &model.TemplateVersion{} }),
		Entry("catalog items of a resource sync", "metadata.ownerUid=%s", "resource_syncs.uid", func(org uuid.UUID) any { return &model.CatalogItem{OrgID: org} }),
		Entry("catalog items of a catalog", "metadata.catalogUid=%s", "catalogs.uid", func(org uuid.UUID) any { return &model.CatalogItem{OrgID: org} }),
		Entry("catalog items of a fleet", "fleetUid in (%s)", "fleets.uid", func(org uuid.UUID) any { return &model.CatalogItem{OrgID: org} }),
		Entry("resource syncs of a repository", "repositoryUid=%s", "repositories.uid", func(uuid.UUID) any { return &model.ResourceSync{} }),
		Entry("devices of a credential", "enrollmentCertificateUid=%s", "certificate_signing_requests.uid", func(uuid.UUID) any { return &model.Device{} }),
		Entry("enrollment requests of a credential", "status.enrollmentCertificateUid=%s", "certificate_signing_requests.uid", func(uuid.UUID) any { return &model.EnrollmentRequest{} }),
		Entry("enrollment approval policies of a credential", "status.certificateUid=%s", "certificate_signing_requests.uid", func(uuid.UUID) any { return &model.EnrollmentApprovalPolicy{} }),
		Entry("image exports of a build", "imageBuildUid=%s", "image_builds.uid", func(uuid.UUID) any { return &imagebuilderstore.ImageExport{} }),
		Entry("image promotions of a build", "imageBuildUid=%s", "image_builds.uid", func(uuid.UUID) any { return &imagebuilderstore.ImagePromotion{} }),
		Entry("events of a device", "involvedObject.uid=%s", "devices.uid", func(uuid.UUID) any { return &model.Event{} }),
	)

	DescribeTable("When devices are selected by UID it should also work for labels, resuming, and lists", func(filter, column string) {
		devices := devicestore.NewDeviceStore(db, log)
		own, foreign := selecting(filter, uidIn(column, orgA)), selecting(filter, uidIn(column, orgB))

		labels, err := devices.Labels(ctx, orgA, own)
		Expect(err).NotTo(HaveOccurred())
		Expect(labels).To(ConsistOf("site=a"))
		labels, err = devices.Labels(ctx, orgA, foreign)
		Expect(err).NotTo(HaveOccurred())
		Expect(labels).To(BeEmpty())

		list, err := devices.List(ctx, orgA, devicestore.DeviceListParams{ListParams: own})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))

		resumed, _, err := devices.RemoveConflictPausedAnnotation(ctx, orgA, foreign)
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed).To(BeZero())
		resumed, _, err = devices.RemoveConflictPausedAnnotation(ctx, orgA, own)
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed).To(BeEquivalentTo(1))
	},
		Entry("of a device", "metadata.uid=%s", "devices.uid"),
		Entry("of their fleet", "metadata.ownerUid=%s", "fleets.uid"),
		Entry("of their credential", "enrollmentCertificateUid=%s", "certificate_signing_requests.uid"),
	)

	It("When fleets are listed with their devices it should select them by UID", func() {
		list, err := fleetstore.NewFleetStore(db, log).List(ctx, orgA, selecting("metadata.uid=%s", uidIn("fleets.uid", orgA)), fleetstore.ListWithDevicesSummary(true))
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
		Expect(list.Items[0].Status.DevicesSummary.Total).To(BeEquivalentTo(1))
	})
})
