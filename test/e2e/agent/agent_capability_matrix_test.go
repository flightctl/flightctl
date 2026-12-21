package agent_test

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	capabilityMatrixFleetLabel = "one-time-windows-capability-matrix"
	capabilityMatrixVMBase     = 2000
)

var _ = Describe("One-time maintenance window capability compatibility", Label("agent-one-time-window-capabilities"), func() {
	It("When a fleet contains every reported capability state it should render one-time schedules only for eligible devices", Label("agent", "slow"), func() {
		harness := e2e.GetWorkerHarness()
		fleetName := "ot-cap-matrix-" + harness.GetTestIDFromContext()

		By("enrolling the supported device on the worker VM")
		supportedDeviceID, _ := harness.EnrollAndWaitForOnlineStatus(map[string]string{
			capabilityMatrixFleetLabel: fleetName,
		})

		extraHarnesses := make([]*e2e.Harness, 0, 2)
		fixtureDeviceIDs := make(map[string]string, 2)
		unsupportedRenderedVersions := make(map[string]int, 2)
		DeferCleanup(func() {
			for _, extraHarness := range extraHarnesses {
				Expect(extraHarness.CleanUpAllTestResources()).To(Succeed())
			}
		})

		By("enrolling additional devices for false and missing capability fixtures")
		for index, fixtureName := range []string{"false", "missing"} {
			extraHarness, err := e2e.NewTestHarnessWithFreshVMFromPool(e2e.GetWorkerContext(), capabilityMatrixVMBase+index)
			Expect(err).NotTo(HaveOccurred())
			extraHarness.SetTestContext(harness.GetTestContext())

			deviceID, _ := extraHarness.EnrollAndWaitForOnlineStatus(map[string]string{
				capabilityMatrixFleetLabel: fleetName,
			})

			// Capture the baseline rendered version while the agent is still running.
			// The fixture agents are stopped below so their explicitly injected
			// capability states are not overwritten by a later status report.
			renderedVersion, err := extraHarness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			unsupportedRenderedVersions[fixtureName] = renderedVersion

			Expect(extraHarness.StopFlightCtlAgent()).To(Succeed())
			extraHarnesses = append(extraHarnesses, extraHarness)
			fixtureDeviceIDs[fixtureName] = deviceID
		}

		By("installing explicit capability fixtures through the device status API")
		setDeviceCapability(harness, supportedDeviceID, boolPtr(true))
		setDeviceCapability(harness, fixtureDeviceIDs["false"], boolPtr(false))
		setDeviceCapability(harness, fixtureDeviceIDs["missing"], nil)

		timeZone := v1beta1.TimeZone("UTC")
		window, err := oneTimeWindowAt(time.Now().UTC().AddDate(0, 0, 1), "1h", nil)
		Expect(err).NotTo(HaveOccurred())
		oneTimePolicy := &v1beta1.DeviceUpdatePolicySpec{
			DownloadSchedule: &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			},
			UpdateSchedule: &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			},
		}
		fleetSelector := v1beta1.LabelSelector{MatchLabels: &map[string]string{
			capabilityMatrixFleetLabel: fleetName,
		}}

		By("applying a fleet policy containing one-time windows")
		Expect(harness.CreateOrUpdateTestFleet(fleetName, fleetSelector, v1beta1.DeviceSpec{
			UpdatePolicy: oneTimePolicy,
		})).To(Succeed())

		By("allowing only the supported device to consume one-time windows")
		assertOneTimeWindowCompatibility(harness, supportedDeviceID, true, window, 0)
		for _, fixtureName := range []string{"false", "missing"} {
			assertOneTimeWindowCompatibility(harness, fixtureDeviceIDs[fixtureName], false, window, unsupportedRenderedVersions[fixtureName])
		}

		recurringAt := v1beta1.CronExpression("0 3 * * 1")
		recurringGrace := v1beta1.Duration("1h")
		combinedPolicy := &v1beta1.DeviceUpdatePolicySpec{
			DownloadSchedule: &v1beta1.UpdateSchedule{
				At:                 recurringAt,
				StartGraceDuration: recurringGrace,
				TimeZone:           &timeZone,
				OneTimeWindows:     &[]v1beta1.OneTimeWindow{window},
			},
			UpdateSchedule: &v1beta1.UpdateSchedule{
				At:                 recurringAt,
				StartGraceDuration: recurringGrace,
				TimeZone:           &timeZone,
				OneTimeWindows:     &[]v1beta1.OneTimeWindow{window},
			},
		}

		By("combining recurring and one-time windows in the same fleet policy")
		Expect(harness.CreateOrUpdateTestFleet(fleetName, fleetSelector, v1beta1.DeviceSpec{
			UpdatePolicy: combinedPolicy,
		})).To(Succeed())
		assertOneTimeWindowCompatibility(harness, supportedDeviceID, true, window, 0)
		for _, fixtureName := range []string{"false", "missing"} {
			assertOneTimeWindowCompatibility(harness, fixtureDeviceIDs[fixtureName], false, window, unsupportedRenderedVersions[fixtureName])
		}
		assertCombinedFleetRendering(harness, supportedDeviceID, recurringAt, recurringGrace, window)
		assertPartiallyBlockedFleetStatus(harness, fleetName)

		By("removing one-time windows from the fleet policy")
		recurringPolicy := &v1beta1.DeviceUpdatePolicySpec{
			DownloadSchedule: &v1beta1.UpdateSchedule{TimeZone: &timeZone, At: recurringAt, StartGraceDuration: recurringGrace},
			UpdateSchedule:   &v1beta1.UpdateSchedule{TimeZone: &timeZone, At: recurringAt, StartGraceDuration: recurringGrace},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, fleetSelector, v1beta1.DeviceSpec{
			UpdatePolicy: recurringPolicy,
		})).To(Succeed())

		By("ensuring the recurring-only policy is rendered for every capability state")
		allDeviceIDs := []string{supportedDeviceID, fixtureDeviceIDs["false"], fixtureDeviceIDs["missing"]}
		for _, deviceID := range allDeviceIDs {
			harness.WaitForDeviceContents(deviceID, "recurring-only policy should clear capability blocking", func(device *v1beta1.Device) bool {
				if device == nil || device.Status == nil {
					return false
				}
				condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
				return condition == nil || condition.Status != v1beta1.ConditionStatusFalse
			}, TIMEOUT)

			rendered := waitForRenderedDevice(harness, deviceID, func(rendered *v1beta1.Device) bool {
				return recurringOnlyPolicyMatches(rendered, recurringAt, recurringGrace)
			})
			Expect(rendered.Spec).NotTo(BeNil())
			Expect(rendered.Spec.UpdatePolicy).NotTo(BeNil())
			Expect(rendered.Spec.UpdatePolicy.DownloadSchedule).NotTo(BeNil())
			Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.At).To(Equal(recurringAt))
			Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.StartGraceDuration).To(Equal(recurringGrace))
			Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).To(BeNil())
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule).NotTo(BeNil())
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.At).To(Equal(recurringAt))
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.StartGraceDuration).To(Equal(recurringGrace))
			Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).To(BeNil())
		}
	})
})

