package registry_config_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Registry configuration for rootless workloads", Label(registryLabel, "agent", "rootless"), func() {
	It("pulls a private fleet workload using the local home of the same account on each guest", func(ctx SpecContext) {
		const (
			user       = "registry-app"
			name       = "private-rootless"
			homeBase   = "/var/home"
			authSuffix = consts.ContainersAuthRelativePath
		)
		primary := e2e.GetWorkerHarness()
		fleet := "homes-" + primary.GetTestIDFromContext()
		scope := "registry-config/" + primary.GetTestIDFromContext()

		By("Provisioning the same non-root workload account with distinct homes on two guests")
		secondary, err := e2e.NewTestHarnessWithoutVM(e2e.GetWorkerContext())
		Expect(err).NotTo(HaveOccurred())
		defer e2e.Cleanup(secondary)
		Expect(secondary.SetupVMFromPool(1000 + GinkgoParallelProcess())).To(Succeed())
		secondary.SetTestContext(primary.GetTestContext())
		guests := []struct {
			harness  *e2e.Harness
			home     string
			deviceID string
		}{
			{harness: primary, home: filepath.Join(homeBase, user+"-a")},
			{harness: secondary, home: filepath.Join(homeBase, user+"-b")},
		}
		for i := range guests {
			guest := &guests[i]
			Expect(provisionRegistryUser(guest.harness, user, guest.home)).To(Succeed())
			actualHome, err := guest.harness.GetUserHomeOnVM(user)
			Expect(err).NotTo(HaveOccurred())
			Expect(actualHome).To(Equal(guest.home))
			Expect(guest.harness.PathDoesNotExistOnDevice(filepath.Join(actualHome, authSuffix))).To(Succeed())
			Expect(guest.harness.StartAgentWithRetry()).To(Succeed())
			guest.deviceID, _ = guest.harness.EnrollAndWaitForOnlineStatus()
			Expect(waitForRegistryConfig(ctx, guest.harness, guest.deviceID)).To(Succeed())
		}
		Expect(guests[0].deviceID).NotTo(Equal(guests[1].deviceID))

		By("Publishing an uncached private image and selecting both devices with one fleet")
		image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/rootless", registry.URL+"/"+workloadBase, scope, "sleep", "3600")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(image.remove, registry.URL)
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(primary, endpoint)).To(Succeed())
		for _, guest := range guests {
			Expect(image.checkAbsentAsUser(guest.harness, user)).To(Succeed())
		}
		Expect(createRegistryRepository(primary, fleet, scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		app, err := e2e.NewContainerApplicationSpecWithRunAs(name, image.reference(), nil, nil, nil, nil, user)
		Expect(err).NotTo(HaveOccurred())
		selector := v1beta1.LabelSelector{MatchLabels: &map[string]string{"test-id": primary.GetTestIDFromContext()}}

		// Keep only one agent active during each pull window, even when both guests share a registry proxy peer.
		Expect(secondary.StopFlightCtlAgent()).To(Succeed())
		since := time.Now()
		Expect(primary.CreateOrUpdateTestFleet(fleet, selector, v1beta1.DeviceSpec{Applications: &[]v1beta1.ApplicationProviderSpec{app}})).To(Succeed())

		for i, guest := range guests {
			if i == 1 {
				Expect(primary.StopFlightCtlAgent()).To(Succeed())
				Expect(image.checkAbsentAsUser(guest.harness, user)).To(Succeed())
				since = time.Now()
				Expect(guest.harness.StartAgentWithRetry()).To(Succeed())
			}
			By(fmt.Sprintf("Verifying the private pull and locally resolved auth path on guest %d", i+1))
			Expect(guest.harness.WaitForApplicationStatus(guest.deviceID, name, v1beta1.ApplicationStatusRunning, util.DURATION_TIMEOUT, util.POLLING)).To(Succeed())
			device, err := guest.harness.GetDevice(guest.deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(lo.FromPtr(device.Metadata.Owner)).To(Equal("Fleet/" + fleet))
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
			_, err = guest.harness.RunShellAsUserOnVM(user, "podman image exists '"+image.reference()+"'")
			Expect(err).NotTo(HaveOccurred(), "guest %s should have the exact image in the workload account's storage", guest.deviceID)

			path := filepath.Join(guest.home, authSuffix)
			mode, err := guest.harness.VM.RunSSH([]string{"sudo", "stat", "-c", "%U:%a", path}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(mode.String())).To(Equal(user + ":600"))
			Expect(guest.harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			Expect(guest.harness.PathDoesNotExistOnDevice(filepath.Join(homeBase, user, authSuffix))).To(Succeed())
		}
	})
})

// provisionRegistryUser creates a workload user and prepares its rootless container directories.
func provisionRegistryUser(harness *e2e.Harness, user, home string) error {
	if _, err := harness.VM.RunSSH([]string{"sudo", "useradd", "--create-home", "--user-group", "--home-dir", home, user}, nil); err != nil {
		return fmt.Errorf("create workload account %s: %w", user, err)
	}
	if _, err := harness.VM.RunSSH([]string{"sudo", "loginctl", "enable-linger", user}, nil); err != nil {
		return fmt.Errorf("enable linger for %s: %w", user, err)
	}
	_, err := harness.VM.RunSSH([]string{"sudo", "-u", user, "mkdir", "-p", filepath.Join(home, ".config"), filepath.Join(home, ".local")}, nil)
	return err
}
