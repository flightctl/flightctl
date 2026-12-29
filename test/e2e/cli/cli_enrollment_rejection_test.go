package cli_test

import (
	"fmt"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

var _ = Describe("Enrollment request manual decisions", Label("sanity", "client"), func() {
	It("rejects and overrides an enrollment request through the CLI", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating a valid enrollment credential")
		credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())

		By("submitting an enrollment request with the enrollment credential")
		enrollmentClient, err := e2e.EnrollmentClientForCredential(configPath)
		Expect(err).NotTo(HaveOccurred())
		deviceName, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
		Expect(err).NotTo(HaveOccurred())
		createResp, err := enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, api.EnrollmentRequest{
			ApiVersion: api.EnrollmentRequestAPIVersion,
			Kind:       api.EnrollmentRequestKind,
			Metadata:   api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec: api.EnrollmentRequestSpec{
				Csr:    string(csrPEM),
				Labels: &map[string]string{testIDLabel: testID},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(createResp).NotTo(BeNil())
		Expect(createResp.StatusCode()).To(Equal(http.StatusCreated), string(createResp.Body))
		Expect(createResp.JSON201).NotTo(BeNil())
		Expect(createResp.JSON201.Status).NotTo(BeNil())
		Expect(createResp.JSON201.Status.EnrollmentCertificateName).To(HaveValue(Equal(credentialName)))
		Expect(waitForPendingDecision(harness, deviceName)).To(Succeed())

		By("rejecting the enrollment request with a custom reason")
		rejectionReason := "e2e enrollment identity mismatch"
		out, err := harness.ManageResource(util.DenyAction, fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName), "--reason", rejectionReason)
		Expect(err).NotTo(HaveOccurred(), out)

		By("verifying the committed rejection")
		rejected, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(rejected.Status).NotTo(BeNil())
		Expect(rejected.Status.Rejection).NotTo(BeNil())
		Expect(rejected.Status.Rejection.Reason).To(Equal(rejectionReason))
		Expect(rejected.Status.Rejection.RejectedBy).NotTo(BeEmpty())
		Expect(rejected.Status.Rejection.RejectedAt.IsZero()).To(BeFalse())
		Expect(rejected.Status.Approval).NotTo(BeNil())
		Expect(rejected.Status.Approval.Approved).To(BeFalse())
		Expect(rejected.Status.Certificate).To(BeNil())
		// Enrollment requests reuse the CSR Denied condition type.
		denied := api.FindStatusCondition(rejected.Status.Conditions, api.ConditionTypeCertificateSigningRequestDenied)
		Expect(denied).NotTo(BeNil())
		Expect(denied.Status).To(Equal(api.ConditionStatusTrue))
		Expect(denied.Reason).To(Equal("ManuallyRejected"))
		Expect(api.IsStatusConditionTrue(rejected.Status.Conditions, api.ConditionTypeEnrollmentRequestApproved)).To(BeFalse())

		By("overriding the rejection by approving the request")
		out, err = harness.ManageResource("approve", fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName))
		Expect(err).NotTo(HaveOccurred(), out)

		By("verifying the override keeps the rejection and issues the certificate")
		approved, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(approved.Status).NotTo(BeNil())
		Expect(approved.Status.Approval).NotTo(BeNil())
		Expect(approved.Status.Approval.Approved).To(BeTrue())
		Expect(approved.Status.Certificate).NotTo(BeNil())
		Expect(approved.Status.Rejection).NotTo(BeNil())
		Expect(*approved.Status.Rejection).To(Equal(*rejected.Status.Rejection))
		Expect(api.IsStatusConditionTrue(approved.Status.Conditions, api.ConditionTypeEnrollmentRequestApproved)).To(BeTrue())
		Expect(api.FindStatusCondition(approved.Status.Conditions, api.ConditionTypeCertificateSigningRequestDenied)).To(BeNil())

		By("verifying the device was created")
		device, err := harness.GetDevice(deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(device).NotTo(BeNil())

		By("cleaning up the device and enrollment request")
		out, err = harness.ManageResource("delete", fmt.Sprintf("%s/%s", util.Device, deviceName))
		Expect(err).NotTo(HaveOccurred(), out)
		Eventually(deleteEnrollmentRequestResource, TIMEOUT, POLLING).WithArguments(harness, deviceName).Should(Succeed())
	})
})