func setDeviceCapability(harness *e2e.Harness, deviceID string, eligible *bool) {
	device, err := harness.GetDevice(deviceID)
	Expect(err).NotTo(HaveOccurred())
	Expect(device.Status).NotTo(BeNil())
	device.Status.SystemInfo.OneTimeWindowsEligible = eligible

	response, err := harness.Client.ReplaceDeviceStatusWithResponse(harness.Context, deviceID, *device)
	Expect(err).NotTo(HaveOccurred())
	Expect(response.StatusCode()).To(Equal(http.StatusOK), string(response.Body))
}

func assertOneTimeWindowCompatibility(harness *e2e.Harness, deviceID string, supported bool, expectedWindow v1beta1.OneTimeWindow, expectedRenderedVersion int) {
	harness.WaitForDeviceContents(deviceID, "one-time-window compatibility condition", func(device *v1beta1.Device) bool {
		if device == nil || device.Status == nil {
			return false
		}
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
		if supported {
			return condition == nil || condition.Status != v1beta1.ConditionStatusFalse
		}
		return condition != nil &&
			condition.Status == v1beta1.ConditionStatusFalse &&
			condition.Reason == "UnsupportedCapabilities" &&
			strings.Contains(condition.Message, "one-time maintenance windows")
	}, TIMEOUT)

	if supported {
		rendered := waitForRenderedDevice(harness, deviceID, func(rendered *v1beta1.Device) bool {
			return oneTimePolicyMatches(rendered, expectedWindow)
		})
		Expect(rendered.Spec).NotTo(BeNil())
		Expect(rendered.Spec.UpdatePolicy).NotTo(BeNil())
		Expect(rendered.Spec.UpdatePolicy.DownloadSchedule).NotTo(BeNil())
		Expect(*rendered.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).To(ConsistOf(expectedWindow))
		return
	}

	desired, err := harness.GetDevice(deviceID)
	Expect(err).NotTo(HaveOccurred())
	Expect(desired.Spec.UpdatePolicy).NotTo(BeNil())
	Expect(desired.Spec.UpdatePolicy.DownloadSchedule).NotTo(BeNil())
	Expect(desired.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).NotTo(BeNil())
	Expect(*desired.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).To(ConsistOf(expectedWindow))
	Expect(desired.Spec.UpdatePolicy.UpdateSchedule).NotTo(BeNil())
	Expect(desired.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).NotTo(BeNil())
	Expect(*desired.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).To(ConsistOf(expectedWindow))
	harness.WaitForDeviceContents(deviceID, "unsupported device should retain its current rendered version", func(device *v1beta1.Device) bool {
		if device == nil || device.Status == nil {
			return false
		}
		renderedVersion, err := e2e.GetRenderedVersion(device)
		return err == nil && renderedVersion == expectedRenderedVersion
	}, TIMEOUT)

	var lastErr error
	Eventually(func() bool {
		response, err := harness.Client.GetRenderedDeviceWithResponse(harness.Context, deviceID, nil)
		if err != nil {
			lastErr = err
			return false
		}
		if response == nil {
			lastErr = fmt.Errorf("rendered device response is nil")
			return false
		}
		if response.StatusCode() != http.StatusNoContent {
			lastErr = fmt.Errorf("expected HTTP %d, got HTTP %d", http.StatusNoContent, response.StatusCode())
			return false
		}
		return true
	}, TIMEOUT, POLLING).Should(BeTrue(), "rendered device %s should be withheld: %v", deviceID, lastErr)
}

