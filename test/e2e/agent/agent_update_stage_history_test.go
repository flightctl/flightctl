package agent_test

import (
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	stageHistoryTransition = "Downloading -> Staged"
	stageHistoryFailure    = "Requested update failed; rollback completed"
	stageHistorySelector   = "involvedObject.name=%s,reason=%s"
)

var _ = Describe("Agent update stage history", Label("agent-update", "slow"), func() {
	var (
		harness  *e2e.Harness
		deviceID string
	)

	BeforeEach(func() {
		harness = e2e.GetWorkerHarness()
		var err error
		deviceID, err = stageTestEnrollDevice(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceID).NotTo(BeEmpty())
	})

	It("When the agent reaches Staged the current stage and accepted transition should both be visible", func() {
		sentinelName, err := stageFilterCreateSentinel(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(sentinelName).NotTo(BeEmpty())

		version, err := harness.PrepareNextDeviceVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		config, err := newInlineConfigVersion(version)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.UpdateDeviceWithRetries(deviceID, stageTestConfigUpdate(config, blockedSchedule))).To(Succeed())

		By("observing the accepted current stage from the device API")
		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusUpdating),
				HaveField("Reason", string(v1beta1.UpdateStateReadyToUpdate)),
				HaveField("ConditionStatus", v1beta1.ConditionStatusTrue),
			))
		selector, err := stageFilterTestIDSelector(harness)
		Expect(err).NotTo(HaveOccurred())
		firstPage, next, err := stageFilterDeviceIDs(harness, selector, "", 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(firstPage).To(Equal([]string{sentinelName}))
		Expect(next).NotTo(BeEmpty())
		ids, _, err := stageFilterDeviceIDs(harness, selector, stageFilterStaged, 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ids).To(ContainElement(deviceID))
		cliDevice, err := harness.RunGetDevices(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cliDevice).To(ContainSubstring(deviceID))
		Expect(cliDevice).To(ContainSubstring(stageTestStagedCLI))

		By("finding the earlier stage and its timestamp in retained event history")
		Eventually(stageHistoryFindEvent, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID, v1beta1.EventReasonDeviceContentUpdating, stageHistoryTransition).ShouldNot(BeNil())
		transition, err := stageHistoryFindEvent(harness, deviceID, v1beta1.EventReasonDeviceContentUpdating, stageHistoryTransition)
		Expect(err).NotTo(HaveOccurred())
		Expect(transition).NotTo(BeNil())
		Expect(transition.Message).To(ContainSubstring(stageHistoryTransition))
		Expect(transition.Metadata.CreationTimestamp).NotTo(BeNil())
		Expect(transition.Metadata.CreationTimestamp.IsZero()).To(BeFalse())
		cliEvents, err := stageHistoryGetDeviceEvents(harness, deviceID, v1beta1.EventReasonDeviceContentUpdating)
		Expect(err).NotTo(HaveOccurred())
		Expect(cliEvents).To(ContainSubstring(deviceID))
		Expect(cliEvents).To(ContainSubstring(stageHistoryTransition))

		current, err := stageTestObserveUpdate(harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Reason).To(Equal(string(v1beta1.UpdateStateReadyToUpdate)))
		Expect(current.Reason).NotTo(Equal(string(v1beta1.UpdateStatePreparing)))
	})

	It("When an update fails the outcome event should remain after the active stage ends", func() {
		condition, err := applyBadImageAndWaitForError(harness, deviceID, ShortAppName, NonExistentImage, LONGTIMEOUT)
		Expect(err).NotTo(HaveOccurred())
		Expect(condition).NotTo(BeNil())
		Expect(condition.Message).NotTo(BeEmpty())

		Eventually(stageTestObserveUpdate, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(
			SatisfyAll(
				HaveField("UpdatedStatus", v1beta1.DeviceUpdatedStatusOutOfDate),
				HaveField("ConditionStatus", v1beta1.ConditionStatusFalse),
				HaveField("Reason", string(v1beta1.UpdateStateError)),
			))
		terminal, err := stageTestObserveUpdate(harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(terminal.Info).To(ContainSubstring(condition.Message))
		selector, err := stageFilterTestIDSelector(harness)
		Expect(err).NotTo(HaveOccurred())
		ids, _, err := stageFilterDeviceIDs(harness, selector, stageFilterDownloading, 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ids).NotTo(ContainElement(deviceID))

		Eventually(stageHistoryFindEvent, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID, v1beta1.EventReasonDeviceUpdateFailed, stageHistoryFailure).ShouldNot(BeNil())
		outcome, err := stageHistoryFindEvent(harness, deviceID, v1beta1.EventReasonDeviceUpdateFailed, stageHistoryFailure)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).NotTo(BeNil())
		Expect(outcome.Message).To(ContainSubstring(condition.Message))
		Expect(outcome.Metadata.CreationTimestamp).NotTo(BeNil())
		Expect(outcome.Metadata.CreationTimestamp.IsZero()).To(BeFalse())
		cliEvents, err := stageHistoryGetDeviceEvents(harness, deviceID, v1beta1.EventReasonDeviceUpdateFailed)
		Expect(err).NotTo(HaveOccurred())
		Expect(cliEvents).To(ContainSubstring(deviceID))
		Expect(cliEvents).To(ContainSubstring(stageHistoryFailure))
	})
})

// stageHistoryFindEvent finds a persisted device event with its operator-facing message.
func stageHistoryFindEvent(h *e2e.Harness, deviceID string, reason v1beta1.EventReason, message string) (*v1beta1.Event, error) {
	if h == nil {
		return nil, fmt.Errorf("stage history harness is nil")
	}
	if deviceID == "" {
		return nil, fmt.Errorf("stage history device ID is empty")
	}
	if reason == "" {
		return nil, fmt.Errorf("stage history event reason for device %s is empty", deviceID)
	}
	if message == "" {
		return nil, fmt.Errorf("stage history event message for device %s is empty", deviceID)
	}
	events, err := h.GetDeviceEvents(deviceID, &reason)
	if err != nil {
		return nil, fmt.Errorf("read update events for %s: %w", deviceID, err)
	}
	for i := range events {
		if events[i].Reason == reason && strings.Contains(events[i].Message, message) {
			return &events[i], nil
		}
	}
	return nil, nil
}

// stageHistoryGetDeviceEvents runs the event CLI with a device-and-reason selector.
func stageHistoryGetDeviceEvents(h *e2e.Harness, deviceID string, reason v1beta1.EventReason) (string, error) {
	if h == nil {
		return "", fmt.Errorf("stage history harness is nil")
	}
	if deviceID == "" {
		return "", fmt.Errorf("stage history device ID is empty")
	}
	if reason == "" {
		return "", fmt.Errorf("stage history event reason for device %s is empty", deviceID)
	}
	selector := fmt.Sprintf(stageHistorySelector, deviceID, reason)
	return h.RunGetEvents("--field-selector", selector)
}
