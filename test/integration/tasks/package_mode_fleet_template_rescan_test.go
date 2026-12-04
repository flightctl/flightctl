package tasks_test

import (
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("PackageModeFleetTemplateRescan", func() {
	f := newOsGuardFixture()

	Context("when an organization is reset", func() {
		It("should scan fleets the completed migration had already passed", func() {
			f.createFleet("first", "quay.io/org/os:v2", nil)
			f.forwardTask().Poll(f.ctx, f.orgID)
			Expect(f.image("first")).To(Equal(osGuardHelperForm))

			f.createFleet("second", "quay.io/org/os:v9", nil)
			f.forwardTask().Poll(f.ctx, f.orgID)
			Expect(f.image("second")).To(Equal("quay.io/org/os:v9"),
				"a completed migration must not revisit the organization")

			Expect(packagemode.ResetForwardOsGuardScan(f.ctx, f.checkpointSvc, f.orgID)).To(Succeed())

			firstBefore := f.resourceVersion("first")
			f.forwardTask().Poll(f.ctx, f.orgID)
			Expect(f.image("second")).To(Equal("{{ if deviceHasImageMode }}quay.io/org/os:v9{{ end }}"))
			Expect(f.resourceVersion("first")).To(Equal(firstBefore),
				"a rescan must not rewrite a fleet that is already guarded")
		})

		It("should be idempotent and leave a rollback's progress alone", func() {
			f.createFleet("guarded", osGuardHelperForm, nil)
			f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
			rolledBack := f.resourceVersion("guarded")

			Expect(packagemode.ResetForwardOsGuardScan(f.ctx, f.checkpointSvc, f.orgID)).To(Succeed())
			Expect(packagemode.ResetForwardOsGuardScan(f.ctx, f.checkpointSvc, f.orgID)).To(Succeed())

			// The rollback's own state is untouched, so it still reports done.
			f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
			Expect(f.resourceVersion("guarded")).To(Equal(rolledBack))
		})
	})

	Context("when the task is disabled", func() {
		It("should neither rewrite fleets nor record progress", func() {
			f.createFleet("literal", "quay.io/org/os:v2", nil)
			before := f.resourceVersion("literal")

			disabled := f.baseConfig
			disabled.Disabled = true
			f.task(disabled).Poll(f.ctx, f.orgID)

			Expect(f.resourceVersion("literal")).To(Equal(before))

			// Nothing was recorded, so enabling the task still does the work.
			f.forwardTask().Poll(f.ctx, f.orgID)
			Expect(f.image("literal")).To(Equal(osGuardHelperForm))
		})
	})
})
