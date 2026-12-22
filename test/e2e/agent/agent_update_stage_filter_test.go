package agent_test

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	stageFilterTestIDPrefix = "test-id="
	stageFilterStaged       = "status.updateStage=Staged"
	stageFilterDownloading  = "status.updateStage=Downloading"
	stageFilterApplying     = "status.updateStage=Applying"
	stageFilterRebooting    = "status.updateStage=Rebooting"
	stageFilterRollingBack  = "status.updateStage=RollingBack"
	stageFilterCoarse       = "status.updated.status=Updating"
	stageFilterInvalid      = "status.updateStage=NotAStage"
)

var _ = Describe("Device update stage filtering with an agent", Label("agent-update", "slow"), func() {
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

	It("When a device is staged beyond the first page it should be returned by the server stage filter", func() {
		version, err := harness.PrepareNextDeviceVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		config, err := newInlineConfigVersion(version)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())

		sentinelName, err := stageFilterCreateSentinel(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(sentinelName).NotTo(BeEmpty())

		By("holding the real agent in ReadyToUpdate")
		Expect(harness.UpdateDeviceWithRetries(deviceID, stageTestConfigUpdate(config, blockedSchedule))).To(Succeed())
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

		By("checking that the server filters before applying the page limit")
		stagedIDs, _, err := stageFilterDeviceIDs(harness, selector, stageFilterStaged, 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(stagedIDs).To(ContainElement(deviceID))
		Expect(stagedIDs).NotTo(ContainElement(sentinelName))
		applyingIDs, _, err := stageFilterDeviceIDs(harness, selector, stageFilterApplying, 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(applyingIDs).NotTo(ContainElement(deviceID))
		coarseIDs, _, err := stageFilterDeviceIDs(harness, selector, stageFilterCoarse, 1, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(coarseIDs).To(ContainElement(deviceID))

		By("checking that a report without reboot direction is not called a forward or rollback stage")
		Expect(stageFilterReportAmbiguousReboot(harness, sentinelName)).To(Succeed())
		ambiguous, err := harness.GetDevice(sentinelName)
		Expect(err).NotTo(HaveOccurred())
		Expect(ambiguous.Status).NotTo(BeNil())
		Expect(ambiguous.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpdating))
		Expect(ambiguous.Status.SystemInfo.RebootDirectionSupported).To(BeNil())
		rebootingIDs, _, err := stageFilterDeviceIDs(harness, selector, stageFilterRebooting, 2, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(rebootingIDs).NotTo(ContainElement(sentinelName))
		rollbackIDs, _, err := stageFilterDeviceIDs(harness, selector, stageFilterRollingBack, 2, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(rollbackIDs).NotTo(ContainElement(sentinelName))
		coarseIDs, _, err = stageFilterDeviceIDs(harness, selector, stageFilterCoarse, 2, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(coarseIDs).To(ContainElement(sentinelName))

		invalid := stageFilterInvalid
		response, err := harness.Client.ListDevicesWithResponse(harness.Context, &v1beta1.ListDevicesParams{FieldSelector: &invalid})
		Expect(err).NotTo(HaveOccurred())
		Expect(response.StatusCode()).To(Equal(http.StatusBadRequest), string(response.Body))
	})

	It("When an agent reports Preparing it should match Downloading but not Applying", func() {
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Status).NotTo(BeNil())
		image, err := util.NewImageReferenceFromString(device.Status.Os.Image)
		Expect(err).NotTo(HaveOccurred())
		blockedSchedule, err := stageTestBlockedSchedule(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.UpdateDeviceWithRetries(deviceID, stageTestOSUpdate(image.WithTag(util.DeviceTags.V2).String(), blockedSchedule))).To(Succeed())

		By("observing the Preparing report and checking both selectors while it is active")
		Eventually(stageFilterPreparingMatches, LONGTIMEOUT, POLLING).WithArguments(harness, deviceID).Should(BeTrue())
	})
})

// stageFilterCreateSentinel places an unrelated device before the enrolled agent in name order.
func stageFilterCreateSentinel(h *e2e.Harness) (string, error) {
	if h == nil {
		return "", fmt.Errorf("stage filter harness is nil")
	}
	testID := h.GetTestIDFromContext()
	if testID == "" {
		return "", fmt.Errorf("stage filter test ID is empty")
	}
	labels, err := h.TestResourceLabels()
	if err != nil {
		return "", fmt.Errorf("get fixture labels: %w", err)
	}
	name := "0-" + strings.ToLower(testID)
	response, err := h.Client.CreateDeviceWithResponse(h.Context, v1beta1.Device{
		ApiVersion: v1beta1.DeviceAPIVersion,
		Kind:       v1beta1.DeviceKind,
		Metadata:   v1beta1.ObjectMeta{Name: &name, Labels: &labels},
		Spec:       &v1beta1.DeviceSpec{},
	})
	if err != nil {
		return "", fmt.Errorf("create first-page sentinel: %w", err)
	}
	if response == nil {
		return "", fmt.Errorf("create first-page sentinel: response is nil")
	}
	if response.StatusCode() != http.StatusCreated {
		return "", fmt.Errorf("create first-page sentinel: status %d body %q", response.StatusCode(), string(response.Body))
	}
	return name, nil
}

// stageFilterDeviceIDs reads one real API page and returns its device IDs and continuation token.
func stageFilterDeviceIDs(h *e2e.Harness, labelSelector, fieldSelector string, limit int32, continuation string) ([]string, string, error) {
	if h == nil {
		return nil, "", fmt.Errorf("stage filter harness is nil")
	}
	if labelSelector == "" {
		return nil, "", fmt.Errorf("stage filter label selector is empty")
	}
	if limit <= 0 {
		return nil, "", fmt.Errorf("stage filter limit %d must be positive", limit)
	}
	params := &v1beta1.ListDevicesParams{Limit: &limit}
	params.LabelSelector = &labelSelector
	if fieldSelector != "" {
		params.FieldSelector = &fieldSelector
	}
	if continuation != "" {
		params.Continue = &continuation
	}
	response, err := h.Client.ListDevicesWithResponse(h.Context, params)
	if err != nil {
		return nil, "", fmt.Errorf("list devices with label %q and field %q: %w", labelSelector, fieldSelector, err)
	}
	if response == nil {
		return nil, "", fmt.Errorf("list devices with label %q and field %q: response is nil", labelSelector, fieldSelector)
	}
	if response.StatusCode() != http.StatusOK || response.JSON200 == nil {
		return nil, "", fmt.Errorf("list devices with label %q and field %q: status %d body %q", labelSelector, fieldSelector, response.StatusCode(), string(response.Body))
	}
	ids := make([]string, 0, len(response.JSON200.Items))
	for _, device := range response.JSON200.Items {
		if device.Metadata.Name == nil || *device.Metadata.Name == "" {
			return nil, "", fmt.Errorf("list devices with label %q and field %q: device has no name", labelSelector, fieldSelector)
		}
		ids = append(ids, *device.Metadata.Name)
	}
	next := ""
	if response.JSON200.Metadata.Continue != nil {
		next = *response.JSON200.Metadata.Continue
	}
	return ids, next, nil
}

// stageFilterTestIDSelector returns the label selector for the current test.
func stageFilterTestIDSelector(h *e2e.Harness) (string, error) {
	if h == nil {
		return "", fmt.Errorf("stage filter harness is nil")
	}
	testID := h.GetTestIDFromContext()
	if testID == "" {
		return "", fmt.Errorf("stage filter test ID is empty")
	}
	return stageFilterTestIDPrefix + testID, nil
}

// stageFilterPreparingMatches requires the API report and selectors to agree on one live observation.
func stageFilterPreparingMatches(h *e2e.Harness, deviceID string) (bool, error) {
	observation, err := stageTestObserveUpdate(h, deviceID)
	if err != nil {
		return false, err
	}
	if observation.UpdatedStatus != v1beta1.DeviceUpdatedStatusUpdating || observation.ConditionStatus != v1beta1.ConditionStatusTrue || observation.Reason != string(v1beta1.UpdateStatePreparing) {
		return false, nil
	}
	selector, err := stageFilterTestIDSelector(h)
	if err != nil {
		return false, err
	}
	downloading, _, err := stageFilterDeviceIDs(h, selector, stageFilterDownloading, 1, "")
	if err != nil {
		return false, err
	}
	applying, _, err := stageFilterDeviceIDs(h, selector, stageFilterApplying, 1, "")
	if err != nil {
		return false, err
	}
	return len(downloading) == 1 && downloading[0] == deviceID && len(applying) == 0, nil
}

// stageFilterContainsDevice checks that the server stage selector returns the named device.
func stageFilterContainsDevice(h *e2e.Harness, deviceID, fieldSelector string) (bool, error) {
	if deviceID == "" {
		return false, fmt.Errorf("stage filter device ID is empty")
	}
	if fieldSelector == "" {
		return false, fmt.Errorf("stage filter field selector for device %s is empty", deviceID)
	}
	selector, err := stageFilterTestIDSelector(h)
	if err != nil {
		return false, err
	}
	ids, _, err := stageFilterDeviceIDs(h, selector, fieldSelector, 1, "")
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if id == deviceID {
			return true, nil
		}
	}
	return false, nil
}

// stageFilterReportAmbiguousReboot sends a status without the agent's direction capability.
func stageFilterReportAmbiguousReboot(h *e2e.Harness, deviceID string) error {
	if h == nil {
		return fmt.Errorf("stage filter harness is nil")
	}
	if deviceID == "" {
		return fmt.Errorf("ambiguous reboot fixture ID is empty")
	}
	device, err := h.GetDevice(deviceID)
	if err != nil {
		return fmt.Errorf("read ambiguous reboot fixture: %w", err)
	}
	if device == nil {
		return fmt.Errorf("ambiguous reboot fixture %s is missing", deviceID)
	}
	status := v1beta1.NewDeviceStatus()
	status.Conditions[0] = v1beta1.Condition{
		Type:               v1beta1.ConditionTypeDeviceUpdating,
		Status:             v1beta1.ConditionStatusTrue,
		Reason:             string(v1beta1.UpdateStateRebooting),
		Message:            "Device is rebooting",
		LastTransitionTime: time.Now().UTC(),
	}
	status.Updated.Status = v1beta1.DeviceUpdatedStatusUpdating
	status.Summary.Status = v1beta1.DeviceSummaryStatusRebooting
	device.Status = &status
	response, err := h.Client.ReplaceDeviceStatusWithResponse(h.Context, deviceID, *device)
	if err != nil {
		return fmt.Errorf("report ambiguous reboot: %w", err)
	}
	if response == nil {
		return fmt.Errorf("report ambiguous reboot: response is nil")
	}
	if response.StatusCode() != http.StatusOK {
		return fmt.Errorf("report ambiguous reboot: status %d body %q", response.StatusCode(), string(response.Body))
	}
	return nil
}
