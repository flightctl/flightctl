package registry_config_test

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentconfig "github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/samber/lo"
)

const (
	legacyAgentEnv    = "FLIGHTCTL_E2E_LEGACY_AGENT_BIN"
	legacyAgentCommit = "ec07729a7"
	stockAgentPath    = "/usr/bin/flightctl-agent"
)

func testRegistryCapabilityRecovery(ctx SpecContext) {
	const dropIn = "90-e2e-legacy-agent.conf"
	harness := e2e.GetWorkerHarness()

	By("Starting the real pre-capability agent under the existing unit and enrolling it once")
	legacyPath, legacyVersion := installLegacyRegistryAgent(ctx, harness)
	restoreUnit := func() error {
		_, err := harness.VM.RunSSH([]string{"sudo", "rm", "-f", "/etc/systemd/system/flightctl-agent.service.d/" + dropIn}, nil)
		if err != nil {
			return err
		}
		return harness.VMDaemonReload()
	}
	restoredStock := false
	DeferCleanup(func() {
		if !restoredStock {
			Expect(harness.StopFlightCtlAgent()).To(Succeed())
			Expect(restoreUnit()).To(Succeed())
		}
	})
	Expect(harness.CreateAgentDropIn(dropIn, "[Service]\nExecStart=\nExecStart="+legacyPath+"\n")).To(Succeed())
	Expect(harness.VMDaemonReload()).To(Succeed())
	Expect(harness.StartFlightCtlAgent()).To(Succeed())
	verifyAgentExecutable(ctx, harness, legacyPath)
	deviceID, _ := harness.EnrollAndWaitForOnlineStatus()
	baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
	Expect(err).NotTo(HaveOccurred())
	device, err := harness.GetDevice(deviceID)
	Expect(err).NotTo(HaveOccurred())
	Expect(device.Status.SystemInfo.AgentVersion).To(Equal(legacyVersion))
	Expect(lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported)).To(BeFalse())
	Expect(device.Metadata.CreationTimestamp).NotTo(BeNil())
	creationTime := device.Metadata.CreationTimestamp
	certPath := filepath.Join(agentconfig.DefaultDataDir, agentconfig.DefaultCertsDirName, agentconfig.GeneratedCertFile)
	managementCert := guestFileSHA256(ctx, harness, certPath)
	Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())

	By("Assigning an uncached private workload once and observing the server-side capability hold")
	scope := "registry-config/" + harness.GetTestIDFromContext()
	image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/recover", registry.URL+"/"+workloadBase, scope, "sleep", "3600")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(image.remove, registry.URL)
	Expect(image.checkAbsent(harness)).To(Succeed())
	endpoint := registry.Authenticated
	Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
	Expect(createRegistryRepository(harness, "recover-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort,
		endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
	app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
	Expect(err).NotTo(HaveOccurred())
	since := time.Now()
	Expect(harness.UpdateDeviceWithRetries(deviceID, setRegistryApps(app))).To(Succeed())
	harness.WaitForDeviceContents(deviceID, "registry resources are held for an incompatible agent", func(device *v1beta1.Device) bool {
		if device.Status == nil {
			return false
		}
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
		return condition != nil && condition.Status == v1beta1.ConditionStatusFalse && condition.Reason == "UnsupportedCapabilities" &&
			strings.Contains(condition.Message, "registry configuration resources")
	}, util.TIMEOUT_5M)
	blocked, err := harness.GetDevice(deviceID)
	Expect(err).NotTo(HaveOccurred())
	Expect(lo.FromPtr(blocked.Status.SystemInfo.ConfigResourcesSupported)).To(BeFalse())
	Expect(blocked.Version()).To(Equal(strconv.Itoa(baseline)))
	applied, err := e2e.GetRenderedVersion(blocked)
	Expect(err).NotTo(HaveOccurred())
	Expect(applied).To(Equal(baseline))
	requests, err := endpoint.Requests(ctx, image.repository, since)
	Expect(err).NotTo(HaveOccurred())
	Expect(requests).NotTo(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Method": Equal(http.MethodGet)})))
	Expect(image.checkAbsent(harness)).To(Succeed())
	Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())

	By("Restarting the same systemd unit with its stock binary and leaving the enrollment and workload unchanged")
	Expect(restoreUnit()).To(Succeed())
	since = time.Now()
	Expect(harness.RestartFlightCtlAgent()).To(Succeed())
	restoredStock = true
	verifyAgentExecutable(ctx, harness, stockAgentPath)
	harness.WaitForDeviceContents(deviceID, "the compatible agent applies the formerly held version", func(device *v1beta1.Device) bool {
		if device.Status == nil || !lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported) {
			return false
		}
		compatible := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceAgentCompatible)
		valid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		applied, err := e2e.GetRenderedVersion(device)
		return compatible != nil && compatible.Status == v1beta1.ConditionStatusTrue && valid != nil && valid.Status == v1beta1.ConditionStatusTrue &&
			err == nil && applied > baseline && device.Version() == strconv.Itoa(applied)
	}, util.TIMEOUT_5M)
	Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

	By("Verifying authenticated recovery without re-enrollment or republishing the device spec")
	Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
	recovered, err := harness.GetDevice(deviceID)
	Expect(err).NotTo(HaveOccurred())
	Expect(recovered.Status.SystemInfo.AgentVersion).NotTo(Equal(legacyVersion))
	Expect(recovered.Metadata.CreationTimestamp).To(Equal(creationTime))
	Expect(recovered.Metadata.Generation).To(Equal(blocked.Metadata.Generation))
	Expect(recovered.Spec).To(Equal(blocked.Spec))
	Expect(guestFileSHA256(ctx, harness, certPath)).To(Equal(managementCert))
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "stat", "-c", "%U:%a", authFile}, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out.String())).To(Equal("root:600"))
}

