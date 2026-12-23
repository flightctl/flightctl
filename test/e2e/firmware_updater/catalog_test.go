//go:build firmware_e2e

package firmware_updater_test

import (
	"net/http"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentconfig "github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Firmware updater catalog and policy", Serial, Label("firmware-updater", "agent", e2e.NeedVMLabel, "slow"), func() {
	catalog := newCatalogFixture()

	Context("administrator catalog", func() {
		It("refreshes approved catalog policy without replacing the device target or OS", func(ctx SpecContext) {
			verifyCatalogPolicyRefresh(ctx, catalog)
		})

		It("retains the revoked policy across an agent service restart", func(ctx SpecContext) {
			verifyRevokedPolicyRetention(ctx, catalog)
		})

		DescribeTable("rejects invalid firmware intent without changing the rendered version",
			func(ctx SpecContext, changeUpdater func(*v1beta1.FirmwareUpdaterSpec), field, reason string) {
				harness := e2e.GetWorkerHarness()

				By("Activating an approved catalog release for this spec")
				release := newCatalogRelease("catalog-" + harness.GetTestIDFromContext())
				catalog.approve(release)
				catalog.activate(ctx)

				By("Enrolling a device and recording its baseline rendered version")
				deviceID, _ := harness.EnrollAndWaitForOnlineStatus()
				baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
				Expect(err).NotTo(HaveOccurred())

				By("Submitting the invalid firmware intent through the Device API")
				firmware := firmwareIntent(release)
				changeUpdater(&firmware.Updater)
				patch := v1beta1.PatchRequest{{Op: "add", Path: "/spec/firmware", Value: firmware}}
				result, err := harness.Client.PatchDeviceWithApplicationJSONPatchPlusJSONBodyWithResponse(ctx, deviceID, patch)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.StatusCode()).To(Equal(http.StatusBadRequest))
				Expect(result.JSON400).NotTo(BeNil())
				Expect(result.JSON400.Message).To(And(ContainSubstring(field), ContainSubstring(reason)))

				By("Observing unchanged firmware intent and rendered version through the public API")
				Consistently(func(g Gomega) {
					device, err := harness.GetDevice(deviceID)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(device.Spec).NotTo(BeNil())
					g.Expect(device.Spec.Firmware).To(BeNil())
					renderedVersion, err := e2e.GetRenderedVersion(device)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(renderedVersion).To(Equal(baseline))
				}, time.Duration(agentconfig.DefaultSpecFetchInterval), util.POLLING).Should(Succeed())
			},
			Entry("when an exact release is unapproved",
				func(updater *v1beta1.FirmwareUpdaterSpec) { updater.Version = "2.0.0" },
				"spec.firmware.updater", "not found"),
			Entry("when approved release configuration violates its schema",
				func(updater *v1beta1.FirmwareUpdaterSpec) { updater.Config["channel"] = 1 },
				"spec.firmware.updater.config.channel", "expected string"),
		)
	})
})
