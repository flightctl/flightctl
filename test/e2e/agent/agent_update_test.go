package agent_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("VM Agent behavior during updates", Label("agent-update"), func() {
	var (
		deviceId string
	)

	BeforeEach(func() {
		// Get harness directly - no shared package-level variable
		harness := e2e.GetWorkerHarness()

		// The harness is already set up with VM from pool and agent started
		// We just need to enroll the device
		deviceId, _ = harness.EnrollAndWaitForOnlineStatus()
	})

	Context("updates", func() {
		It("should update to the requested image", Label("75523", "agent"), func() {
			// Get harness directly - no shared package-level variable
			harness := e2e.GetWorkerHarness()

			By("Verifying update to agent with requested image")
			device, newImageReference, err := harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.V2)
			Expect(err).ToNot(HaveOccurred())

			currentImage := device.Status.Os.Image
			GinkgoWriter.Printf("Current image is: %s\n", currentImage)
			GinkgoWriter.Printf("New image is: %s\n", newImageReference)

			harness.WaitForDeviceContents(deviceId, "The device is preparing an update to renderedVersion: 2",
				deviceInOSTUpdateProgress, LONGTIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusOnline))

			harness.WaitForDeviceContents(deviceId, "the device is rebooting",
				func(device *v1beta1.Device) bool {
					return e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStateRebooting))
				}, LONGTIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusRebooting))

			harness.WaitForDeviceContents(deviceId, "Updated to desired renderedVersion: 2",
				func(device *v1beta1.Device) bool {
					for _, condition := range device.Status.Conditions {
						if condition.Type == "Updating" && condition.Reason == "Updated" && condition.Status == "False" &&
							condition.Message == UpdateRenderedVersionSuccess.String() {
							return true
						}
					}
					return false
				}, TIMEOUT)
			GinkgoWriter.Printf("Device updated to new image 🎉\n")
		})

		It("Should update to v4 with embedded application", Label("77671", "sanity", "agent"), func() {
			// Get harness directly - no shared package-level variable
			harness := e2e.GetWorkerHarness()

			By("Verifying update to agent with embedded application")

			device, newImageReference, err := harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.V4)
			Expect(err).ToNot(HaveOccurred())

			currentImage := device.Status.Os.Image
			GinkgoWriter.Printf("Current image is: %s\n", currentImage)
			GinkgoWriter.Printf("New image is: %s\n", newImageReference)

			harness.WaitForDeviceContents(deviceId, "The device is preparing an update to renderedVersion: 2",
				deviceInOSTUpdateProgress, LONGTIMEOUT)

			Expect(device.Status.Summary.Status).To(Equal(v1beta1.DeviceSummaryStatusOnline))

			harness.WaitForDeviceContents(deviceId, "the device is rebooting",
				func(device *v1beta1.Device) bool {
					return e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStateRebooting))
				}, LONGTIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusRebooting))

			harness.WaitForDeviceContents(deviceId, "Updated to desired renderedVersion: 2",
				func(device *v1beta1.Device) bool {
					for _, condition := range device.Status.Conditions {
						if condition.Type == "Updating" && condition.Reason == "Updated" && condition.Status == "False" &&
							condition.Message == UpdateRenderedVersionSuccess.String() {
							return true
						}
					}
					return false
				}, TIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusOnline))

			GinkgoWriter.Printf("Device updated to new image %s 🎉\n", util.NewDeviceImageReference(util.DeviceTags.V4).String())
			GinkgoWriter.Printf("We expect containers with sleep infinity process to be present but not running\n")
			stdout, err := harness.VM.RunSSH([]string{"sudo", "podman", "ps"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout.String()).To(ContainSubstring("sleep infinity"))

			GinkgoWriter.Printf("We expect podman containers with sleep infinity process to be present but not running 👌\n")

			device, newImageReference, err = harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.Base)
			Expect(err).ToNot(HaveOccurred())

			currentImage = device.Status.Os.Image
			GinkgoWriter.Printf("Current image is: %s\n", currentImage)
			GinkgoWriter.Printf("New image is: %s\n", newImageReference)

			harness.WaitForDeviceContents(deviceId, "The device is preparing an update to renderedVersion: 3",
				deviceInOSTUpdateProgress, TIMEOUT)

			Expect(device.Status.Summary.Status).To(Equal(v1beta1.DeviceSummaryStatusType("Online")))

			harness.WaitForDeviceContents(deviceId, "the device is rebooting",
				func(device *v1beta1.Device) bool {
					return e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStateRebooting))
				}, TIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusType("Rebooting")))

			harness.WaitForDeviceContents(deviceId, "Updated to desired renderedVersion: 3",
				func(device *v1beta1.Device) bool {
					for _, condition := range device.Status.Conditions {
						if condition.Type == "Updating" && condition.Reason == "Updated" && condition.Status == "False" &&
							condition.Message == "Updated to desired renderedVersion: 3" {
							return true
						}
					}
					return false
				}, TIMEOUT)

			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusType("Online")))

			GinkgoWriter.Printf("Device updated to new image %s 🎉\n", util.NewDeviceImageReference(util.DeviceTags.Base).String())
			Expect(device.Spec.Applications).To(BeNil())
			GinkgoWriter.Printf("Application demo_embedded_app is not present in new image 🌞\n")

			stdout1, err1 := harness.VM.RunSSH([]string{"sudo", "podman", "ps"}, nil)
			Expect(err1).NotTo(HaveOccurred())
			Expect(stdout1.String()).NotTo(ContainSubstring("sleep infinity"))

			GinkgoWriter.Printf("Went back to base image and checked that there is no application now👌\n")

			By("The agent executable should have the proper SELinux domain after the upgrade")
			stdout, err = harness.VM.RunSSH([]string{"sudo", "ls", "-Z", "/usr/bin/flightctl-agent"}, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(stdout.String()).To(ContainSubstring("flightctl_agent_exec_t"))
		})

		It("Should resolve to the latest version when multiple updates are applied", Label("77672", "agent"), func() {
			// Get harness directly - no shared package-level variable
			harness := e2e.GetWorkerHarness()

			initialVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())

			By("Setting up extra dependencies for future device spec applications")
			err = harness.ReplaceRepository(spec, repoMetadata)
			Expect(err).NotTo(HaveOccurred())
			// clean up the repository when we're done with it
			defer func() {
				err := harness.DeleteRepository(*repoMetadata.Name)
				if err != nil {
					GinkgoWriter.Printf("Failed to delete repository %s: %v\n", *repoMetadata.Name, err)
				}
			}()

			repositoryAccessible := false
			By("Checking whether the shared HTTP repository is accessible")
			Eventually(func(g Gomega) {
				repo, err := harness.GetRepository(validRepoName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(repo.Status).NotTo(BeNil())

				cond := v1beta1.FindStatusCondition(repo.Status.Conditions, v1beta1.ConditionTypeRepositoryAccessible)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Or(Equal(v1beta1.ConditionStatusTrue), Equal(v1beta1.ConditionStatusFalse)))
				repositoryAccessible = cond.Status == v1beta1.ConditionStatusTrue
			}, MEDIUMTIMEOUT, TENSECPOLLING).Should(Succeed())

			// Add more factories here if desired. In disconnected environments the public
			// repository-backed config is not reachable, so use a local inline config instead.
			type providerFactory = func(providerSpec *v1beta1.ConfigProviderSpec) error
			configFactories := []providerFactory{}
			if repositoryAccessible {
				configFactories = append(configFactories, func(providerSpec *v1beta1.ConfigProviderSpec) error {
					return providerSpec.FromHttpConfigProviderSpec(flightDemosHttpRepoConfig)
				})
			} else {
				GinkgoWriter.Printf("Repository %s is not accessible; using inline-only config updates for disconnected execution\n", validRepoName)
				disconnectedInlineConfig := v1beta1.InlineConfigProviderSpec{
					Name: "disconnected-inline-config",
					Inline: []v1beta1.FileSpec{{
						Path:    "/etc/motd.disconnected",
						Content: "disconnected fallback config",
					}},
				}
				configFactories = append(configFactories, func(providerSpec *v1beta1.ConfigProviderSpec) error {
					return providerSpec.FromInlineConfigProviderSpec(disconnectedInlineConfig)
				})
			}
			configFactories = append(configFactories, func(providerSpec *v1beta1.ConfigProviderSpec) error {
				return providerSpec.FromInlineConfigProviderSpec(validInlineConfig)
			})

			// Build the device spec progressively and update through harness device-spec helpers,
			// matching automation behavior.
			deviceSpecConfig := make([]v1beta1.ConfigProviderSpec, 0, len(configFactories))
			for i, factory := range configFactories {
				specVersion := i + 1
				By(fmt.Sprintf("Applying spec update: %d", specVersion))
				var configProviderSpec v1beta1.ConfigProviderSpec
				err := factory(&configProviderSpec)
				Expect(err).ToNot(HaveOccurred())
				deviceSpecConfig = append(deviceSpecConfig, configProviderSpec)

				nextRenderedVersion, err := harness.PrepareNextDeviceVersion(deviceId)
				Expect(err).NotTo(HaveOccurred())
				err = harness.UpdateDeviceConfigWithRetries(deviceId, deviceSpecConfig, nextRenderedVersion)
				Expect(err).ToNot(HaveOccurred())
			}

			By(fmt.Sprintf("applying all defined specs, the end version should indicate %d updates were applied", len(configFactories)))
			expectedVersion := initialVersion + len(configFactories)
			finalVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(finalVersion).To(Equal(expectedVersion))
		})
		It("Should rollback when updating to a broken image", Label("82481", "sanity", "agent"), func() {
			harness := e2e.GetWorkerHarness()

			expectedVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			dev, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			initialImage := dev.Status.Os.Image
			GinkgoWriter.Printf("Initial OS image: %s\n", initialImage)

			By("Updating device to v8 image (contains bad compose file)")
			_, _, err = harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.V8)
			Expect(err).ToNot(HaveOccurred())

			harness.WaitForDeviceContents(deviceId, "device spec should be updated to the new image", func(device *v1beta1.Device) bool {
				return device.Spec.Os != nil && device.Spec.Os.Image != initialImage
			}, TIMEOUT)

			By("Waiting for device to start rebooting (rollback triggered after prefetch failure)")
			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusRebooting))

			By("Waiting for device to come back online after rollback reboot")
			harness.WaitForDeviceContents(deviceId, "device should be online after rollback reboot", func(device *v1beta1.Device) bool {
				return device.Status.Summary.Status == v1beta1.DeviceSummaryStatusOnline
			}, LONGTIMEOUT)

			By("Verifying agent logs show rollback attempt")
			Eventually(readAgentLogsForRollbackAssertion, TIMEOUT, TENSECTIMEOUT).
				WithArguments(harness).
				WithContext(harness.GetTestContext()).
				Should(ContainSubstring(fmt.Sprintf("Attempting to rollback to previous renderedVersion: %d", expectedVersion)))

			By("Verifying device booted OS image reverted to initial image")
			harness.WaitForDeviceContents(deviceId, "device status OS image should be reverted to initial", func(device *v1beta1.Device) bool {
				return device.Status.Os.Image == initialImage
			}, TIMEOUT)

			By("Verifying device is OutOfDate (spec still wants v8, but running initial)")
			harness.WaitForDeviceContents(deviceId, "device should be out of date", func(device *v1beta1.Device) bool {
				return device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusOutOfDate
			}, TIMEOUT)
		})
		It("Should trigger greenboot rollback when agent fails to start", Label("greenboot-rollback", "87279", "greenboot-rollback-recovery", "sanity", "agent"), func() {
			harness := e2e.GetWorkerHarness()
			initialStatusImage, postRollbackBootID := waitForGreenbootOSRollbackFromV11BrokenAgent(harness, deviceId, false)

			By("Verifying device does NOT retry the failed v11 image")
			// Wait for the device to be Online on the original image. With
			// greenboot-rs (0.16.x) the device may do extra boot cycles after
			// rollback, so we don't pin a boot ID — just wait for Online +
			// correct image, then capture the stable boot ID.
			harness.WaitForDeviceContents(deviceId, "device should be online on original image after rollback", func(device *v1beta1.Device) bool {
				return device.Status.Summary.Status == v1beta1.DeviceSummaryStatusOnline &&
					device.Status.Os.Image == initialStatusImage
			}, TIMEOUT)

			stableDev, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			stableBootID := stableDev.Status.SystemInfo.BootID
			GinkgoWriter.Printf("Stable boot ID after rollback: %s (initially captured: %s)\n", stableBootID, postRollbackBootID)

			// Don't check Summary.Status here: after a long rollback cycle (~6 min
			// offline), the periodic healthcheck may briefly flip the device to
			// Unknown before the first heartbeat lands. The key invariant is that
			// the device stays on the original image and doesn't reboot (retry v11).
			//
			// 45s (not the original 2m): a spurious retry would show up as a BootID
			// change the moment a re-deploy reboot starts, which doesn't need the full
			// deploy+reboot cycle to observe - it only needs the reboot to begin. That's
			// the same order of magnitude as other "prove nothing happens" stability
			// windows in this package (see agent_prefetch_manager_test.go), not tied to
			// any hardware/OS timing constant the way the deploy/reboot cycles above are.
			harness.EnsureDeviceContents(deviceId, "device should remain stable and not retry failed image", func(device *v1beta1.Device) bool {
				return device.Status.Os.Image == initialStatusImage &&
					device.Status.SystemInfo.BootID == stableBootID
			}, "45s")
			GinkgoWriter.Println("Confirmed: device did not retry the failed v11 image after rollback")

			By("Recovering with a new good OS image after rollback (operator pushes a fix)")
			nextRendered, err := harness.PrepareNextDeviceVersionFromCurrentStatus(deviceId)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				cur, perr := util.NewImageReferenceFromString(device.Status.Os.Image)
				Expect(perr).NotTo(HaveOccurred())
				device.Spec.Os = &v1beta1.DeviceOsSpec{Image: cur.WithTag(util.DeviceTags.V2).String()}
			})
			Expect(err).NotTo(HaveOccurred())
			err = harness.WaitForDeviceNewRenderedVersionWithReboot(deviceId, nextRendered)
			Expect(err).NotTo(HaveOccurred())

			harness.WaitForDeviceContents(deviceId, "device should be up to date on good image after recovery update", func(device *v1beta1.Device) bool {
				return device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate &&
					device.Status.Summary.Status == v1beta1.DeviceSummaryStatusOnline &&
					strings.Contains(device.Status.Os.Image, util.DeviceTags.V2) &&
					device.Status.Os.Image != initialStatusImage
			}, LONGTIMEOUT)
			GinkgoWriter.Println("Confirmed: device accepted new image and recovered after greenboot rollback")
		})

		It("Should retain pre-rollback script output in journal when Storage=persistent", Label("88425", "sanity", "agent"), func() {
			harness := e2e.GetWorkerHarness()
			configureJournaldForGreenbootE2E(harness, true)
			waitForGreenbootOSRollbackFromV11BrokenAgent(harness, deviceId, false)

			By("Verifying pre-rollback diagnostics are still visible after rollback reboot (persistent journal)")
			Eventually(func() bool {
				diagOut, err := journalGrepPreRollbackMarkerFromVM(harness)
				Expect(err).NotTo(HaveOccurred())
				return hasPreRollbackJournalEvidence(diagOut)
			}, "45s", "3s").Should(BeTrue(),
				"Expected 40_flightctl_agent_pre_rollback.sh output in persistent journal after rollback reboot")
			GinkgoWriter.Println("Confirmed: pre-rollback script output persisted across rollback reboot")
		})

		It("Should not retain pre-rollback script output across rollback when journal is volatile", Label("88426", "agent"), func() {
			harness := e2e.GetWorkerHarness()
			configureJournaldForGreenbootE2E(harness, false)
			waitForGreenbootOSRollbackFromV11BrokenAgent(harness, deviceId, true)

			By("Verifying pre-rollback diagnostics from the failed boot are not in retained journal")
			diagOut, err := journalGrepPreRollbackMarkerFromVMCurrentBootOnly(harness)
			Expect(err).NotTo(HaveOccurred())
			Expect(hasPreRollbackJournalEvidence(diagOut)).To(BeFalse(),
				"Pre-rollback collection runs before rollback reboot; with volatile journal those logs should not survive (current boot only)")
			GinkgoWriter.Println("Confirmed: pre-rollback script output not present after reboot with volatile journal")
		})
		It("Should rollback when third-party health check (MicroShift) fails", Label("greenboot-third-party", "88229", "agent"), func() {
			harness := e2e.GetWorkerHarness()
			// Shorten flightctl and MicroShift greenboot check timeouts; LONGTIMEOUT below
			// is the outer bound for the full reboot+rollback cycle.
			setFastGreenbootHealthTimeouts(harness)

			By("Getting initial device state")
			dev, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			initialStatusImage := dev.Status.Os.Image
			initialBootID := dev.Status.SystemInfo.BootID

			By("Updating device to v7 (MicroShift image)")
			// v7 includes MicroShift which installs 40_microshift_running_check.sh under
			// greenboot required.d. MicroShift fails its health check on constrained e2e VMs,
			// so greenboot should roll the OS back to the previous deployment.
			_, _, err = harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.V7)
			Expect(err).ToNot(HaveOccurred())

			harness.WaitForDeviceContents(deviceId, "device spec should be updated to v7", func(device *v1beta1.Device) bool {
				return device.Spec.Os != nil && strings.Contains(device.Spec.Os.Image, "v7")
			}, TIMEOUT)

			By("Waiting for device to start rebooting into v7")
			Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
				deviceId).Should(Equal(v1beta1.DeviceSummaryStatusRebooting))

			By("Waiting for greenboot to roll back after MicroShift health check failure")
			harness.WaitForDeviceContents(deviceId, "device should rollback to initial OS image and come online", func(device *v1beta1.Device) bool {
				return device.Status.Os.Image == initialStatusImage &&
					device.Status.Summary.Status == v1beta1.DeviceSummaryStatusOnline &&
					device.Status.SystemInfo.BootID != initialBootID
			}, LONGTIMEOUT)

			assertGreenbootFallbackJournalDetected(harness, true)

			By("Verifying device reports as OutOfDate after rollback (spec wants v7, running initial)")
			harness.WaitForDeviceContents(deviceId, "device should be out of date after rollback", func(device *v1beta1.Device) bool {
				if device.Status.Updated.Status != v1beta1.DeviceUpdatedStatusOutOfDate {
					return false
				}
				if device.Status.Updated.Info == nil {
					return false
				}
				return strings.Contains(*device.Status.Updated.Info, "Device OS image mismatch")
			}, TIMEOUT)

			GinkgoWriter.Println("Confirmed: third-party MicroShift health check triggered rollback; device reports OutOfDate")
		})
		It("Should respect the spec's update schedule", Label("79220", "sanity", "agent", "slow"), func() {
			// Get harness directly - no shared package-level variable
			harness := e2e.GetWorkerHarness()

			const everyMinuteExpression = "* * * * *"
			const startGracePeriod v1beta1.Duration = "1m"

			// function for generating a cron expression to execute in a specified number of minutes from the current time
			inNMinutes := func(minutes int) string {

				stdout, err := harness.VM.RunSSH([]string{"date", "-Iseconds"}, nil)
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("Current device time: %s\n", stdout.String())
				// convert the current time to a time.Time object
				timeStr := strings.TrimSpace(stdout.String())
				currentDeviceTime, err := time.Parse(time.RFC3339, timeStr)
				Expect(err).NotTo(HaveOccurred())
				// add minutes to the current time
				minutesFromNow := currentDeviceTime.Add(time.Duration(minutes) * time.Minute)
				// format the time as a cron expression
				inMinutes := fmt.Sprintf("%d * * * *", minutesFromNow.Minute())
				return inMinutes
			}
			// cron is time based and since we can't control when this specific test will run, we do our best to ensure
			// that this test will always succeed whenever it is run.
			yesterday := time.Now().AddDate(0, 0, -1)
			// To ensure an update won't ever occur, we set the update time to midnight yesterday.
			wontUpdatePolicy := fmt.Sprintf("0 0 %d %d *", yesterday.Day(), yesterday.Month())
			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			expectedVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())

			By("Updating the device with a policy that won't trigger should prevent an update from occurring")
			inlineCfg, cfgErr := newInlineConfigVersion(expectedVersion)
			Expect(cfgErr).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineCfg}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					UpdateSchedule: &v1beta1.UpdateSchedule{
						At:                 wontUpdatePolicy,
						StartGraceDuration: startGracePeriod,
					},
					DownloadSchedule: &v1beta1.UpdateSchedule{
						At:                 wontUpdatePolicy,
						StartGraceDuration: startGracePeriod,
					},
				}
			})
			Expect(err).ToNot(HaveOccurred())
			harness.WaitForDeviceContents(deviceId, "status should indicate that we are OutOfDate but not updating", func(device *v1beta1.Device) bool {
				if device.Status.Updated.Status != v1beta1.DeviceUpdatedStatusOutOfDate {
					return false
				}
				if device.Status.Config.RenderedVersion != strconv.Itoa(currentVersion) {
					return false
				}
				return true
			}, TIMEOUT)
			// 45s: wontUpdatePolicy's cron ("0 0 <yesterday's day> <yesterday's month> *")
			// won't match again for the rest of this test run, so this isn't waiting out a
			// timer - it's a "the reconciler doesn't misapply despite the policy" stability
			// check, same category as the 45s windows used for equivalent checks elsewhere
			// (e.g. agent_prefetch_manager_test.go).
			harness.EnsureDeviceContents(deviceId, "the spec contents should not apply", func(device *v1beta1.Device) bool {
				return device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "45s")

			By("Reducing the policies, the spec should be applied")
			// pick a time two minutes in the future so that we can confirm that we wait at least some time before applying the update
			inTwoMinutes := inNMinutes(2)
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.UpdatePolicy.UpdateSchedule.At = inTwoMinutes
				device.Spec.UpdatePolicy.DownloadSchedule.At = inTwoMinutes
			})
			Expect(err).ToNot(HaveOccurred())
			expectedVersion++
			err = harness.WaitForDeviceNewRenderedVersion(deviceId, expectedVersion)
			Expect(err).NotTo(HaveOccurred())

			currentVersion, err = harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(currentVersion).To(Equal(expectedVersion))
			expectedVersion, err = harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())

			By("applying another spec, the update should be applied quickly")
			inlineCfg, cfgErr = newInlineConfigVersion(expectedVersion)
			Expect(cfgErr).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				// change the spec to update every minute so that we don't have to wait as long
				device.Spec.UpdatePolicy.UpdateSchedule.At = v1beta1.CronExpression(everyMinuteExpression)
				device.Spec.UpdatePolicy.DownloadSchedule.At = v1beta1.CronExpression(everyMinuteExpression)
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineCfg}
			})
			Expect(err).ToNot(HaveOccurred())
			// eventually the next update should be applied
			err = harness.WaitForDeviceNewRenderedVersion(deviceId, expectedVersion)
			Expect(err).NotTo(HaveOccurred())

			expectedVersion++
			inTwoMinutes = inNMinutes(2)
			By("applying an immediate download policy and an eventual update policy, the process should stall at updating")
			inlineCfg, cfgErr = newInlineConfigVersion(expectedVersion)
			Expect(cfgErr).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.UpdatePolicy.UpdateSchedule.At = inTwoMinutes
				device.Spec.UpdatePolicy.DownloadSchedule.At = v1beta1.CronExpression(everyMinuteExpression)
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineCfg}
			})
			Expect(err).ToNot(HaveOccurred())
			harness.WaitForDeviceContents(deviceId, "status should indicate that we are blocked by updating", func(device *v1beta1.Device) bool {
				cond := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
				if cond == nil || cond.Status != v1beta1.ConditionStatusTrue {
					return false
				}
				return cond.Reason == string(v1beta1.UpdateStatePreparing) ||
					cond.Reason == string(v1beta1.UpdateStateReadyToUpdate) ||
					cond.Reason == string(v1beta1.UpdateStateApplyingUpdate)
			}, TIMEOUT)
		})

		It("When a one-time window is active it should apply the update and when expired it should retain it without updating", Label("sanity", "agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()

			stdout, err := harness.VM.RunSSH([]string{"date", "-u", "-Iseconds"}, nil)
			Expect(err).NotTo(HaveOccurred())
			deviceNow, err := time.Parse(time.RFC3339, strings.TrimSpace(stdout.String()))
			Expect(err).NotTo(HaveOccurred())

			activeTimeZone := v1beta1.TimeZone("Asia/Tokyo")
			activeLocation, err := time.LoadLocation(activeTimeZone)
			Expect(err).NotTo(HaveOccurred())
			activeStart := deviceNow.In(activeLocation).Add(-5 * time.Minute)
			activeWindow := v1beta1.OneTimeWindow{
				Date:               activeStart.Format("2006-01-02"),
				StartTime:          activeStart.Format("15:04"),
				StartGraceDuration: "30m",
				TimeZone:           &activeTimeZone,
			}
			expiredWindow := v1beta1.OneTimeWindow{
				Date:               deviceNow.Add(-48 * time.Hour).Format("2006-01-02"),
				StartTime:          deviceNow.Add(-48 * time.Hour).Format("15:04"),
				StartGraceDuration: "1m",
			}

			oneTimeSchedule := func(window v1beta1.OneTimeWindow) *v1beta1.UpdateSchedule {
				timeZone := v1beta1.TimeZone("UTC")
				return &v1beta1.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
				}
			}

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			activeVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			activeConfig, err := newInlineConfigVersion(activeVersion)
			Expect(err).NotTo(HaveOccurred())

			By("applying a device spec whose download and update windows are currently active")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{activeConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: oneTimeSchedule(activeWindow),
					UpdateSchedule:   oneTimeSchedule(activeWindow),
				}
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, activeVersion)).To(Succeed())

			By("applying a device spec whose one-time window has expired")
			expiredVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			expiredConfig, err := newInlineConfigVersion(expiredVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{expiredConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: oneTimeSchedule(expiredWindow),
					UpdateSchedule:   oneTimeSchedule(expiredWindow),
				}
			})
			Expect(err).NotTo(HaveOccurred())

			harness.WaitForDeviceContents(deviceId, "the expired one-time window should leave the device out of date", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil &&
					device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusOutOfDate &&
					device.Status.Config.RenderedVersion == strconv.Itoa(activeVersion)
			}, TIMEOUT)
			harness.EnsureDeviceContents(deviceId, "the expired one-time window should not be retried", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil &&
					device.Status.Config.RenderedVersion == strconv.Itoa(activeVersion)
			}, "45s")

			device, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Spec.UpdatePolicy).NotTo(BeNil())
			Expect(device.Spec.UpdatePolicy.UpdateSchedule).NotTo(BeNil())
			Expect(device.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).NotTo(BeNil())
			Expect(*device.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).To(HaveLen(1))
			Expect((*device.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows)[0]).To(Equal(expiredWindow))
			Expect(currentVersion).To(BeNumerically("<", activeVersion))
			Expect(expiredVersion).To(BeNumerically(">", activeVersion))
		})

		It("When recurring and overlapping one-time windows coexist it should admit work from the open one-time interval", Label("agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			timeZone := v1beta1.TimeZone("UTC")
			previous := deviceNow.UTC().Add(-24 * time.Hour)
			recurringAt := fmt.Sprintf("0 0 %d %d *", previous.Day(), int(previous.Month()))
			firstWindow, err := oneTimeWindowAt(deviceNow.Add(-5*time.Minute), "30m", nil)
			Expect(err).NotTo(HaveOccurred())
			overlappingWindow, err := oneTimeWindowAt(deviceNow.Add(5*time.Minute), "30m", nil)
			Expect(err).NotTo(HaveOccurred())
			schedule := &v1beta1.UpdateSchedule{
				At:                 recurringAt,
				StartGraceDuration: "1m",
				TimeZone:           &timeZone,
				OneTimeWindows:     &[]v1beta1.OneTimeWindow{firstWindow, overlappingWindow},
			}

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			config, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())

			By("applying a recurring schedule together with overlapping one-time windows")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{config}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())

			harness.WaitForDeviceContents(deviceId, "the submitted overlapping windows should remain in the device policy", func(device *v1beta1.Device) bool {
				if device == nil || device.Spec == nil || device.Spec.UpdatePolicy == nil || device.Spec.UpdatePolicy.UpdateSchedule == nil {
					return false
				}
				updateSchedule := device.Spec.UpdatePolicy.UpdateSchedule
				return updateSchedule.At == recurringAt &&
					updateSchedule.OneTimeWindows != nil &&
					len(*updateSchedule.OneTimeWindows) == 2
			}, TIMEOUT)

			By("admitting the pending update from the active one-time interval while recurring work is closed")
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
			Expect(nextVersion).To(BeNumerically(">", currentVersion))
		})

		It("When a rendered one-time schedule is malformed it should fail closed without starting the update", Label("agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			config, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())
			window, err := oneTimeWindowAt(deviceNow.Add(time.Hour), "30m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			policy := &v1beta1.DeviceUpdatePolicySpec{
				DownloadSchedule: &v1beta1.UpdateSchedule{TimeZone: &timeZone, OneTimeWindows: &[]v1beta1.OneTimeWindow{window}},
				UpdateSchedule:   &v1beta1.UpdateSchedule{TimeZone: &timeZone, OneTimeWindows: &[]v1beta1.OneTimeWindow{window}},
			}

			By("staging a valid future one-time schedule so the rendered device is available locally")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{config}
				device.Spec.UpdatePolicy = policy
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the future one-time schedule should remain queued", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")

			// Policy-blocked specs remain in the in-memory queue and are not written to
			// desired.json until their policy is admitted. Fetch the rendered spec from
			// the API and seed desired.json explicitly so this test can exercise
			// recovery from malformed persisted schedule data.
			var rendered *v1beta1.Device
			Eventually(func() bool {
				response, readErr := harness.Client.GetRenderedDeviceWithResponse(harness.Context, deviceId, nil)
				if readErr != nil || response == nil || response.JSON200 == nil {
					return false
				}
				renderedBytes, marshalErr := json.Marshal(response.JSON200)
				if marshalErr != nil {
					return false
				}
				rendered = response.JSON200
				return rendered.Spec != nil && rendered.Spec.UpdatePolicy != nil &&
					rendered.Spec.UpdatePolicy.UpdateSchedule != nil &&
					rendered.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows != nil &&
					strings.Contains(string(renderedBytes), window.Date) &&
					strings.Contains(string(renderedBytes), strconv.Itoa(nextVersion))
			}, TIMEOUT, POLLING).Should(BeTrue(), "the valid rendered schedule should be available from the API")

			desiredBytes, err := json.Marshal(rendered)
			Expect(err).NotTo(HaveOccurred())
			originalDesired := string(desiredBytes)
			Expect(harness.WriteAgentFile("/var/lib/flightctl/desired.json", originalDesired)).To(Succeed())
			DeferCleanup(func() {
				Expect(harness.WriteAgentFile("/var/lib/flightctl/desired.json", originalDesired)).To(Succeed())
				Expect(harness.RestartFlightCtlAgent()).To(Succeed())
			})

			var desired map[string]any
			Expect(json.Unmarshal([]byte(originalDesired), &desired)).To(Succeed())
			spec, ok := desired["spec"].(map[string]any)
			Expect(ok).To(BeTrue(), "desired.json should contain a spec object")
			updatePolicy, ok := spec["updatePolicy"].(map[string]any)
			Expect(ok).To(BeTrue(), "desired.json should contain updatePolicy")
			updateSchedule, ok := updatePolicy["updateSchedule"].(map[string]any)
			Expect(ok).To(BeTrue(), "desired.json should contain updateSchedule")
			oneTimeWindows, ok := updateSchedule["oneTimeWindows"].([]any)
			Expect(ok).To(BeTrue(), "desired.json should contain oneTimeWindows")
			Expect(oneTimeWindows).NotTo(BeEmpty())
			firstWindow, ok := oneTimeWindows[0].(map[string]any)
			Expect(ok).To(BeTrue(), "oneTimeWindows should contain objects")
			firstWindow["date"] = "not-a-date"

			malformedDesired, err := json.Marshal(desired)
			Expect(err).NotTo(HaveOccurred())
			By("restarting the agent with malformed rendered schedule data")
			Expect(harness.WriteAgentFile("/var/lib/flightctl/desired.json", string(malformedDesired))).To(Succeed())
			Expect(harness.RestartFlightCtlAgent()).To(Succeed())
			harness.WaitForAgentJournalToContain("the agent should report the rendered schedule parse failure", "Failed to sync persisted device version", "", 300, TIMEOUT, POLLING)
			harness.EnsureDeviceContents(deviceId, "the malformed rendered schedule should not start the queued update", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")
		})

		It("When an agent omits one-time-window capability it should block the rendered schedule", Label("sanity", "agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			device, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(device).NotTo(BeNil())
			requireLegacyAgentFixture()

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the agent omits the one-time-window capability")
			Eventually(func() bool {
				device, err := harness.GetDevice(deviceId)
				return err == nil && device != nil && device.Status != nil &&
					device.Status.SystemInfo.OneTimeWindowsEligible == nil
			}, TIMEOUT).Should(BeTrue())

			windowDate := time.Now().UTC().Format("2006-01-02")
			window := v1beta1.OneTimeWindow{
				Date:               windowDate,
				StartTime:          "00:00",
				StartGraceDuration: "1h",
			}
			timeZone := v1beta1.TimeZone("UTC")

			By("applying a device spec containing a one-time update schedule")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				if device.Spec == nil {
					device.Spec = &v1beta1.DeviceSpec{}
				}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: &v1beta1.UpdateSchedule{
						TimeZone:       &timeZone,
						OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
					},
					UpdateSchedule: &v1beta1.UpdateSchedule{
						TimeZone:       &timeZone,
						OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
					},
				}
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the service to report the missing capability")
			harness.WaitForDeviceContents(deviceId, "device should be blocked by missing one-time-window capability", func(device *v1beta1.Device) bool {
				if device == nil || device.Status == nil {
					return false
				}
				condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
				return condition != nil &&
					condition.Status == v1beta1.ConditionStatusFalse &&
					condition.Reason == "UnsupportedCapabilities" &&
					strings.Contains(condition.Message, "one-time maintenance windows")
			}, TIMEOUT)

			blockedDevice, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(blockedDevice.Spec.UpdatePolicy).NotTo(BeNil())
			Expect(blockedDevice.Spec.UpdatePolicy.DownloadSchedule).NotTo(BeNil())
			Expect(blockedDevice.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).NotTo(BeNil())
			Expect(*blockedDevice.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).To(ConsistOf(window))
			Expect(blockedDevice.Spec.UpdatePolicy.UpdateSchedule).NotTo(BeNil())
			Expect(blockedDevice.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).NotTo(BeNil())
			Expect(*blockedDevice.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).To(ConsistOf(window))
			Expect(blockedDevice.Status).NotTo(BeNil())
			Expect(blockedDevice.Status.Config.RenderedVersion).To(Equal(strconv.Itoa(currentVersion)))
		})

		It("When download is admitted before update it should continue independently after the download window closes", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			timeZone := v1beta1.TimeZone("UTC")
			windowStart := deviceNow.UTC().Truncate(time.Minute).Add(2 * time.Minute)
			downloadActive, err := oneTimeWindowAt(windowStart, "1m", nil)
			Expect(err).NotTo(HaveOccurred())
			updateStart := windowStart.Add(3 * time.Minute)
			updateFuture, err := oneTimeWindowAt(updateStart, "30m", nil)
			Expect(err).NotTo(HaveOccurred())

			oneTimeSchedule := func(oneTimeWindow v1beta1.OneTimeWindow) *v1beta1.UpdateSchedule {
				return &v1beta1.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]v1beta1.OneTimeWindow{oneTimeWindow},
				}
			}

			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-time.Minute))).To(Succeed())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())

			By("admitting the download while keeping the update window closed")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: oneTimeSchedule(downloadActive),
					UpdateSchedule:   oneTimeSchedule(updateFuture),
				}
			})
			Expect(err).NotTo(HaveOccurred())

			By("opening the download window")
			Expect(setDeviceClock(harness, windowStart)).To(Succeed())
			harness.WaitForDeviceContents(deviceId, "download should complete while update remains blocked", func(device *v1beta1.Device) bool {
				if device == nil || device.Status == nil || device.Status.Config.RenderedVersion != strconv.Itoa(currentVersion) {
					return false
				}
				condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
				return condition != nil &&
					condition.Status == v1beta1.ConditionStatusTrue &&
					condition.Reason == string(v1beta1.UpdateStateReadyToUpdate)
			}, TIMEOUT)

			By("closing the download window while keeping the update window closed")
			Expect(setDeviceClock(harness, windowStart.Add(2*time.Minute))).To(Succeed())
			harness.WaitForDeviceContents(deviceId, "download should remain admitted after its window closes", func(device *v1beta1.Device) bool {
				if device == nil || device.Status == nil || device.Status.Config.RenderedVersion != strconv.Itoa(currentVersion) {
					return false
				}
				condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
				return condition != nil &&
					condition.Status == v1beta1.ConditionStatusTrue &&
					condition.Reason == string(v1beta1.UpdateStateReadyToUpdate)
			}, TIMEOUT)

			By("opening the update window after the download window closes")
			Expect(setDeviceClock(harness, updateStart)).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
		})

		It("When a queued one-time window is edited or removed it should re-evaluate pending work", Label("agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			scheduleFor := func(window v1beta1.OneTimeWindow) *v1beta1.UpdateSchedule {
				return &v1beta1.UpdateSchedule{
					TimeZone:       &timeZone,
					OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
				}
			}
			futureWindow, err := oneTimeWindowAt(deviceNow.Add(10*time.Minute), "5m", nil)
			Expect(err).NotTo(HaveOccurred())
			activeWindow, err := oneTimeWindowAt(deviceNow.Add(-5*time.Minute), "30m", nil)
			Expect(err).NotTo(HaveOccurred())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())

			By("queuing work behind a future one-time window")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: scheduleFor(futureWindow),
					UpdateSchedule:   scheduleFor(futureWindow),
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the future one-time window should keep work queued", func(device *v1beta1.Device) bool {
				return device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")

			By("editing the queued window to an active interval")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.UpdatePolicy.DownloadSchedule = scheduleFor(activeWindow)
				device.Spec.UpdatePolicy.UpdateSchedule = scheduleFor(activeWindow)
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
			appliedVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())

			By("removing the one-time policy from a second queued update")
			removedVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			removedConfig, err := newInlineConfigVersion(removedVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{removedConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: scheduleFor(futureWindow),
					UpdateSchedule:   scheduleFor(futureWindow),
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the second update should remain queued while its window is closed", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(appliedVersion)
			}, "30s")

			By("removing the policy from the queued update")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.UpdatePolicy = nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, removedVersion)).To(Succeed())
		})

		It("When a running operation's one-time window is removed it should continue unaffected", Label("agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			device, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status).NotTo(BeNil())
			currentImage, err := util.NewImageReferenceFromString(device.Status.Os.Image)
			Expect(err).NotTo(HaveOccurred())
			targetImage := currentImage.WithTag(util.DeviceTags.V2).String()
			if targetImage == device.Status.Os.Image {
				targetImage = currentImage.WithTag(util.DeviceTags.V3).String()
			}

			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())
			activeWindow, err := oneTimeWindowAt(deviceNow.Add(-5*time.Minute), "30m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			activeSchedule := &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{activeWindow},
			}

			Expect(auxSvcs).NotTo(BeNil(), "auxiliary registry is required to hold the update in progress")
			registryHost, registryPort := auxSvcs.Registry.Host, auxSvcs.Registry.Port
			networkFailureActive := false
			DeferCleanup(func() {
				if networkFailureActive {
					Expect(harness.FixNetworkFailure(registryHost, registryPort)).To(Succeed())
				}
			})
			Expect(harness.SimulateNetworkFailure(registryHost, registryPort)).To(Succeed())
			networkFailureActive = true

			By("starting an OS update while its one-time window is open")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Os = &v1beta1.DeviceOsSpec{Image: targetImage}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: activeSchedule,
					UpdateSchedule:   activeSchedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.WaitForDeviceContents(deviceId, "the OS update should remain in progress while the registry is unavailable", func(device *v1beta1.Device) bool {
				return e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStatePreparing)) ||
					e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStateReadyToUpdate))
			}, TIMEOUT)

			By("removing the one-time window while the OS update is running")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.UpdatePolicy = nil
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "removing the schedule must not cancel the running OS update", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil && device.Spec != nil && device.Spec.UpdatePolicy == nil &&
					(e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStatePreparing)) ||
						e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, string(v1beta1.UpdateStateReadyToUpdate)))
			}, "30s")

			By("restoring registry access and allowing the running update to finish")
			Expect(harness.FixNetworkFailure(registryHost, registryPort)).To(Succeed())
			networkFailureActive = false
			harness.WaitForDeviceContents(deviceId, "the running OS update should complete after its window is removed", func(device *v1beta1.Device) bool {
				return device.Status != nil &&
					device.Status.Os.Image == targetImage &&
					device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate
			}, LONGTIMEOUT)
		})

		It("When a one-time window reaches its exact start boundary it should admit queued work", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			windowStart := deviceNow.UTC().Truncate(time.Minute).Add(5 * time.Minute)
			window, err := oneTimeWindowAt(windowStart, "1m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			schedule := &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			}

			By("holding the device before the one-time window")
			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-2*time.Minute))).To(Succeed())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the update should remain queued before the exact start boundary", func(device *v1beta1.Device) bool {
				return device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")

			By("moving to the exact inclusive start boundary")
			Expect(setDeviceClock(harness, windowStart)).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
		})

		It("When timezone fields are omitted it should use device-local time, while explicit schedule time remains stable", Label("agent", "slow"), func() {
			harness := e2e.GetWorkerHarness()
			originalTimeZone, err := readDeviceTimeZone(harness)
			Expect(err).NotTo(HaveOccurred())
			deviceTimeZone := "America/New_York"
			registerDeviceTimeZoneCleanup(harness, originalTimeZone)
			Expect(setDeviceTimeZone(harness, deviceTimeZone)).To(Succeed())
			Expect(harness.RestartFlightCtlAgent()).To(Succeed())

			localNow, err := readDeviceClockLocal(harness)
			Expect(err).NotTo(HaveOccurred())
			localTimeZone, err := time.LoadLocation(deviceTimeZone)
			Expect(err).NotTo(HaveOccurred())
			localWindow, err := activeLocalWindow(localNow.In(localTimeZone), localTimeZone)
			Expect(err).NotTo(HaveOccurred())
			localVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			localConfig, err := newInlineConfigVersion(localVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{localConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: &v1beta1.UpdateSchedule{OneTimeWindows: &[]v1beta1.OneTimeWindow{localWindow}},
					UpdateSchedule:   &v1beta1.UpdateSchedule{OneTimeWindows: &[]v1beta1.OneTimeWindow{localWindow}},
				}
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, localVersion)).To(Succeed())

			By("verifying a schedule-level timezone is used when the window has no override")
			scheduleTimeZone := v1beta1.TimeZone("UTC")
			utcNow := localNow.UTC()
			utcWindow, err := oneTimeWindowAt(utcNow.Add(-5*time.Minute), "30m", nil)
			Expect(err).NotTo(HaveOccurred())
			utcVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			utcConfig, err := newInlineConfigVersion(utcVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{utcConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: &v1beta1.UpdateSchedule{TimeZone: &scheduleTimeZone, OneTimeWindows: &[]v1beta1.OneTimeWindow{utcWindow}},
					UpdateSchedule:   &v1beta1.UpdateSchedule{TimeZone: &scheduleTimeZone, OneTimeWindows: &[]v1beta1.OneTimeWindow{utcWindow}},
				}
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, utcVersion)).To(Succeed())
		})

		It("When an OS update starts inside a one-time window it should continue after the window ends", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			device, err := harness.GetDevice(deviceId)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status).NotTo(BeNil())
			currentImage, err := util.NewImageReferenceFromString(device.Status.Os.Image)
			Expect(err).NotTo(HaveOccurred())
			targetImage := currentImage.WithTag(util.DeviceTags.V2).String()
			if targetImage == device.Status.Os.Image {
				targetImage = currentImage.WithTag(util.DeviceTags.V3).String()
			}

			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())
			windowStart := deviceNow.UTC().Truncate(time.Minute).Add(5 * time.Minute)
			window, err := oneTimeWindowAt(windowStart, "1m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			schedule := &v1beta1.UpdateSchedule{TimeZone: &timeZone, OneTimeWindows: &[]v1beta1.OneTimeWindow{window}}

			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-2*time.Minute))).To(Succeed())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Os = &v1beta1.DeviceOsSpec{Image: targetImage}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())

			By("opening the one-time window and confirming the OS update starts")
			Expect(setDeviceClock(harness, windowStart)).To(Succeed())
			harness.WaitForDeviceContents(deviceId, "the OS update should be admitted inside the one-time window", deviceInOSApplyingUpdate, LONGTIMEOUT)

			By("closing the window while the OS update is in progress")
			Expect(setDeviceClock(harness, windowStart.Add(2*time.Minute))).To(Succeed())
			harness.WaitForDeviceContents(deviceId, "the OS update should complete after the one-time window ends", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil &&
					device.Status.Os.Image == targetImage &&
					device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate
			}, LONGTIMEOUT)
		})

		It("When a one-time window is closed it should retry at its inclusive end boundary", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			windowStart := deviceNow.UTC().Truncate(time.Minute).Add(5 * time.Minute)
			window, err := oneTimeWindowAt(windowStart, "1m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			schedule := &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			}

			By("holding the device just before the one-time window")
			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-2*time.Minute))).To(Succeed())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())

			By("queuing the update while the window is closed")
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the update should remain queued before the one-time window", func(device *v1beta1.Device) bool {
				return device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")

			By("moving just inside the inclusive end boundary")
			Expect(setDeviceClock(harness, windowStart.Add(time.Minute-time.Second))).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())

			By("verifying a later queued update is not admitted after the window ends")
			laterVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			laterConfig, err := newInlineConfigVersion(laterVersion)
			Expect(err).NotTo(HaveOccurred())
			Expect(setDeviceClock(harness, windowStart.Add(time.Minute+time.Second))).To(Succeed())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{laterConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the later update should remain queued after the one-time window", func(device *v1beta1.Device) bool {
				return device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(nextVersion)
			}, "30s")
		})

		It("When a one-time window crosses midnight it should remain active after the date changes", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			windowStart := time.Date(deviceNow.Year(), deviceNow.Month(), deviceNow.Day(), 23, 59, 0, 0, time.UTC)
			if !windowStart.After(deviceNow.Add(2 * time.Minute)) {
				windowStart = windowStart.AddDate(0, 0, 1)
			}
			window, err := oneTimeWindowAt(windowStart, "2m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			schedule := &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			}

			By("holding the device before the 23:59 window")
			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-time.Minute))).To(Succeed())

			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the update should remain queued before midnight", func(device *v1beta1.Device) bool {
				return device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(currentVersion)
			}, "30s")

			By("moving to midnight inside the same one-time window")
			Expect(setDeviceClock(harness, windowStart.Add(time.Minute))).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
		})

		It("When the clock reaches the same date in the following year it should not authorize the one-time window again", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())

			windowStart := deviceNow.UTC().Truncate(time.Minute).Add(5 * time.Minute)
			window, err := oneTimeWindowAt(windowStart, "2m", nil)
			Expect(err).NotTo(HaveOccurred())
			timeZone := v1beta1.TimeZone("UTC")
			schedule := &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			}

			registerDeviceClockCleanup(harness)
			By("admitting a pending update during the configured one-time interval")
			Expect(setDeviceClock(harness, windowStart.Add(-2*time.Minute))).To(Succeed())
			currentVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			firstVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			firstConfig, err := newInlineConfigVersion(firstVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{firstConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(setDeviceClock(harness, windowStart)).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, firstVersion)).To(Succeed())

			By("queuing a second update after the one-time interval has ended")
			Expect(setDeviceClock(harness, windowStart.Add(3*time.Minute))).To(Succeed())
			secondVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			secondConfig, err := newInlineConfigVersion(secondVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{secondConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())
			harness.EnsureDeviceContents(deviceId, "the second update should remain queued after the window ends", func(device *v1beta1.Device) bool {
				return device != nil && device.Status != nil && device.Status.Config.RenderedVersion == strconv.Itoa(firstVersion)
			}, "30s")
			Eventually(func() (string, error) {
				return readLocalDesiredRenderedVersion(harness)
			}, TIMEOUT, POLLING).Should(Equal(strconv.Itoa(secondVersion)), "the agent must receive the second rendered version before the year jump")

			By("advancing the device clock to the same date and time in the following year")
			Expect(setDeviceClock(harness, windowStart.AddDate(1, 0, 0).Add(time.Minute))).To(Succeed())
			Consistently(func() string {
				version, readErr := readLocalRenderedVersion(harness)
				Expect(readErr).NotTo(HaveOccurred())
				return version
			}, "45s", POLLING).Should(Equal(strconv.Itoa(firstVersion)), "the one-time window must not recur in the following year")
			Expect(firstVersion).To(BeNumerically(">", currentVersion))
			Expect(secondVersion).To(BeNumerically(">", firstVersion))
		})

		It("When a per-window timezone spans a DST transition it should evaluate the local window correctly", Label("agent", "slow", "clock"), func() {
			harness := e2e.GetWorkerHarness()
			deviceNow, err := readDeviceClock(harness)
			Expect(err).NotTo(HaveOccurred())
			location, err := time.LoadLocation("America/New_York")
			Expect(err).NotTo(HaveOccurred())
			transition, ok := nextTimezoneOffsetChange(deviceNow, location)
			if !ok {
				Skip("America/New_York has no DST transition in the next year")
			}

			windowStart := transition.In(location).Add(-30 * time.Minute)
			windowTimeZone := v1beta1.TimeZone("America/New_York")
			scheduleTimeZone := v1beta1.TimeZone("UTC")
			window, err := oneTimeWindowAt(windowStart, "2h", &windowTimeZone)
			Expect(err).NotTo(HaveOccurred())
			schedule := &v1beta1.UpdateSchedule{
				TimeZone:       &scheduleTimeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			}

			By("holding the device before the local DST window")
			registerDeviceClockCleanup(harness)
			Expect(setDeviceClock(harness, windowStart.Add(-time.Minute))).To(Succeed())

			nextVersion, err := harness.PrepareNextDeviceVersion(deviceId)
			Expect(err).NotTo(HaveOccurred())
			inlineConfig, err := newInlineConfigVersion(nextVersion)
			Expect(err).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, func(device *v1beta1.Device) {
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{inlineConfig}
				device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
					DownloadSchedule: schedule,
					UpdateSchedule:   schedule,
				}
			})
			Expect(err).NotTo(HaveOccurred())

			By("moving through the DST transition while the local window is open")
			Expect(setDeviceClock(harness, windowStart.Add(90*time.Minute))).To(Succeed())
			Expect(harness.WaitForDeviceNewRenderedVersion(deviceId, nextVersion)).To(Succeed())
		})

		It("Should not crash in case of unexpected services configs", Label("78711", "sanity", "agent"), func() {
			// Get harness directly - no shared package-level variable
			harness := e2e.GetWorkerHarness()

			stdout, err := harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/current.json"}, nil)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("before updateCurrent.json: %s\n", stdout.String())

			stdout, err = harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/desired.json"}, nil)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("before update desired.json: %s\n", stdout.String())

			const (
				rapidFilesCount  = 10
				firewallZonesDir = "/etc/firewalld/zones"
				badZoneFile      = firewallZonesDir + "/bad-zone.xml"
				conflictFile     = firewallZonesDir + "/conflict.json"
			)

			// ------------------------------------------------------------------
			// Malformed XML — should cause firewall reload hook to fail
			// ------------------------------------------------------------------
			By(fmt.Sprintf("Applying malformed XML to %s", badZoneFile))
			badZoneCfg, cfgErr := util.BuildInlineConfigSpec("bad-zone", badZoneFile, "<invalid", "")
			Expect(cfgErr).NotTo(HaveOccurred())
			err = harness.UpdateDeviceWithRetries(deviceId, e2e.SetDeviceConfig(badZoneCfg))
			Expect(err).NotTo(HaveOccurred())
			stdout, err = harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/current.json"}, nil)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("after update current.json: %s\n", stdout.String())

			stdout, err = harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/desired.json"}, nil)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("after update desired.json: %s\n", stdout.String())

			harness.WaitForDeviceContents(deviceId, "device status should indicate updating failure", func(device *v1beta1.Device) bool {
				return e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusFalse, string(v1beta1.UpdateStateError))
			}, "10m")

			// ------------------------------------------------------------------
			// Rapidly add, remove, or update multiple files
			// ------------------------------------------------------------------
			By("Rapidly applying multiple config changes in quick succession")
			for i := 1; i <= rapidFilesCount; i++ {
				GinkgoWriter.Printf("Applying update %d\n", i)
				path := fmt.Sprintf("%s/rapid-%d.json", firewallZonesDir, i)
				name := fmt.Sprintf("rapid-%d", i)
				rapidCfg, cfgErr := util.BuildInlineConfigSpec(name, path, name, "")
				Expect(cfgErr).NotTo(HaveOccurred())
				err := harness.UpdateDeviceWithRetries(deviceId, e2e.SetDeviceConfig(rapidCfg))
				Expect(err).NotTo(HaveOccurred())
			}
			By("Verifying the last file remains after rapid updates")
			listFiles := func() ([]string, error) {
				stdout, err := harness.VM.RunSSH([]string{"sudo", "ls", firewallZonesDir}, nil)
				if err != nil {
					return nil, err
				}
				return strings.Fields(stdout.String()), nil
			}
			lastFile := fmt.Sprintf("rapid-%d.json", rapidFilesCount)
			// Can take a few seconds to process all updates
			Eventually(listFiles, TIMEOUT, POLLING).
				Should(ConsistOf(lastFile))

			// ------------------------------------------------------------------
			// Conflicting inline configs targeting the same path
			// ------------------------------------------------------------------
			By("Applying two inline configs that write to the same file path - through UpdateDevice")
			cfg1, cfgErr := util.BuildInlineConfigSpec("c1", conflictFile, "cfg1", "")
			Expect(cfgErr).NotTo(HaveOccurred())
			cfg2, cfgErr := util.BuildInlineConfigSpec("c2", conflictFile, "cfg2", "")
			Expect(cfgErr).NotTo(HaveOccurred())

			err = harness.UpdateDevice(deviceId, e2e.SetDeviceConfig(cfg1, cfg2))
			Expect(err).To(MatchError(ContainSubstring("must be unique")))

		})

	})
})