func assertCombinedFleetRendering(harness *e2e.Harness, supportedDeviceID string, recurringAt v1beta1.CronExpression, recurringGrace v1beta1.Duration, expectedWindow v1beta1.OneTimeWindow) {
	rendered := waitForRenderedDevice(harness, supportedDeviceID, func(rendered *v1beta1.Device) bool {
		return combinedPolicyMatches(rendered, recurringAt, recurringGrace, expectedWindow)
	})
	Expect(rendered.Spec).NotTo(BeNil())
	Expect(rendered.Spec.UpdatePolicy).NotTo(BeNil())
	Expect(rendered.Spec.UpdatePolicy.DownloadSchedule).NotTo(BeNil())
	Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.At).To(Equal(recurringAt))
	Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.StartGraceDuration).To(Equal(recurringGrace))
	Expect(rendered.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows).NotTo(BeNil())
	Expect(rendered.Spec.UpdatePolicy.UpdateSchedule).NotTo(BeNil())
	Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.At).To(Equal(recurringAt))
	Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.StartGraceDuration).To(Equal(recurringGrace))
	Expect(rendered.Spec.UpdatePolicy.UpdateSchedule.OneTimeWindows).NotTo(BeNil())
}

func assertPartiallyBlockedFleetStatus(harness *e2e.Harness, fleetName string) {
	addDevicesSummary := true
	params := &v1beta1.GetFleetParams{AddDevicesSummary: &addDevicesSummary}
	var lastErr error
	Eventually(func() bool {
		response, err := harness.Client.GetFleetWithResponse(harness.Context, fleetName, params)
		if err != nil {
			lastErr = err
			return false
		}
		if response == nil {
			lastErr = fmt.Errorf("fleet response is nil")
			return false
		}
		if response.JSON200 == nil || response.JSON200.Status == nil || response.JSON200.Status.DevicesSummary == nil {
			lastErr = fmt.Errorf("fleet response does not contain a device summary")
			return false
		}
		summary := response.JSON200.Status.DevicesSummary
		return summary.Total == 3 && summary.UpdateStatus[string(v1beta1.DeviceUpdatedStatusOutOfDate)] >= 2
	}, TIMEOUT, POLLING).Should(BeTrue(), "fleet aggregate status should report the incompatible devices as out of date: %v", lastErr)
}

