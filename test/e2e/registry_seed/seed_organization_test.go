package registry_seed_test

import (
	"errors"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("New-organization seeding", Label(seedLabel, "helm"), Serial, func() {
	BeforeEach(func() {
		if infra.DetectEnvironment() == infra.EnvironmentKind {
			Skip("organization creation requires the OpenShift project identity path; the kind identity provider only reports the default organization")
		}
		infra.SkipIfNotK8s("the installation Secret source is a Helm deployment capability")
	})

	It("seeds organizations created after worker startup through the org-created event", func(ctx SpecContext) {
		seedSrc, seedErr := seedSourceForEnvironment()
		if errors.Is(seedErr, errNoSeedSource) {
			Skip(seedSourceSkipReason)
		}
		Expect(seedErr).NotTo(HaveOccurred(), "read the installation seed source")
		source := seedSrc
		endpoint := registry.Authenticated
		providers := setup.GetDefaultProviders()

		By("Seeding the default organization with the source credential")
		Expect(deleteInstallationSeeds(harness)).To(Succeed())
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, document)).To(Succeed())
		Expect(configureSeeding(true, []string{endpoint.HostPort})).To(Succeed())
		_, err = waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())

		By("Rotating the source credential without restarting the worker")
		rotated, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.AlternateUsername, Password: endpoint.AlternatePassword},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(updateSeedSource(ctx, source, rotated)).To(Succeed())

		By("Creating an organization through the project path")
		firstOrg := "seed-org-" + harness.GetTestIDFromContext()
		Expect(providers.RBAC.CreateOrganization(ctx, firstOrg)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) error {
			return providers.RBAC.DeleteOrganization(cleanupCtx, firstOrg)
		}, NodeTimeout(util.TIMEOUT))
		_, err = login.LoginToAPIWithTokenWithRetry(harness, util.TIMEOUT)
		Expect(err).NotTo(HaveOccurred())
		firstID, err := waitForOrganizationID(ctx, harness, firstOrg)
		Expect(err).NotTo(HaveOccurred())
		Expect(switchOrganization(harness, firstID)).To(Succeed())

		By("Verifying the new organization received a seed from the worker")
		firstSeed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(firstSeed, endpoint.HostPort)).To(Succeed())
		firstSpec, err := firstSeed.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		firstAuth, err := firstSpec.OciAuth.AsDockerAuth()
		Expect(err).NotTo(HaveOccurred())
		Expect(firstAuth.Username).To(Equal(endpoint.AlternateUsername), "the new organization must receive the rotated source credential")

		By("Editing the first organization's seed and disabling its delivery")
		Expect(rotateSeedCredential(harness, endpoint.HostPort, "edited-user", "edited-password")).To(Succeed())
		Expect(updateSeedDelivery(harness, lo.FromPtr(firstSeed.Metadata.Name), lo.ToPtr(false))).To(Succeed())

		By("Creating a second organization through the project path")
		secondOrg := firstOrg + "-second"
		Expect(providers.RBAC.CreateOrganization(ctx, secondOrg)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) error {
			return providers.RBAC.DeleteOrganization(cleanupCtx, secondOrg)
		}, NodeTimeout(util.TIMEOUT))
		_, err = login.LoginToAPIWithTokenWithRetry(harness, util.TIMEOUT)
		Expect(err).NotTo(HaveOccurred())
		secondID, err := waitForOrganizationID(ctx, harness, secondOrg)
		Expect(err).NotTo(HaveOccurred())
		Expect(switchOrganization(harness, secondID)).To(Succeed())
		secondSeed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(secondSeed, endpoint.HostPort)).To(Succeed())

		By("Verifying default provisioning did not overwrite the first organization's edits")
		_, err = login.LoginToAPIWithTokenWithRetry(harness, util.TIMEOUT)
		Expect(err).NotTo(HaveOccurred())
		Expect(switchOrganization(harness, firstID)).To(Succeed())
		firstSeed, err = waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		editedSpec, err := firstSeed.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(editedSpec.DevicePullAccess).To(HaveValue(BeFalse()), "new-organization provisioning must not re-enable a disabled seed")
		Expect(editedSpec.OciAuth).NotTo(BeNil(), "provisioning must keep the edited credential")

		By("Restarting the enabled worker with the rotated source")
		Expect(restartSeedWorker()).To(Succeed())
		firstSeed, err = waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		refreshedSpec, err := firstSeed.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(refreshedSpec.DevicePullAccess).To(HaveValue(BeFalse()), "startup refresh must preserve the disabled delivery flag")
	})
})