// deviceInOSTUpdateProgress is true while the OS image update is being pulled or applied (Preparing / ReadyToUpdate / ApplyingUpdate).
// Slow image pulls can keep the device in Preparing for a long time; ApplyingUpdate alone is too narrow and flakes in CI.
// Logging is throttled: WaitForDeviceContents polls this frequently.
func deviceInOSTUpdateProgress(device *v1beta1.Device) bool {
	for _, reason := range []string{
		string(v1beta1.UpdateStatePreparing),
		string(v1beta1.UpdateStateReadyToUpdate),
		string(v1beta1.UpdateStateApplyingUpdate),
	} {
		if e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, reason) {
			deviceInOSProgressLogThrottled(reason)
			return true
		}
	}
	return false
}

func deviceInOSApplyingUpdate(device *v1beta1.Device) bool {
	reason := string(v1beta1.UpdateStateApplyingUpdate)
	if e2e.ConditionExists(device, v1beta1.ConditionTypeDeviceUpdating, v1beta1.ConditionStatusTrue, reason) {
		deviceInOSProgressLogThrottled(reason)
		return true
	}
	return false
}

var (
	deviceInOSProgressLogMu       sync.Mutex
	deviceInOSProgressLastReason  string
	deviceInOSProgressLastLogTime time.Time
)