func waitForRenderedDevice(harness *e2e.Harness, deviceID string, matches func(*v1beta1.Device) bool) *v1beta1.Device {
	var rendered *v1beta1.Device
	var lastErr error
	Eventually(func() bool {
		response, err := harness.Client.GetRenderedDeviceWithResponse(harness.Context, deviceID, nil)
		if err != nil {
			lastErr = err
			return false
		}
		if response == nil {
			lastErr = fmt.Errorf("rendered device response is nil")
			return false
		}
		if response.JSON200 == nil {
			lastErr = fmt.Errorf("expected HTTP 200, got HTTP %d", response.StatusCode())
			return false
		}
		if !matches(response.JSON200) {
			lastErr = fmt.Errorf("rendered policy does not match the expected state")
			return false
		}
		rendered = response.JSON200
		return true
	}, TIMEOUT, POLLING).Should(BeTrue(), "rendered device %s should match the expected policy: %v", deviceID, lastErr)
	return rendered
}

func oneTimePolicyMatches(device *v1beta1.Device, expectedWindow v1beta1.OneTimeWindow) bool {
	if device == nil || device.Spec == nil || device.Spec.UpdatePolicy == nil {
		return false
	}
	policy := device.Spec.UpdatePolicy
	return oneTimeScheduleMatches(policy.DownloadSchedule, expectedWindow) &&
		oneTimeScheduleMatches(policy.UpdateSchedule, expectedWindow)
}

func combinedPolicyMatches(device *v1beta1.Device, recurringAt v1beta1.CronExpression, recurringGrace v1beta1.Duration, expectedWindow v1beta1.OneTimeWindow) bool {
	if device == nil || device.Spec == nil || device.Spec.UpdatePolicy == nil {
		return false
	}
	policy := device.Spec.UpdatePolicy
	return recurringScheduleMatches(policy.DownloadSchedule, recurringAt, recurringGrace, &expectedWindow) &&
		recurringScheduleMatches(policy.UpdateSchedule, recurringAt, recurringGrace, &expectedWindow)
}

func recurringOnlyPolicyMatches(device *v1beta1.Device, recurringAt v1beta1.CronExpression, recurringGrace v1beta1.Duration) bool {
	if device == nil || device.Spec == nil || device.Spec.UpdatePolicy == nil {
		return false
	}
	policy := device.Spec.UpdatePolicy
	return recurringScheduleMatches(policy.DownloadSchedule, recurringAt, recurringGrace, nil) &&
		recurringScheduleMatches(policy.UpdateSchedule, recurringAt, recurringGrace, nil)
}

func oneTimeScheduleMatches(schedule *v1beta1.UpdateSchedule, expectedWindow v1beta1.OneTimeWindow) bool {
	if schedule == nil || schedule.OneTimeWindows == nil || len(*schedule.OneTimeWindows) != 1 {
		return false
	}
	return oneTimeWindowMatches((*schedule.OneTimeWindows)[0], expectedWindow)
}

func recurringScheduleMatches(schedule *v1beta1.UpdateSchedule, recurringAt v1beta1.CronExpression, recurringGrace v1beta1.Duration, expectedWindow *v1beta1.OneTimeWindow) bool {
	if schedule == nil || schedule.At != recurringAt || schedule.StartGraceDuration != recurringGrace {
		return false
	}
	if expectedWindow == nil {
		return schedule.OneTimeWindows == nil
	}
	return oneTimeScheduleMatches(schedule, *expectedWindow)
}

func oneTimeWindowMatches(actual, expected v1beta1.OneTimeWindow) bool {
	if actual.Date != expected.Date || actual.StartTime != expected.StartTime || actual.StartGraceDuration != expected.StartGraceDuration {
		return false
	}
	if actual.TimeZone == nil || expected.TimeZone == nil {
		return actual.TimeZone == nil && expected.TimeZone == nil
	}
	return *actual.TimeZone == *expected.TimeZone
}

func boolPtr(value bool) *bool {
	return &value
}