func installLegacyRegistryAgent(ctx SpecContext, harness *e2e.Harness) (path, version string) {
	GinkgoHelper()
	fixture := os.Getenv(legacyAgentEnv)
	Expect(fixture).NotTo(BeEmpty(), "set %s to the pre-capability agent built from %s (see the suite README)", legacyAgentEnv, legacyAgentCommit)
	data, err := os.ReadFile(fixture)
	Expect(err).NotTo(HaveOccurred())
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "mktemp", "-d", "/var/lib/flightctl-e2e-legacy.XXXXXXXX"}, nil)
	Expect(err).NotTo(HaveOccurred())
	dir := strings.TrimSpace(out.String())
	path = filepath.Join(dir, "flightctl-agent")
	DeferCleanup(func() error {
		_, err := harness.VM.RunSSH([]string{"sudo", "rmdir", dir}, nil)
		return err
	})
	DeferCleanup(func() error {
		_, err := harness.VM.RunSSH([]string{"sudo", "rm", "-f", path}, nil)
		return err
	})
	_, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "tee", path, ">/dev/null"}, bytes.NewBuffer(data))
	Expect(err).NotTo(HaveOccurred())
	_, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "chmod", "0755", path}, nil)
	Expect(err).NotTo(HaveOccurred())
	_, err = harness.RunScriptOnVM(fmt.Sprintf("set -e\nif [ -e /sys/fs/selinux/enforce ]; then chcon --reference=%s %s; fi\n", stockAgentPath, path))
	Expect(err).NotTo(HaveOccurred())
	// Running the version subcommand verifies the binary works on the guest architecture.
	out, err = harness.VM.RunSSHContext(ctx, []string{"sudo", path, "version"}, nil)
	Expect(err).NotTo(HaveOccurred())
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	Expect(lines).To(ContainElement("Git Commit: " + legacyAgentCommit))
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "Agent Version: "); ok {
			version = value
		}
	}
	Expect(version).NotTo(BeEmpty())
	return path, version
}

func verifyAgentExecutable(ctx SpecContext, harness *e2e.Harness, wantedPath string) {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx, []string{"systemctl", "show", "flightctl-agent", "--property=MainPID", "--value"}, nil)
	Expect(err).NotTo(HaveOccurred())
	pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	Expect(err).NotTo(HaveOccurred())
	Expect(pid).To(BeNumerically(">", 0))
	out, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "readlink", fmt.Sprintf("/proc/%d/exe", pid)}, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out.String())).To(Equal(wantedPath))
}