func deviceInOSProgressLogThrottled(reason string) {
	const minInterval = 8 * time.Second
	now := time.Now()
	deviceInOSProgressLogMu.Lock()
	defer deviceInOSProgressLogMu.Unlock()
	if reason == deviceInOSProgressLastReason && now.Sub(deviceInOSProgressLastLogTime) < minInterval {
		return
	}
	deviceInOSProgressLastReason = reason
	deviceInOSProgressLastLogTime = now
	GinkgoWriter.Printf("[deviceInOSTUpdateProgress] Updating=True reason=%s\n", reason)
}

// preRollbackJournalMarker is emitted by packaging/greenboot/flightctl-agent-pre-rollback.sh (log_info).
const preRollbackJournalMarker = "flightctl-agent pre-rollback script started"

// hasPreRollbackJournalEvidence returns true if s looks like output from 40_flightctl_agent_pre_rollback.sh
// (journal MESSAGE formatting varies by systemd/journald version).
func hasPreRollbackJournalEvidence(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, sub := range []string{
		preRollbackJournalMarker,
		"40_flightctl_agent_pre_rollback",
		"rollback imminent - collecting debug info",
		"[pre-rollback]",
	} {
		if strings.Contains(s, sub) {
			GinkgoWriter.Printf("[hasPreRollbackJournalEvidence] matched pattern %q (snippet len=%d)\n", sub, len(s))
			return true
		}
	}
	return false
}

