package registry_config_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentclientwrapper "github.com/flightctl/flightctl/internal/agent/client"
	agentcfg "github.com/flightctl/flightctl/internal/agent/config"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	baseclient "github.com/flightctl/flightctl/internal/client"
	pkglog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

const (
	// vmAgentConfigPath is the agent configuration installed on the e2e guest.
	vmAgentConfigPath = "/etc/flightctl/config.yaml"
	// vmDeviceCertPath and vmDeviceKeyPath hold the enrolled device certificate
	// the agent uses for its management connection.
	vmDeviceCertPath = "/var/lib/flightctl/certs/agent.crt"
	vmDeviceKeyPath  = "/var/lib/flightctl/certs/agent.key"
)

var _ = Describe("Registry configuration capability gating", Label(registryLabel, "agent"), func() {
	It("When the agent does not report configResources support it should hold registry renders while ordinary files keep rendering", func(ctx SpecContext) {
		deviceID, scope, err := enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())

		By("Stopping the agent and taking over status reporting with the device certificate")
		Expect(harness.StopFlightCtlAgent()).To(Succeed())
		deviceClient, err := newDeviceStatusClient(harness)
		Expect(err).NotTo(HaveOccurred())

		By("Clearing the reported configResources capability from the stored device status")
		patch := v1beta1.PatchRequest{{
			Op:    "replace",
			Path:  "/status/systemInfo/configResourcesSupported",
			Value: false,
		}}
		response, err := deviceClient.PatchDeviceStatusWithApplicationJSONPatchPlusJSONBodyWithResponse(ctx, deviceID, patch)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.StatusCode()).To(Equal(http.StatusOK), "patch device status as the device: %s", response.Body)
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Status.SystemInfo.ConfigResourcesSupported).To(Equal(lo.ToPtr(false)),
			"the stored capability report must read as unsupported")

		By("Publishing a private workload whose enabled Repository requires registry delivery")
		image, err := publishRegistryWorkload(ctx, scope+"/capability")
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkFixtureCredentials(harness, registry.Authenticated)).To(Succeed())
		Expect(createRegistryRepository(harness, "capability-"+harness.GetTestIDFromContext(), scope+"/capability",
			registry.Authenticated.HostPort, registry.Authenticated.Username, registry.Authenticated.Password, v1beta1.Read, true)).To(Succeed())
		baseline, err := publishedRenderedVersion(ctx, harness, deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Requesting the registry-needing workload and observing the capability hold")
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.UpdateDeviceWithRetries(deviceID, setRegistryApps(app))).To(Succeed())
		Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the capability hold", capabilityHoldCondition())).To(Succeed())
		published, err := publishedRenderedVersion(ctx, harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(Equal(baseline), "a capability-held render must retain the last successful rendered version")

		By("Replacing the workload with ordinary files and verifying the render still publishes")
		marker := "/var/tmp/capability-" + harness.GetTestIDFromContext() + ".txt"
		inlineConfig, err := util.BuildInlineConfigSpec("capability-config", marker, "unsupported agent file\n", rootUser)
		Expect(err).NotTo(HaveOccurred())
		fileOnlyUpdate := registryDeviceUpdate{apps: []v1beta1.ApplicationProviderSpec{}, config: inlineConfig}
		Expect(harness.UpdateDeviceWithRetries(deviceID, fileOnlyUpdate.apply)).To(Succeed())
		Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the recovered file-only render", capabilityCompatibleCondition())).To(Succeed())
		published, err = publishedRenderedVersion(ctx, harness, deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(BeNumerically(">", baseline), "an ordinary file-only render must publish without reported support")
	})
})

