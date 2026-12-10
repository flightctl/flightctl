package agent_test

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("VM Agent console and schedule compatibility", Label("agent-console-schedule-compatibility"), func() {
	var deviceID string

	BeforeEach(func() {
		harness := e2e.GetWorkerHarness()
		deviceID, _ = harness.EnrollAndWaitForOnlineStatus()
	})

	It("keeps a queued update waiting when the rendered policy snapshot is missing", Label("agent", "slow"), func() {
		harness := e2e.GetWorkerHarness()
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device).NotTo(BeNil())
		requireLegacyAgentFixture()
		harness.WaitForDeviceContents(deviceID, "the legacy fixture should omit one-time-window capability", func(device *v1beta1.Device) bool {
			return device != nil && device.Status != nil && device.Status.SystemInfo.OneTimeWindowsEligible == nil
		}, TIMEOUT)

		admittedVersion, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		timeZone := v1beta1.TimeZone("UTC")
		oldSchedule := &v1beta1.UpdateSchedule{
			At:                 "* * * * *",
			TimeZone:           &timeZone,
			StartGraceDuration: v1beta1.Duration("1m"),
		}
		nextAdmittedVersion := admittedVersion + 1
		oldConfig, err := newInlineConfigVersion(nextAdmittedVersion)
		Expect(err).NotTo(HaveOccurred())

		By("admitting a recurring maintenance schedule")
		err = harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			device.Spec.Config = &[]v1beta1.ConfigProviderSpec{oldConfig}
			device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
				DownloadSchedule: oldSchedule,
				UpdateSchedule:   oldSchedule,
			}
		})
		Expect(err).NotTo(HaveOccurred())

		admittedVersion = nextAdmittedVersion
		err = harness.WaitForDeviceNewRenderedVersion(deviceID, admittedVersion)
		Expect(err).NotTo(HaveOccurred())

		By("removing the rendered policy snapshot to represent a pre-upgrade device")
		err = clearRenderedUpdatePolicy(harness, deviceID)
		Expect(err).NotTo(HaveOccurred())

		window := v1beta1.OneTimeWindow{
			Date:               time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"),
			StartTime:          "00:00",
			StartGraceDuration: v1beta1.Duration("1h"),
		}
		queuedPolicy := &v1beta1.DeviceUpdatePolicySpec{
			DownloadSchedule: &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			},
			UpdateSchedule: &v1beta1.UpdateSchedule{
				TimeZone:       &timeZone,
				OneTimeWindows: &[]v1beta1.OneTimeWindow{window},
			},
		}

		By("queuing an update that the legacy agent cannot consume")
		err = harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			device.Spec.UpdatePolicy = queuedPolicy
		})
		Expect(err).NotTo(HaveOccurred())

		harness.WaitForDeviceContents(deviceID, "device should be blocked by the missing one-time-window capability", func(device *v1beta1.Device) bool {
			if device == nil || device.Status == nil {
				return false
			}
			condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
			return condition != nil &&
				condition.Status == v1beta1.ConditionStatusFalse &&
				condition.Reason == "UnsupportedCapabilities" &&
				strings.Contains(condition.Message, "one-time maintenance windows")
		}, TIMEOUT)

		By("opening the console while the update is queued")
		console := harness.NewConsoleSession(deviceID)
		DeferCleanup(console.Close)
		console.MustSend("printf 'console-compatibility-%s\\n' ok")
		console.MustExpect("console-compatibility-ok")

		By("ensuring the queued update remains behind the admitted maintenance schedule")
		harness.EnsureDeviceContents(deviceID, "rendered version should remain unchanged while the update waits", func(device *v1beta1.Device) bool {
			if device == nil || device.Status == nil {
				return false
			}
			condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
			return device.Status.Config.RenderedVersion == strconv.Itoa(admittedVersion) &&
				condition != nil &&
				condition.Status == v1beta1.ConditionStatusFalse &&
				condition.Reason == "UnsupportedCapabilities"
		}, "45s")
	})
})

func clearRenderedUpdatePolicy(harness *e2e.Harness, deviceID string) error {
	orgID, err := harness.GetOrganizationID()
	if err != nil {
		return fmt.Errorf("get organization ID: %w", err)
	}

	// Clear only the rendered snapshot so the test can model an upgraded device
	// without changing its desired spec through the API.
	query := "WITH updated AS (" +
		"UPDATE devices SET rendered_update_policy = NULL WHERE org_id = $1" +
		" AND name = $2" +
		" RETURNING name) SELECT name FROM updated"
	result, err := infra.QueryDBWithParams(setup.GetDefaultProviders(), query, orgID, deviceID)
	if err != nil {
		return fmt.Errorf("clear rendered update policy for %s: %w", deviceID, err)
	}
	if strings.TrimSpace(result) != deviceID {
		return fmt.Errorf("clear rendered update policy for %s returned %q", deviceID, result)
	}
	return nil
}

func requireLegacyAgentFixture() {
	if strings.TrimSpace(os.Getenv("E2E_LEGACY_AGENT_BASE_DISK")) == "" {
		Skip("requires E2E_LEGACY_AGENT_BASE_DISK pointing to an agent image without one-time-window capability")
	}
}
