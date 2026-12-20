package agent_test

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	rollbackStageCLI     = "Updating (Rolling back)"
	rollbackActivePrefix = "Updating ("
	rollbackCompleted    = "rollback completed"
	rollbackUnknownCell  = "Unknown"
)

type rollbackStageObservation struct {
	UpdatedStatus      v1beta1.DeviceUpdatedStatusType
	DeviceSummary      v1beta1.DeviceSummaryStatusType
	ApplicationSummary v1beta1.ApplicationsSummaryStatusType
	ApplicationCount   int
	ConditionStatus    v1beta1.ConditionStatus
	Reason             string
	Message            string
	Info               string
	Outcome            v1beta1.DeviceUpdateContext
	Image              string
}

var _ = Describe("Real device rollback stages and outcomes", Label("agent-update", "slow"), func() {
	var (
		harness  *e2e.Harness
		deviceID string
	)

	BeforeEach(func() {
		harness = e2e.GetWorkerHarness()
		deviceID, _ = harness.EnrollAndWaitForOnlineStatus()
	})

	It("When an OS update rolls back it should retain Rolling back through reboot and report a terminal failure", func() {
		initial, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(initial.Status).NotTo(BeNil())
		initialImage := initial.Status.Os.Image
		Expect(initialImage).NotTo(BeEmpty())

		By("updating to the image with a broken application configuration")
		_, targetImage, err := harness.WaitForBootstrapAndUpdateToVersion(deviceID, util.DeviceTags.V8)
		Expect(err).NotTo(HaveOccurred())
		Expect(targetImage.String()).NotTo(Equal(initialImage))

		By("observing the agent's active rollback before its reboot")
		Eventually(rollbackStageFromAPI, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
				HaveField("Reason", string(v1beta1.UpdateStateRollingBack)),
				HaveField("DeviceSummary", v1beta1.DeviceSummaryStatusOnline),
			))

		By("checking the rollback reboot is still Rolling back, with reboot summaries")
		Eventually(rollbackStageFromAPI, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
				HaveField("Reason", string(v1beta1.UpdateStateRollingBack)),
				HaveField("DeviceSummary", v1beta1.DeviceSummaryStatusRebooting),
				WithTransform(rollbackRebootApplicationSummaryMatches, BeTrue()),
			))
		output, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(rollbackStageCLI))

		By("waiting for the previous OS to return with a reported rollback result")
		Eventually(rollbackStageFromAPI, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusOutOfDate),
				HaveField("ConditionStatus", v1beta1.ConditionStatusFalse),
				HaveField("Reason", string(v1beta1.UpdateStateError)),
				HaveField("Outcome", v1beta1.DeviceUpdateContextRollbackCompleted),
				HaveField("DeviceSummary", v1beta1.DeviceSummaryStatusOnline),
				HaveField("Image", initialImage),
				WithTransform(rollbackMessageIncludesResult, BeTrue()),
			))
		terminal, err := rollbackStageFromAPI(harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(terminal.Message).NotTo(BeEmpty())
		Expect(terminal.Info).To(ContainSubstring(terminal.Message))

		By("comparing the terminal explanation in API and structured CLI output")
		cliJSON, err := harness.CLI("get", "device", deviceID, "-o", "json")
		Expect(err).NotTo(HaveOccurred())
		var cliDevice v1beta1.Device
		Expect(json.Unmarshal([]byte(cliJSON), &cliDevice)).To(Succeed())
		Expect(cliDevice.Status).NotTo(BeNil())
		Expect(cliDevice.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusOutOfDate))
		cliCondition := v1beta1.FindStatusCondition(cliDevice.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		Expect(cliCondition).NotTo(BeNil())
		Expect(cliCondition.Status).To(Equal(v1beta1.ConditionStatusFalse))
		Expect(cliCondition.Reason).To(Equal(string(v1beta1.UpdateStateError)))
		Expect(cliDevice.Status.UpdateContext).NotTo(BeNil())
		Expect(*cliDevice.Status.UpdateContext).To(Equal(terminal.Outcome))
		Expect(cliDevice.Status.Updated.Info).NotTo(BeNil())
		Expect(*cliDevice.Status.Updated.Info).To(Equal(terminal.Info))
		output, err = harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(string(v1beta1.DeviceUpdatedStatusOutOfDate)))
		Expect(output).NotTo(ContainSubstring(rollbackStageCLI))
	})

	It("When preparation fails it should explain the error without an active stage", func() {
		condition, err := applyBadImageAndWaitForError(harness, deviceID, ShortAppName, NonExistentImage, LONGTIMEOUT)
		Expect(err).NotTo(HaveOccurred())
		Expect(condition.Message).NotTo(BeEmpty())

		Eventually(rollbackStageFromAPI, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusOutOfDate),
				HaveField("ConditionStatus", v1beta1.ConditionStatusFalse),
				HaveField("Reason", string(v1beta1.UpdateStateError)),
			))
		terminal, err := rollbackStageFromAPI(harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(terminal.Info).To(ContainSubstring(condition.Message))

		output, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(string(v1beta1.DeviceUpdatedStatusOutOfDate)))
		Expect(output).NotTo(ContainSubstring(rollbackActivePrefix))
	})

	It("When an updating device disconnects it should not retain an active stage", func() {
		version, err := harness.PrepareNextDeviceVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		config, err := newInlineConfigVersion(version)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())

		err = harness.UpdateDeviceWithRetries(deviceID, stageTestConfigUpdate(config, blockedSchedule))
		Expect(err).NotTo(HaveOccurred())
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("Status", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateReadyToUpdate)),
			))

		By("stopping the agent while its last reported condition remains active")
		Expect(harness.StopFlightCtlAgent()).To(Succeed())
		DeferCleanup(harness.StartFlightCtlAgent)
		Eventually(rollbackStageFromAPI, LONGTIMEOUT, TENSECPOLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUnknown),
				HaveField("DeviceSummary", v1beta1.DeviceSummaryStatusUnknown),
			))
		output, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(rollbackUnknownCell))
		Expect(output).NotTo(ContainSubstring(rollbackActivePrefix))
	})
})

