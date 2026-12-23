package registry_seed_test

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Seed credential lifecycle", Label(seedLabel, "helm", "agent"), Serial, func() {
	BeforeEach(func() {
		infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
	})

	It("propagates seed edits to devices and restores the source credential only on enabled worker restarts", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Starting a second trusted registry endpoint")
		second, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{
			{Username: "second-user", Password: "second-password"},
			{Username: "second-alternate", Password: "second-alternate-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Terminate)
		endpoints := []seedEndpoint{
			{
				hostPort:          registry.Authenticated.HostPort,
				endpoint:          registry.Authenticated.RegistryEndpoint,
				username:          registry.Authenticated.Username,
				password:          registry.Authenticated.Password,
				alternateUsername: registry.Authenticated.AlternateUsername,
				alternatePassword: registry.Authenticated.AlternatePassword,
			},
			{
				hostPort:          second.HostPort,
				endpoint:          second,
				username:          "second-user",
				password:          "second-password",
				alternateUsername: "second-alternate",
				alternatePassword: "second-alternate-password",
			},
		}

		By("Removing pre-existing seeds so startup seeds fresh source credentials")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())

		By("Seeding both allowlisted registries with the source credential")
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoints[0].hostPort: {Username: endpoints[0].username, Password: endpoints[0].password},
			endpoints[1].hostPort: {Username: endpoints[1].username, Password: endpoints[1].password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())
		allowlist := []string{endpoints[0].hostPort, endpoints[1].hostPort}
		Expect(configureSeeding(true, allowlist)).To(Succeed())
		for _, endpoint := range endpoints {
			_, err := waitForSeed(ctx, harness, endpoint.hostPort)
			Expect(err).NotTo(HaveOccurred())
		}

		By("Enrolling a device that pulls private workloads from both seeded registries")
		deviceID, err := enrollSeedDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		scope := "registry-seed/" + harness.GetTestIDFromContext()
		sourceUsernames := []string{endpoints[0].username, endpoints[1].username}
		alternateUsernames := []string{endpoints[0].alternateUsername, endpoints[1].alternateUsername}

		By("Verifying the initial deployment pulls with the source credential")
		Expect(deploySeedWorkloads(ctx, harness, deviceID, scope, "initial", endpoints, sourceUsernames)).To(Succeed())

		By("Rotating both seeds through ordinary Repository edits")
		for _, endpoint := range endpoints {
			Expect(rotateSeedCredential(harness, endpoint.hostPort, endpoint.alternateUsername, endpoint.alternatePassword)).To(Succeed())
		}

		By("Verifying the edits reach the device without a restart")
		Expect(deploySeedWorkloads(ctx, harness, deviceID, scope, "edited", endpoints, alternateUsernames)).To(Succeed())

		By("Restarting only the API")
		providers := setup.GetDefaultProviders()
		Expect(providers.Lifecycle.Restart(infra.ServiceAPI)).To(Succeed())
		Expect(providers.Lifecycle.WaitForReady(infra.ServiceAPI, util.DURATION_TIMEOUT)).To(Succeed())
		_, err = login.LoginToAPIWithTokenWithRetry(harness, util.TIMEOUT)
		Expect(err).NotTo(HaveOccurred())

		By("Verifying an API-only restart does not restore the source credential")
		Expect(deploySeedWorkloads(ctx, harness, deviceID, scope, "api-restart", endpoints, alternateUsernames)).To(Succeed())

		By("Restarting the enabled worker")
		Expect(restartSeedWorker()).To(Succeed())

		By("Verifying the worker restart restores the source credential")
		Expect(deploySeedWorkloads(ctx, harness, deviceID, scope, "worker-restart", endpoints, sourceUsernames)).To(Succeed())
	})

	It("preserves disabled and omitted delivery flags across enabled worker restarts", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Seeding a registry with delivery enabled")
		endpoint := registry.Authenticated
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort})).To(Succeed())
		seed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())

		By("Disabling delivery on the seed")
		Expect(updateSeedDelivery(harness, lo.FromPtr(seed.Metadata.Name), lo.ToPtr(false))).To(Succeed())

		By("Omitting the delivery flag on a second seed")
		second, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{
			{Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Terminate)
		secondDocument, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.AlternateUsername, Password: endpoint.AlternatePassword},
			second.HostPort:   {Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, secondDocument)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort, second.HostPort})).To(Succeed())
		secondSeed, err := waitForSeed(ctx, harness, second.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedDelivery(harness, lo.FromPtr(secondSeed.Metadata.Name), nil)).To(Succeed())

		// Rotate the source again after configureSeeding so the restart under test
		// must apply a value the worker has not yet seen.
		By("Rotating the source again after the seeding restart")
		thirdDocument, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: "third-user", Password: "third-password"},
			second.HostPort:   {Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, thirdDocument)).To(Succeed())

		By("Restarting the enabled worker")
		Expect(restartSeedWorker()).To(Succeed())

		By("Verifying the refresh preserves both delivery settings")
		disabled, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		spec, err := disabled.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.DevicePullAccess).To(HaveValue(BeFalse()), "a disabled delivery flag must survive startup refresh")
		Expect(spec.OciAuth).NotTo(BeNil(), "startup refresh must keep the credential")
		disabledAuth, err := spec.OciAuth.AsDockerAuth()
		Expect(err).NotTo(HaveOccurred())
		Expect(disabledAuth.Username).To(Equal("third-user"), "the restart under test must apply the freshly rotated source credential")
		omitted, err := waitForSeed(ctx, harness, second.HostPort)
		Expect(err).NotTo(HaveOccurred())
		omittedSpec, err := omitted.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(omittedSpec.DevicePullAccess).NotTo(HaveValue(BeTrue()), "startup refresh must not re-enable a delivery setting that was disabled or omitted")
	})
})

