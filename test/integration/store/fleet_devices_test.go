package store_test

import (
	"context"
	"encoding/json"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	vulnerabilityfindingstore "github.com/flightctl/flightctl/internal/store/vulnerabilityfinding"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Devices of a fleet that was created again", func() {
	DescribeTable("When the fleet is queried or changed it should use only its own devices", func(assigned bool, want int) {
		ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
		log := flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(testdb.DeleteTestDB(context.WithoutCancel(ctx), log, cfg, created, dbName)).To(Succeed())
		})
		db := created.WithContext(ctx)
		exec := func(sql string, args ...any) {
			GinkgoHelper()
			Expect(db.Exec(sql, args...).Error).To(Succeed(), sql)
		}
		text := func(sql string, args ...any) string {
			GinkgoHelper()
			var values []string
			Expect(db.Raw(sql, args...).Scan(&values).Error).To(Succeed(), sql)
			Expect(values).To(HaveLen(1), sql)
			return values[0]
		}
		asJSON := func(annotations map[string]string) string {
			GinkgoHelper()
			encoded, err := json.Marshal(annotations)
			Expect(err).NotTo(HaveOccurred())
			return string(encoded)
		}

		org := uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationstore.NewOrganizationStore(db), org)).To(Succeed())
		createFleet := func() {
			GinkgoHelper()
			exec(`INSERT INTO fleets (org_id, name, annotations, spec, status) VALUES (?, 'edge', ?, '{}', '{}')`,
				org, asJSON(map[string]string{domain.FleetAnnotationTemplateVersion: "v2"}))
		}
		createFleet()
		exec(`INSERT INTO devices (org_id, name, owner, resource_version, annotations, spec, status) VALUES (?, 'member', 'Fleet/edge', 1, ?, '{}',
			'{"config": {"renderedVersion": "1"}, "summary": {"status": "Online"}, "updated": {"status": "UpToDate"}, "os": {"image": "os:1", "imageDigest": "sha256:1"}}')`,
			org, asJSON(map[string]string{
				domain.DeviceAnnotationSelectedForRollout: "", domain.DeviceAnnotationTemplateVersion: "v2",
				domain.DeviceAnnotationRenderedTemplateVersion: "v1", domain.DeviceAnnotationRenderedVersion: "1",
			}))
		exec(`DELETE FROM fleets WHERE org_id = ?`, org)
		createFleet()
		if assigned {
			exec(`UPDATE devices SET owner_uid = (SELECT uid FROM fleets WHERE org_id = ?) WHERE org_id = ?`, org, org)
		}
		fleetUID := uuid.MustParse(text(`SELECT uid::text FROM fleets WHERE org_id = ?`, org))
		Expect(text(`SELECT owner FROM devices WHERE org_id = ?`, org)).To(Equal("Fleet/edge"))
		fleets, devices := fleetstore.NewFleetStore(db, log), devicestore.NewDeviceStore(db, log)

		list, err := fleets.List(ctx, org, store.ListParams{}, fleetstore.ListWithDevicesSummary(true))
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
		summary := list.Items[0].Status.DevicesSummary
		Expect(summary.Total).To(BeEquivalentTo(want))
		Expect(summary.SummaryStatus).To(HaveLen(want))

		rollouts, err := fleets.ListRolloutDeviceSelection(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(rollouts.Items).To(HaveLen(want))
		budgets, err := fleets.ListDisruptionBudgetFleets(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(budgets.Items).To(HaveLen(want))
		counts, err := devices.CompletionCounts(ctx, org, fleetUID, "v2", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(counts).To(HaveLen(want))
		digests, err := vulnerabilityfindingstore.NewVulnerabilityFindingStore(db, log).ListFleetDeviceImageDigests(ctx, org, fleetUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(digests).To(HaveLen(want))

		Expect(devices.SetOutOfDate(ctx, org, fleetUID)).To(Succeed())
		Expect(text(`SELECT status->'updated'->>'status' FROM devices WHERE org_id = ?`, org)).To(Equal(lo.Ternary(assigned, "OutOfDate", "UpToDate")))
		Expect(devices.UnmarkRolloutSelection(ctx, org, fleetUID)).To(Succeed())
		Expect(text(`SELECT (jsonb_exists(annotations, ?))::text FROM devices WHERE org_id = ?`, domain.DeviceAnnotationSelectedForRollout, org)).To(Equal(lo.Ternary(assigned, "false", "true")))
	},
		Entry("and ignore those of the deleted fleet", false, 0),
		Entry("and include those that were assigned to it", true, 1),
	)
})
