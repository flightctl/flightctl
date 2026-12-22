package tpm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentcfg "github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"sigs.k8s.io/yaml"
)

const testIDLabel = "test-id"

var (
	logLookbackDuration = "10 minutes ago"
)

var _ = Describe("TPM Device Authentication", func() {
	var (
		ctx      context.Context
		harness  *e2e.Harness
		workerID int
	)

	AfterEach(func() {
		harness = e2e.GetWorkerHarness()
		suiteCtx := e2e.GetWorkerContext()

		harness.PrintAgentLogsIfFailed()
		harness.CaptureDeploymentLogsIfFailed()

		if CurrentSpecReport().Failed() {
			if err := runTPMDiagnostic(harness); err != nil {
				logrus.Warnf("Failed to run TPM diagnostics: %v", err)
			}
		}

		ctx = util.StartSpecTracerForGinkgo(suiteCtx)
		harness.SetTestContext(ctx)

		err := harness.CleanUpTestResources()
		Expect(err).ToNot(HaveOccurred())
	})

	Context("software TPM", func() {
		BeforeEach(func() {
			workerID = GinkgoParallelProcess()
			harness = e2e.GetWorkerHarness()
			suiteCtx := e2e.GetWorkerContext()

			ctx = util.StartSpecTracerForGinkgo(suiteCtx)
			harness.SetTestContext(ctx)

			err := harness.SetupVMFromPoolWithTPM(workerID, e2e.TPMTypeSwtpm)
			Expect(err).ToNot(HaveOccurred())

		})

		It("should enroll device with swtpm and verify attestation", Label("83974", "tpm", "sanity", "tpm-sw"), func() {
			runTPMEnrollmentTest(harness)
		})

		It("should auto-approve a TPM-verified enrollment with a TPM-required policy", Label("tpm", "tpm-sw", "enrollment-policy"), func() {
			testID := harness.GetTestIDFromContext()

			By("authenticating the CLI for per-test credential setup")
			_, err := login.LoginToAPIWithToken(harness)
			Expect(err).NotTo(HaveOccurred())

			By("creating a per-test credential and a TPM-required policy")
			credentialName, configPath, err := harness.CreateEnrollmentCredential(testID)
			Expect(err).NotTo(HaveOccurred())
			policyName := fmt.Sprintf("tpm-required-%s", testID)
			_, err = createTPMPolicy(harness, policyName, credentialName, map[string]string{"tpm": "verified"})
			Expect(err).NotTo(HaveOccurred())

			By("submitting a TPM-less enrollment request")
			enrollmentClient, err := harness.EnrollmentClientForCredential(configPath)
			Expect(err).NotTo(HaveOccurred())
			tpmLessName, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
			Expect(err).NotTo(HaveOccurred())
			createResp, err := enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, v1beta1.EnrollmentRequest{
				ApiVersion: v1beta1.EnrollmentRequestAPIVersion,
				Kind:       v1beta1.EnrollmentRequestKind,
				Metadata:   v1beta1.ObjectMeta{Name: lo.ToPtr(tpmLessName)},
				Spec: v1beta1.EnrollmentRequestSpec{
					Csr:    string(csrPEM),
					Labels: &map[string]string{testIDLabel: testID},
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(createResp.StatusCode()).To(Equal(201))
			_, err = harness.WaitForEnrollmentRequestCondition(
				tpmLessName,
				v1beta1.ConditionTypeEnrollmentRequestAutoApprovalPending,
				v1beta1.ConditionStatusTrue,
				"TPMVerificationRequired",
				TIMEOUT,
				POLLING,
			)
			Expect(err).NotTo(HaveOccurred())

			By("configuring the swtpm agent with the same credential")
			// The suite setup starts the agent with the default credential, which
			// creates a request for the TPM-derived device name. Remove it before
			// re-enrolling with the per-test credential.
			_, err = harness.WaitForEnrollmentIDFromAgentLogs(TIMEOUT.String(), POLLING.String())
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.StopFlightCtlAgent()).To(Succeed())
			Expect(harness.DeleteCurrentEnrollmentRequestFromAgentLogs()).To(Succeed())
			Expect(resetAgentEnrollmentStatePreservingTPM(harness)).To(Succeed())
			Expect(configureVMAgentWithCredential(harness, configPath)).To(Succeed())
			Expect(harness.StartFlightCtlAgent()).To(Succeed())

			By("waiting for the TPM-verified enrollment request")
			lookup := &tpmEnrollmentRequestLookup{harness: harness, credentialName: credentialName, excludeName: tpmLessName}
			Eventually(lookup.find, util.TIMEOUT, util.POLLING).Should(Succeed())
			enrollmentID := lookup.name

			verified := &tpmVerifiedCheck{harness: harness, name: enrollmentID}
			Eventually(verified.check, 5*util.TIMEOUT, 5*util.POLLING).Should(BeTrue(), "TPMVerified condition should become true")
			By("waiting for the TPM-required policy to auto-approve the verified request")
			enrollmentRequest, err := harness.WaitForEnrollmentRequestCondition(
				enrollmentID,
				v1beta1.ConditionTypeEnrollmentRequestApproved,
				v1beta1.ConditionStatusTrue,
				"AutomaticallyApproved",
				TIMEOUT,
				POLLING,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(enrollmentRequest.Status.EnrollmentPolicyName).To(HaveValue(Equal(policyName)))
			Expect(enrollmentRequest.Status.EnrollmentCertificateName).To(HaveValue(Equal(credentialName)))

			By("verifying the device, labels, accounting, and assurance fields")
			Eventually(harness.GetDeviceWithStatusSummary, TIMEOUT, POLLING).WithArguments(enrollmentID).Should(Equal(v1beta1.DeviceSummaryStatusOnline))

			device, err := harness.WaitForDeviceLabels(enrollmentID, map[string]string{"tpm": "verified"}, TIMEOUT, POLLING)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status).NotTo(BeNil())
			Expect(device.Status.EnrollmentCredential).NotTo(BeNil())
			Expect(device.Status.EnrollmentCredential.Revoked).To(BeFalse())

			policy, err := harness.WaitForEnrollmentApprovalPolicyCount(policyName, 1, TIMEOUT, POLLING)
			Expect(err).NotTo(HaveOccurred())
			Expect(policy.Status.EnrollmentCount).To(Equal(int64(1)))

			By("verifying device integrity and TPM attestation data")
			integrity := &deviceIntegrityCheck{harness: harness, name: enrollmentID}
			Eventually(integrity.verified, 2*util.TIMEOUT, 5*util.POLLING).Should(BeTrue(), "TPM integrity verification should reach Verified status")
			Expect(harness.VerifyDeviceTPMAttestationData(integrity.device)).To(Succeed())

			tpmCondition := v1beta1.FindStatusCondition(enrollmentRequest.Status.Conditions, v1beta1.ConditionTypeEnrollmentRequestTPMVerified)
			Expect(tpmCondition).NotTo(BeNil())
			Expect(tpmCondition.Status).To(Equal(v1beta1.ConditionStatusTrue))
			Expect(enrollmentRequest.Status.EnrollmentPolicyResourceVersion).NotTo(BeNil())
		})
	})

	Context("real TPM passthrough", func() {
		BeforeEach(func() {
			if !hasRealTPM {
				Skip(fmt.Sprintf("Skipping real TPM test: %s not available on host", realTPMDevice))
			}

			workerID = GinkgoParallelProcess()
			harness = e2e.GetWorkerHarness()
			suiteCtx := e2e.GetWorkerContext()

			ctx = util.StartSpecTracerForGinkgo(suiteCtx)
			harness.SetTestContext(ctx)

			err := harness.SetupVMWithTPMPassthrough(workerID, realTPMDevice)

			// TPM passthrough acquires a lock on the TPM that we must ensure is given back.
			// Registered before Expect so cleanup runs even if setup fails.
			DeferCleanup(func() {
				if harness.VM != nil {
					if deleteErr := harness.VM.ForceDelete(); deleteErr != nil {
						logrus.Warnf("Failed to force delete TPM passthrough VM: %v", deleteErr)
					}
					harness.VM = nil
				}
			})

			Expect(err).ToNot(HaveOccurred())

			By("verifying VM is using real TPM hardware (not swtpm)")
			detectedType, err := harness.DetectTPMType()
			Expect(err).ToNot(HaveOccurred())
			Expect(detectedType).To(Equal(e2e.TPMTypeReal), "Expected real TPM but detected swtpm - passthrough may have failed")
		})

		It("should enroll device with real TPM passthrough and verify attestation", Label("83974", "tpm", "tpm-real"), func() {
			runTPMEnrollmentTest(harness)
		})
	})
})

const (
	tpmAgentConfigPath = "/etc/flightctl/config.yaml"
	tpmAgentCertsPath  = "/etc/flightctl/certs"
)

// createTPMPolicy creates an enabled policy that requires server-verified TPM.
func createTPMPolicy(harness *e2e.Harness, name, credentialName string, labels map[string]string) (*v1beta1.EnrollmentApprovalPolicy, error) {
	if labels == nil {
		labels = map[string]string{}
	}
	labels[testIDLabel] = harness.GetTestIDFromContext()
	policy, err := harness.CreateEnrollmentApprovalPolicy(v1beta1.EnrollmentApprovalPolicy{
		ApiVersion: v1beta1.EnrollmentApprovalPolicyAPIVersion,
		Kind:       v1beta1.EnrollmentApprovalPolicyKind,
		Metadata:   v1beta1.ObjectMeta{Name: lo.ToPtr(name)},
		Spec: v1beta1.EnrollmentApprovalPolicySpec{
			Enabled:                true,
			CertificateName:        credentialName,
			MatchExpression:        "true",
			RequireTPMVerification: true,
			DeviceLabels:           labels,
		},
	})
	if err != nil {
		return nil, err
	}
	DeferCleanup(deleteEnrollmentApprovalPolicy, harness, name)
	return policy, nil
}

// deleteEnrollmentApprovalPolicy removes a policy during cleanup.
func deleteEnrollmentApprovalPolicy(harness *e2e.Harness, name string) {
	_ = harness.DeleteEnrollmentApprovalPolicy(name)
}

// resetAgentEnrollmentStatePreservingTPM clears enrollment state while
// keeping the TPM storage file. The swtpm state persists for the VM lifetime,
// so deleting tpm-blob.yaml would make the agent recreate its SRK with
// different authorization and fail with TPM_RC_BAD_AUTH.
func resetAgentEnrollmentStatePreservingTPM(harness *e2e.Harness) error {
	script := `
set -e
systemctl stop flightctl-agent || true
find /var/lib/flightctl -mindepth 1 -maxdepth 1 ! -name 'tpm-blob.yaml' -exec rm -rf {} +
journalctl --rotate || true
systemctl reset-failed flightctl-agent || true
`
	_, err := harness.RunScriptOnVM(script)
	return err
}

// configureVMAgentWithCredential writes the per-test enrollment config and
// certificates while preserving the TPM settings installed by the suite.
func configureVMAgentWithCredential(harness *e2e.Harness, configPath string) error {
	config, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	existing, err := harness.GetAgentConfig()
	if err != nil {
		return err
	}
	if existing == nil {
		existing = &agentcfg.Config{}
	}
	agentConfig := &agentcfg.Config{}
	if err := yaml.Unmarshal(config, agentConfig); err != nil {
		return err
	}
	agentConfig.TPM = existing.TPM
	merged, err := yaml.Marshal(agentConfig)
	if err != nil {
		return err
	}
	certDir := filepath.Join(filepath.Dir(configPath), "certs")
	if _, err := harness.VM.RunSSH([]string{"sudo", "mkdir", "-p", tpmAgentCertsPath}, nil); err != nil {
		return err
	}
	entries, err := os.ReadDir(certDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(certDir, entry.Name()))
		if err != nil {
			return err
		}
		if err := harness.WriteAgentFile(filepath.Join(tpmAgentCertsPath, entry.Name()), string(contents)); err != nil {
			return err
		}
	}
	return harness.WriteAgentFile(tpmAgentConfigPath, string(merged))
}

