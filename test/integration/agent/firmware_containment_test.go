package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/test/harness"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

const containmentUpdaterImage = "quay.io/flightctl-test/nvidia-orin-updater:0.1.0"

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type managementRequestCounter struct {
	total          atomic.Int64
	firmwarePolicy atomic.Int64
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func (c *managementRequestCounter) httpClientOption() baseclient.HTTPClientOption {
	return func(client *http.Client) error {
		base := client.Transport
		client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			c.total.Add(1)
			if strings.Contains(r.URL.Path, "firmwarepolicy") {
				c.firmwarePolicy.Add(1)
			}
			return base.RoundTrip(r)
		})
		return nil
	}
}

type podmanShim struct {
	logPath string
}

func installPodmanShim() *podmanShim {
	dir := GinkgoT().TempDir()
	shim := &podmanShim{logPath: filepath.Join(dir, "podman.log")}
	realPodman, err := exec.LookPath("podman")
	Expect(err).ToNot(HaveOccurred())

	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "${PODMAN_SHIM_RECORD_ONLY:-}" = "1" ]; then
  exit 0
fi
exec %q "$@"
`, shim.logPath, realPodman)
	shimPath := filepath.Join(dir, "podman")
	Expect(os.WriteFile(shimPath, []byte(script), 0o600)).To(Succeed())
	Expect(os.Chmod(shimPath, 0o700)).To(Succeed())

	oldPath := os.Getenv("PATH")
	Expect(os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath)).To(Succeed())
	DeferCleanup(func() {
		Expect(os.Setenv("PATH", oldPath)).To(Succeed())
	})
	return shim
}

func (s *podmanShim) lines() []string {
	data, err := os.ReadFile(s.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	Expect(err).ToNot(HaveOccurred())
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func hasField(fields []string, want string) bool {
	for _, field := range fields {
		if field == want {
			return true
		}
	}
	return false
}

func (s *podmanShim) count(match func(fields []string, line string) bool) int {
	count := 0
	for _, line := range s.lines() {
		if match(strings.Fields(line), line) {
			count++
		}
	}
	return count
}

func (s *podmanShim) updaterPulls(image string) int {
	return s.count(func(fields []string, line string) bool {
		return hasField(fields, "pull") && strings.Contains(line, image)
	})
}

func (s *podmanShim) updaterExecutions(image string) int {
	return s.count(func(fields []string, line string) bool {
		return (hasField(fields, "run") || hasField(fields, "create")) && strings.Contains(line, image)
	})
}

func newContainmentHarness(opts ...harness.TestHarnessOption) (*harness.TestHarness, *lockedBuffer) {
	agentLogs := &lockedBuffer{}
	baseOpts := []harness.TestHarnessOption{
		harness.WithRedis(redisHost, redisPort, redisPassword),
		harness.WithAgentLogOutput(agentLogs),
		harness.WithoutAutoStartAgent(),
	}
	h, err := harness.NewTestHarness(suiteCtx, GinkgoT().TempDir(), func(err error) {
		fmt.Fprintf(os.Stderr, "Error in test harness go routine: %v\n", err)
		GinkgoWriter.Printf("Error in go routine: %v\n", err)
		GinkgoRecover()
	}, append(baseOpts, opts...)...)
	Expect(err).ToNot(HaveOccurred())
	return h, agentLogs
}

func eventCountForOrg(ctx context.Context, h *harness.TestHarness) int {
	list, err := h.EventStore.List(ctx, org.DefaultID, store.ListParams{Limit: 1000})
	Expect(err).ToNot(HaveOccurred())
	return len(list.Items)
}

func enrollAndStopAgent(h *harness.TestHarness) *domain.Device {
	h.StartAgent()
	device := enrollAndWaitForDevice(h, testutil.TestEnrollmentApproval())
	Eventually(h.AgentDownloadedCertificate, TIMEOUT, POLLING).Should(BeTrue())
	h.StopAgent()
	return device
}

func expectPrivateRoutesAbsent(ctx context.Context, h *harness.TestHarness, deviceName string) {
	before, err := h.DeviceStore.Get(ctx, org.DefaultID, deviceName)
	Expect(err).ToNot(HaveOccurred())
	beforeEvents := eventCountForOrg(ctx, h)
	beforeDevices, err := h.DeviceStore.List(ctx, org.DefaultID, devicestore.DeviceListParams{})
	Expect(err).ToNot(HaveOccurred())

	client, err := baseclient.NewHTTPClientFromConfig(h.AgentConfig().ManagementService.Config.DeepCopy())
	Expect(err).ToNot(HaveOccurred())

	calls := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/internal/devices/" + deviceName + "/rendered"},
		{method: http.MethodPut, path: "/internal/devices/" + deviceName + "/status", body: `{"apiVersion":"v1beta1","kind":"Device","metadata":{"name":"` + deviceName + `"},"status":{}}`},
		{method: http.MethodPost, path: "/internal/enrollmentrequests", body: `{"metadata":{"name":"request"},"spec":{"csr":"csr"}}`},
		{method: http.MethodGet, path: "/internal/devices/" + deviceName + "/firmwarepolicy"},
		{method: http.MethodPut, path: "/internal/devices/" + deviceName + "/firmwarepolicy", body: `{}`},
	}

	for _, call := range calls {
		var body io.Reader
		if call.body != "" {
			body = strings.NewReader(call.body)
		}
		req, err := http.NewRequestWithContext(ctx, call.method, h.AgentEndpoint+call.path, body)
		Expect(err).ToNot(HaveOccurred())
		if call.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusNotFound), "%s %s", call.method, call.path)
	}

	after, err := h.DeviceStore.Get(ctx, org.DefaultID, deviceName)
	Expect(err).ToNot(HaveOccurred())
	Expect(after.Status).To(Equal(before.Status))
	Expect(eventCountForOrg(ctx, h)).To(Equal(beforeEvents))
	afterDevices, err := h.DeviceStore.List(ctx, org.DefaultID, devicestore.DeviceListParams{})
	Expect(err).ToNot(HaveOccurred())
	Expect(afterDevices.Items).To(HaveLen(len(beforeDevices.Items)))
}

var _ = Describe("Firmware runtime containment", func() {
	Context("private agent routes", func() {
		var (
			ctx context.Context
			h   *harness.TestHarness
		)

		AfterEach(func() {
			if h != nil {
				h.Cleanup()
			}
		})

		It("When both firmware gates are off it should return 404 for every private route without side effects", func() {
			ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
			h, _ = newContainmentHarness()
			device := enrollAndStopAgent(h)

			expectPrivateRoutesAbsent(ctx, h, *device.Metadata.Name)
		})

		It("When both firmware gates are on it should still return 404 for every private route without side effects", func() {
			ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
			h, _ = newContainmentHarness(harness.WithServerFirmwareGate(), harness.WithAgentFirmwareGate())
			Expect(h.AgentConfig().Firmware.Enabled).To(BeTrue())
			device := enrollAndStopAgent(h)

			expectPrivateRoutesAbsent(ctx, h, *device.Metadata.Name)
		})
	})

	Context("agent runtime", func() {
		var (
			ctx       context.Context
			h         *harness.TestHarness
			agentLogs *lockedBuffer
		)

		BeforeEach(func() {
			ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
			h, agentLogs = newContainmentHarness()
		})

		AfterEach(func() {
			if h != nil {
				h.Cleanup()
			}
		})

		It("When both firmware gates are off it should keep stored firmware dormant without blocking ordinary updates", func() {
			Expect(h.AgentConfig().Firmware.Enabled).To(BeFalse())

			requests := &managementRequestCounter{}
			h.AgentConfig().ManagementService.Config.AddHTTPOptions(requests.httpClientOption())
			shim := installPodmanShim()

			versionOutput, err := exec.Command("podman", "--version").CombinedOutput()
			Expect(err).ToNot(HaveOccurred())
			Expect(string(versionOutput)).To(ContainSubstring("podman version"))
			Expect(shim.lines()).To(ContainElement(ContainSubstring("--version")))

			bootIDDir := filepath.Join(h.TestDirPath, "proc", "sys", "kernel", "random")
			Expect(os.MkdirAll(bootIDDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(bootIDDir, "boot_id"), []byte("c4070599-f0f0-472d-8084-09b7274ebf18\n"), 0o600)).To(Succeed())

			device := enrollAndStopAgent(h)
			deviceName := *device.Metadata.Name

			var bootID string
			Eventually(func() string {
				current, status := h.Device.GetDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName)
				if status.Code != 200 || current.Status == nil {
					return ""
				}
				bootID = current.Status.SystemInfo.BootID
				return bootID
			}, TIMEOUT, POLLING).ShouldNot(BeEmpty())

			_, _, _, err = h.DeviceStore.Mutate(ctx, org.DefaultID, deviceName, nil, func(mutation *devicestore.DeviceMutation) error {
				if err := mutation.RequireExisting(); err != nil {
					return err
				}
				if mutation.Device.Spec == nil {
					mutation.Device.Spec = &domain.DeviceSpec{}
				}
				mutation.Device.Spec.Firmware = &domain.FirmwareSpec{
					Updater: domain.FirmwareUpdaterSpec{
						Name:    "nvidia-orin",
						Version: "0.1.0",
						Config:  map[string]any{},
					},
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			for _, name := range []string{"current.json", "desired.json"} {
				path := filepath.Join(h.TestDirPath, "var", "lib", "flightctl", name)
				Eventually(func() bool {
					_, err := os.Stat(path)
					return err == nil
				}, TIMEOUT, POLLING).Should(BeTrue())

				data, err := os.ReadFile(path)
				Expect(err).ToNot(HaveOccurred())
				var cached domain.Device
				Expect(json.Unmarshal(data, &cached)).To(Succeed())
				if cached.Spec == nil {
					cached.Spec = &domain.DeviceSpec{}
				}
				cached.Spec.Firmware = &domain.FirmwareSpec{
					Updater: domain.FirmwareUpdaterSpec{
						Name:    "nvidia-orin",
						Version: "0.1.0",
						Config:  map[string]any{},
					},
				}
				data, err = json.Marshal(cached)
				Expect(err).ToNot(HaveOccurred())
				Expect(os.WriteFile(path, data, 0o600)).To(Succeed())
			}

			h.StartAgent()

			var beforeStatusVersion int64
			Eventually(func() bool {
				current, status := h.Device.GetDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName)
				if status.Code != http.StatusOK || current.Status == nil || current.Status.AgentStatusVersion == nil {
					return false
				}
				beforeStatusVersion = *current.Status.AgentStatusVersion
				return true
			}, TIMEOUT, POLLING).Should(BeTrue())

			const configPath = "/etc/firmware-gate-ordinary"
			provider := v1beta1.ConfigProviderSpec{}
			Expect(provider.FromInlineConfigProviderSpec(v1beta1.InlineConfigProviderSpec{
				Name: "ordinary-config",
				Inline: []v1beta1.FileSpec{{
					Path:    configPath,
					Content: "applied",
					Mode:    lo.ToPtr(0600),
					User:    v1beta1.Username(strconv.Itoa(os.Getuid())),
					Group:   strconv.Itoa(os.Getgid()),
				}},
			})).To(Succeed())
			providers := []v1beta1.ConfigProviderSpec{provider}
			updated, getStatus := h.Device.GetDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName)
			Expect(getStatus.Code).To(BeEquivalentTo(http.StatusOK), getStatus.Message)
			if updated.Spec == nil {
				updated.Spec = &domain.DeviceSpec{}
			}
			updated.Spec.Config = &providers
			_, replaceStatus := h.Device.ReplaceDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName, *updated, nil, false, false)
			Expect(replaceStatus.Code).To(BeEquivalentTo(http.StatusOK), replaceStatus.Message)

			renderedConfig, err := json.Marshal(providers)
			Expect(err).ToNot(HaveOccurred())
			renderStatus := h.Device.UpdateRenderedDevice(h.Context, org.DefaultID, deviceName, string(renderedConfig), "", "", "firmware-gate-ordinary-render", "", nil, false, nil)
			Expect(renderStatus.Code).To(BeEquivalentTo(http.StatusOK), renderStatus.Message)

			waitForFile(configPath, deviceName, h.TestDirPath, lo.ToPtr("applied"), lo.ToPtr(0600))

			Eventually(func() bool {
				current, status := h.Device.GetDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName)
				return status.Code == http.StatusOK && current.Status != nil &&
					current.Status.AgentStatusVersion != nil && *current.Status.AgentStatusVersion > beforeStatusVersion
			}, TIMEOUT, POLLING).Should(BeTrue())

			Consistently(func(g Gomega) {
				current, status := h.Device.GetDevice(h.AuthenticatedContext(h.Context), org.DefaultID, deviceName)
				g.Expect(status.Code).To(Equal(int32(200)), status.Message)
				g.Expect(current.Status).ToNot(BeNil())
				g.Expect(current.Status.Firmware).To(BeNil())
				g.Expect(current.Status.SystemInfo.BootID).To(Equal(bootID))
				if condition := v1beta1.FindStatusCondition(current.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating); condition != nil {
					g.Expect(condition.Reason).ToNot(Equal("FirmwareAdmissionHeld"))
				}
			}, 6*time.Second, POLLING).Should(Succeed())

			h.StopAgent()

			Expect(agentLogs.String()).ToNot(ContainSubstring("firmware policy"))
			Expect(agentLogs.String()).ToNot(ContainSubstring("FirmwareAdmissionHeld"))
			Expect(agentLogs.String()).ToNot(ContainSubstring("firmware runtime"))

			_, err = os.Stat(filepath.Join(h.TestDirPath, "var", "lib", "flightctl", "firmware"))
			Expect(os.IsNotExist(err)).To(BeTrue(), "the firmware runtime directory must not be created")

			Expect(requests.total.Load()).To(BeNumerically(">", 0), "the request counter must observe ordinary management traffic")
			Expect(requests.firmwarePolicy.Load()).To(BeZero(), "no firmware-policy request may be made")
			Expect(shim.updaterPulls(containmentUpdaterImage)).To(BeZero(), "the updater image must not be pulled")
			Expect(shim.updaterExecutions(containmentUpdaterImage)).To(BeZero(), "the updater must not run")

			events, err := h.EventStore.List(ctx, org.DefaultID, store.ListParams{Limit: 1000})
			Expect(err).ToNot(HaveOccurred())
			for _, event := range events.Items {
				text := strings.ToLower(string(event.Reason) + " " + event.Message)
				Expect(text).ToNot(ContainSubstring("firmware"))
			}
		})
	})

	Context("podman shim counters", func() {
		It("When updater commands are exercised it should count matching pulls and executions", func() {
			shim := installPodmanShim()

			versionOutput, err := exec.Command("podman", "--version").CombinedOutput()
			Expect(err).ToNot(HaveOccurred())
			Expect(string(versionOutput)).To(ContainSubstring("podman version"))
			Expect(shim.lines()).To(ContainElement(ContainSubstring("--version")))

			pull := exec.Command("podman", "pull", containmentUpdaterImage)
			pull.Env = append(os.Environ(), "PODMAN_SHIM_RECORD_ONLY=1")
			Expect(pull.Run()).To(Succeed())

			run := exec.Command("podman", "run", "--rm", containmentUpdaterImage)
			run.Env = append(os.Environ(), "PODMAN_SHIM_RECORD_ONLY=1")
			Expect(run.Run()).To(Succeed())

			Expect(shim.updaterPulls(containmentUpdaterImage)).To(Equal(1))
			Expect(shim.updaterExecutions(containmentUpdaterImage)).To(Equal(1))
		})
	})
})