var _ = Describe("Enrollment request manual decision edge cases", Label("client"), func() {
	It("keeps rejection isolated and preserves it across report and policy changes", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating a credential and two enrollment requests")
		credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())
		rejectedName, err := createDecisionEnrollmentRequest(harness, configPath, testID)
		Expect(err).NotTo(HaveOccurred())
		otherName, err := createDecisionEnrollmentRequest(harness, configPath, testID)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForPendingDecision(harness, rejectedName)).To(Succeed())
		Expect(waitForPendingDecision(harness, otherName)).To(Succeed())

		By("enrolling a separate device before the rejection")
		enrolledName, err := createDecisionEnrollmentRequest(harness, configPath, testID)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForPendingDecision(harness, enrolledName)).To(Succeed())
		status, err := harness.ApproveEnrollmentRequestWithLabels(enrolledName, map[string]string{testIDLabel: testID})
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK))
		Eventually(harness.GetDevice, TIMEOUT, POLLING).WithArguments(enrolledName).ShouldNot(BeNil())
		enrolledBefore, err := harness.GetDevice(enrolledName)
		Expect(err).NotTo(HaveOccurred())

		By("rejecting only one request")
		reason := "e2e isolated rejection"
		resp, err := harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, rejectedName, api.EnrollmentRequestApproval{
			Approved: false,
			Reason:   lo.ToPtr(reason),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusOK))

		rejected, err := getEnrollmentRequestThroughCLI(harness, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(rejected.Status.Rejection).NotTo(BeNil())
		Expect(rejected.Status.Rejection.Reason).To(Equal(reason))
		Expect(rejected.Status.Certificate).To(BeNil())
		rejectedDeviceResp, err := harness.Client.GetDeviceWithResponse(harness.Context, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(rejectedDeviceResp.StatusCode()).To(Equal(http.StatusNotFound))

		enrolledAfter, err := harness.GetDevice(enrolledName)
		Expect(err).NotTo(HaveOccurred())
		Expect(enrolledAfter.Metadata.Labels).To(Equal(enrolledBefore.Metadata.Labels))
		Expect(enrolledAfter.Metadata.Owner).To(Equal(enrolledBefore.Metadata.Owner))
		Expect(enrolledAfter.Status.Summary.Status).To(Equal(enrolledBefore.Status.Summary.Status))

		other, err := getEnrollmentRequestThroughCLI(harness, otherName)
		Expect(err).NotTo(HaveOccurred())
		Expect(other.Status).NotTo(BeNil())
		Expect(other.Status.Rejection).To(BeNil())
		Expect(other.Status.Certificate).To(BeNil())
		deviceResp, err := harness.Client.GetDeviceWithResponse(harness.Context, otherName)
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceResp.StatusCode()).To(Equal(http.StatusNotFound))

		By("verifying the enrollment credential is still usable")
		csrResp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, credentialName)
		Expect(err).NotTo(HaveOccurred())
		Expect(csrResp.JSON200).NotTo(BeNil())
		Expect(csrResp.JSON200.Status).NotTo(BeNil())
		Expect(csrResp.JSON200.Status.Revocation).To(BeNil())

		By("preserving rejection across a report replacement")
		current, err := harness.Client.GetEnrollmentRequestWithResponse(harness.Context, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.JSON200).NotTo(BeNil())
		replacement := *current.JSON200
		replacement.Spec.DeviceStatus = &api.DeviceStatus{
			SystemInfo: api.DeviceSystemInfo{
				AdditionalProperties: map[string]string{"productSerial": "changed"},
			},
			Applications:        []api.DeviceApplicationStatus{},
			ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: api.ApplicationsSummaryStatusNoApplications},
			Conditions:          []api.Condition{},
			Resources:           api.DeviceResourceStatus{Cpu: api.DeviceResourceStatusUnknown, Disk: api.DeviceResourceStatusUnknown, Memory: api.DeviceResourceStatusUnknown},
			Integrity:           api.DeviceIntegrityStatus{Status: api.DeviceIntegrityStatusUnknown},
			Lifecycle:           api.DeviceLifecycleStatus{Status: api.DeviceLifecycleStatusUnknown},
			Summary:             api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusUnknown},
			Updated:             api.DeviceUpdatedStatus{Status: api.DeviceUpdatedStatusUnknown},
		}
		replaceResp, err := harness.Client.ReplaceEnrollmentRequestWithResponse(harness.Context, rejectedName, replacement)
		Expect(err).NotTo(HaveOccurred())
		Expect(replaceResp.StatusCode()).To(Equal(http.StatusOK))
		afterReport, err := getEnrollmentRequestThroughCLI(harness, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(afterReport.Status.Rejection).NotTo(BeNil())
		Expect(*afterReport.Status.Rejection).To(Equal(*rejected.Status.Rejection))

		By("preserving rejection when a matching policy is created")
		policyName := fmt.Sprintf("decision-%s", testID)
		_, err = harness.CreateEnrollmentApprovalPolicy(api.EnrollmentApprovalPolicy{
			ApiVersion: api.EnrollmentApprovalPolicyAPIVersion,
			Kind:       api.EnrollmentApprovalPolicyKind,
			Metadata:   api.ObjectMeta{Name: lo.ToPtr(policyName)},
			Spec: api.EnrollmentApprovalPolicySpec{
				Enabled:         true,
				CertificateName: credentialName,
				MatchExpression: "true",
				DeviceLabels:    map[string]string{testIDLabel: testID},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(deleteEnrollmentPolicyViaCLI, harness, policyName)
		By("waiting for the policy to approve the other request as proof of evaluation")
		_, err = harness.WaitForEnrollmentRequestCondition(
			otherName,
			api.ConditionTypeEnrollmentRequestApproved,
			api.ConditionStatusTrue,
			"AutomaticallyApproved",
			TIMEOUT,
			POLLING,
		)
		Expect(err).NotTo(HaveOccurred())
		afterPolicy, err := getEnrollmentRequestThroughCLI(harness, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(afterPolicy.Status.Rejection).NotTo(BeNil())
		Expect(*afterPolicy.Status.Rejection).To(Equal(*rejected.Status.Rejection))
		Expect(afterPolicy.Status.Certificate).To(BeNil())

		By("deleting only the rejected request")
		deleteResp, err := harness.Client.DeleteEnrollmentRequestWithResponse(harness.Context, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleteResp.StatusCode()).To(Equal(http.StatusOK))
		getResp, err := harness.Client.GetEnrollmentRequestWithResponse(harness.Context, rejectedName)
		Expect(err).NotTo(HaveOccurred())
		Expect(getResp.StatusCode()).To(Equal(http.StatusNotFound))

		remaining, err := getEnrollmentRequestThroughCLI(harness, otherName)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining.Status.Rejection).To(BeNil())
	})

	It("enforces version checks and idempotent manual decisions", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating and rejecting an enrollment request")
		_, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())
		deviceName, err := createDecisionEnrollmentRequest(harness, configPath, testID)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForPendingDecision(harness, deviceName)).To(Succeed())
		reason := "e2e versioned rejection"
		resp, err := harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{
			Approved: false,
			Reason:   lo.ToPtr(reason),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusOK), string(resp.Body))
		rejected, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(rejected.Status.Rejection).NotTo(BeNil())

		By("retaining the original rejection when the decision is repeated")
		resp, err = harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{
			Approved: false,
			Reason:   lo.ToPtr("different reason"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusOK))
		repeated, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(repeated.Status.Rejection).NotTo(BeNil())
		Expect(*repeated.Status.Rejection).To(Equal(*rejected.Status.Rejection))

		By("requiring the current resource version for an override")
		resp, err = harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{Approved: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusBadRequest))

		resp, err = harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{
			Approved:        true,
			ResourceVersion: lo.ToPtr("0"),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusConflict))

		By("overriding with the current version and retaining both decisions")
		resp, err = harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{
			Approved:        true,
			ResourceVersion: repeated.Metadata.ResourceVersion,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusOK))
		approved, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(approved.Status.Approval).NotTo(BeNil())
		Expect(approved.Status.Approval.Approved).To(BeTrue())
		Expect(approved.Status.Certificate).NotTo(BeNil())
		Expect(approved.Status.Rejection).NotTo(BeNil())
		Expect(*approved.Status.Rejection).To(Equal(*rejected.Status.Rejection))

		By("returning the original approval on a repeated decision")
		resp, err = harness.Client.ApproveEnrollmentRequestWithResponse(harness.Context, deviceName, api.EnrollmentRequestApproval{
			Approved:        true,
			ResourceVersion: approved.Metadata.ResourceVersion,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode()).To(Equal(http.StatusOK))
		repeatedApproval, err := getEnrollmentRequestThroughCLI(harness, deviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(repeatedApproval.Status.Approval).NotTo(BeNil())
		Expect(repeatedApproval.Status.Approval.ApprovedAt).To(Equal(approved.Status.Approval.ApprovedAt))
		Expect(repeatedApproval.Status.Approval.ApprovedBy).To(Equal(approved.Status.Approval.ApprovedBy))

		By("cleaning up the device and enrollment request")
		out, err := harness.ManageResource("delete", fmt.Sprintf("%s/%s", util.Device, deviceName))
		Expect(err).NotTo(HaveOccurred(), out)
		Eventually(deleteEnrollmentRequestResource, TIMEOUT, POLLING).WithArguments(harness, deviceName).Should(Succeed())
	})
})