func runTPMDiagnostic(harness *e2e.Harness) error {
	By("running TPM diagnostic commands inside VM")

	if harness.VM != nil {
		blobOutput, blobErr := harness.VM.RunSSH([]string{"sudo", "cat", "/var/lib/flightctl/tpm-blob.yaml"}, nil)
		if blobErr != nil {
			logrus.Warnf("Failed to read tpm-blob.yaml: %v", blobErr)
		} else {
			logrus.Infof("tpm-blob.yaml contents:\n%s", blobOutput.String())
		}
	}

	// Stop the agent so we have exclusive TPM access
	stopOutput, err := harness.VM.RunSSH([]string{"sudo", "systemctl", "stop", "flightctl-agent"}, nil)
	if err != nil {
		return fmt.Errorf("stopping flightctl-agent: %w (output: %s)", err, stopOutput)
	}

	script := `#!/bin/bash
echo "=== TPM Devices ==="
ls -la /dev/tpm* 2>/dev/null || echo "No TPM devices found"

echo ""
echo "=== TPM Fixed Properties ==="
tpm2_getcap properties-fixed 2>/dev/null || echo "Failed to get fixed properties"

echo ""
echo "=== TPM Variable Properties ==="
tpm2_getcap properties-variable 2>/dev/null || echo "Failed to get variable properties"

echo ""
echo "=== Persistent Handles ==="
tpm2_getcap handles-persistent 2>/dev/null || echo "No persistent handles"

echo ""
echo "=== Persistent EK Handles ==="
echo "RSA EK (0x81010001):"
tpm2_readpublic -c 0x81010001 2>&1 | head -5 || echo "  Not present"
echo "ECC EK (0x81010002):"
tpm2_readpublic -c 0x81010002 2>&1 | head -5 || echo "  Not present"

echo ""
echo "=== NV Indices (EK certs and templates) ==="
tpm2_nvreadpublic 0x01c00002 2>/dev/null && echo "RSA EK cert (0x01c00002): PRESENT" || echo "RSA EK cert (0x01c00002): ABSENT"
tpm2_nvreadpublic 0x01c0000a 2>/dev/null && echo "ECC EK cert (0x01c0000a): PRESENT" || echo "ECC EK cert (0x01c0000a): ABSENT"
tpm2_nvreadpublic 0x01c00004 2>/dev/null && echo "RSA EK template (0x01c00004): PRESENT" || echo "RSA EK template (0x01c00004): ABSENT"
tpm2_nvreadpublic 0x01c0000c 2>/dev/null && echo "ECC EK template (0x01c0000c): PRESENT" || echo "ECC EK template (0x01c0000c): ABSENT"

echo ""
echo "=== Transient Handles ==="
tpm2_getcap handles-transient 2>/dev/null || echo "No transient handles"

echo ""
echo "=== swtpm processes (should be empty for real TPM) ==="
ps aux | grep -i swtpm | grep -v grep || echo "No swtpm processes"

echo ""
echo "=== libvirt session domcapabilities (TPM) ==="
virsh -c qemu:///session domcapabilities 2>/dev/null | grep -A 10 '<tpm' || echo "Failed to get session domcapabilities"

echo ""
echo "=== libvirt session emulator ==="
virsh -c qemu:///session domcapabilities 2>/dev/null | grep '<path>' || echo "Failed"

echo ""
echo "=== libvirt session domain XML (TPM section) ==="
for dom in $(virsh -c qemu:///session list --name 2>/dev/null); do
    echo "Domain: ${dom}"
    virsh -c qemu:///session dumpxml "${dom}" 2>/dev/null | grep -A 5 '<tpm' || echo "  No TPM config"
done
`
	scriptStdin := bytes.NewBufferString(script)
	output, err := harness.VM.RunSSH([]string{"sudo", "bash"}, scriptStdin)
	if err != nil {
		return fmt.Errorf("TPM diagnostic commands failed: %w (output: %s)", err, output)
	}
	if output != nil {
		GinkgoWriter.Printf("%s\n", output.String())
	}

	// Restart the agent
	_, err = harness.VM.RunSSH([]string{"sudo", "systemctl", "start", "flightctl-agent"}, nil)
	if err != nil {
		return fmt.Errorf("restarting flightctl-agent: %w (output: %s)", err, output)
	}
	return nil
}

