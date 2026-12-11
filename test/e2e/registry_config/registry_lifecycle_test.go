package registry_config_test

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Registry configuration during preparation and rollback", Label(registryLabel, "agent"), func() {
	var harness *e2e.Harness
	var deviceID, scope string

	BeforeEach(func(ctx SpecContext) {
		harness = e2e.GetWorkerHarness()
		var err error
		deviceID, scope, err = enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
	})

	It("prefetches a private workload while the update schedule holds application", func(ctx SpecContext) {
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		marker := "/var/tmp/registry-gate-" + harness.GetTestIDFromContext()
		Expect(harness.PathDoesNotExistOnDevice(marker)).To(Succeed())

		By("Preparing an uncached private workload and an update window that has already closed")
		image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/gated", registry.URL+"/"+workloadBase, scope, "sleep", "3600")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(image.remove, registry.URL)
		Expect(image.checkAbsent(harness)).To(Succeed())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		Expect(createRegistryRepository(harness, "gated-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort,
			endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		config, err := util.BuildInlineConfigSpec("pending-config", marker, "pending update\n", rootUser)
		Expect(err).NotTo(HaveOccurred())

		out, err := harness.VM.RunSSHContext(ctx, []string{"date", "-u", "+%s"}, nil)
		Expect(err).NotTo(HaveOccurred())
		seconds, err := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64)
		Expect(err).NotTo(HaveOccurred())
		guestNow := time.Unix(seconds, 0).UTC()
		Expect(time.Now()).To(BeTemporally("~", guestNow, util.TIMEOUT), "guest clock must agree with registry observation time")
		yesterday := guestNow.AddDate(0, 0, -1)
		schedule := v1beta1.UpdateSchedule{
			At: fmt.Sprintf("0 0 %d %d *", yesterday.Day(), yesterday.Month()), StartGraceDuration: "1m", TimeZone: lo.ToPtr(v1beta1.TimeZone("UTC")),
		}

		By("Assigning the workload and sentinel with downloads open but application held")
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			setRegistryApps(app)(device)
			e2e.SetDeviceConfig(config)(device)
			device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{UpdateSchedule: &schedule}
		})).To(Succeed())

		By("Verifying the ready rendered version has prefetched the private image without applying the update")
		harness.WaitForDeviceContents(deviceID, "the fresh version is ReadyToUpdate", func(device *v1beta1.Device) bool {
			desired, err := strconv.Atoi(device.Version())
			if err != nil || desired <= baseline || device.Status == nil {
				return false
			}
			condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
			return condition != nil && condition.Status == v1beta1.ConditionStatusTrue && condition.Reason == string(v1beta1.UpdateStateReadyToUpdate) &&
				strings.HasSuffix(condition.Message, "renderedVersion: "+device.Version())
		}, util.TIMEOUT_5M)
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
		_, err = harness.RunShellAsUserOnVM(rootUser, "podman image exists '"+image.reference()+"'")
		Expect(err).NotTo(HaveOccurred(), "the prefetched image must be in the guest cache")
		Expect(harness.PathDoesNotExistOnDevice(marker)).To(Succeed())
		Expect(runningRegistryContainers(harness, image)).To(BeEmpty(), "the prefetched workload must not be running")
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(baseline))
		Expect(device.Status.Applications).To(BeEmpty())
	})

	It("rolls back provisional registry trust after a configuration write fails", func(ctx SpecContext) {
		const name = "ca-workload"

		By("Committing a workload with working scoped trust for its anonymous registry")
		committedEndpoint, committedImage, err := rollbackRegistryFixture(ctx, harness, scope+"/committed", "committed")
		Expect(err).NotTo(HaveOccurred())
		app, err := e2e.NewContainerApplicationSpec(name, committedImage.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		Expect(committedImage.checkPull(ctx, committedEndpoint.RegistryEndpoint, since, "", "https")).To(Succeed())
		Expect(checkDeliveredRegistryCA(ctx, harness, committedEndpoint)).To(Succeed())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Creating a fresh CA-only endpoint and a guest-local read-only config destination")
		provisionalEndpoint, provisionalImage, err := rollbackRegistryFixture(ctx, harness, scope+"/provisional", "provisional")
		Expect(err).NotTo(HaveOccurred())
		blockedDir, err := mountReadOnlyConfigDir(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		blockedFile := filepath.Join(blockedDir, "sentinel")
		Expect(harness.PathDoesNotExistOnDevice(blockedFile)).To(Succeed())
		config, err := util.BuildInlineConfigSpec("blocked-config", blockedFile, "failed update\n", rootUser)
		Expect(err).NotTo(HaveOccurred())
		app, err = e2e.NewContainerApplicationSpec(name, provisionalImage.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		By("Requesting the fresh image together with the ordinary configuration write that must fail")
		since = time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			setRegistryApps(app)(device)
			e2e.SetDeviceConfig(config)(device)
		})).To(Succeed())
		harness.WaitForDeviceContents(deviceID, "terminal rollback after the intended config write failed", func(device *v1beta1.Device) bool {
			if device.Status == nil || lo.FromPtr(device.Status.UpdateContext) != v1beta1.DeviceUpdateContextRollbackCompleted {
				return false
			}
			condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
			return condition != nil && condition.Status == v1beta1.ConditionStatusFalse && condition.Reason == string(v1beta1.UpdateStateError) &&
				strings.Contains(condition.Message, "config failed for "+blockedFile)
		}, util.TIMEOUT_5M)

		By("Proving fresh HTTPS prefetch preceded failure, and verifying both the rollback and trust cleanup")
		Expect(provisionalImage.checkPull(ctx, provisionalEndpoint.RegistryEndpoint, since, "", "https")).To(Succeed())
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		desired, err := strconv.Atoi(device.Version())
		Expect(err).NotTo(HaveOccurred())
		Expect(desired).To(BeNumerically(">", baseline))
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(baseline))
		Eventually(ctx, runningRegistryContainers).WithArguments(harness, committedImage).
			WithTimeout(util.TIMEOUT).WithPolling(util.POLLING).ShouldNot(BeEmpty())
		Expect(runningRegistryContainers(harness, provisionalImage)).To(BeEmpty())
		Expect(checkDeliveredRegistryCA(ctx, harness, committedEndpoint)).To(Succeed())
		Expect(harness.PathDoesNotExistOnDevice(registryCAPath(provisionalEndpoint.HostPort))).To(Succeed())
		Expect(harness.PathDoesNotExistOnDevice(blockedFile)).To(Succeed())
	})
})