// journalPreRollbackGrepScript searches persistent journal for pre-rollback hook output. Tries several
// boots (-1..-3), full merge, and redboot-task-runner; uses grep -E with alternates because exact MESSAGE
// text can differ between OS versions.
const journalPreRollbackGrepScript = `
pick_pat='flightctl-agent pre-rollback script started|40_flightctl_agent_pre_rollback|rollback imminent - collecting debug info|\[pre-rollback\]'
pick() { grep -E "$pick_pat" 2>/dev/null | head -1 || true; }
out=""
for b in -1 -2 -3; do
  out=$(sudo journalctl -b "$b" --no-pager 2>/dev/null | pick)
  [ -n "$out" ] && break
done
if [ -z "$out" ]; then
  out=$(sudo journalctl --no-pager 2>/dev/null | pick)
fi
if [ -z "$out" ]; then
  for b in -1 -2; do
    out=$(sudo journalctl -b "$b" -o cat -u redboot-task-runner.service --no-pager 2>/dev/null | pick)
    [ -n "$out" ] && break
  done
fi
if [ -z "$out" ]; then
  out=$(sudo journalctl -o cat -u redboot-task-runner.service --no-pager 2>/dev/null | pick)
fi
printf '%s' "$out"
`

// journalPreRollbackGrepCurrentBootScript only reads the current boot (-b). Used when journald is volatile:
// a full `journalctl` merge can still pick up stale lines from disk if /var/log/journal was not fully empty,
// which would flake 88426 (expect no pre-rollback output retained).
const journalPreRollbackGrepCurrentBootScript = `
pick_pat='flightctl-agent pre-rollback script started|40_flightctl_agent_pre_rollback|rollback imminent - collecting debug info|\[pre-rollback\]'
pick() { grep -E "$pick_pat" 2>/dev/null | head -1 || true; }
out=$(sudo journalctl -b --no-pager 2>/dev/null | pick)
if [ -z "$out" ]; then
  out=$(sudo journalctl -b -o cat -u redboot-task-runner.service --no-pager 2>/dev/null | pick)
fi
printf '%s' "$out"
`