// seedEndpoint pairs an allowlisted registry with the credentials the lifecycle uses.
type seedEndpoint struct {
	hostPort          string
	endpoint          auxiliary.RegistryEndpoint
	username          string
	password          string
	alternateUsername string
	alternatePassword string
}

// deploySeedWorkloads publishes one fresh workload per endpoint, assigns them to
// the device, and verifies each pulled with the expected principal.
func deploySeedWorkloads(ctx SpecContext, h *e2e.Harness, deviceID, scope, phase string, endpoints []seedEndpoint, expectedUsernames []string) error {
	apps := make([]v1beta1.ApplicationProviderSpec, 0, len(endpoints))
	images := make([]seedImage, 0, len(endpoints))
	names := make([]string, 0, len(endpoints))
	for i := range endpoints {
		repository := scope + "/" + phase + "-" + strconv.Itoa(i)
		image, err := publishSeedWorkload(ctx, repository)
		if err != nil {
			return err
		}
		image.endpoint = endpoints[i].hostPort
		name := seedAppName + "-" + phase + "-" + strconv.Itoa(i)
		app, err := e2e.NewContainerApplicationSpec(name, image.reference(), nil, nil, nil, nil)
		if err != nil {
			return err
		}
		apps = append(apps, app)
		images = append(images, image)
		names = append(names, name)
	}
	since := time.Now()
	if err := h.SetDeviceApplications(deviceID, &apps); err != nil {
		return err
	}
	for i, endpoint := range endpoints {
		if err := h.WaitForApplicationStatus(deviceID, names[i], v1beta1.ApplicationStatusRunning, util.LONG_TIMEOUT, util.POLLING); err != nil {
			return err
		}
		if err := seedPullCheck(ctx, endpoint.endpoint, images[i], since, expectedUsernames[i]); err != nil {
			return err
		}
	}
	return nil
}

// updateSeedDelivery replaces the named seed's delivery setting with a fresh
// read, preserving its stored credential.
func updateSeedDelivery(h *e2e.Harness, seedName string, enabled *bool) error {
	repo, err := h.GetRepository(seedName)
	if err != nil {
		return err
	}
	spec, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		return fmt.Errorf("decode installation seed spec: %w", err)
	}
	spec.DevicePullAccess = enabled
	newSpec := v1beta1.RepositorySpec{}
	if err := newSpec.FromOciRepoSpec(spec); err != nil {
		return fmt.Errorf("encode installation seed spec: %w", err)
	}
	repo.Spec = newSpec
	return replaceSeedRepository(h, *repo)
}

// replaceSeedRepository replaces the seed through the API and checks the response.
func replaceSeedRepository(h *e2e.Harness, seed v1beta1.Repository) error {
	resp, err := h.Client.ReplaceRepositoryWithResponse(h.Context, lo.FromPtr(seed.Metadata.Name), seed)
	if err != nil {
		return fmt.Errorf("replace installation seed: %w", err)
	}
	if resp.StatusCode() != http.StatusOK {
		return fmt.Errorf("replace installation seed: HTTP %d: %s", resp.StatusCode(), resp.Body)
	}
	return nil
}
