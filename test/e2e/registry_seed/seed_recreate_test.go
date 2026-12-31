package registry_seed_test

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// seedVMApp is the VM application consuming the seeded launcher credential.
	seedVMApp = "seed-private-vm"
	// seedGuestDisk is the publicly fetched guest disk of the VM application.
	seedGuestDisk = "quay.io/containerdisks/fedora:40"
)

var _ = Describe("Seed recreation and need-based delivery", Label(seedLabel, "helm", "vm", "agent"), Serial, func() {
	BeforeEach(func() {
		infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
	})

	It("recreates deleted seeds with delivery enabled and supplies the VM launcher while uninvolved devices receive nothing", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Starting a second trusted registry endpoint the device does not need")
		second, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{
			{Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Terminate)
		endpoint := registry.Authenticated

		By("Removing pre-existing seeds so startup seeds fresh source credentials")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())

		By("Seeding both allowlisted registries with the source credential")
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
			second.HostPort:   {Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort, second.HostPort})).To(Succeed())
		for _, seededRegistry := range []string{endpoint.HostPort, second.HostPort} {
			_, err := waitForSeed(ctx, harness, seededRegistry)
			Expect(err).NotTo(HaveOccurred())
		}

		By("Enrolling two devices in the organization")
		Expect(harness.SetupVMFromPool(GinkgoParallelProcess())).To(Succeed())
		Expect(harness.StartAgentWithRetry()).To(Succeed())
		launcherDeviceID, _ := harness.EnrollAndWaitForOnlineStatus()
		secondary, err := e2e.NewTestHarnessWithoutVM(e2e.GetWorkerContext())
		Expect(err).NotTo(HaveOccurred())
		defer e2e.Cleanup(secondary)
		Expect(secondary.SetupVMFromPool(1000 + GinkgoParallelProcess())).To(Succeed())
		secondary.SetTestContext(harness.GetTestContext())
		Expect(secondary.StartAgentWithRetry()).To(Succeed())
		idleDeviceID, _ := secondary.EnrollAndWaitForOnlineStatus()
		Expect(idleDeviceID).NotTo(Equal(launcherDeviceID))

		By("Selecting a private launcher published in the seeded registry")
		scope := "registry-seed/" + harness.GetTestIDFromContext()
		guestDisk := seedGuestDisk
		if configured := os.Getenv("FLIGHTCTL_E2E_VM_IMAGE"); configured != "" {
			guestDisk = configured
		}
		launcher, err := publishSeedLauncher(ctx, scope+"/launcher")
		Expect(err).NotTo(HaveOccurred())
		launcher.endpoint = endpoint.HostPort
		Expect(configureSeedLauncher(launcher.reference())).To(Succeed())

		By("Deleting the seed and restarting the enabled worker")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())
		Expect(restartSeedWorker()).To(Succeed())

		By("Verifying the seed is recreated with delivery enabled")
		seed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(seed, endpoint.HostPort)).To(Succeed())

		By("Booting a VM whose launcher pull is supplied by the recreated seed")
		_, err = harness.VM.RunSSH([]string{"sudo", "test", "-c", "/dev/kvm"}, nil)
		Expect(err).NotTo(HaveOccurred(), "the prepared guest needs nested KVM to start the VM application")
		app, err := e2e.NewVmApplicationSpec(seedVMApp, guestDisk)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.SetDeviceApplications(launcherDeviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())
		Expect(harness.WaitForApplicationStatus(launcherDeviceID, seedVMApp, v1beta1.ApplicationStatusRunning, util.LONG_TIMEOUT, util.POLLING)).To(Succeed())
		Expect(seedPullCheck(ctx, endpoint.RegistryEndpoint, launcher, since, endpoint.Username)).To(Succeed())

		By("Verifying only the needed seeded credential reaches the launcher device")
		delivered, err := deliveredAuthHosts(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(delivered).To(ContainElement(endpoint.HostPort), "the launcher device must receive the applicable seed")
		Expect(delivered).NotTo(ContainElement(second.HostPort), "an unneeded seeded registry must not reach the device")

		By("Verifying the idle device receives no seeded credential")
		Expect(secondary.PathDoesNotExistOnDevice(consts.RootContainersAuthPath)).To(Succeed())

		By("Removing the VM workload before the launcher selection is restored")
		Expect(harness.SetDeviceApplications(launcherDeviceID, &[]v1beta1.ApplicationProviderSpec{})).To(Succeed())
	})
})

// deliveredAuthHosts reads the registry hosts present in the device's delivered auth file.
func deliveredAuthHosts(h *e2e.Harness) ([]string, error) {
	out, err := h.VM.RunSSH([]string{"sudo", "cat", consts.RootContainersAuthPath}, nil)
	if err != nil {
		return nil, err
	}
	var document struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(out.Bytes(), &document); err != nil {
		return nil, err
	}
	hosts := make([]string, 0, len(document.Auths))
	for host := range document.Auths {
		hosts = append(hosts, strings.TrimPrefix(host, "https://"))
	}
	return hosts, nil
}
