package cli_test

import (
	"fmt"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"
)

var _ = Describe("CLI - enrollment approval policy", Label("client", "enrollment-policy"), func() {
	It("manages an enrollment approval policy and displays its outcome", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()
		policyName := fmt.Sprintf("cli-eap-%s", testID)

		By("creating a per-test enrollment credential")
		credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
		Expect(err).NotTo(HaveOccurred())

		By("creating the policy with apply")
		out, err := harness.CLIWithStdin(enrollmentPolicyManifest(policyName, credentialName, "west"), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(policyName))
		DeferCleanup(deleteEnrollmentPolicyViaCLI, harness, policyName)

		By("reading the policy back through the CLI")
		out, err = harness.CLI("get", fmt.Sprintf(enrollmentPolicyResource, policyName), "-o", "yaml")
		Expect(err).NotTo(HaveOccurred(), out)
		var policy api.EnrollmentApprovalPolicy
		Expect(yaml.Unmarshal([]byte(out), &policy)).To(Succeed(), out)
		Expect(policy.Spec.CertificateName).To(Equal(credentialName))
		Expect(policy.Spec.DeviceLabels).To(Equal(map[string]string{"site": "west", "user": "admin"}))

		out, err = harness.CLI("get", "enrollmentapprovalpolicies")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(policyName))

		By("updating the policy with apply")
		out, err = harness.CLIWithStdin(enrollmentPolicyManifest(policyName, credentialName, "east"), "apply", "-f", "-")
		Expect(err).NotTo(HaveOccurred(), out)
		out, err = harness.CLI("get", fmt.Sprintf(enrollmentPolicyResource, policyName), "-o", "yaml")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(yaml.Unmarshal([]byte(out), &policy)).To(Succeed(), out)
		Expect(policy.Spec.DeviceLabels).To(Equal(map[string]string{"site": "east", "user": "admin"}))

		By("starting a simulator that waits for approval")
		simulator, err := harness.StartLabeledSimulatorWithOptions(harness.Context, testID, "cli-eap", 0, 1, e2e.StartLabeledSimulatorOptions{
			SkipAutoApprove: true,
			ConfigPath:      configPath,
		})
		Expect(err).NotTo(HaveOccurred())
		cliSimulators = append(cliSimulators, simulator)

		erName, err := harness.WaitForSimulatorEnrollmentRequest(testID, e2e.DeviceSimulatorAgentAlias(0), TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())

		By("displaying the automatic-approval outcome through the CLI")
		Eventually(waitForCLIEnrollmentApproval, TIMEOUT, POLLING).WithArguments(harness, erName).Should(Succeed())
		enrollmentRequest, err := getEnrollmentRequestThroughCLI(harness, erName)
		Expect(err).NotTo(HaveOccurred())
		Expect(enrollmentRequest.Status.EnrollmentPolicyName).To(HaveValue(Equal(policyName)))
		Expect(enrollmentRequest.Status.Approval).NotTo(BeNil())
		Expect(enrollmentRequest.Status.Approval.Labels).NotTo(BeNil())
		Expect((*enrollmentRequest.Status.Approval.Labels)["site"]).To(Equal("east"))
		Expect((*enrollmentRequest.Status.Approval.Labels)["user"]).To(Equal("admin"))

		By("deleting the policy without deleting the approved device")
		out, err = harness.CLI("delete", fmt.Sprintf(enrollmentPolicyResource, policyName))
		Expect(err).NotTo(HaveOccurred(), out)
		device, err := harness.GetDevice(erName)
		Expect(err).NotTo(HaveOccurred())
		Expect(device).NotTo(BeNil())
	})
})

// waitForCLIEnrollmentApproval returns an error until the CLI reports the
// enrollment request as approved.
func waitForCLIEnrollmentApproval(harness *e2e.Harness, erName string) error {
	out, err := harness.CLI("get", fmt.Sprintf("enrollmentrequest/%s", erName), "-o", "yaml")
	if err != nil {
		return err
	}
	var enrollmentRequest api.EnrollmentRequest
	if err := yaml.Unmarshal([]byte(out), &enrollmentRequest); err != nil {
		return err
	}
	if enrollmentRequest.Status == nil || !api.IsStatusConditionTrue(enrollmentRequest.Status.Conditions, api.ConditionTypeEnrollmentRequestApproved) {
		return fmt.Errorf("enrollment request is not approved yet")
	}
	return nil
}

// enrollmentPolicyManifest renders a policy with static labels and an
// allowlist for the simulator-provided labels.
func enrollmentPolicyManifest(policyName, credentialName, site string) string {
	return fmt.Sprintf(`apiVersion: flightctl.io/v1beta1
kind: EnrollmentApprovalPolicy
metadata:
  name: %s
spec:
  certificateName: %s
  enabled: true
  matchExpression: "true"
  deviceLabels:
    site: %s
    user: admin
  allowedIncomingLabels:
    - test-id
    - user
    - alias
`, policyName, credentialName, site)
}