// rollbackStageFromAPI reads the accepted status and condition from one API response.
func rollbackStageFromAPI(h *e2e.Harness, deviceID string) (rollbackStageObservation, error) {
	device, err := h.GetDevice(deviceID)
	if err != nil {
		return rollbackStageObservation{}, err
	}
	if device == nil || device.Status == nil {
		return rollbackStageObservation{}, fmt.Errorf("device %s has no status", deviceID)
	}
	status := device.Status
	observation := rollbackStageObservation{
		UpdatedStatus:      status.Updated.Status,
		DeviceSummary:      status.Summary.Status,
		ApplicationSummary: status.ApplicationsSummary.Status,
		ApplicationCount:   len(status.Applications),
		Image:              status.Os.Image,
	}
	if condition := v1beta1.FindStatusCondition(status.Conditions, v1beta1.ConditionTypeDeviceUpdating); condition != nil {
		observation.ConditionStatus = condition.Status
		observation.Reason = condition.Reason
		observation.Message = condition.Message
	}
	if status.Updated.Info != nil {
		observation.Info = *status.Updated.Info
	}
	if status.UpdateContext != nil {
		observation.Outcome = *status.UpdateContext
	}
	return observation, nil
}

// rollbackRebootApplicationSummaryMatches checks the server's reboot summary rule.
func rollbackRebootApplicationSummaryMatches(observation rollbackStageObservation) bool {
	if observation.ApplicationCount == 0 {
		return observation.ApplicationSummary == v1beta1.ApplicationsSummaryStatusNoApplications
	}
	return observation.ApplicationSummary == v1beta1.ApplicationsSummaryStatusDegraded
}

// rollbackMessageIncludesResult checks that the reported outcome is explained.
func rollbackMessageIncludesResult(observation rollbackStageObservation) bool {
	return strings.Contains(observation.Message, rollbackCompleted) && strings.Contains(observation.Info, rollbackCompleted)
}