// journalGrepPreRollbackMarkerFromVM returns the first journal line matching pre-rollback diagnostics, or "".
func journalGrepPreRollbackMarkerFromVM(harness *e2e.Harness) (string, error) {
	GinkgoWriter.Println("[journalGrepPreRollbackMarkerFromVM] running full journal grep (multi-boot + merge + redboot-task-runner)")
	stdout, err := harness.VM.RunSSH([]string{"bash", "-lc", journalPreRollbackGrepScript}, nil)
	if err != nil {
		return "", err
	}
	out := stdout.String()
	logJournalGrepResult("journalGrepPreRollbackMarkerFromVM", out)
	return out, nil
}

func journalGrepPreRollbackMarkerFromVMCurrentBootOnly(harness *e2e.Harness) (string, error) {
	GinkgoWriter.Println("[journalGrepPreRollbackMarkerFromVMCurrentBootOnly] running current-boot journal grep only")
	stdout, err := harness.VM.RunSSH([]string{"bash", "-lc", journalPreRollbackGrepCurrentBootScript}, nil)
	if err != nil {
		return "", err
	}
	out := stdout.String()
	logJournalGrepResult("journalGrepPreRollbackMarkerFromVMCurrentBootOnly", out)
	return out, nil
}

func logJournalGrepResult(label, out string) {
	out = strings.TrimSpace(out)
	if out == "" {
		GinkgoWriter.Printf("[%s] no pre-rollback marker line matched\n", label)
		return
	}
	snip := out
	if len(snip) > 240 {
		snip = snip[:240] + "...(truncated)"
	}
	GinkgoWriter.Printf("[%s] matched (len=%d): %s\n", label, len(out), snip)
}

