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

const (
	registryWorkloadUser = "registry-app"
	registryRootlessApp  = "private-rootless"
	registryHomeBase     = "/var/home"
	rootlessAuthSuffix   = consts.ContainersAuthRelativePath
)

var _ = Describe("Registry configuration for rootless workloads", Label(registryLabel, "agent", "rootless"), func() {
	It("pulls a private fleet workload using the local home of the same account on each guest", func(ctx SpecContext) {
		fleet := "homes-" + harness.GetTestIDFromContext()
		scope := registryScopePrefix + harness.GetTestIDFromContext()

		By("Provisioning the same non-root workload account with distinct homes on two guests")
		secondary, err := e2e.NewTestHarnessWithoutVM(e2e.GetWorkerContext())
		Expect(err).NotTo(HaveOccurred())
		defer e2e.Cleanup(secondary)
		Expect(secondary.SetupVMFromPool(1000 + GinkgoParallelProcess())).To(Succeed())
		secondary.SetTestContext(harness.GetTestContext())
		guests := []struct {
			harness  *e2e.Harness
			home     string
			deviceID string
		}{
			{harness: harness, home: filepath.Join(registryHomeBase, registryWorkloadUser+"-a")},
			{harness: secondary, home: filepath.Join(registryHomeBase, registryWorkloadUser+"-b")},
		}
		for i := range guests {
			guest := &guests[i]
			Expect(provisionRegistryUser(guest.harness, registryWorkloadUser, guest.home)).To(Succeed())
			actualHome, err := guest.harness.GetUserHomeOnVM(registryWorkloadUser)
			Expect(err).NotTo(HaveOccurred())
			Expect(actualHome).To(Equal(guest.home))
			Expect(guest.harness.PathDoesNotExistOnDevice(filepath.Join(actualHome, rootlessAuthSuffix))).To(Succeed())
			Expect(guest.harness.StartAgentWithRetry()).To(Succeed())
			guest.deviceID, _ = guest.harness.EnrollAndWaitForOnlineStatus()
			Expect(waitForRegistryConfig(ctx, guest.harness, guest.deviceID)).To(Succeed())
		}
		Expect(guests[0].deviceID).NotTo(Equal(guests[1].deviceID))

		By("Publishing an uncached private image and selecting both devices with one fleet")
		image, err := publishRegistryWorkload(ctx, scope+"/rootless")
		Expect(err).NotTo(HaveOccurred())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		for _, guest := range guests {
			Expect(checkPodmanImageOnVM(guest.harness, registryWorkloadUser, image.reference(), false)).To(Succeed())
		}
		Expect(createRegistryRepository(harness, fleet, scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		app, err := e2e.NewContainerApplicationSpecWithRunAs(registryRootlessApp, image.reference(), nil, nil, nil, nil, registryWorkloadUser)
		Expect(err).NotTo(HaveOccurred())
		selector := v1beta1.LabelSelector{MatchLabels: &map[string]string{"test-id": harness.GetTestIDFromContext()}}

		// Keep only one agent active during each pull window, even when both guests share a registry proxy peer.
		Expect(secondary.StopFlightCtlAgent()).To(Succeed())
		since := time.Now()
		Expect(harness.CreateOrUpdateTestFleet(fleet, selector, v1beta1.DeviceSpec{Applications: &[]v1beta1.ApplicationProviderSpec{app}})).To(Succeed())

		for i, guest := range guests {
			if i == 1 {
				Expect(harness.StopFlightCtlAgent()).To(Succeed())
				Expect(checkPodmanImageOnVM(guest.harness, registryWorkloadUser, image.reference(), false)).To(Succeed())
				since = time.Now()
				Expect(guest.harness.StartAgentWithRetry()).To(Succeed())
			}
			By(fmt.Sprintf("Verifying the private pull and locally resolved auth path on guest %d", i+1))
			Expect(guest.harness.WaitForApplicationStatus(guest.deviceID, registryRootlessApp, v1beta1.ApplicationStatusRunning, util.DURATION_TIMEOUT, util.POLLING)).To(Succeed())
			device, err := guest.harness.GetDevice(guest.deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(lo.FromPtr(device.Metadata.Owner)).To(Equal("Fleet/" + fleet))
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(checkPodmanImageOnVM(guest.harness, registryWorkloadUser, image.reference(), true)).To(Succeed(), "guest %s should have the exact image in the workload account's storage", guest.deviceID)

			path := filepath.Join(guest.home, rootlessAuthSuffix)
			mode, err := guest.harness.VM.RunSSH([]string{"sudo", "stat", "-c", "%U:%a", path}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(mode.String())).To(Equal(registryWorkloadUser + ":600"))
			Expect(guest.harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			Expect(guest.harness.PathDoesNotExistOnDevice(filepath.Join(registryHomeBase, registryWorkloadUser, rootlessAuthSuffix))).To(Succeed())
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
