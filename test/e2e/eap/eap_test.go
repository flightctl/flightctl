package eap

import (
	"fmt"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Enrollment auto-approval policy", Label("eap", "enrollment-policy"), func() {
	It("enrolls a simulator device through an opt-in policy and preserves committed labels and provenance", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()
		policyName := fmt.Sprintf("eap-%s", testID)

		By("creating a per-test enrollment credential")
		credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())

		By("creating a disabled policy")
		policy, err := createPolicy(harness, policyName, credentialName, policyOptions{
			enabled:               false,
			deviceLabels:          map[string]string{"site": "west", "user": "admin"},
			allowedIncomingLabels: &[]string{testIDLabel, "user", "alias"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status).NotTo(BeNil())
		Expect(policy.Status.EnrollmentCount).To(BeZero())

		By("starting a simulator that waits for approval")
		simulator, err := harness.StartLabeledSimulatorWithOptions(harness.Context, testID, "eap", 0, 1, e2e.StartLabeledSimulatorOptions{
			SkipAutoApprove: true,
			ConfigPath:      configPath,
		})
		Expect(err).NotTo(HaveOccurred())
		simulators = append(simulators, simulator)

		erName, err := harness.WaitForSimulatorEnrollmentRequest(testID, e2e.DeviceSimulatorAgentAlias(0), testutil.TIMEOUT, testutil.POLLING)
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(
			erName,
			api.ConditionTypeEnrollmentRequestAutoApprovalPending,
			api.ConditionStatusTrue,
			reasonNoMatchingPolicy,
			testutil.TIMEOUT,
			testutil.POLLING,
		)
		Expect(err).NotTo(HaveOccurred())

		By("verifying the request stays pending while the policy is disabled")
		enrollmentRequest, err := harness.WaitForEnrollmentRequestResource(erName, testutil.TIMEOUT.String(), testutil.POLLING.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(enrollmentRequest.Status).NotTo(BeNil())
		Expect(enrollmentRequest.Status.Certificate).To(BeNil())
		Expect(api.IsStatusConditionTrue(enrollmentRequest.Status.Conditions, api.ConditionTypeEnrollmentRequestApproved)).To(BeFalse())

		deviceResp, err := harness.Client.GetDeviceWithResponse(harness.Context, erName)
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceResp.StatusCode()).To(Equal(http.StatusNotFound))

		By("enabling the policy and waiting for automatic approval")
		policy.Spec.Enabled = true
		updatedPolicy, err := harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())

		enrollmentRequest, err = harness.WaitForEnrollmentRequestCondition(
			erName,
			api.ConditionTypeEnrollmentRequestApproved,
			api.ConditionStatusTrue,
			reasonAutomaticallyApproved,
			testutil.TIMEOUT,
			testutil.POLLING,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(enrollmentRequest.Status.Certificate).NotTo(BeNil())

		By("verifying the device comes online with the sealed labels")
		Eventually(harness.GetDeviceWithStatusSummary, testutil.TIMEOUT, testutil.POLLING).WithArguments(erName).Should(Equal(api.DeviceSummaryStatusOnline))

		expectedLabels := map[string]string{
			"site":      "west",
			"user":      "admin",
			testIDLabel: testID,
			"alias":     e2e.DeviceSimulatorAgentAlias(0),
		}
		device, err := harness.WaitForDeviceLabels(erName, expectedLabels, testutil.TIMEOUT, testutil.POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Metadata.Labels).NotTo(BeNil())
		Expect((*device.Metadata.Labels)["user"]).To(Equal("admin"))
		Expect(*device.Metadata.Labels).NotTo(HaveKey("created_by"))
		Expect(device.Status).NotTo(BeNil())
		Expect(device.Status.EnrollmentCredential).NotTo(BeNil())
		Expect(device.Status.EnrollmentCredential.Revoked).To(BeFalse())

		By("verifying policy accounting and enrollment provenance")
		policy, err = harness.WaitForEnrollmentApprovalPolicyCount(policyName, 1, testutil.TIMEOUT, testutil.POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status).NotTo(BeNil())

		Expect(enrollmentRequest.Status.EnrollmentCertificateName).To(HaveValue(Equal(credentialName)))
		Expect(enrollmentRequest.Status.EnrollmentPolicyName).To(HaveValue(Equal(policyName)))
		Expect(enrollmentRequest.Status.EnrollmentPolicyResourceVersion).To(HaveValue(Equal(*updatedPolicy.Metadata.ResourceVersion)))

		By("verifying credential-scoped selectors find the request and device")
		erList, err := harness.Client.ListEnrollmentRequestsWithResponse(harness.Context, &api.ListEnrollmentRequestsParams{
			FieldSelector: lo.ToPtr("status.enrollmentCertificateName=" + credentialName),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(erList.JSON200).NotTo(BeNil())
		Expect(erList.JSON200.Items).To(HaveLen(1))
		Expect(erList.JSON200.Items[0].Metadata.Name).To(HaveValue(Equal(erName)))

		deviceList, err := harness.Client.ListDevicesWithResponse(harness.Context, &api.ListDevicesParams{
			FieldSelector: lo.ToPtr("enrollmentCertificateName=" + credentialName),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceList.JSON200).NotTo(BeNil())
		Expect(deviceList.JSON200.Items).To(HaveLen(1))
		Expect(deviceList.JSON200.Items[0].Metadata.Name).To(HaveValue(Equal(erName)))

		By("changing the policy without changing the approved device")
		policy, err = harness.GetEnrollmentApprovalPolicy(policyName)
		Expect(err).NotTo(HaveOccurred())
		policy.Spec.MatchExpression = "false"
		policy.Spec.DeviceLabels = map[string]string{"site": "changed"}
		_, err = harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())

		_, err = harness.WaitForDeviceLabels(erName, expectedLabels, testutil.TIMEOUT, testutil.POLLING)
		Expect(err).NotTo(HaveOccurred())

		By("submitting a request that no longer matches")
		enrollmentClient, err := e2e.EnrollmentClientForCredential(configPath)
		Expect(err).NotTo(HaveOccurred())
		pendingName, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
		Expect(err).NotTo(HaveOccurred())
		createResp, err := submitEnrollmentRequest(harness, enrollmentClient, pendingName, csrPEM, nil, map[string]string{testIDLabel: testID})
		Expect(err).NotTo(HaveOccurred())
		Expect(createResp.StatusCode()).To(Equal(http.StatusCreated))

		_, err = harness.WaitForEnrollmentRequestCondition(
			pendingName,
			api.ConditionTypeEnrollmentRequestAutoApprovalPending,
			api.ConditionStatusTrue,
			reasonNoMatchingPolicy,
			testutil.TIMEOUT,
			testutil.POLLING,
		)
		Expect(err).NotTo(HaveOccurred())

		By("disabling and deleting the policy without changing either outcome")
		policy, err = harness.GetEnrollmentApprovalPolicy(policyName)
		Expect(err).NotTo(HaveOccurred())
		policy.Spec.Enabled = false
		_, err = harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.DeleteEnrollmentApprovalPolicy(policyName)).To(Succeed())

		pending, err := harness.WaitForEnrollmentRequestResource(pendingName, testutil.TIMEOUT.String(), testutil.POLLING.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(pending.Status.Certificate).To(BeNil())
		pendingDeviceResp, err := harness.Client.GetDeviceWithResponse(harness.Context, pendingName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pendingDeviceResp.StatusCode()).To(Equal(http.StatusNotFound))

		_, err = harness.WaitForDeviceLabels(erName, expectedLabels, testutil.TIMEOUT, testutil.POLLING)
		Expect(err).NotTo(HaveOccurred())
	})
})