func readAgentLogsForRollbackAssertion(harness *e2e.Harness) string {
	if harness == nil {
		GinkgoWriter.Println("[readAgentLogsForRollbackAssertion] harness is nil")
		return ""
	}
	GinkgoWriter.Println("[readAgentLogsForRollbackAssertion] checking flightctl-agent logs for rollback attempt")
	logs, err := harness.ReadPrimaryVMAgentLogs("", util.FLIGHTCTL_AGENT_SERVICE)
	if err != nil {
		GinkgoWriter.Printf("[readAgentLogsForRollbackAssertion] failed to read flightctl-agent logs; will retry: %v\n", err)
		return ""
	}
	if strings.TrimSpace(logs) == "" {
		GinkgoWriter.Println("[readAgentLogsForRollbackAssertion] flightctl-agent logs are empty; will retry")
		return ""
	}
	return logs
}

// fastGreenbootOverrideScript overrides the greenboot health check's Phase 1 timeout
// and Phase 2 stability window (see packaging/greenboot/flightctl-agent-running-check.sh)
// via /etc/greenboot/greenboot.conf, the same file used for GREENBOOT_MAX_BOOT_ATTEMPTS.
// Production defaults are 150s/60s, calibrated for real hardware; these tests only need
// to observe that rollback triggers and that stability is checked, not the exact
// durations, so there's no fidelity lost by shortening them here.
//
// Phase 1 stays at 90s (>= systemd TimeoutStartSec for Type=notify) because this
// override lands in /etc and survives ostree merge into later good boots in the
// same flow (rollback + recovery). A shorter Phase 1 would speed up the broken
// v11 wait, but risks greenboot failing a healthy agent that is slow to hit
// active under load. Phase 2/poll can still be aggressive — they only run after
// the agent is already active.
//
// /etc is carried across bootc deployments via ostree's 3-way merge, so writing this to
// the currently-booted deployment before triggering the v11 update also takes effect on
// the v11 boot and the rollback boot that follows it.
//
// MICROSHIFT_WAIT_TIMEOUT_SEC shortens 40_microshift_running_check.sh (default 5–10m
// per attempt) so third-party rollback e2e fits within LONGTIMEOUT.
//
// Existing FLIGHTCTL_HEALTH_* and MICROSHIFT_WAIT_TIMEOUT_SEC keys are stripped
// before append so repeated calls (or a non-pristine VM) do not grow
// greenboot.conf with duplicate assignments.
const fastGreenbootOverrideScript = `sudo mkdir -p /etc/greenboot
sudo touch /etc/greenboot/greenboot.conf
sudo sed -i \
  -e '/^FLIGHTCTL_HEALTH_CHECK_TIMEOUT=/d' \
  -e '/^FLIGHTCTL_HEALTH_STABILITY_WINDOW=/d' \
  -e '/^FLIGHTCTL_HEALTH_POLL_INTERVAL=/d' \
  -e '/^MICROSHIFT_WAIT_TIMEOUT_SEC=/d' \
  /etc/greenboot/greenboot.conf
cat <<'EOF' | sudo tee -a /etc/greenboot/greenboot.conf >/dev/null
FLIGHTCTL_HEALTH_CHECK_TIMEOUT=90
FLIGHTCTL_HEALTH_STABILITY_WINDOW=10
FLIGHTCTL_HEALTH_POLL_INTERVAL=2
MICROSHIFT_WAIT_TIMEOUT_SEC=60
EOF
`

