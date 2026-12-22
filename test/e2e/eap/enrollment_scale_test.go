package eap

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	defaultScaleCount = 10
	scaleTimeout      = 10 * time.Minute
)

var _ = Describe("Enrollment auto-approval policy at scale", Label("eap", "slow", "enrollment-policy"), func() {
	It("onboards simulated devices without individual approval and blocks beyond the policy limit", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()
		count := scaleCount()

		By("creating a per-test enrollment credential")
		credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())

		By("creating a finite policy for the simulated fleet")
		policyName := fmt.Sprintf("scale-%s", testID)
		_, err = createPolicy(harness, policyName, credentialName, policyOptions{
			enabled:       true,
			approvalLimit: int32Pointer(int32(count)),
			deviceLabels:  map[string]string{"scale": "eap"},
		})
		Expect(err).NotTo(HaveOccurred())

		fleetName := fmt.Sprintf("scale-fleet-%s", testID)
		By("creating a fleet that selects the policy-controlled labels")
		Expect(harness.CreateFleetWithSelector(fleetName, map[string]string{"scale": "eap", testIDLabel: testID})).To(Succeed())
		DeferCleanup(deleteFleetIgnoreNotFound, harness, fleetName)

		By("starting the simulated fleet without individual approval calls")
		simulator, err := harness.StartLabeledSimulatorWithOptions(harness.Context, testID, "eap-scale", 0, count, e2e.StartLabeledSimulatorOptions{
			SkipAutoApprove: true,
			ConfigPath:      configPath,
		})
		Expect(err).NotTo(HaveOccurred())
		simulators = append(simulators, simulator)

		By("waiting for every simulated request to be approved by the policy")
		for i := 0; i < count; i++ {
			name, err := harness.WaitForSimulatorEnrollmentRequest(testID, e2e.DeviceSimulatorAgentAlias(i), scaleTimeout, POLLING)
			Expect(err).NotTo(HaveOccurred())
			_, err = harness.WaitForEnrollmentRequestCondition(
				name,
				api.ConditionTypeEnrollmentRequestApproved,
				api.ConditionStatusTrue,
				reasonAutomaticallyApproved,
				scaleTimeout,
				POLLING,
			)
			Expect(err).NotTo(HaveOccurred())
			Eventually(harness.GetDeviceWithStatusSummary, scaleTimeout, POLLING).WithArguments(name).Should(Equal(api.DeviceSummaryStatusOnline))
			_, err = harness.WaitForDeviceLabels(name, map[string]string{"scale": "eap"}, scaleTimeout, POLLING)
			Expect(err).NotTo(HaveOccurred())
			Eventually(deviceOwner, scaleTimeout, POLLING).WithArguments(harness, name).Should(ContainSubstring(fleetName))
		}

		policy, err := harness.WaitForEnrollmentApprovalPolicyCount(policyName, int64(count), scaleTimeout, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status.EnrollmentCount).To(Equal(int64(count)))

		By("leaving an additional request pending when the policy limit is exhausted")
		extraSimulator, err := harness.StartLabeledSimulatorWithOptions(harness.Context, testID, "eap-scale-extra", count, 1, e2e.StartLabeledSimulatorOptions{
			SkipAutoApprove: true,
			ConfigPath:      configPath,
		})
		Expect(err).NotTo(HaveOccurred())
		simulators = append(simulators, extraSimulator)

		extraName, err := harness.WaitForSimulatorEnrollmentRequest(testID, e2e.DeviceSimulatorAgentAlias(count), scaleTimeout, POLLING)
		Expect(err).NotTo(HaveOccurred())
		extra, err := harness.WaitForEnrollmentRequestCondition(
			extraName,
			api.ConditionTypeEnrollmentRequestAutoApprovalPending,
			api.ConditionStatusTrue,
			reasonPolicyApprovalLimitReached,
			scaleTimeout,
			POLLING,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(extra.Status.Certificate).To(BeNil())
		condition := api.FindStatusCondition(extra.Status.Conditions, api.ConditionTypeEnrollmentRequestAutoApprovalPending)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Message).To(Equal("auto-approve passed but was not approved due to limit"))

		deviceResp, err := harness.Client.GetDeviceWithResponse(harness.Context, extraName)
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceResp.StatusCode()).To(Equal(http.StatusNotFound))

		policy, err = harness.GetEnrollmentApprovalPolicy(policyName)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status.EnrollmentCount).To(Equal(int64(count)))
	})
})

// scaleCount returns the configured simulator count, defaulting to a small
// CI-safe value when the environment variable is absent or invalid.
func scaleCount() int {
	value := os.Getenv("E2E_EAP_SCALE_COUNT")
	if value == "" {
		return defaultScaleCount
	}
	count, err := strconv.Atoi(value)
	if err != nil || count < 1 {
		return defaultScaleCount
	}
	return count
}

// deviceOwner returns the Device owner reference, or an empty string when the
// Device has no owner yet.
func deviceOwner(harness *e2e.Harness, name string) (string, error) {
	device, err := getDevice(harness, name)
	if err != nil {
		return "", err
	}
	if device.Metadata.Owner == nil {
		return "", nil
	}
	return *device.Metadata.Owner, nil
}
