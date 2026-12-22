package rollout_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Rollout Policies", Label("rollout"), func() {
	var (
		ctx context.Context
		tc  *TestContext
	)

	BeforeEach(func() {
		// Get harness and context directly - no shared package-level variables
		harness := e2e.GetWorkerHarness()
		testCtx := e2e.GetWorkerContext()

		// Initialize the test context
		ctx = testCtx
		testID := harness.GetTestIDFromContext()
		GinkgoWriter.Printf("Test ID: %s\n", testID)
		tc = setupTestContext(ctx)

	})

	AfterEach(func() {
		for i, harness := range tc.harnesses {
			if harness != nil {
				GinkgoWriter.Printf("Cleaning up harness for rollout worker %d\n", i)
				err := harness.CleanUpAllTestResources()
				if err != nil {
					Fail(fmt.Sprintf("Error cleaning up test resources: %v", err))
				}
				e2e.Cleanup(harness)
			}
		}
		tc.harnesses = nil
		tc.deviceIDs = nil

	})

	Context("Multi Device Selection", Label("79648"), func() {
		It("should select devices correctly based on BatchSequence strategy", Label("sanity"), func() {
			By("create a fleet and Enroll devices into the fleet")

			madridSelector := map[string]string{labelSite: siteMadrid}
			bsq1 := api.BatchSequence{
				Sequence: &[]api.Batch{
					{
						Selector: &api.LabelSelector{MatchLabels: &madridSelector},
						Limit:    intLimit(1),
					},
					{
						Selector: &api.LabelSelector{MatchLabels: &madridSelector},
						Limit:    percentageLimit("50%"),
					},
				},
			}

			labelsList := []map[string]string{
				{labelSite: siteMadrid},
				{labelSite: siteMadrid},
				{labelSite: siteMadrid},
				{labelSite: siteParis},
			}

			err := tc.setupFleetAndDevices(ctx, 4, labelsList)
			Expect(err).ToNot(HaveOccurred())
			GinkgoWriter.Printf("Fleet and devices setup completed\n")

			architecture := ""
			for index, deviceID := range tc.deviceIDs {
				reportedArchitecture := tc.harness.WaitForDeviceReportedLabel(deviceID, labelSystemInfoArchitecture, util.LONGTIMEOUT)
				if index == 0 {
					architecture = reportedArchitecture
				} else {
					Expect(reportedArchitecture).To(Equal(architecture), "all pool VMs should report the same architecture")
				}
			}
			madridSelector[labelSystemInfoArchitecture] = architecture

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			// Update fleet with template
			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(bsq1, lo.ToPtr(api.Percentage("50%")), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			By("Verifying the first batch selects 1 device")

			tc.harness.WaitForBatchStart(fleetName, 0)

			By("Verifying the first batch selects 1 device")
			selectedDevices, err := tc.harness.GetSelectedDevicesForBatch(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(selectedDevices)).To(Equal(1))
			Expect((*selectedDevices[0].Metadata.Labels)[labelSite]).To(Equal(siteMadrid))
			Expect((*selectedDevices[0].Metadata.Labels)[labelSystemInfoArchitecture]).To(Equal(architecture))

			tc.harness.WaitForBatchStart(fleetName, 1)

			By("Verifying the second batch selects 50% of remaining devices")
			selectedDevices, err = tc.harness.GetSelectedDevicesForBatch(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(selectedDevices)).To(Equal(1))
			Expect((*selectedDevices[0].Metadata.Labels)[labelSite]).To(Equal(siteMadrid))
			Expect((*selectedDevices[0].Metadata.Labels)[labelSystemInfoArchitecture]).To(Equal(architecture))

			Expect(err).ToNot(HaveOccurred())
			By("Here we expect remaining 2 devices to be selected")
			tc.harness.WaitForBatchStart(fleetName, 2)
			selectedDevices, err = tc.harness.GetSelectedDevicesForBatch(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(selectedDevices)).To(Equal(2))
			for _, device := range selectedDevices {
				Expect((*device.Metadata.Labels)[labelSystemInfoArchitecture]).To(Equal(architecture))
			}

			By("Verifying the application is updated on all devices")
			tc.harness.WaitForBatchStart(fleetName, 3)
			err = tc.verifyAllDevicesUpdated(4)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("One-time maintenance windows", Label("slow"), func() {
		It("When a rollout is blocked by an expired one-time window it should honor the update timeout", Label("slow"), func() {
			By("enrolling a device selected by the rollout")
			err := tc.setupFleetAndDevices(ctx, 1, []map[string]string{{}})
			Expect(err).NotTo(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).NotTo(HaveOccurred())
			timeZone := api.TimeZone("UTC")
			now := time.Now().UTC().Add(-48 * time.Hour)
			expiredWindow := api.OneTimeWindow{
				Date:               now.Format("2006-01-02"),
				StartTime:          now.Format("15:04"),
				StartGraceDuration: "1m",
			}
			deviceSpec.UpdatePolicy = &api.DeviceUpdatePolicySpec{
				DownloadSchedule: &api.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]api.OneTimeWindow{expiredWindow},
				},
				UpdateSchedule: &api.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]api.OneTimeWindow{expiredWindow},
				},
			}

			batchSequence := api.BatchSequence{Sequence: &[]api.Batch{{Limit: intLimit(1)}}}
			fleetSpec := createFleetSpec(batchSequence, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec)
			updateTimeout := "30s"
			fleetSpec.RolloutPolicy.DefaultUpdateTimeout = &updateTimeout
			Expect(tc.harness.CreateOrUpdateTestFleet(fleetName, fleetSpec)).To(Succeed())

			By("waiting for the rollout to select the device")
			tc.harness.WaitForBatchStart(fleetName, 0)

			By("waiting for the selected device to be rendered")
			renderedAt := waitForSelectedDeviceRender(tc.harness, fleetName)

			By("waiting for the rollout to suspend at the configured timeout")
			tc.harness.WaitForFleetUpdateToFail(fleetName)
			rolloutDuration := time.Since(renderedAt)
			Expect(rolloutDuration).To(BeNumerically(">=", 25*time.Second))
			Expect(rolloutDuration).To(BeNumerically("<", 3*time.Minute))
			rolloutStatus, err := tc.harness.GetRolloutStatus(fleetName)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolloutStatus.Message).To(ContainSubstring("timed out=1"))
		})

		It("When the update window is open but download is not admitted it should still honor the rollout timeout", Label("slow"), func() {
			By("enrolling a device selected by the rollout")
			err := tc.setupFleetAndDevices(ctx, 1, []map[string]string{{}})
			Expect(err).NotTo(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).NotTo(HaveOccurred())
			timeZone := api.TimeZone("UTC")
			now := time.Now().UTC()
			expiredDownloadWindow := api.OneTimeWindow{
				Date:               now.Add(-48 * time.Hour).Format("2006-01-02"),
				StartTime:          now.Add(-48 * time.Hour).Format("15:04"),
				StartGraceDuration: "1m",
			}
			openUpdateWindow := api.OneTimeWindow{
				Date:               now.Add(-1 * time.Minute).Format("2006-01-02"),
				StartTime:          now.Add(-1 * time.Minute).Format("15:04"),
				StartGraceDuration: "1h",
			}
			deviceSpec.UpdatePolicy = &api.DeviceUpdatePolicySpec{
				DownloadSchedule: &api.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]api.OneTimeWindow{expiredDownloadWindow},
				},
				UpdateSchedule: &api.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]api.OneTimeWindow{openUpdateWindow},
				},
			}

			batchSequence := api.BatchSequence{Sequence: &[]api.Batch{{Limit: intLimit(1)}}}
			fleetSpec := createFleetSpec(batchSequence, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec)
			updateTimeout := "30s"
			fleetSpec.RolloutPolicy.DefaultUpdateTimeout = &updateTimeout
			Expect(tc.harness.CreateOrUpdateTestFleet(fleetName, fleetSpec)).To(Succeed())

			By("waiting for the selected device to be rendered")
			tc.harness.WaitForBatchStart(fleetName, 0)
			renderedAt := waitForSelectedDeviceRender(tc.harness, fleetName)

			By("waiting for the rollout to time out despite the open update window")
			tc.harness.WaitForFleetUpdateToFail(fleetName)
			rolloutDuration := time.Since(renderedAt)
			Expect(rolloutDuration).To(BeNumerically(">=", 25*time.Second))
			Expect(rolloutDuration).To(BeNumerically("<", 3*time.Minute))
			rolloutStatus, err := tc.harness.GetRolloutStatus(fleetName)
			Expect(err).NotTo(HaveOccurred())
			Expect(rolloutStatus.Message).To(ContainSubstring("timed out=1"))
		})
	})

	Context("Rollout Disruption Budget", Label("79649"), func() {
		It("should enforce the rollout disruption budget during rollouts", func() {
			By("creating a fleet with disruption budget")

			labelsList := []map[string]string{
				{labelSite: siteMadrid, labelFunction: functionWeb},
				{labelSite: siteMadrid, labelFunction: functionDb},
				{labelSite: siteMadrid, labelFunction: functionWeb},
			}

			err := tc.setupFleetAndDevices(ctx, 3, labelsList)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			deviceVersions, err := tc.prepareNextDeviceVersions()
			Expect(err).ToNot(HaveOccurred())

			fleetSpec := createFleetSpecWithoutDeviceSelection(lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec)
			fleetSpec.RolloutPolicy.DisruptionBudget = createDisruptionBudget(2, lo.ToPtr(2), []string{})

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, fleetSpec)
			Expect(err).ToNot(HaveOccurred())

			unavailableMonitor := tc.startUnavailableDeviceLimitMonitor([]string{}, 1)
			defer unavailableMonitor.cancel()

			By("Verifying that the disruption budget is respected")
			Eventually(tc.checkUnavailableDeviceCounts, TIMEOUT, POLLING).
				WithArguments([]string{}, map[string]int{"": 1}).
				Should(Succeed())
			Expect(readMonitorError(unavailableMonitor.errChan)).ToNot(HaveOccurred())

			err = tc.waitForDeviceVersionsWithMonitor(deviceVersions, unavailableMonitor)
			Expect(err).ToNot(HaveOccurred())
			err = unavailableMonitor.stop()
			Expect(err).ToNot(HaveOccurred())

			By("Verifying all devices are eventually updated")
			err = tc.verifyAllDevicesUpdated(3)
			Expect(err).ToNot(HaveOccurred())

			By("Checking Disruption Budget by Grouping Devices")
			err = tc.updateAppVersion(util.SleepAppTags.V2)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err = tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			deviceVersions, err = tc.prepareNextDeviceVersions()
			Expect(err).ToNot(HaveOccurred())

			fleetSpec = createFleetSpecWithoutDeviceSelection(lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec)
			fleetSpec.RolloutPolicy.DisruptionBudget = createDisruptionBudget(2, nil, []string{labelSite})

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, fleetSpec)
			Expect(err).ToNot(HaveOccurred())

			groupedUnavailableMonitor := tc.startUnavailableDeviceLimitMonitor([]string{labelSite}, 2)
			defer groupedUnavailableMonitor.cancel()

			By("Verifying that the disruption budget is respected")
			Eventually(tc.checkUnavailableDeviceCounts, TIMEOUT, POLLING).
				WithArguments([]string{labelSite}, map[string]int{siteMadrid: 2}).
				Should(Succeed())
			Expect(readMonitorError(groupedUnavailableMonitor.errChan)).ToNot(HaveOccurred())

			err = tc.waitForDeviceVersionsWithMonitor(deviceVersions, groupedUnavailableMonitor)
			Expect(err).ToNot(HaveOccurred())
			err = groupedUnavailableMonitor.stop()
			Expect(err).ToNot(HaveOccurred())

			By("Verifying all devices are eventually updated")
			err = tc.verifyAllDevicesUpdated(3)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Failed Rollout", Label("79650"), func() {
		It("should pause the rollout if the success threshold is not met", func() {
			By("creating a fleet with success threshold")

			bsq2 := api.BatchSequence{
				Sequence: &[]api.Batch{
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteMadrid},
						},
						Limit: intLimit(1),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteParis},
						},
						Limit: intLimit(1),
					},
				},
			}

			labelsList := []map[string]string{
				{labelSite: siteMadrid},
				{labelSite: siteParis},
			}

			err := tc.setupFleetAndDevices(ctx, 2, labelsList)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			deviceVersions := make(map[string]int)
			for _, deviceID := range tc.deviceIDs {
				deviceVersions[deviceID], err = tc.harness.PrepareNextDeviceVersion(deviceID)
				Expect(err).ToNot(HaveOccurred())
			}

			By("Simulating a failure in the first batch")
			Expect(auxSvcs).ToNot(BeNil(), "aux registry required for network failure test")
			regHost, regPort := auxSvcs.Registry.Host, auxSvcs.Registry.Port
			for _, harness := range tc.harnesses {
				h := harness // capture per-iteration
				DeferCleanup(func() { _ = h.FixNetworkFailure(regHost, regPort) })
				err = h.SimulateNetworkFailure(regHost, regPort)
				Expect(err).ToNot(HaveOccurred())
			}

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(bsq2, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			tc.harness.WaitForBatchStart(fleetName, 0)

			tc.harness.WaitForFleetUpdateToFail(fleetName)

			By("Verifying that the rollout is paused due to unmet success threshold")
			rolloutStatus, err := tc.harness.GetRolloutStatus(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(rolloutStatus.Status).To(Equal(api.ConditionStatusFalse), "Rollout Update Status should be false")
			Expect(rolloutStatus.Reason).To(Equal(api.RolloutSuspendedReason), "Rollout should be paused when success threshold is not met")

			By("Fixing the failed device and verifying the rollout continues")
			for _, harness := range tc.harnesses {
				h := harness // capture per-iteration
				err = h.FixNetworkFailure(regHost, regPort)
				Expect(err).ToNot(HaveOccurred())
			}

			// Wait for rollout to continue
			By("Verifying that the rollout is resumed")
			err = tc.harness.WaitForDeviceNewRenderedVersion(tc.deviceIDs[0], deviceVersions[tc.deviceIDs[0]])
			Expect(err).ToNot(HaveOccurred())

			By("Verifying the first device is updated")
			// Verify that the first device is updated
			updatedDevices, err := tc.harness.GetUpdatedDevices(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(updatedDevices)).To(Equal(1), "Only One device should be updated")

			By("Verifying a new rollout can be triggered")
			deviceVersions[tc.deviceIDs[0]], err = tc.harness.PrepareNextDeviceVersion(tc.deviceIDs[0])
			Expect(err).ToNot(HaveOccurred())

			// update Name of app version in device spec to trigger a new rollout
			err = tc.updateAppVersion(util.SleepAppTags.V2)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err = tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(bsq2, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			// Wait for all devices to be updated
			for _, deviceID := range tc.deviceIDs {
				err = tc.harness.WaitForDeviceNewRenderedVersion(deviceID, deviceVersions[deviceID])
				Expect(err).ToNot(HaveOccurred())
			}

			err = tc.verifyAllDevicesUpdated(2)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Template Version Update During Rollout", Label("79651"), func() {
		It("should handle updating template version during an active rollout", func() {
			By("creating a fleet with batch sequence rollout policy")

			bsq3 := api.BatchSequence{
				Sequence: &[]api.Batch{
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteMadrid},
						},
						Limit: intLimit(1),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteParis},
						},
						Limit: intLimit(1),
					},
				},
			}

			labelsList := []map[string]string{
				{labelSite: siteMadrid},
				{labelSite: siteParis},
			}

			err := tc.setupFleetAndDevices(ctx, 2, labelsList)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(bsq3, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the first batch to start rolling out")
			tc.harness.WaitForBatchStart(fleetName, 1)

			By("Updating the fleet template version during rollout")
			err = tc.updateAppVersion(util.SleepAppTags.V2)
			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err = tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(bsq3, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			newRenderedVersion, err := tc.harness.PrepareNextDeviceVersion(tc.deviceIDs[0])
			Expect(err).ToNot(HaveOccurred())

			By("Verifying that devices ae updated to new template version of the updated template")
			for _, deviceID := range tc.deviceIDs {
				err = tc.harness.WaitForDeviceNewRenderedVersion(deviceID, newRenderedVersion)
				Expect(err).ToNot(HaveOccurred())
			}

			err = tc.verifyAllDevicesUpdated(2)
			Expect(err).ToNot(HaveOccurred())

		})
	})

	Context("Changing Rollout Flow During Application Upgrade", Label("79652"), func() {
		It("should handle changes to batch sequence during an application rollout", func() {
			By("creating a fleet with initial batch sequence rollout policy")

			// Define the initial batch sequence with minimum required batches
			initialBatchSequence := api.BatchSequence{
				Sequence: &[]api.Batch{
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteMadrid},
						},
						Limit:            intLimit(1),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteRome},
						},
						Limit:            intLimit(1),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{},
						},
						Limit:            percentageLimit(SuccessThreshold),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
				},
			}

			labelsList := []map[string]string{
				{labelSite: siteMadrid},
				{labelSite: siteParis},
				{labelSite: siteRome},
			}

			err := tc.setupFleetAndDevices(ctx, 3, labelsList)

			Expect(err).ToNot(HaveOccurred())

			deviceSpec, err := tc.createDeviceSpec()
			Expect(err).ToNot(HaveOccurred())

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(initialBatchSequence, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the first batch to start rolling out")
			tc.harness.WaitForBatchStart(fleetName, 1)

			rolloutStatus, err := tc.harness.GetRolloutStatus(fleetName)
			Expect(err).ToNot(HaveOccurred())
			Expect(rolloutStatus.Status).To(Equal(api.ConditionStatusTrue), "A new rollout should be active")

			updatedBatchSequence := api.BatchSequence{
				Sequence: &[]api.Batch{
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteParis},
						},
						Limit:            intLimit(1),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteRome},
						},
						Limit:            intLimit(1),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
					{
						Selector: &api.LabelSelector{
							MatchLabels: &map[string]string{labelSite: siteMadrid},
						},
						Limit:            intLimit(1),
						SuccessThreshold: lo.ToPtr(api.Percentage(SuccessThreshold)),
					},
				},
			}

			err = tc.harness.CreateOrUpdateTestFleet(fleetName, createFleetSpec(updatedBatchSequence, lo.ToPtr(api.Percentage(SuccessThreshold)), deviceSpec))
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the first batch of the new flow to start and verifying Paris device is selected")
			// Poll quickly to catch batch 0 before it completes and verify Paris is selected
			Eventually(func() error {
				// Get current batch number
				batchNumber, err := tc.getCurrentBatchNumber(ctx, fleetName)
				if err != nil {
					return err
				}

				// Only check when we're exactly at batch 0
				if batchNumber != 0 {
					return fmt.Errorf("batch 0 already completed, now at batch %d", batchNumber)
				}

				// Now get selected devices for batch 0
				selectedDevices, err := tc.harness.GetSelectedDevicesForBatch(fleetName)
				if err != nil {
					return fmt.Errorf("failed to get selected devices: %w", err)
				}
				if len(selectedDevices) != 1 {
					return fmt.Errorf("expected 1 selected device, got %d", len(selectedDevices))
				}

				// Verify the Paris device is selected
				site := (*selectedDevices[0].Metadata.Labels)[labelSite]
				if site != siteParis {
					return fmt.Errorf("expected Paris device, got %s", site)
				}
				return nil
			}, LONGTIMEOUT, FASTPOLLING).Should(Succeed())

		})
	})
})

