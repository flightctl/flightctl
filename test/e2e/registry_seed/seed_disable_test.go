package registry_seed_test

import (
	"errors"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Disabled seed management", Label(seedLabel, "helm"), Serial, func() {
	BeforeEach(func() {
		infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
	})

	It("keeps deleted seeds absent when management is disabled and excludes only the removed registry", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc

		By("Starting a second trusted registry endpoint")
		second, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{
			{Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(second.Terminate)
		endpoint := registry.Authenticated

		By("Creating an ordinary Repository that disabling must not touch")
		ordinaryName := "ordinary-" + harness.GetTestIDFromContext()
		ordinaryURL := "http://example.com/" + ordinaryName
		_, err = harness.CreateHTTPRepository(ordinaryName, ordinaryURL, lo.ToPtr("ordinary-user"), lo.ToPtr("ordinary-password"))
		Expect(err).NotTo(HaveOccurred())

		By("Seeding both allowlisted registries")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
			second.HostPort:   {Username: "second-user", Password: "second-password"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())
		allowlist := []string{endpoint.HostPort, second.HostPort}
		Expect(configureSeeding(true, allowlist)).To(Succeed())
		for _, seededRegistry := range allowlist {
			_, err := waitForSeed(ctx, harness, seededRegistry)
			Expect(err).NotTo(HaveOccurred())
		}

		By("Deleting the first registry's seed and disabling seed management")
		seeds, err := installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.DeleteRepository(lo.FromPtr(seeds[endpoint.HostPort].Metadata.Name))).To(Succeed())
		Expect(configureSeeding(false, nil)).To(Succeed())

		By("Verifying the disabled worker does not recreate the deleted seed")
		seeds, err = installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(seeds).NotTo(HaveKey(endpoint.HostPort), "a deleted seed must stay absent while management is disabled")
		Expect(seeds).To(HaveKey(second.HostPort), "disabling must not delete existing seeds")

		By("Verifying the ordinary Repository is unchanged")
		ordinary, err := harness.GetRepository(ordinaryName)
		Expect(err).NotTo(HaveOccurred())
		httpSpec, err := ordinary.Spec.AsHttpRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(httpSpec.Url).To(Equal(ordinaryURL))
		Expect(httpSpec.HttpConfig.Username).To(HaveValue(Equal("ordinary-user")))
		Expect(httpSpec.HttpConfig.Password).To(HaveValue(Equal(v1beta1.MaskedValuePlaceholder)))

		By("Re-enabling with an allowlist that excludes the deleted registry")
		Expect(configureSeeding(true, []string{second.HostPort})).To(Succeed())

		By("Verifying the excluded registry stays absent while the other stays eligible")
		seed, err := waitForSeed(ctx, harness, second.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(seed, second.HostPort)).To(Succeed())
		seeds, err = installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(seeds).NotTo(HaveKey(endpoint.HostPort), "an excluded registry must not be seeded")
	})
})