func setFastGreenbootHealthTimeouts(harness *e2e.Harness) {
	_, err := harness.VM.RunSSH([]string{"bash", "-lc", fastGreenbootOverrideScript}, nil)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Println("[setFastGreenbootHealthTimeouts] set greenboot.conf override: flightctl timeout=90s stability-window=10s poll-interval=2s microshift-wait=60s")
}

// waitForGreenbootOSRollbackFromV11BrokenAgent updates the device to the v11 image (broken flightctl-agent),
// waits for greenboot to roll the OS back to the initial image, and verifies OutOfDate.
// When skipFallbackJournalAssert is false, also asserts FALLBACK in greenboot-healthcheck logs (greenboot-rs).
// With journald Storage=volatile, prior-boot logs are lost and greenboot-rs will not emit FALLBACK — pass true.
// It returns the initial status OS image reference and the boot ID after rollback completes.
func waitForGreenbootOSRollbackFromV11BrokenAgent(harness *e2e.Harness, deviceId string, skipFallbackJournalAssert bool) (initialStatusImage, postRollbackBootID string) {
	GinkgoWriter.Printf("[waitForGreenbootOSRollbackFromV11BrokenAgent] deviceId=%s skipFallbackJournalAssert=%v\n", deviceId, skipFallbackJournalAssert)
	setFastGreenbootHealthTimeouts(harness)
	By("Getting initial device state")
	dev, err := harness.GetDevice(deviceId)
	Expect(err).NotTo(HaveOccurred())
	initialStatusImage = dev.Status.Os.Image
	initialBootID := dev.Status.SystemInfo.BootID
	GinkgoWriter.Printf("Initial image: %s initialBootID=%s\n", initialStatusImage, initialBootID)

	By("Updating device to v11 image (contains systemd drop-in that breaks flightctl-agent)")
	// The v11 image contains a systemd drop-in that causes flightctl-agent to fail.
	// Greenboot health checks fail and the OS rolls back to the previous deployment.
	_, _, err = harness.WaitForBootstrapAndUpdateToVersion(deviceId, util.DeviceTags.V11)
	Expect(err).ToNot(HaveOccurred())

	harness.WaitForDeviceContents(deviceId, "device spec should be updated to v11", func(device *v1beta1.Device) bool {
		return device.Spec.Os != nil && strings.Contains(device.Spec.Os.Image, "v11")
	}, TIMEOUT)

	By("Waiting for device to start rebooting into v11")
	Eventually(harness.GetDeviceWithStatusSummary, LONGTIMEOUT, POLLING).WithArguments(
		deviceId).Should(Equal(v1beta1.DeviceSummaryStatusRebooting))

	By("Waiting for greenboot to detect agent failure and trigger OS rollback")
	postRollbackBootID = ""
	harness.WaitForDeviceContents(deviceId, "device should rollback to initial OS image and come online", func(device *v1beta1.Device) bool {
		if device.Status.Os.Image != initialStatusImage ||
			device.Status.Summary.Status != v1beta1.DeviceSummaryStatusOnline ||
			device.Status.SystemInfo.BootID == initialBootID {
			return false
		}
		postRollbackBootID = device.Status.SystemInfo.BootID
		return true
	}, LONGTIMEOUT)
	GinkgoWriter.Printf("[waitForGreenbootOSRollbackFromV11BrokenAgent] rollback observed postRollbackBootID=%s\n", postRollbackBootID)

	assertGreenbootFallbackJournalDetected(harness, skipFallbackJournalAssert)

	By("Verifying device reports as OutOfDate after rollback")
	harness.WaitForDeviceContents(deviceId, "device should be out of date after rollback", func(device *v1beta1.Device) bool {
		return device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusOutOfDate
	}, TIMEOUT)

	GinkgoWriter.Printf("Device successfully rolled back from v11 to %s via greenboot\n", initialStatusImage)
	return initialStatusImage, postRollbackBootID
}