const (
	fleetName                   = "rollout"
	siteMadrid                  = "madrid"
	siteParis                   = "paris"
	siteRome                    = "rome"
	functionWeb                 = "web"
	functionDb                  = "db"
	labelFleet                  = "fleet"
	labelSite                   = "site"
	labelFunction               = "function"
	labelSystemInfoArchitecture = "systeminfo.flightctl.io/architecture"
	SuccessThreshold            = "100%"

	maxConcurrentVMs        = 2
	pendingDevicesSeparator = "; "
	monitorRequestTimeout   = 10 * time.Second
)

var testFleetSelector = api.LabelSelector{
	MatchLabels: &map[string]string{labelFleet: fleetName},
}

func percentageLimit(p api.Percentage) *api.Batch_Limit {
	ret := &api.Batch_Limit{}
	Expect(ret.FromPercentage(p)).ToNot(HaveOccurred())
	return ret
}

func intLimit(i int) *api.Batch_Limit {
	ret := &api.Batch_Limit{}
	Expect(ret.FromBatchLimit1(i)).ToNot(HaveOccurred())
	return ret
}

func rolloutDeviceSelection(b api.BatchSequence) *api.RolloutDeviceSelection {
	ret := &api.RolloutDeviceSelection{}
	Expect(ret.FromBatchSequence(b)).ToNot(HaveOccurred())
	return ret
}

