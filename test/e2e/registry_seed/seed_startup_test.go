package registry_seed_test

import (
	"errors"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Installation seed at enabled startup", Label(seedLabel, "helm"), Serial, func() {
	BeforeEach(func() {
		infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
	})

	It("seeds only the Red Hat registry from a mixed-registry source Secret", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Removing pre-existing seeds so startup must create fresh ones")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())

		By("Writing a mixed-registry installation source Secret")
		endpoint := registry.Authenticated
		document, err := dockerAuthDocument(map[string]seedCredential{
			seedRedHatRegistry:    {Username: "seed-user", Password: "seed-password"},
			endpoint.HostPort:     {Username: endpoint.Username, Password: endpoint.Password},
			"invalid.example.com": {Username: "incomplete-user"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())

		By("Restarting the enabled worker with the default allowlist")
		Expect(configureSeeding(true, nil)).To(Succeed())

		By("Verifying the default organization holds only the Red Hat seed")
		seed, err := waitForSeed(ctx, harness, seedRedHatRegistry)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(seed, seedRedHatRegistry)).To(Succeed())
		Expect(seed.Metadata.Name).To(HaveValue(Equal("installation-registry-redhat-io")))
		seeds, err := installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		for _, unlisted := range []string{endpoint.HostPort, "invalid.example.com"} {
			Expect(seeds).NotTo(HaveKey(unlisted), "the unlisted registry %s must not be seeded", unlisted)
		}

		By("Verifying the worker has get-only Secret access and the API has none")
		Expect(assertSeedSecretGrants(ctx, source)).To(Succeed())

		By("Verifying the source Secret content is not logged")
		logProvider, ok := setup.GetDefaultProviders().Infra.(infra.ServiceLogProvider)
		if ok {
			logs, err := logProvider.GetServiceLogs(ctx, infra.ServiceWorker, 5000)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).NotTo(ContainSubstring("seed-password"))
		}

		By("Verifying the seed origin is visible with a masked credential")
		spec, err := seed.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		dockerAuth, err := spec.OciAuth.AsDockerAuth()
		Expect(err).NotTo(HaveOccurred())
		Expect(dockerAuth.Password).To(Equal(v1beta1.MaskedValuePlaceholder))
		out, err := harness.CLI("get", "repository", lo.FromPtr(seed.Metadata.Name))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Installation seed"))
	})

	It("seeds separate delivery-enabled Repositories for an explicit two-registry allowlist", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Removing pre-existing seeds so startup must create fresh ones")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())

		By("Starting a second authenticated registry endpoint")
		second, err := registry.StartPrivateTLSListener(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Terminate)
		endpoints := []string{registry.Authenticated.HostPort, second.HostPort}

		By("Writing a source Secret with usable, unusable and unlisted entries")
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoints[0]:          {Username: registry.Authenticated.Username, Password: registry.Authenticated.Password},
			endpoints[1]:          {Username: second.Username, Password: second.Password},
			"invalid.example.com": {Username: "incomplete-user"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())

		By("Restarting the worker with the explicit allowlist")
		Expect(configureSeeding(true, append([]string{"invalid.example.com"}, endpoints...))).To(Succeed())

		By("Verifying each allowlisted registry with a usable credential has its own seed")
		var names []string
		for _, seededRegistry := range endpoints {
			seed, err := waitForSeed(ctx, harness, seededRegistry)
			Expect(err).NotTo(HaveOccurred())
			Expect(seedCheck(seed, seededRegistry)).To(Succeed())
			names = append(names, lo.FromPtr(seed.Metadata.Name))
			Expect(names[len(names)-1]).To(HavePrefix("installation-registry-"), "seed names must follow the installation scheme")
		}
		Expect(names[0]).NotTo(Equal(names[1]), "each allowlisted registry must have its own Repository")

		By("Verifying the unusable and unlisted entries are not seeded")
		seeds, err := installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(seeds).NotTo(HaveKey("invalid.example.com"), "an allowlisted registry without a usable credential must not be seeded")
	})
})