// assertGreenbootFallbackJournalDetected checks greenboot-healthcheck logs for FALLBACK.
// When skipIfUnavailable is true, a missing FALLBACK line is tolerated (volatile journal or
// greenboot-rs timing) because rollback is already confirmed via device status.
func assertGreenbootFallbackJournalDetected(harness *e2e.Harness, skipIfUnavailable bool) {
	By("Verifying greenboot triggered an OS rollback (not just a reboot)")
	if skipIfUnavailable {
		GinkgoWriter.Println("Skipping FALLBACK journal assertion: rollback already confirmed via device status")
		return
	}
	fallbackOutput, err := harness.VM.RunSSH([]string{
		"sudo", "journalctl", "-b", "-u", "greenboot-healthcheck.service", "--no-pager", "-n", "300",
	}, nil)
	Expect(err).NotTo(HaveOccurred(), "Failed to read greenboot-healthcheck logs")
	GinkgoWriter.Printf("[assertGreenbootFallbackJournalDetected] greenboot-healthcheck journal bytes=%d\n", len(fallbackOutput.String()))
	Expect(fallbackOutput.String()).To(ContainSubstring("FALLBACK BOOT DETECTED"),
		"Expected greenboot-rs healthcheck to log FALLBACK after OS rollback (rollback already confirmed via device status)")
	GinkgoWriter.Println("Confirmed: greenboot-rs logged 'FALLBACK BOOT DETECTED' - OS rollback verified")
}

func configureJournaldForGreenbootE2E(harness *e2e.Harness, persistent bool) {
	storage := "volatile"
	if persistent {
		storage = "persistent"
	}
	By(fmt.Sprintf("Configuring journald Storage=%s for pre-rollback visibility test", storage))
	script := fmt.Sprintf(`set -euo pipefail
sudo mkdir -p /etc/systemd/journald.conf.d
echo '[Journal]
Storage=%s' | sudo tee /etc/systemd/journald.conf.d/99-e2e-greenboot-journal.conf >/dev/null
`, storage)
	if persistent {
		script += `sudo mkdir -p /var/log/journal
sudo systemd-tmpfiles --create --prefix /var/log/journal 2>/dev/null || true
`
	} else {
		script += `sudo rm -rf /var/log/journal
`
	}
	script += `sudo systemctl restart systemd-journald
`
	_, err := harness.VM.RunSSH([]string{"bash", "-lc", script}, nil)
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("[configureJournaldForGreenbootE2E] applied Storage=%s and restarted systemd-journald\n", storage)
}

var flightDemosHttpRepoConfig = v1beta1.HttpConfigProviderSpec{
	HttpRef: struct {
		FilePath   string  `json:"filePath"`
		Repository string  `json:"repository"`
		Suffix     *string `json:"suffix,omitempty"`
	}{
		FilePath:   "/etc/config",
		Repository: validRepoName,
		Suffix:     nil,
	},
	Name: "flightctl-demos-cfg",
}

func newInlineConfigVersion(version int) (v1beta1.ConfigProviderSpec, error) {
	content := fmt.Sprintf("%s %d", inlineConfig.Content, version)
	return util.BuildInlineConfigSpec(validInlineConfig.Name, inlineConfig.Path, content, "")
}

func readDeviceClock(harness *e2e.Harness) (time.Time, error) {
	stdout, err := harness.VM.RunSSH([]string{"date", "-u", "-Iseconds"}, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("read device clock: %w", err)
	}
	deviceTime, err := time.Parse(time.RFC3339, strings.TrimSpace(stdout.String()))
	if err != nil {
		return time.Time{}, fmt.Errorf("parse device clock: %w", err)
	}
	return deviceTime, nil
}

func readDeviceClockLocal(harness *e2e.Harness) (time.Time, error) {
	stdout, err := harness.VM.RunSSH([]string{"date", "-Iseconds"}, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("read local device clock: %w", err)
	}
	deviceTime, err := time.Parse(time.RFC3339, strings.TrimSpace(stdout.String()))
	if err != nil {
		return time.Time{}, fmt.Errorf("parse local device clock: %w", err)
	}
	return deviceTime, nil
}

func readDeviceTimeZone(harness *e2e.Harness) (string, error) {
	stdout, err := harness.VM.RunSSH([]string{"timedatectl", "show", "-p", "Timezone", "--value"}, nil)
	if err != nil {
		return "", fmt.Errorf("read device timezone: %w", err)
	}
	timeZone := strings.TrimSpace(stdout.String())
	if timeZone == "" {
		return "", fmt.Errorf("device timezone is empty")
	}
	return timeZone, nil
}

func setDeviceTimeZone(harness *e2e.Harness, timeZone string) error {
	if _, err := harness.VM.RunSSH([]string{"sudo", "timedatectl", "set-timezone", timeZone}, nil); err != nil {
		return fmt.Errorf("set device timezone to %s: %w", timeZone, err)
	}
	return nil
}

func registerDeviceTimeZoneCleanup(harness *e2e.Harness, timeZone string) {
	DeferCleanup(func() {
		Expect(setDeviceTimeZone(harness, timeZone)).To(Succeed())
		Expect(harness.RestartFlightCtlAgent()).To(Succeed())
	})
}

func setDeviceClock(harness *e2e.Harness, target time.Time) error {
	if _, err := harness.VM.RunSSH([]string{"sudo", "systemctl", "stop", "chronyd.service"}, nil); err != nil {
		return fmt.Errorf("stop chronyd before setting device clock: %w", err)
	}
	if _, err := harness.VM.RunSSH([]string{"sudo", "date", "-u", "-s", target.UTC().Format("2006-01-02T15:04:05")}, nil); err != nil {
		return fmt.Errorf("set device clock to %s: %w", target.UTC().Format(time.RFC3339), err)
	}
	return nil
}

func restoreDeviceClock(harness *e2e.Harness) error {
	syncErr := harness.SyncVMClock()
	_, startErr := harness.VM.RunSSH([]string{"sudo", "systemctl", "start", "chronyd.service"}, nil)
	if syncErr != nil {
		return fmt.Errorf("restore device clock: %w", syncErr)
	}
	if startErr != nil {
		return fmt.Errorf("restart chronyd after restoring device clock: %w", startErr)
	}
	return nil
}

func registerDeviceClockCleanup(harness *e2e.Harness) {
	DeferCleanup(func() {
		Expect(restoreDeviceClock(harness)).To(Succeed())
	})
}

func oneTimeWindowAt(start time.Time, duration v1beta1.Duration, timeZone *v1beta1.TimeZone) (v1beta1.OneTimeWindow, error) {
	localStart := start
	if timeZone != nil {
		location, err := time.LoadLocation(*timeZone)
		if err != nil {
			return v1beta1.OneTimeWindow{}, fmt.Errorf("load time zone %q: %w", *timeZone, err)
		}
		localStart = start.In(location)
	}
	return v1beta1.OneTimeWindow{
		Date:               localStart.Format("2006-01-02"),
		StartTime:          localStart.Format("15:04"),
		StartGraceDuration: duration,
		TimeZone:           timeZone,
	}, nil
}

func readLocalRenderedVersion(harness *e2e.Harness) (string, error) {
	stdout, err := harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/current.json"}, nil)
	if err != nil {
		return "", err
	}
	var device v1beta1.Device
	if err := json.Unmarshal(stdout.Bytes(), &device); err != nil {
		return "", err
	}
	if device.Metadata.Annotations == nil {
		return "", fmt.Errorf("current.json has no metadata annotations")
	}
	version, ok := (*device.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedVersion]
	if !ok {
		return "", fmt.Errorf("current.json has no rendered version annotation")
	}
	return version, nil
}

func readLocalDesiredRenderedVersion(harness *e2e.Harness) (string, error) {
	stdout, err := harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/desired.json"}, nil)
	if err != nil {
		return "", err
	}
	var device v1beta1.Device
	if err := json.Unmarshal(stdout.Bytes(), &device); err != nil {
		return "", err
	}
	if device.Metadata.Annotations == nil {
		return "", fmt.Errorf("desired.json has no metadata annotations")
	}
	version, ok := (*device.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedVersion]
	if !ok {
		return "", fmt.Errorf("desired.json has no rendered version annotation")
	}
	return version, nil
}

func activeLocalWindow(now time.Time, location *time.Location) (v1beta1.OneTimeWindow, error) {
	localNow := now.In(location)
	start := localNow.Add(-5 * time.Minute).Truncate(time.Minute)
	parsedStart := time.Date(start.Year(), start.Month(), start.Day(), start.Hour(), start.Minute(), 0, 0, location)
	if !localNow.Before(parsedStart) && localNow.Before(parsedStart.Add(30*time.Minute)) {
		return v1beta1.OneTimeWindow{
			Date:               start.Format("2006-01-02"),
			StartTime:          start.Format("15:04"),
			StartGraceDuration: "30m",
		}, nil
	}

	// During the repeated DST hour, a minute-only local timestamp cannot
	// identify the second occurrence. Use an unambiguous all-day window for
	// that rare case so the device-local test still exercises the local zone.
	return v1beta1.OneTimeWindow{
		Date:               localNow.Format("2006-01-02"),
		StartTime:          "00:00",
		StartGraceDuration: "24h",
	}, nil
}

func nextTimezoneOffsetChange(from time.Time, location *time.Location) (time.Time, bool) {
	previousSample := from.In(location)
	_, previousOffset := previousSample.Zone()
	for day := 1; day <= 366; day++ {
		candidate := from.AddDate(0, 0, day).In(location)
		_, offset := candidate.Zone()
		if offset == previousOffset {
			previousSample = candidate
			continue
		}

		low := previousSample
		high := candidate
		for high.Sub(low) > time.Second {
			mid := low.Add(high.Sub(low) / 2)
			_, midOffset := mid.In(location).Zone()
			if midOffset == previousOffset {
				low = mid
			} else {
				high = mid
			}
		}
		return high, true
	}
	return time.Time{}, false
}