func createFleetSpec(b api.BatchSequence, threshold *api.Percentage, testFleetSpec api.DeviceSpec) api.FleetSpec {
	return api.FleetSpec{
		RolloutPolicy: &api.RolloutPolicy{
			DefaultUpdateTimeout: lo.ToPtr(DEFAULTUPDATETIMEOUT),
			DeviceSelection:      rolloutDeviceSelection(b),
			SuccessThreshold:     threshold,
		},
		Selector: &testFleetSelector,
		Template: struct {
			Metadata *api.ObjectMeta "json:\"metadata,omitempty\""
			Spec     api.DeviceSpec  "json:\"spec\""
		}{
			Spec: testFleetSpec,
		},
	}
}

func createFleetSpecWithoutDeviceSelection(threshold *api.Percentage, testFleetSpec api.DeviceSpec) api.FleetSpec {
	return api.FleetSpec{
		RolloutPolicy: &api.RolloutPolicy{
			SuccessThreshold: threshold,
		},
		Selector: &testFleetSelector,
		Template: struct {
			Metadata *api.ObjectMeta "json:\"metadata,omitempty\""
			Spec     api.DeviceSpec  "json:\"spec\""
		}{
			Spec: testFleetSpec,
		},
	}
}

func createDisruptionBudget(maxUnavailable int, minAvailable *int, groupBy []string) *api.DisruptionBudget {
	return &api.DisruptionBudget{
		GroupBy:        &groupBy,
		MaxUnavailable: lo.ToPtr(maxUnavailable),
		MinAvailable:   minAvailable,
	}
}

