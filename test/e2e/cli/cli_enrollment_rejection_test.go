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
		credentialName, configPath := createEnrollmentCredential(harness, testID)

		By("submitting an enrollment request with the enrollment credential")
		enrollmentClient := enrollmentClientForCredential(configPath)
		deviceName, csrPEM := GenerateDeviceNameAndCSR()
		createResp, err := enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, api.EnrollmentRequest{
			ApiVersion: api.EnrollmentRequestAPIVersion,
			Kind:       api.EnrollmentRequestKind,
			Metadata:   api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec: api.EnrollmentRequestSpec{
				Csr:    string(csrPEM),
				Labels: &map[string]string{"test-id": testID},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(createResp).NotTo(BeNil())
		Expect(createResp.StatusCode()).To(Equal(http.StatusCreated), string(createResp.Body))
		Expect(createResp.JSON201).NotTo(BeNil())
		Expect(createResp.JSON201.Status).NotTo(BeNil())
		Expect(createResp.JSON201.Status.EnrollmentCertificateName).To(HaveValue(Equal(credentialName)))

		By("rejecting the enrollment request with a custom reason")
		rejectionReason := "e2e enrollment identity mismatch"
		out, err := harness.ManageResource(util.DenyAction, fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName), "--reason", rejectionReason)
		Expect(err).NotTo(HaveOccurred(), out)

		By("verifying the committed rejection")
		rejected := getEnrollmentRequestThroughCLI(harness, deviceName)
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

		By("verifying the rejected request cannot be deleted")
		out, err = harness.ManageResource("delete", fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName))
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("manually rejected"))

		By("overriding the rejection by approving the request")
		out, err = harness.ManageResource("approve", fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName))
		Expect(err).NotTo(HaveOccurred(), out)

		By("verifying the override keeps the rejection and issues the certificate")
		approved := getEnrollmentRequestThroughCLI(harness, deviceName)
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
		Eventually(func() error {
			_, err := harness.ManageResource("delete", fmt.Sprintf("%s/%s", util.EnrollmentRequest, deviceName))
			return err
		}, TIMEOUT, POLLING).Should(Succeed())
	})
})

func getEnrollmentRequestThroughCLI(harness *e2e.Harness, name string) api.EnrollmentRequest {
	var er api.EnrollmentRequest
	out, err := harness.CLI("get", fmt.Sprintf("%s/%s", util.EnrollmentRequest, name), "-o", "yaml")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	ExpectWithOffset(1, yaml.Unmarshal([]byte(out), &er)).To(Succeed(), out)
	return er
}