// waitForPendingDecision waits until the admission worker has finished
// evaluating a request with no matching policy, so manual decisions do not
// race the worker's status update.
func waitForPendingDecision(harness *e2e.Harness, name string) error {
	_, err := harness.WaitForEnrollmentRequestCondition(
		name,
		api.ConditionTypeEnrollmentRequestAutoApprovalPending,
		api.ConditionStatusTrue,
		reasonNoMatchingPolicy,
		TIMEOUT,
		POLLING,
	)
	return err
}

// createDecisionEnrollmentRequest submits a fresh ER through the enrollment
// client and returns its name.
func createDecisionEnrollmentRequest(harness *e2e.Harness, configPath, testID string) (string, error) {
	enrollmentClient, err := e2e.EnrollmentClientForCredential(configPath)
	if err != nil {
		return "", err
	}
	deviceName, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
	if err != nil {
		return "", err
	}
	resp, err := enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, api.EnrollmentRequest{
		ApiVersion: api.EnrollmentRequestAPIVersion,
		Kind:       api.EnrollmentRequestKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(deviceName)},
		Spec: api.EnrollmentRequestSpec{
			Csr:    string(csrPEM),
			Labels: &map[string]string{testIDLabel: testID},
		},
	})
	if err != nil {
		return "", err
	}
	if resp.StatusCode() != http.StatusCreated {
		return "", fmt.Errorf("creating enrollment request %s returned status %d: %s", deviceName, resp.StatusCode(), string(resp.Body))
	}
	return deviceName, nil
}

// getEnrollmentRequestThroughCLI reads an EnrollmentRequest through the CLI.
func getEnrollmentRequestThroughCLI(harness *e2e.Harness, name string) (api.EnrollmentRequest, error) {
	var er api.EnrollmentRequest
	out, err := harness.CLI("get", fmt.Sprintf("%s/%s", util.EnrollmentRequest, name), "-o", "yaml")
	if err != nil {
		return er, err
	}
	if err := yaml.Unmarshal([]byte(out), &er); err != nil {
		return er, err
	}
	return er, nil
}

// deleteEnrollmentRequestResource deletes an enrollment request and returns
// any CLI error for polling.
func deleteEnrollmentRequestResource(harness *e2e.Harness, name string) error {
	_, err := harness.ManageResource("delete", fmt.Sprintf("%s/%s", util.EnrollmentRequest, name))
	return err
}
