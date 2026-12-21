package cli_test

import (
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"syscall"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

const (
	revokeReason        = "e2e enrollment credential compromised"
	overrideReason      = "e2e reviewed device enrollment"
	revokeSimulatorUser = "revoke-e2e"
	revokeYesFlag       = "--yes"
)

var _ = Describe("enrollment credential revocation", Label("client"), func() {
	var simulators []*exec.Cmd

	BeforeEach(func() {
		simulators = nil
	})

	AfterEach(func() {
		harness := e2e.GetWorkerHarness()
		for index, simulator := range simulators {
			pid := 0
			if simulator != nil && simulator.Process != nil {
				pid = simulator.Process.Pid
			}
			if err := harness.StopDeviceSimulator(simulator, 30*time.Second); err != nil {
				if isExpectedSimulatorTermination(err) {
					GinkgoWriter.Printf("revocation simulator %d (pid %d) terminated as expected: %v\n", index, pid, err)
					continue
				}
				GinkgoWriter.Printf("stopping revocation simulator %d (pid %d) failed: %v\n", index, pid, err)
			}
		}
		simulators = nil
	})

	It("revokes an issued enrollment credential via the CLI", Label("sanity"), func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating and issuing an enrollment credential CSR")
		csr := CreateTestCSR()
		csr.Metadata.Labels = &map[string]string{"test-id": testID}
		csrYAML, err := yaml.Marshal(&csr)
		Expect(err).NotTo(HaveOccurred())
		out, err := harness.CLIWithStdin(string(csrYAML), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(csr.Metadata.Name).NotTo(BeNil())
		csrName := *csr.Metadata.Name

		Eventually(func() error {
			resp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
			if err != nil {
				return err
			}
			if resp.JSON200 == nil {
				return fmt.Errorf("unexpected status %d", resp.StatusCode())
			}
			if resp.JSON200.Status == nil || resp.JSON200.Status.Certificate == nil || len(*resp.JSON200.Status.Certificate) == 0 {
				return fmt.Errorf("enrollment certificate not issued yet")
			}
			return nil
		}, TIMEOUT, POLLING).Should(Succeed())

		By("showing the revoke command help")
		out, err = harness.CLI("revoke", "-h")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Revoke an issued enrollment credential."))
		Expect(out).To(ContainSubstring("flightctl revoke (TYPE/NAME | TYPE NAME)"))

		By("rejecting revoke without a reason")
		out, err = harness.CLI("revoke", fmt.Sprintf("csr/%s", csrName))
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring(`required flag(s) "reason" not set`))

		By("rejecting resources other than a CSR")
		out, err = harness.CLI("revoke", "device/"+testID, "--reason", revokeReason)
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("kind must be certificatesigningrequest"))

		By("reporting a missing CSR")
		out, err = harness.CLI("revoke", "csr/does-not-exist", "--reason", revokeReason, revokeYesFlag)
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("404"))

		By("cancelling the revocation when the confirmation is declined")
		out, err = harness.CLIWithStdin("n\n", "revoke", fmt.Sprintf("csr/%s", csrName), "--reason", revokeReason)
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("is not currently associated with any devices"))
		Expect(out).To(ContainSubstring("(y/N): "))
		Expect(out).To(ContainSubstring("cancelled"))
		cancelledResp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
		Expect(err).NotTo(HaveOccurred())
		Expect(cancelledResp.JSON200).NotTo(BeNil())
		Expect(cancelledResp.JSON200.Status).NotTo(BeNil())
		Expect(cancelledResp.JSON200.Status.Revocation).To(BeNil())

		By("revoking the credential")
		out, err = harness.CLI("revoke", fmt.Sprintf("csr/%s", csrName), "--reason", revokeReason, revokeYesFlag)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(fmt.Sprintf("Revoked certificate signing request %q", csrName)))

		By("showing the revoked credential in the CSR table")
		out, err = harness.CLI("get", fmt.Sprintf("csr/%s", csrName))
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("Approved,Issued,Revoked"))

		By("recording the immutable revocation on the CSR")
		var firstRevocation *v1beta1.EnrollmentCertificateRevocation
		Eventually(func() error {
			resp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
			if err != nil {
				return err
			}
			if resp.JSON200 == nil || resp.JSON200.Status == nil || resp.JSON200.Status.Revocation == nil {
				return fmt.Errorf("revocation not recorded yet")
			}
			revocation := resp.JSON200.Status.Revocation
			if revocation.Reason != revokeReason {
				return fmt.Errorf("unexpected reason %q", revocation.Reason)
			}
			if revocation.RevokedBy == "" {
				return fmt.Errorf("revokedBy is empty")
			}
			if revocation.RevokedAt.IsZero() {
				return fmt.Errorf("revokedAt is zero")
			}
			firstRevocation = revocation
			return nil
		}, TIMEOUT, POLLING).Should(Succeed())

		By("publishing an enrollment credential revocation event")
		Eventually(func() (bool, error) {
			events, err := harness.ListEventsByReason(string(v1beta1.EventReasonEnrollmentCredentialRevoked))
			if err != nil {
				return false, err
			}
			for _, event := range events {
				if event.InvolvedObject.Name == csrName && event.InvolvedObject.Kind == v1beta1.CertificateSigningRequestKind {
					return true, nil
				}
			}
			return false, nil
		}, TIMEOUT, POLLING).Should(BeTrue())

		By("accepting a repeated revocation without changing the original state")
		out, err = harness.CLI("revoke", fmt.Sprintf("csr/%s", csrName), "--reason", "different reason", revokeYesFlag)
		Expect(err).NotTo(HaveOccurred(), out)
		resp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.JSON200).NotTo(BeNil())
		Expect(resp.JSON200.Status.Revocation).NotTo(BeNil())
		Expect(resp.JSON200.Status.Revocation.Reason).To(Equal(revokeReason))
		Expect(resp.JSON200.Status.Revocation.RevokedAt).To(Equal(firstRevocation.RevokedAt))
	})

	It("denies pending requests and dismisses an admitted device's revocation flag through the CLI", Label("sanity"), func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating an enrollment credential for the simulated devices")
		csrName, configPath := createEnrollmentCredential(harness, testID)

		simulators = make([]*exec.Cmd, 0, 2)

		By("enrolling a device with the credential")
		simulators = append(simulators, startRevocationSimulator(harness, testID, configPath, 0))
		enrolledER := waitForSimulatorEnrollmentRequest(harness, testID, 0)
		status, err := harness.ApproveEnrollmentRequestWithLabels(enrolledER, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK))
		Eventually(func() (v1beta1.DeviceSummaryStatusType, error) {
			return harness.GetDeviceWithStatusSummary(enrolledER)
		}, TIMEOUT, POLLING).Should(Equal(v1beta1.DeviceSummaryStatusOnline))
		deviceName := enrolledER

		By("leaving a second enrollment request pending with the same credential")
		simulators = append(simulators, startRevocationSimulator(harness, testID, configPath, 1))
		pendingER := waitForSimulatorEnrollmentRequest(harness, testID, 1)

		By("revoking the enrollment credential after confirming the reported device count")
		out, err := harness.CLIWithStdin("y\n", "revoke", fmt.Sprintf("csr/%s", csrName), "--reason", revokeReason)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("is currently associated with 1 device"))
		Expect(out).To(ContainSubstring(fmt.Sprintf("Revoked certificate signing request %q", csrName)))

		By("denying the pending enrollment request")
		Eventually(func() error {
			resp, err := harness.Client.GetEnrollmentRequestWithResponse(harness.Context, pendingER)
			if err != nil {
				return err
			}
			if resp.JSON200 == nil || resp.JSON200.Status == nil {
				return fmt.Errorf("enrollment request not readable")
			}
			condition := v1beta1.FindStatusCondition(resp.JSON200.Status.Conditions, v1beta1.ConditionTypeCertificateSigningRequestDenied)
			if condition == nil || condition.Status != v1beta1.ConditionStatusTrue {
				return fmt.Errorf("pending enrollment request is not denied yet")
			}
			if condition.Reason != v1beta1.EnrollmentCredentialRevokedReason {
				return fmt.Errorf("unexpected denial reason %q", condition.Reason)
			}
			return nil
		}, LONG_TIMEOUT, POLLING).Should(Succeed())

		By("flagging the admitted device without evicting it")
		Eventually(func() error {
			resp, err := harness.Client.GetDeviceWithResponse(harness.Context, deviceName)
			if err != nil {
				return err
			}
			if resp.JSON200 == nil || resp.JSON200.Status == nil {
				return fmt.Errorf("device status not readable after revocation")
			}
			credential := resp.JSON200.Status.EnrollmentCredential
			if credential == nil || !credential.Revoked {
				return fmt.Errorf("device is not flagged as revoked yet")
			}
			condition := v1beta1.FindStatusCondition(resp.JSON200.Status.Conditions, v1beta1.ConditionTypeDeviceEnrollmentCredentialRevoked)
			if condition == nil || condition.Status != v1beta1.ConditionStatusTrue {
				return fmt.Errorf("device revocation condition is not true yet")
			}
			if condition.Reason != v1beta1.EnrollmentCredentialRevokedReason {
				return fmt.Errorf("unexpected device condition reason %q", condition.Reason)
			}
			return nil
		}, LONG_TIMEOUT, LONG_POLLING).Should(Succeed())

		By("recording completion of consequence processing on the CSR")
		var recordedRevocation *v1beta1.EnrollmentCertificateRevocation
		Eventually(func() error {
			resp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
			if err != nil {
				return err
			}
			if resp.JSON200 == nil || resp.JSON200.Status == nil || resp.JSON200.Status.Revocation == nil {
				return fmt.Errorf("revocation not recorded")
			}
			revocation := resp.JSON200.Status.Revocation
			if revocation.FlaggingCompletedAt == nil {
				return fmt.Errorf("flagging has not completed yet")
			}
			recordedRevocation = revocation
			return nil
		}, LONG_TIMEOUT, LONG_POLLING).Should(Succeed())
		Expect(recordedRevocation.FlaggingCompletedAt.Sub(recordedRevocation.RevokedAt)).To(BeNumerically("<=", 5*time.Minute),
			"flagging should complete within five minutes of revocation")

		By("listing flagged devices with the revocation field selector")
		activeSelector := "status.enrollmentCredential.revoked=true,enrollmentCertificateName=" + csrName
		out, err = harness.CLI("get", "devices", "--field-selector", activeSelector)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(deviceName))

		By("dismissing the Device flag through the CLI and reading its audit record")
		out, err = harness.CLI("override", "device/"+deviceName, "--reason", overrideReason)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(fmt.Sprintf("Dismissed revoked enrollment credential flag on device %q", deviceName)))
		readOverride := func() *v1beta1.DeviceEnrollmentCredentialOverride {
			GinkgoHelper()
			resp, err := harness.Client.GetDeviceWithResponse(harness.Context, deviceName)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.JSON200).NotTo(BeNil())
			Expect(resp.JSON200.Status).NotTo(BeNil())
			credential := resp.JSON200.Status.EnrollmentCredential
			Expect(credential).NotTo(BeNil())
			Expect(credential.Revoked).To(BeTrue())
			Expect(credential.Override).NotTo(BeNil())
			Expect(v1beta1.FindStatusCondition(resp.JSON200.Status.Conditions, v1beta1.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())
			return credential.Override
		}
		firstOverride := readOverride()
		Expect(firstOverride.Reason).To(Equal(overrideReason))
		Expect(firstOverride.OverriddenBy).To(Equal(recordedRevocation.RevokedBy))
		Expect(firstOverride.OverriddenAt).To(BeTemporally(">=", recordedRevocation.RevokedAt))

		By("preserving the original dismissal on a repeated override")
		out, err = harness.CLI("override", "device", deviceName, "-r", "different reason")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(readOverride()).To(Equal(firstOverride))

		By("showing the dismissed device through the audit selector")
		out, err = harness.CLI("get", "devices", "--field-selector", activeSelector)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).NotTo(ContainSubstring(deviceName))
		out, err = harness.CLI("get", "devices", "--field-selector", "status.enrollmentCredential.override,enrollmentCertificateName="+csrName)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(deviceName))

		By("keeping the admitted device managed after the dismissal")
		Eventually(func() (bool, error) {
			summary, err := harness.GetDeviceWithStatusSummary(deviceName)
			if err != nil {
				return false, err
			}
			lastSeenResp, err := harness.Client.GetDeviceLastSeenWithResponse(harness.Context, deviceName)
			if err != nil {
				return false, err
			}
			if lastSeenResp.JSON200 == nil {
				return false, fmt.Errorf("unexpected lastSeen status %d", lastSeenResp.StatusCode())
			}
			return summary == v1beta1.DeviceSummaryStatusOnline && lastSeenResp.JSON200.LastSeen.After(firstOverride.OverriddenAt), nil
		}, TIMEOUT, POLLING).Should(BeTrue(), "device should remain online and report activity after the dismissal")

		By("keeping the original CSR revocation and rejecting new enrollment")
		csrResp, err := harness.Client.GetCertificateSigningRequestWithResponse(harness.Context, csrName)
		Expect(err).NotTo(HaveOccurred())
		Expect(csrResp.JSON200).NotTo(BeNil())
		Expect(csrResp.JSON200.Status).NotTo(BeNil())
		Expect(csrResp.JSON200.Status.Revocation).To(Equal(recordedRevocation))
		enrollmentClient := enrollmentClientForCredential(configPath)
		newDeviceName, csrPEM := GenerateDeviceNameAndCSR()
		createResp, err := enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, v1beta1.EnrollmentRequest{
			ApiVersion: v1beta1.EnrollmentRequestAPIVersion,
			Kind:       v1beta1.EnrollmentRequestKind,
			Metadata:   v1beta1.ObjectMeta{Name: lo.ToPtr(newDeviceName)},
			Spec:       v1beta1.EnrollmentRequestSpec{Csr: string(csrPEM)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(createResp).NotTo(BeNil())
		Expect(createResp.StatusCode()).To(Equal(http.StatusUnauthorized))
		Expect(createResp.JSON401).NotTo(BeNil())
		Expect(createResp.JSON401.Message).To(ContainSubstring("Enrollment certificate is revoked"))
	})
})

