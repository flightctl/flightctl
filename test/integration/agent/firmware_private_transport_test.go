package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/test/harness"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Firmware runtime containment", func() {
	var (
		ctx context.Context
		h   *harness.TestHarness
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)

		var err error
		h, err = harness.NewTestHarness(ctx,
			GinkgoT().TempDir(),
			func(err error) {
				fmt.Fprintf(os.Stderr, "Error in test harness go routine: %v\n", err)
				GinkgoWriter.Printf("Error in go routine: %v\n", err)
				GinkgoRecover()
			},
			harness.WithRedis(redisHost, redisPort, redisPassword),
			harness.WithoutAutoStartAgent())
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		if h != nil {
			h.Cleanup()
		}
	})

	It("When both firmware gates are off it should keep stored firmware dormant without stopping status updates", func() {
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
		}, 6*time.Second, POLLING).Should(Succeed())

		_, err = os.Stat(filepath.Join(h.TestDirPath, "var", "lib", "flightctl", "firmware"))
		Expect(os.IsNotExist(err)).To(BeTrue(), "the firmware runtime directory must not be created")
	})
})