func runTPMEnrollmentTest(harness *e2e.Harness) {
	By("verifying agent reports TPM usage in logs")
	util.EventuallySlow(harness.ReadPrimaryVMAgentLogs).
		WithArguments(logLookbackDuration, util.FLIGHTCTL_AGENT_SERVICE).
		Should(ContainSubstring("Using TPM-based identity provider"))

	By("waiting for enrollment request with TPM attestation")
	var enrollmentID string

	Eventually(func() error {
		enrollmentID = harness.GetEnrollmentIDFromServiceLogs("flightctl-agent")
		if enrollmentID == "" {
			return errors.New("enrollment ID not found in agent logs")
		}
		logrus.Infof("Enrollment ID found: %s", enrollmentID)
		return nil
	}, util.TIMEOUT, util.POLLING).Should(Succeed())

	Eventually(func() error {
		enrollmentRequest := harness.WaitForEnrollmentRequest(enrollmentID)
		if enrollmentRequest == nil {
			return errors.New("enrollment request not found")
		}
		if enrollmentRequest.Spec.DeviceStatus == nil {
			return errors.New("device status is nil")
		}
		if enrollmentRequest.Spec.DeviceStatus.SystemInfo.IsEmpty() {
			return errors.New("system info is empty")
		}

		err := harness.VerifyEnrollmentTPMAttestationData(enrollmentRequest.Spec.DeviceStatus.SystemInfo)
		if err != nil {
			return err
		}

		logrus.Info("TPM attestation data found in enrollment request")
		return nil
	}, util.TIMEOUT, 5*util.POLLING).Should(Succeed())

	By("verifying TPM verified condition on enrollment request")
	Eventually(func() bool {
		resp, err := harness.Client.GetEnrollmentRequestWithResponse(harness.Context, enrollmentID)
		if err != nil || resp.JSON200 == nil || resp.JSON200.Status == nil {
			return false
		}
		cond := v1beta1.FindStatusCondition(resp.JSON200.Status.Conditions, v1beta1.ConditionTypeEnrollmentRequestTPMVerified)
		if cond == nil {
			return false
		}
		logrus.Infof("EnrollmentRequest TPMVerified condition: status=%s, reason=%s", cond.Status, cond.Reason)
		return cond.Status == v1beta1.ConditionStatusTrue
	}, 5*util.TIMEOUT, 5*util.POLLING).Should(BeTrue(), "EnrollmentRequest should have TPMVerified condition set to True")

	By("approving enrollment and waiting for device online")
	deviceId, _ := harness.EnrollAndWaitForOnlineStatus()

	By("checking TPM key persistence")
	Eventually(func() error {
		_, err := harness.VM.RunSSH([]string{"ls", "-la", "/var/lib/flightctl/tpm-blob.yaml"}, nil)
		return err
	}, util.TIMEOUT, 5*util.POLLING).Should(Succeed())

	By("verifying TPM integrity verification reports Verified status")
	var device *v1beta1.Device
	Eventually(func() bool {
		resp, err := harness.Client.GetDeviceWithResponse(harness.Context, deviceId)
		if err != nil || resp.JSON200 == nil {
			return false
		}
		device = resp.JSON200

		if device.Status == nil {
			return false
		}
		if device.Status.Integrity.Tpm == nil || device.Status.Integrity.DeviceIdentity == nil {
			return false
		}

		logrus.Infof("Integrity status - TPM: %s, DeviceIdentity: %s, Overall: %s",
			device.Status.Integrity.Tpm.Status,
			device.Status.Integrity.DeviceIdentity.Status,
			device.Status.Integrity.Status)

		return device.Status.Integrity.Tpm.Status == v1beta1.DeviceIntegrityCheckStatusVerified &&
			device.Status.Integrity.DeviceIdentity.Status == v1beta1.DeviceIntegrityCheckStatusVerified &&
			device.Status.Integrity.Status == v1beta1.DeviceIntegrityStatusVerified
	}, 2*util.TIMEOUT, 5*util.POLLING).Should(BeTrue(), "TPM integrity verification should reach Verified status")

	By("verifying TPM attestation data is present in device system info")
	err := harness.VerifyDeviceTPMAttestationData(device)
	Expect(err).ToNot(HaveOccurred())

	By("verifying TPM-based identity is used for communication")
	newRenderedVersion, err := harness.PrepareNextDeviceVersion(deviceId)
	Expect(err).ToNot(HaveOccurred())

	testConfig := v1beta1.ConfigProviderSpec{}
	testFilePath := "/tmp/tpm-test-marker"
	testFileContent := fmt.Sprintf("TPM test marker - %d", time.Now().Unix())

	inlineConfig := v1beta1.InlineConfigProviderSpec{
		Name: "tpm-test-config",
		Inline: []v1beta1.FileSpec{
			{
				Path:    testFilePath,
				Content: testFileContent,
				Mode:    lo.ToPtr(0644),
			},
		},
	}
	err = testConfig.FromInlineConfigProviderSpec(inlineConfig)
	Expect(err).ToNot(HaveOccurred())

	err = harness.UpdateDeviceConfigWithRetries(deviceId, []v1beta1.ConfigProviderSpec{testConfig}, newRenderedVersion)
	Expect(err).ToNot(HaveOccurred())

	By("verifying the configuration was applied")
	var configOutput *bytes.Buffer
	configOutput, err = harness.VM.RunSSH([]string{"cat", testFilePath}, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(configOutput.String()).To(ContainSubstring("TPM test marker"))
}

// tpmEnrollmentRequestLookup finds the TPM-verified request for a credential.
type tpmEnrollmentRequestLookup struct {
	harness        *e2e.Harness
	credentialName string
	excludeName    string
	name           string
}

// find returns an error until a request other than the TPM-less one exists.
func (l *tpmEnrollmentRequestLookup) find() error {
	resp, err := l.harness.Client.ListEnrollmentRequestsWithResponse(l.harness.Context, &v1beta1.ListEnrollmentRequestsParams{
		FieldSelector: lo.ToPtr("status.enrollmentCertificateName=" + l.credentialName),
	})
	if err != nil {
		return err
	}
	if resp.JSON200 == nil {
		return fmt.Errorf("enrollment request list unavailable")
	}
	for _, item := range resp.JSON200.Items {
		if item.Metadata.Name != nil && *item.Metadata.Name != l.excludeName {
			l.name = *item.Metadata.Name
			return nil
		}
	}
	return fmt.Errorf("TPM enrollment request not found yet")
}

// tpmVerifiedCheck polls for the TPMVerified condition.
type tpmVerifiedCheck struct {
	harness *e2e.Harness
	name    string
	request *v1beta1.EnrollmentRequest
}

// check reports whether the request carries a true TPMVerified condition.
func (c *tpmVerifiedCheck) check() bool {
	resp, err := c.harness.Client.GetEnrollmentRequestWithResponse(c.harness.Context, c.name)
	if err != nil || resp.JSON200 == nil || resp.JSON200.Status == nil {
		return false
	}
	c.request = resp.JSON200
	if c.request.Status.EnrollmentCertificateName == nil {
		return false
	}
	condition := v1beta1.FindStatusCondition(c.request.Status.Conditions, v1beta1.ConditionTypeEnrollmentRequestTPMVerified)
	return condition != nil && condition.Status == v1beta1.ConditionStatusTrue
}

// deviceIntegrityCheck polls for verified TPM and device-identity integrity.
type deviceIntegrityCheck struct {
	harness *e2e.Harness
	name    string
	device  *v1beta1.Device
}

// verified reports whether both integrity checks and the overall status are verified.
func (c *deviceIntegrityCheck) verified() bool {
	resp, err := c.harness.Client.GetDeviceWithResponse(c.harness.Context, c.name)
	if err != nil || resp.JSON200 == nil || resp.JSON200.Status == nil {
		return false
	}
	c.device = resp.JSON200
	if c.device.Status.Integrity.Tpm == nil || c.device.Status.Integrity.DeviceIdentity == nil {
		return false
	}
	return c.device.Status.Integrity.Tpm.Status == v1beta1.DeviceIntegrityCheckStatusVerified &&
		c.device.Status.Integrity.DeviceIdentity.Status == v1beta1.DeviceIntegrityCheckStatusVerified &&
		c.device.Status.Integrity.Status == v1beta1.DeviceIntegrityStatusVerified
}