// createEnrollmentCredential requests a unique enrollment certificate and
// prepares a config plus the fixed certificate file names used by enrollment API
// clients and the device simulator.
func createEnrollmentCredential(harness *e2e.Harness, testID string) (string, string) {
	GinkgoHelper()

	csrName, configPath, err := harness.CreateEnrollmentCredential(testID)
	Expect(err).NotTo(HaveOccurred())
	return csrName, configPath
}

// enrollmentClientForCredential builds an API client that authenticates with the
// enrollment certificate referenced by the generated agent config.
func enrollmentClientForCredential(configPath string) *apiclient.ClientWithResponses {
	GinkgoHelper()

	apiClient, err := e2e.EnrollmentClientForCredential(configPath)
	Expect(err).NotTo(HaveOccurred())
	return apiClient
}

// isExpectedSimulatorTermination reports whether err is the result of the
// SIGTERM that StopDeviceSimulator sends intentionally. Non-zero exits and the
// SIGKILL used after a shutdown timeout are not expected.
func isExpectedSimulatorTermination(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGTERM
}

func startRevocationSimulator(harness *e2e.Harness, testID, configPath string, initialIndex int) *exec.Cmd {
	GinkgoHelper()

	simulator, err := harness.StartLabeledSimulatorWithOptions(harness.Context, testID, revokeSimulatorUser, initialIndex, 1, e2e.StartLabeledSimulatorOptions{
		SkipAutoApprove: true,
		ConfigPath:      configPath,
	})
	Expect(err).NotTo(HaveOccurred())
	return simulator
}

func waitForSimulatorEnrollmentRequest(harness *e2e.Harness, testID string, initialIndex int) string {
	GinkgoHelper()

	enrollmentRequest, err := harness.WaitForSimulatorEnrollmentRequest(testID, e2e.DeviceSimulatorAgentAlias(initialIndex), TIMEOUT, POLLING)
	Expect(err).NotTo(HaveOccurred())
	Expect(enrollmentRequest).NotTo(BeEmpty())
	return enrollmentRequest
}
