package registry_seed_test

import (
	"context"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

const (
	// seedMountPath is the worker-container mount of the filtered pull-auth secret.
	seedMountPath = "/run/secrets/flightctl-installation-pull-auth"
	// seedUnavailableRegistry is allowlisted without a host credential.
	seedUnavailableRegistry = "unavailable.example.com"
)

var _ = Describe("Quadlet installation pull-auth", Label(seedLabel, "quadlet"), Serial, func() {
	BeforeEach(func() {
		infra.SkipIfNotQuadlet("the host pull-auth helper is a Quadlet deployment capability")
	})

	It("imports current allowlisted rootful credentials through the worker-only mount and tolerates absence", func(ctx SpecContext) {
		providers := setup.GetDefaultProviders()
		pullAuth, ok := providers.Infra.(infra.InstallationPullAuthProvider)
		if !ok {
			Skip("the deployment does not expose the installation pull-auth fixture")
		}
		endpoint := registry.Authenticated
		allowlist := []string{endpoint.HostPort, seedUnavailableRegistry}

		By("Writing a rootful auth document for the allowlisted registry")
		document, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.Username, Password: endpoint.Password},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(pullAuth.SetInstallationPullAuth(ctx, document)).To(Succeed())
		DeferCleanup(func(cleanupCtx SpecContext) error {
			return pullAuth.ClearInstallationPullAuth(cleanupCtx)
		}, NodeTimeout(util.TIMEOUT))

		By("Enabling the worker with the allowlist")
		Expect(configureSeeding(true, allowlist)).To(Succeed())

		By("Verifying the filtered secret contains only the allowlisted credential")
		secret, err := pullAuth.ReadInstallationPullAuthSecret(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(secret)).To(ContainSubstring(endpoint.HostPort))
		Expect(string(secret)).To(ContainSubstring(endpoint.Username))
		Expect(string(secret)).NotTo(ContainSubstring(seedUnavailableRegistry), "the filtered secret must contain only the target registry")

		By("Verifying the worker imports the rootful credential as a delivery-enabled seed")
		seed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(seed, endpoint.HostPort)).To(Succeed())
		seeds, err := installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(seeds).NotTo(HaveKey(seedUnavailableRegistry), "a registry without a usable host credential must not be seeded")

		By("Verifying the worker-only mount is root-owned and read-only")
		out, err := providers.Infra.ExecInService(infra.ServiceWorker, []string{"stat", "-c", "%U:%a", seedMountPath})
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("root:600"))
		_, err = providers.Infra.ExecInService(infra.ServiceAPI, []string{"test", "-e", seedMountPath})
		Expect(err).To(HaveOccurred(), "the installation secret must be mounted only into the worker")

		By("Rotating the rootful credential and restarting the worker")
		rotated, err := dockerAuthDocument(map[string]seedCredential{
			endpoint.HostPort: {Username: endpoint.AlternateUsername, Password: endpoint.AlternatePassword},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(pullAuth.SetInstallationPullAuth(ctx, rotated)).To(Succeed())
		Expect(restartSeedWorker()).To(Succeed())

		By("Verifying the startup resolves the current rootful credential")
		secret, err = pullAuth.ReadInstallationPullAuthSecret(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(secret)).To(ContainSubstring(endpoint.AlternateUsername))
		Expect(string(secret)).NotTo(ContainSubstring(":"+endpoint.Username+"\""), "the previous credential must not be reused")
		rotatedSeed, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(rotatedSeed, endpoint.HostPort)).To(Succeed())

		By("Removing the host credential and restarting the worker")
		Expect(pullAuth.ClearInstallationPullAuth(ctx)).To(Succeed())
		Expect(restartSeedWorker()).To(Succeed())

		By("Verifying startup warns and leaves the existing seed unchanged")
		secret, err = pullAuth.ReadInstallationPullAuthSecret(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(secret)).NotTo(ContainSubstring(endpoint.AlternateUsername), "stale startup input must not be reused")
		Expect(string(secret)).NotTo(ContainSubstring(endpoint.Username))
		current, err := waitForSeed(ctx, harness, endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(seedCheck(current, endpoint.HostPort)).To(Succeed(), "the existing seed must survive the missing credential")
		Expect(current.Metadata.ResourceVersion).To(HaveValue(Equal(lo.FromPtr(rotatedSeed.Metadata.ResourceVersion))), "a missing credential must not refresh the existing seed")
		seeds, err = installationSeeds(harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(seeds).NotTo(HaveKey(seedUnavailableRegistry), "no absent seed must be created")

		By("Verifying the worker logged the missing-source warning")
		logs, err := workerStartupLogs(ctx, providers)
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(ContainSubstring("Installation registry credential unavailable"))
	})
})

// workerStartupLogs reads recent worker logs through the deployment provider.
func workerStartupLogs(ctx context.Context, providers *infra.Providers) (string, error) {
	logProvider, ok := providers.Infra.(infra.ServiceLogProvider)
	if !ok {
		return "", nil
	}
	logCtx, cancel := context.WithTimeout(ctx, util.TIMEOUT)
	defer cancel()
	return logProvider.GetServiceLogs(logCtx, infra.ServiceWorker, 500)
}