// TestContext encapsulates common test setup and configuration
type TestContext struct {
	harness       *e2e.Harness
	harnesses     []*e2e.Harness
	deviceIDs     []string
	composeApp    api.ComposeApplication
	sleepAppImage string
	registryHost  string
	registryPort  string
}

func setupTestContext(ctx context.Context) *TestContext {
	harness := e2e.GetWorkerHarness()
	regHost, regPort := auxSvcs.Registry.Host, auxSvcs.Registry.Port
	sleepAppImage := harness.GetSleepAppImageRefForFleet(regHost, regPort, util.SleepAppTags.V1)

	composeApp := api.ComposeApplication{
		Name:    lo.ToPtr("sleepapp"),
		AppType: api.AppTypeCompose,
	}
	err := composeApp.FromImageApplicationProviderSpec(api.ImageApplicationProviderSpec{
		Image: sleepAppImage,
	})
	if err != nil {
		panic(fmt.Sprintf("failed to set image on compose app: %v", err))
	}

	return &TestContext{
		harness:       harness,
		composeApp:    composeApp,
		sleepAppImage: sleepAppImage,
		registryHost:  regHost,
		registryPort:  regPort,
	}
}

func (tc *TestContext) setupFleetAndDevices(context context.Context, numDevices int, labelsList []map[string]string) error {

	err := tc.harness.CreateOrUpdateTestFleet(fleetName, testFleetSelector, api.DeviceSpec{})
	if err != nil {
		return err
	}
	// Create multiple devices using the resources package
	tc.deviceIDs = make([]string, numDevices)
	tc.harnesses = make([]*e2e.Harness, numDevices)

	// Use goroutines to set up devices concurrently
	// Limit concurrent VM creation to avoid resource exhaustion in nested VM environments
	GinkgoWriter.Printf("Creating %d device VMs (max %d concurrent)...\n", numDevices, maxConcurrentVMs)
	var wg sync.WaitGroup
	errChan := make(chan error, numDevices)
	semaphore := make(chan struct{}, maxConcurrentVMs)

	for i := 0; i < numDevices; i++ {
		wg.Add(1)
		go func(index int) {
			defer GinkgoRecover()
			defer wg.Done()

			// Acquire semaphore slot before creating VM
			semaphore <- struct{}{}
			defer func() { <-semaphore }() // Release slot when done

			testID := tc.harness.GetTestIDFromContext()
			GinkgoWriter.Printf("📦 [VM %d] Starting creation (Test ID: %s)\n", index+1, testID)

			// Use fresh VMs from pool (no snapshots, overlay disks, 1GB RAM)
			// This avoids snapshot revert issues while still using pool management
			vmHarness, err := e2e.NewTestHarnessWithFreshVMFromPool(context, 1000+index)
			if err != nil {
				errChan <- fmt.Errorf("VM %d: %w", index+1, err)
				return
			}

			// Set the test context to inherit the same test ID as the main harness
			vmHarness.SetTestContext(tc.harness.GetTestContext())
			testID = vmHarness.GetTestIDFromContext()
			GinkgoWriter.Printf("✅ [VM %d] Created successfully (Test ID: %s)\n", index+1, testID)
			tc.harnesses[index] = vmHarness

			if index >= len(labelsList) {
				errChan <- fmt.Errorf("VM %d: missing labels entry at index %d", index+1, index)
				return
			}
			labelsListEntry := labelsList[index]

			labels := map[string]string{}
			for key, value := range labelsListEntry {
				labels[key] = value
			}
			labels[labelFleet] = fleetName

			GinkgoWriter.Printf("🔄 [VM %d] Enrolling device...\n", index+1)
			deviceID, device := vmHarness.EnrollAndWaitForOnlineStatus(labels)
			if device == nil {
				errChan <- fmt.Errorf("VM %d: failed to enroll - device is nil", index+1)
				return
			}
			tc.deviceIDs[index] = deviceID
			GinkgoWriter.Printf("✅ [VM %d] Enrolled successfully (ID: %s)\n", index+1, deviceID)

		}(i)
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(errChan)

	// Check for any errors
	for err := range errChan {
		if err != nil {
			return err
		}
	}

	GinkgoWriter.Printf("✅ All %d devices created and enrolled successfully\n", numDevices)
	err = tc.waitForDevicesStable()
	if err != nil {
		return err
	}
	GinkgoWriter.Printf("✅ All %d devices stabilized and ready for rollout\n", len(tc.deviceIDs))
	return nil
}

func (tc *TestContext) createDeviceSpec() (api.DeviceSpec, error) {
	var appSpec api.ApplicationProviderSpec
	err := appSpec.FromComposeApplication(tc.composeApp)
	if err != nil {
		return api.DeviceSpec{}, err
	}

	return api.DeviceSpec{
		Applications: &[]api.ApplicationProviderSpec{appSpec},
	}, nil
}

func (tc *TestContext) updateAppVersion(version string) error {
	tc.composeApp.Name = lo.ToPtr(fmt.Sprintf("sleepapp-%s", version))
	return tc.composeApp.FromImageApplicationProviderSpec(api.ImageApplicationProviderSpec{
		Image: tc.harness.GetSleepAppImageRefForFleet(tc.registryHost, tc.registryPort, version),
	})
}

// prepareNextDeviceVersions records the expected next rendered version for each rollout device.
func (tc *TestContext) prepareNextDeviceVersions() (map[string]int, error) {
	deviceVersions := make(map[string]int, len(tc.deviceIDs))
	for _, deviceID := range tc.deviceIDs {
		newRenderedVersion, err := tc.harness.PrepareNextDeviceVersion(deviceID)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare next rendered version for device %s: %w", deviceID, err)
		}
		deviceVersions[deviceID] = newRenderedVersion
	}
	return deviceVersions, nil
}

