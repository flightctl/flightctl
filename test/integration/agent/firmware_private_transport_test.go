package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/test/harness"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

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

var _ = Describe("Firmware runtime containment", func() {
	var (
		ctx       context.Context
		h         *harness.TestHarness
		agentLogs *lockedBuffer
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		agentLogs = &lockedBuffer{}

		var err error
		h, err = harness.NewTestHarness(ctx,
			GinkgoT().TempDir(),
			func(err error) {
				fmt.Fprintf(os.Stderr, "Error in test harness go routine: %v\n", err)
				GinkgoWriter.Printf("Error in go routine: %v\n", err)
				GinkgoRecover()
			},
			harness.WithRedis(redisHost, redisPort, redisPassword),
			harness.WithAgentLogOutput(agentLogs),
			harness.WithoutAutoStartAgent())
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		if h != nil {
			h.Cleanup()
		}
	})

	It("When both firmware gates are off it should keep stored firmware dormant without blocking ordinary updates", func() {
		Expect(h.AgentConfig().Firmware.Enabled).To(BeFalse())

		bootIDDir := filepath.Join(h.TestDirPath, "proc", "sys", "kernel", "random")
		Expect(os.MkdirAll(bootIDDir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bootIDDir, "boot_id"), []byte("c4070599-f0f0-472d-8084-09b7274ebf18\n"), 0o600)).To(Succeed())

		h.StartAgent()

		device := enrollAndWaitForDevice(h, testutil.TestEnrollmentApproval())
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

		Eventually(func() bool {
			lastSeen, err := h.DeviceStore.GetLastSeen(ctx, org.DefaultID, deviceName)
			return err == nil && lastSeen != nil
		}, TIMEOUT, POLLING).Should(BeTrue())

		h.StopAgent()

		before, err := h.DeviceStore.GetLastSeen(ctx, org.DefaultID, deviceName)
		Expect(err).ToNot(HaveOccurred())
		Expect(before).ToNot(BeNil())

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

		// A standalone device has no rollout controller, so publish the rendered
		// config explicitly. With the firmware gate off this must not be held even
		// though the stored device spec still carries firmware.
		renderedConfig, err := json.Marshal(providers)
		Expect(err).ToNot(HaveOccurred())
		renderStatus := h.Device.UpdateRenderedDevice(h.Context, org.DefaultID, deviceName, string(renderedConfig), "", "", "firmware-gate-ordinary-render", "", nil, false, nil)
		Expect(renderStatus.Code).To(BeEquivalentTo(http.StatusOK), renderStatus.Message)

		h.StartAgent()

		waitForFile(configPath, deviceName, h.TestDirPath, lo.ToPtr("applied"), lo.ToPtr(0600))

		Eventually(func() time.Time {
			lastSeen, err := h.DeviceStore.GetLastSeen(ctx, org.DefaultID, deviceName)
			if err != nil || lastSeen == nil {
				return time.Time{}
			}
			return *lastSeen
		}, TIMEOUT, POLLING).Should(BeTemporally(">", *before))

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

		Consistently(agentLogs.String, 6*time.Second, POLLING).ShouldNot(ContainSubstring("firmware policy"))
		Expect(agentLogs.String()).ToNot(ContainSubstring("FirmwareAdmissionHeld"))
		Expect(agentLogs.String()).ToNot(ContainSubstring("Pulling image"))

		_, err = os.Stat(filepath.Join(h.TestDirPath, "var", "lib", "flightctl", "firmware"))
		Expect(os.IsNotExist(err)).To(BeTrue(), "the firmware runtime directory must not be created")
	})
})