// rollbackRegistryFixture creates an uncached image and an endpoint that requires its own CA.
func rollbackRegistryFixture(ctx SpecContext, harness *e2e.Harness, repository, name string) (endpoint auxiliary.AnonymousEndpoint, image registryImage, err error) {
	endpoint, err = registry.StartAnonymousEndpoint(ctx, true)
	if err != nil {
		return endpoint, image, err
	}
	DeferCleanup(endpoint.Terminate)
	if err := probeRegistry(ctx, harness, "https://"+endpoint.HostPort, curlCertificateVerifyError, ""); err != nil {
		return endpoint, image, err
	}
	if err := probeRegistry(ctx, harness, "https://"+endpoint.HostPort, 0, "200", "--insecure"); err != nil {
		return endpoint, image, err
	}
	if err := harness.PathDoesNotExistOnDevice(registryCAPath(endpoint.HostPort)); err != nil {
		return endpoint, image, err
	}
	image, err = publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
	if err != nil {
		return endpoint, image, err
	}
	DeferCleanup(image.remove, registry.URL)
	image.endpoint = endpoint.HostPort
	if err := image.checkAbsent(harness); err != nil {
		return endpoint, image, err
	}
	err = createOCIRegistryRepository(harness, name+"-"+harness.GetTestIDFromContext(), v1beta1.OciRepoSpec{
		Registry: endpoint.HostPort, Repository: &repository, AccessMode: lo.ToPtr(v1beta1.Read), Scheme: lo.ToPtr(v1beta1.Https),
		CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(endpoint.CA)), SkipServerVerification: lo.ToPtr(false), DevicePullAccess: lo.ToPtr(true),
	})
	return endpoint, image, err
}

// mountReadOnlyConfigDir leaves the destination absent and stat-able during rollback.
func mountReadOnlyConfigDir(ctx SpecContext, harness *e2e.Harness) (string, error) {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "mktemp", "-d", "/var/tmp/registry-rollback.XXXXXXXX"}, nil)
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(out.String())
	DeferCleanup(func() error {
		_, err := harness.VM.RunSSH([]string{"sudo", "rmdir", dir}, nil)
		return err
	})
	if _, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "mount", "--bind", dir, dir}, nil); err != nil {
		return "", err
	}
	DeferCleanup(func() error {
		_, err := harness.VM.RunSSH([]string{"sudo", "umount", dir}, nil)
		return err
	})
	if _, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "mount", "-o", "remount,bind,ro", dir}, nil); err != nil {
		return "", err
	}
	out, err = harness.VM.RunSSHContext(ctx, []string{"findmnt", "-n", "-o", "VFS-OPTIONS", "--mountpoint", dir}, nil)
	if err != nil {
		return "", err
	}
	if !lo.Contains(strings.Split(strings.TrimSpace(out.String()), ","), "ro") {
		return "", fmt.Errorf("config fixture mount %s must be read-only, got %s", dir, out.String())
	}
	return dir, nil
}

// runningRegistryContainers lists the guest's running container IDs for the pinned fixture image.
func runningRegistryContainers(harness *e2e.Harness, image registryImage) (string, error) {
	out, err := harness.RunShellAsUserOnVM(rootUser, "podman ps -q --filter 'ancestor="+image.reference()+"'")
	return strings.TrimSpace(out), err
}