// unavailableDeviceLimitMonitor tracks asynchronous disruption-budget limit checks.
type unavailableDeviceLimitMonitor struct {
	cancel  context.CancelFunc
	errChan <-chan error
}

// startUnavailableDeviceLimitMonitor starts polling for grouped unavailable-device budget violations.
func (tc *TestContext) startUnavailableDeviceLimitMonitor(groupBy []string, unavailableLimit int) unavailableDeviceLimitMonitor {
	monitorCtx, cancel := context.WithCancel(context.Background())
	errChan := make(chan error, 1)
	go tc.monitorUnavailableDeviceLimit(monitorCtx, groupBy, unavailableLimit, errChan)
	return unavailableDeviceLimitMonitor{cancel: cancel, errChan: errChan}
}

// stop cancels the monitor and waits for the polling goroutine to exit.
func (m unavailableDeviceLimitMonitor) stop() error {
	m.cancel()
	return waitMonitorError(m.errChan)
}

// waitForDeviceVersionsWithMonitor waits for device updates while checking monitor failures between waits.
func (tc *TestContext) waitForDeviceVersionsWithMonitor(deviceVersions map[string]int, monitor unavailableDeviceLimitMonitor) error {
	for deviceID, newRenderedVersion := range deviceVersions {
		if err := tc.harness.WaitForDeviceNewRenderedVersion(deviceID, newRenderedVersion); err != nil {
			return err
		}
		if err := readMonitorError(monitor.errChan); err != nil {
			return err
		}
	}
	return nil
}

