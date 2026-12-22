package agent_test

import (
	"fmt"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	stageTestOpenSchedule = "* * * * *"
	stageTestGracePeriod  = v1beta1.Duration("1m")
	stageTestStagedCLI    = "Updating (Staged)"
)

type updateStageObservation struct {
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
	DirectionSupported bool
}

var _ = Describe("Device update stages on a real agent", Label("agent-update", "slow"), func() {
	var (
		harness  *e2e.Harness
		deviceID string
	)

	BeforeEach(func() {
		harness = e2e.GetWorkerHarness()
		var err error
		deviceID, err = stageTestEnrollDevice(harness)
		Expect(err).NotTo(HaveOccurred())
	})

	It("When an OS update waits for policy it should expose the same stage through the API and CLI", func() {
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Status).NotTo(BeNil())

		image, err := util.NewImageReferenceFromString(device.Status.Os.Image)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())
		targetImage := image.WithTag(util.DeviceTags.V2).String()

		By("starting an OS image update with downloads allowed and application blocked")
		err = harness.UpdateDeviceWithRetries(deviceID, stageTestOSUpdate(targetImage, blockedSchedule))
		Expect(err).NotTo(HaveOccurred())

		By("observing preparation as Downloading while the coarse status remains Updating")
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStatePreparing)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
			))

		By("checking that completed preparation waits in Staged rather than Applying")
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateReadyToUpdate)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
			))
		output, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(stageTestStagedCLI))

		By("allowing application and observing the next two reported stages")
		err = harness.UpdateDeviceWithRetries(deviceID, stageTestReleaseUpdatePolicy)
		Expect(err).NotTo(HaveOccurred())
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateApplyingUpdate)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
			))
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateRebooting)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
				HaveField("DirectionSupported", true),
			))
		Eventually(stageFilterContainsDevice, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID, stageFilterRebooting).Should(BeTrue())

		By("confirming that the completed update has no active stage")
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpToDate))
		completed, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed.Status.Os.Image).To(Equal(targetImage))
		output, err = harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(string(v1beta1.DeviceUpdatedStatusUpToDate)))
		Expect(output).NotTo(ContainSubstring("UpToDate ("))
	})

	It("When a configuration update waits for policy it should use the same Staged mapping", func() {
		version, err := harness.PrepareNextDeviceVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		config, err := newInlineConfigVersion(version)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())

		By("submitting a configuration update that cannot apply yet")
		err = harness.UpdateDeviceWithRetries(deviceID, stageTestConfigUpdate(config, blockedSchedule))
		Expect(err).NotTo(HaveOccurred())
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateReadyToUpdate)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
			))
		output, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring(deviceID))
		Expect(output).To(ContainSubstring(stageTestStagedCLI))

		By("letting the configuration apply and checking that no active stage remains")
		err = harness.UpdateDeviceWithRetries(deviceID, stageTestReleaseUpdatePolicy)
		Expect(err).NotTo(HaveOccurred())
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpToDate))
	})
})

// stageTestEnrollDevice enrolls a device and returns a non-empty online device ID.
func stageTestEnrollDevice(h *e2e.Harness) (string, error) {
	if h == nil {
		return "", fmt.Errorf("stage test harness is nil")
	}
	deviceID, device := h.EnrollAndWaitForOnlineStatus()
	if deviceID == "" {
		return "", fmt.Errorf("stage test enrolled device ID is empty")
	}
	if device == nil || device.Status == nil {
		return deviceID, fmt.Errorf("stage test device %s has no status", deviceID)
	}
	if device.Status.Summary.Status != v1beta1.DeviceSummaryStatusOnline {
		return deviceID, fmt.Errorf("stage test device %s is not online, got status %q", deviceID, device.Status.Summary.Status)
	}
	return deviceID, nil
}

// stageTestBlockedSchedule returns a cron window that has already passed on the device.
func stageTestBlockedSchedule(h *e2e.Harness) (v1beta1.CronExpression, error) {
	if h == nil || h.VM == nil {
		return "", fmt.Errorf("stage test device VM is not initialized")
	}
	now, err := readDeviceClockLocal(h)
	if err != nil {
		return "", fmt.Errorf("read local device clock for blocked schedule: %w", err)
	}
	yesterday := now.AddDate(0, 0, -1)
	return fmt.Sprintf("0 0 %d %d *", yesterday.Day(), yesterday.Month()), nil
}

// stageTestOSUpdate sets an OS image target and schedules download before application.
func stageTestOSUpdate(image string, updateAt v1beta1.CronExpression) func(*v1beta1.Device) {
	return func(device *v1beta1.Device) {
		device.Spec.Os = &v1beta1.DeviceOsSpec{Image: image}
		device.Spec.UpdatePolicy = stageTestPolicy(updateAt)
	}
}

// stageTestConfigUpdate sets an inline configuration and delays its application.
func stageTestConfigUpdate(config v1beta1.ConfigProviderSpec, updateAt v1beta1.CronExpression) func(*v1beta1.Device) {
	return func(device *v1beta1.Device) {
		device.Spec.Config = &[]v1beta1.ConfigProviderSpec{config}
		device.Spec.UpdatePolicy = stageTestPolicy(updateAt)
	}
}

// stageTestPolicy permits download while deferring application until updateAt.
func stageTestPolicy(updateAt v1beta1.CronExpression) *v1beta1.DeviceUpdatePolicySpec {
	return &v1beta1.DeviceUpdatePolicySpec{
		DownloadSchedule: &v1beta1.UpdateSchedule{At: stageTestOpenSchedule, StartGraceDuration: stageTestGracePeriod},
		UpdateSchedule:   &v1beta1.UpdateSchedule{At: updateAt, StartGraceDuration: stageTestGracePeriod},
	}
}

// stageTestReleaseUpdatePolicy allows the staged update to apply at the next minute.
func stageTestReleaseUpdatePolicy(device *v1beta1.Device) {
	device.Spec.UpdatePolicy = stageTestPolicy(stageTestOpenSchedule)
}

// stageTestObserveUpdate reads the existing API fields from one device snapshot.
func stageTestObserveUpdate(h *e2e.Harness, deviceID string) (updateStageObservation, error) {
	if h == nil {
		return updateStageObservation{}, fmt.Errorf("stage test harness is nil")
	}
	if deviceID == "" {
		return updateStageObservation{}, fmt.Errorf("stage test device ID is empty")
	}
	device, err := h.GetDevice(deviceID)
	if err != nil {
		return updateStageObservation{}, err
	}
	if device == nil || device.Status == nil {
		return updateStageObservation{}, fmt.Errorf("device %s has no status", deviceID)
	}
	status := device.Status
	observation := updateStageObservation{
		UpdatedStatus:      status.Updated.Status,
		DeviceSummary:      status.Summary.Status,
		ApplicationSummary: status.ApplicationsSummary.Status,
		ApplicationCount:   len(status.Applications),
		Image:              status.Os.Image,
	}
	if condition := v1beta1.FindStatusCondition(status.Conditions, v1beta1.ConditionTypeDeviceUpdating); condition != nil {
		observation.Reason = condition.Reason
		observation.ConditionStatus = condition.Status
		observation.Message = condition.Message
	}
	if status.Updated.Info != nil {
		observation.Info = *status.Updated.Info
	}
	if status.UpdateContext != nil {
		observation.Outcome = *status.UpdateContext
	}
	if capability := device.Status.SystemInfo.RebootDirectionSupported; capability != nil {
		observation.DirectionSupported = *capability
	}
	return observation, nil
}