// newDeviceStatusClient builds an agent API client authenticating with the enrolled
// device certificate, so the spec can keep reporting status after the agent is stopped.
func newDeviceStatusClient(h *e2e.Harness) (*agentclient.ClientWithResponses, error) {
	config, err := vmAgentConfig(h)
	if err != nil {
		return nil, err
	}
	server := config.ManagementService.Service.Server
	caData := config.ManagementService.Service.CertificateAuthorityData
	if server == "" {
		// An empty management section falls back to the enrollment service, the
		// same defaulting the agent applies to its own config.
		server = config.EnrollmentService.Service.Server
		caData = config.EnrollmentService.Service.CertificateAuthorityData
	}
	if server == "" {
		return nil, fmt.Errorf("agent config on the VM names no management server")
	}
	certPEM, err := readVMFile(h, vmDeviceCertPath)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readVMFile(h, vmDeviceKeyPath)
	if err != nil {
		return nil, err
	}
	clientConfig := &baseclient.Config{
		Service: baseclient.Service{
			Server:                   server,
			CertificateAuthorityData: caData,
		},
		AuthInfo: baseclient.AuthInfo{
			ClientCertificateData: certPEM,
			ClientKeyData:         keyPEM,
		},
	}
	return agentclientwrapper.NewFromConfig(clientConfig, pkglog.NewPrefixLogger("registry-capability-e2e"))
}

// vmAgentConfig reads and parses the agent configuration installed on the VM.
func vmAgentConfig(h *e2e.Harness) (*agentcfg.Config, error) {
	raw, err := readVMFile(h, vmAgentConfigPath)
	if err != nil {
		return nil, err
	}
	config := &agentcfg.Config{}
	if err := yaml.Unmarshal(raw, config); err != nil {
		return nil, fmt.Errorf("parse agent config %s: %w", vmAgentConfigPath, err)
	}
	return config, nil
}

// readVMFile returns the contents of a root-owned file on the guest.
func readVMFile(h *e2e.Harness, path string) ([]byte, error) {
	out, err := h.VM.RunSSH([]string{"sudo", "cat", path}, nil)
	if err != nil {
		return nil, fmt.Errorf("read %s from the VM: %w", path, err)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// publishedRenderedVersion reads the server-published rendered version through the
// admin API, so observation does not depend on the stopped agent acknowledging it.
func publishedRenderedVersion(ctx context.Context, h *e2e.Harness, deviceID string) (int, error) {
	response, err := h.Client.GetRenderedDeviceWithResponse(ctx, deviceID, nil)
	if err != nil {
		return -1, err
	}
	if response.JSON200 == nil {
		return -1, fmt.Errorf("get rendered device %s: HTTP %d", deviceID, response.StatusCode())
	}
	version, err := strconv.Atoi(response.JSON200.Version())
	if err != nil {
		return -1, fmt.Errorf("rendered device %s has no version annotation: %w", deviceID, err)
	}
	return version, nil
}

// capabilityHoldCondition checks that the render is held for missing configResources
// support: the agent-compatibility condition is false while the spec itself stays valid.
func capabilityHoldCondition() func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		compatible := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
		if compatible == nil || compatible.Status != v1beta1.ConditionStatusFalse || compatible.Reason != "UnsupportedCapabilities" {
			return fmt.Errorf("device has no agent-compatibility hold: %+v", compatible)
		}
		if !strings.Contains(compatible.Message, "registry configuration resources") ||
			!strings.Contains(compatible.Message, "Upgrade the agent") {
			return fmt.Errorf("hold message must describe the missing registry capability: %q", compatible.Message)
		}
		specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		if specValid != nil && specValid.Status == v1beta1.ConditionStatusFalse {
			return fmt.Errorf("a capability hold must not invalidate the device spec: %+v", specValid)
		}
		return nil
	}
}

// capabilityCompatibleCondition checks that a successful file-only render cleared the
// capability hold and left the device spec valid.
func capabilityCompatibleCondition() func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		compatible := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
		if compatible == nil || compatible.Status != v1beta1.ConditionStatusTrue || compatible.Reason != "Compatible" {
			return fmt.Errorf("device has not recovered from the capability hold: %+v", compatible)
		}
		specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		if specValid == nil || specValid.Status != v1beta1.ConditionStatusTrue {
			return fmt.Errorf("the file-only render must keep the device spec valid: %+v", specValid)
		}
		return nil
	}
}