// monitorUnavailableDeviceLimit polls unavailable-device counts until canceled or a limit is exceeded.
func (tc *TestContext) monitorUnavailableDeviceLimit(ctx context.Context, groupBy []string, unavailableLimit int, errChan chan<- error) {
	defer close(errChan)

	pollInterval, err := time.ParseDuration(POLLING)
	if err != nil {
		errChan <- fmt.Errorf("failed to parse polling interval %q: %w", POLLING, err)
		return
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		requestCtx, cancel := context.WithTimeout(ctx, monitorRequestTimeout)
		err := tc.checkUnavailableDeviceLimit(requestCtx, groupBy, unavailableLimit)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			errChan <- err
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// readMonitorError returns a monitor error if one is already available.
func readMonitorError(errChan <-chan error) error {
	select {
	case err := <-errChan:
		return err
	default:
		return nil
	}
}

// waitMonitorError waits for the monitor to finish and returns its final error.
func waitMonitorError(errChan <-chan error) error {
	return <-errChan
}

func (tc *TestContext) verifyAllDevicesUpdated(expectedCount int) error {
	// Add retries for 5 minutes with Eventually pattern
	Eventually(func() error {
		updatedDevices, err := tc.harness.GetUpdatedDevices(fleetName)
		if err != nil {
			return err
		}

		if len(updatedDevices) != expectedCount {
			return fmt.Errorf("expected %d devices to be updated, but got %d", expectedCount, len(updatedDevices))
		}

		for _, device := range updatedDevices {
			deviceName := *device.Metadata.Name
			if len(device.Status.Applications) == 0 {
				return fmt.Errorf("device %s has no applications reported yet", deviceName)
			}

			app := device.Status.Applications[0]
			if app.Status != api.ApplicationStatusRunning {
				return fmt.Errorf("device %s application %q is not running (status=%q)", deviceName, app.Name, app.Status)
			}
			if tc.composeApp.Name != nil && app.Name != *tc.composeApp.Name {
				return fmt.Errorf("device %s application name is %q, expected %q", deviceName, app.Name, *tc.composeApp.Name)
			}
		}
		return nil
	}, MEDIUMTIMEOUT, POLLINGINTERVAL).Should(Succeed())
	return nil
}

// checkUnavailableDeviceLimit fails when any observed group exceeds the disruption-budget limit.
func (tc *TestContext) checkUnavailableDeviceLimit(ctx context.Context, groupBy []string, unavailableLimit int) error {
	unavailableDevices, err := tc.harness.GetUnavailableDevicesPerGroupWithContext(ctx, fleetName, groupBy)
	if err != nil {
		return fmt.Errorf("failed to get unavailable devices for fleet %q grouped by %v: %w", fleetName, groupBy, err)
	}

	var overLimit []string
	for groupKey, devices := range unavailableDevices {
		if len(devices) > unavailableLimit {
			overLimit = append(overLimit, fmt.Sprintf("group %q has %d unavailable devices, limit is %d", groupKey, len(devices), unavailableLimit))
		}
	}
	if len(overLimit) > 0 {
		return fmt.Errorf("unavailable device counts exceeded disruption budget: %s", strings.Join(overLimit, pendingDevicesSeparator))
	}
	return nil
}

// checkUnavailableDeviceCounts verifies exact unavailable-device counts for selected groups.
func (tc *TestContext) checkUnavailableDeviceCounts(groupBy []string, expectedCounts map[string]int) error {
	ctx, cancel := context.WithTimeout(tc.harness.Context, monitorRequestTimeout)
	defer cancel()

	unavailableDevices, err := tc.harness.GetUnavailableDevicesPerGroupWithContext(ctx, fleetName, groupBy)
	if err != nil {
		return fmt.Errorf("failed to get unavailable devices for fleet %q grouped by %v: %w", fleetName, groupBy, err)
	}

	var pending []string
	for groupKey, expectedCount := range expectedCounts {
		actualCount := len(unavailableDevices[groupKey])
		if actualCount != expectedCount {
			pending = append(pending, fmt.Sprintf("group %q has %d unavailable devices, expected %d", groupKey, actualCount, expectedCount))
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("unavailable device counts do not match disruption budget: %s", strings.Join(pending, pendingDevicesSeparator))
	}
	return nil
}

// waitForDevicesStable waits until all enrolled devices are ready for a rollout.
func (tc *TestContext) waitForDevicesStable() error {
	var lastPending string
	Eventually(func() error {
		var pending []string
		for _, deviceID := range tc.deviceIDs {
			if deviceID == "" {
				pending = append(pending, "empty device ID")
				continue
			}

			if err := tc.deviceStabilityError(deviceID); err != nil {
				pending = append(pending, err.Error())
			}
		}

		if len(pending) > 0 {
			currentPending := strings.Join(pending, pendingDevicesSeparator)
			if currentPending != lastPending {
				GinkgoWriter.Printf("Waiting for devices to stabilize before rollout: %s\n", currentPending)
				lastPending = currentPending
			}
			return fmt.Errorf("devices did not stabilize before rollout: %s", currentPending)
		}

		return nil
	}, TIMEOUT, POLLINGINTERVAL).Should(Succeed())
	return nil
}

// deviceStabilityError reports why a device is not ready for a rollout.
func (tc *TestContext) deviceStabilityError(deviceID string) error {
	response, err := tc.harness.Client.GetDeviceWithResponse(tc.harness.Context, deviceID)
	if err != nil {
		return fmt.Errorf("device %s: failed to get device: %w", deviceID, err)
	}
	if response == nil || response.JSON200 == nil {
		return fmt.Errorf("device %s: response is nil", deviceID)
	}
	device := response.JSON200
	if device.Status == nil {
		return fmt.Errorf("device %s: status is nil", deviceID)
	}
	if device.Status.Summary.Status != api.DeviceSummaryStatusOnline {
		return fmt.Errorf("device %s: summary status is %q", deviceID, device.Status.Summary.Status)
	}
	if !e2e.IsDeviceUpToDate(device) {
		info := lo.FromPtr(device.Status.Updated.Info)
		return fmt.Errorf("device %s: update status is %q: %s", deviceID, device.Status.Updated.Status, info)
	}
	if _, err := e2e.GetRenderedVersion(device); err != nil {
		return fmt.Errorf("device %s: rendered version %q is invalid: %w", deviceID, device.Status.Config.RenderedVersion, err)
	}
	return nil
}

// getCurrentBatchNumber retrieves the current batch number from fleet annotations
func (tc *TestContext) getCurrentBatchNumber(ctx context.Context, fleetName string) (int, error) {
	response, err := tc.harness.Client.GetFleetWithResponse(ctx, fleetName, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get fleet: %w", err)
	}
	if response == nil || response.JSON200 == nil {
		return 0, fmt.Errorf("fleet response is nil")
	}

	fleet := response.JSON200
	annotations := fleet.Metadata.Annotations
	if annotations == nil {
		return 0, fmt.Errorf("fleet annotations are nil")
	}

	batchNumberStr, ok := (*annotations)[api.FleetAnnotationBatchNumber]
	if !ok {
		return 0, fmt.Errorf("batch number annotation not found")
	}

	batchNumber, err := strconv.Atoi(batchNumberStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse batch number: %w", err)
	}

	return batchNumber, nil
}

func waitForSelectedDeviceRender(harness *e2e.Harness, fleetName string) time.Time {
	var renderedAt time.Time
	var lastErr error
	Eventually(func() bool {
		selected, err := harness.GetSelectedDevicesForBatch(fleetName)
		if err != nil {
			lastErr = fmt.Errorf("get selected devices: %w", err)
			return false
		}
		if len(selected) == 0 {
			lastErr = fmt.Errorf("no devices selected for the current batch")
			return false
		}
		fleet, err := harness.GetFleet(fleetName)
		if err != nil {
			lastErr = fmt.Errorf("get fleet: %w", err)
			return false
		}
		if fleet.Metadata.Annotations == nil {
			lastErr = fmt.Errorf("fleet annotations are nil")
			return false
		}
		templateVersion, ok := (*fleet.Metadata.Annotations)[api.FleetAnnotationTemplateVersion]
		if !ok || templateVersion == "" {
			lastErr = fmt.Errorf("fleet template version annotation is missing")
			return false
		}

		orgID, err := harness.GetOrganizationID()
		if err != nil {
			lastErr = fmt.Errorf("get organization ID: %w", err)
			return false
		}
		for _, device := range selected {
			if device == nil || device.Metadata.Name == nil || device.Metadata.Annotations == nil {
				lastErr = fmt.Errorf("selected device is missing its name or annotations")
				continue
			}
			if (*device.Metadata.Annotations)[api.DeviceAnnotationRenderedTemplateVersion] != templateVersion {
				lastErr = fmt.Errorf("selected device has not rendered template version %s", templateVersion)
				continue
			}
			query := "SELECT EXTRACT(EPOCH FROM render_timestamp)::text FROM devices WHERE org_id = $1 AND name = $2"
			result, queryErr := infra.QueryDBWithParams(setup.GetDefaultProviders(), query, orgID, *device.Metadata.Name)
			if queryErr != nil {
				lastErr = fmt.Errorf("query render timestamp for device %s: %w", *device.Metadata.Name, queryErr)
				return false
			}
			seconds, parseErr := strconv.ParseFloat(strings.TrimSpace(result), 64)
			if parseErr != nil {
				lastErr = fmt.Errorf("parse render timestamp %q: %w", strings.TrimSpace(result), parseErr)
				return false
			}
			if seconds <= 0 {
				lastErr = fmt.Errorf("render timestamp %q is not positive", strings.TrimSpace(result))
				return false
			}
			renderedAt = time.Unix(0, int64(seconds*float64(time.Second))).UTC()
			return true
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("no selected device matched the rendered template version")
		}
		return false
	}, LONGTIMEOUT, POLLING).Should(BeTrue(), "selected device was not rendered for fleet %s: %v", fleetName, lastErr)
	return renderedAt
}
