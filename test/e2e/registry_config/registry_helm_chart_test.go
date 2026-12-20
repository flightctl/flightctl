package registry_config_test

import (
	"net/http"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"
)

const (
	helmInitialVersion   = "0.1.0"
	helmFreshVersion     = "0.2.0"
	helmAuthConfigName   = "helm-registry-auth"
	helmWithdrawalMarker = "/etc/flightctl/e2e-helm-registry-withdrawal"
)

var _ = Describe("Helm registry configuration", Label(registryLabel, "helm", "agent", "slow", "microshift"), func() {
	Context("MicroShift chart pulls", func() {
		var harness *e2e.Harness
		var deviceID, scope, namespace, testID string
		var baseline int

		BeforeEach(func(ctx SpecContext) {
			harness = e2e.GetWorkerHarness()
			testID = harness.GetTestIDFromContext()
			namespace = "helm-" + testID
			By("Migrating an enrolled guest to MicroShift with registry configuration support")
			var err error
			deviceID, scope, err = prepareHelmRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
			baseline, err = harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When registry-wide credentials are withdrawn it should reject fresh chart pulls after sync", func(ctx SpecContext) {
			By("Publishing two revisions of a private chart with a same-registry dependency")
			wide := auxiliary.RegistryCredential{Username: "registry-wide", Password: uuid.NewString()}
			parent := auxiliary.RegistryCredential{Username: "parent-scoped", Password: uuid.NewString()}
			child := auxiliary.RegistryCredential{Username: "child-scoped", Password: uuid.NewString()}
			endpoint, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{wide, parent, child})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(endpoint.Terminate)
			Expect(probeRegistry(ctx, harness, "https://"+endpoint.HostPort, 0, http.StatusUnauthorized)).To(Succeed())
			initial, err := publishRegistryCharts(ctx, harness, endpoint, scope, helmInitialVersion, true)
			Expect(err).NotTo(HaveOccurred())
			fresh, err := publishRegistryCharts(ctx, harness, endpoint, scope, helmFreshVersion, true)
			Expect(err).NotTo(HaveOccurred())
			for _, charts := range [][]registryChart{initial, fresh} {
				for i, scoped := range []auxiliary.RegistryCredential{parent, child} {
					Expect(charts[i].checkPrincipal(harness, wide)).To(Succeed())
					Expect(charts[i].checkPrincipal(harness, scoped)).To(Succeed())
				}
			}
			wideRepo := "helm-wide-" + testID
			Expect(createHelmRegistryRepository(harness, wideRepo, endpoint.HostPort, nil, wide)).To(Succeed())
			Expect(createHelmRegistryRepository(harness, "helm-parent-"+testID, endpoint.HostPort, &initial[0].repository, parent)).To(Succeed())
			Expect(createHelmRegistryRepository(harness, "helm-child-"+testID, endpoint.HostPort, &initial[1].repository, child)).To(Succeed())

			By("Verifying the registry-wide principal downloads both charts and installs the remote dependency marker")
			applied, since, err := startHelmRegistryUpdate(ctx, harness, deviceID, namespace, baseline, endpoint, initial, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(waitForHelmRegistryUpdate(ctx, harness, deviceID, applied, baseline, false)).To(Succeed())
			for _, chart := range initial {
				Expect(chart.checkMarker(ctx, harness, namespace)).To(Succeed())
				Expect(chart.checkChartRequests(ctx, endpoint, since, wide.Username, false)).To(Succeed())
			}

			By("Applying credential withdrawal while keeping the installed chart revision")
			Expect(harness.PathExistsOnDevice(consts.HelmRegistryConfigPath)).To(Succeed())
			Expect(harness.DeleteRepository(wideRepo)).To(Succeed())
			// An unrelated file change triggers a device render with the same chart reference.
			withdrawalConfig, err := util.BuildInlineConfigSpec("helm-registry-withdrawal", helmWithdrawalMarker, testID, rootUser)
			Expect(err).NotTo(HaveOccurred())
			withdrawn, _, err := startHelmRegistryUpdate(ctx, harness, deviceID, namespace, applied, endpoint, initial, &withdrawalConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(waitForHelmRegistryUpdate(ctx, harness, deviceID, withdrawn, applied, false)).To(Succeed())
			Expect(harness.PathExistsOnDevice(helmWithdrawalMarker)).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(consts.HelmRegistryConfigPath)).To(Succeed())

			By("Requiring an uncached pull to fail with only path-scoped Repositories enabled")
			version, since, err := startHelmRegistryUpdate(ctx, harness, deviceID, namespace, withdrawn, endpoint, fresh, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(waitForHelmRegistryUpdate(ctx, harness, deviceID, version, withdrawn, true)).To(Succeed())
			Expect(fresh[0].checkChartRequests(ctx, endpoint, since, "", true)).To(Succeed())
			requests, err := endpoint.Requests(ctx, fresh[1].repository, since)
			Expect(err).NotTo(HaveOccurred())
			Expect(requests).To(BeEmpty(), "the failed parent pull should not reach its dependency")
			for _, chart := range initial {
				Expect(chart.checkMarker(ctx, harness, namespace)).To(Succeed())
			}
		})

		It("When Helm auth is authored it should use it unchanged and reject stale credentials without fallback", func(ctx SpecContext) {
			By("Making both the Repository and the authored principal valid for an uncached chart")
			generated := auxiliary.RegistryCredential{Username: "generated", Password: uuid.NewString()}
			authored := auxiliary.RegistryCredential{Username: "authored", Password: uuid.NewString()}
			endpoint, err := registry.StartTrustedRegistryListener(ctx, []auxiliary.RegistryCredential{generated, authored})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(endpoint.Terminate)
			Expect(probeRegistry(ctx, harness, "https://"+endpoint.HostPort, 0, http.StatusUnauthorized)).To(Succeed())
			initial, err := publishRegistryCharts(ctx, harness, endpoint, scope, helmInitialVersion, false)
			Expect(err).NotTo(HaveOccurred())
			fresh, err := publishRegistryCharts(ctx, harness, endpoint, scope, helmFreshVersion, false)
			Expect(err).NotTo(HaveOccurred())
			for _, chart := range []registryChart{initial[0], fresh[0]} {
				Expect(chart.checkPrincipal(harness, generated)).To(Succeed())
				Expect(chart.checkPrincipal(harness, authored)).To(Succeed())
			}
			Expect(createHelmRegistryRepository(harness, "helm-generated-"+testID, endpoint.HostPort, nil, generated)).To(Succeed())
			valid := authoredRegistryAuth(endpoint.HostPort, authored.Username, authored.Password)
			stale := authoredRegistryAuth(endpoint.HostPort, authored.Username, "stale-"+authored.Password)
			validConfig, err := util.BuildInlineConfigSpec(helmAuthConfigName, consts.HelmRegistryConfigPath, valid, rootUser)
			Expect(err).NotTo(HaveOccurred())
			staleConfig, err := util.BuildInlineConfigSpec(helmAuthConfigName, consts.HelmRegistryConfigPath, stale, rootUser)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the guest uses the authored principal and preserves the authored bytes")
			applied, since, err := startHelmRegistryUpdate(ctx, harness, deviceID, namespace, baseline, endpoint, initial, &validConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(waitForHelmRegistryUpdate(ctx, harness, deviceID, applied, baseline, false)).To(Succeed())
			Expect(initial[0].checkMarker(ctx, harness, namespace)).To(Succeed())
			Expect(initial[0].checkChartRequests(ctx, endpoint, since, authored.Username, false)).To(Succeed())
			sha, err := guestFileSHA256(ctx, harness, consts.HelmRegistryConfigPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha).To(Equal(digest.FromString(valid).Encoded()), "authored Helm config bytes changed")

			By("Requiring an ordinary chart pull failure with stale authored auth even though generated auth would work")
			version, since, err := startHelmRegistryUpdate(ctx, harness, deviceID, namespace, applied, endpoint, fresh, &staleConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(waitForHelmRegistryUpdate(ctx, harness, deviceID, version, applied, true)).To(Succeed())
			Expect(fresh[0].checkChartRequests(ctx, endpoint, since, authored.Username, true)).To(Succeed())
			Expect(initial[0].checkMarker(ctx, harness, namespace)).To(Succeed())
		})
	})
})

// createHelmRegistryRepository enables a fixture credential for the registry or an exact repository.
func createHelmRegistryRepository(h *e2e.Harness, name, endpoint string, repository *string, principal auxiliary.RegistryCredential) error {
	auth, err := dockerRegistryAuth(principal.Username, principal.Password)
	if err != nil {
		return err
	}
	return createOCIRegistryRepository(h, name, v1beta1.OciRepoSpec{
		Registry: endpoint, Repository: repository, OciAuth: auth,
		AccessMode: lo.ToPtr(v1beta1.Read), DevicePullAccess: lo.ToPtr(true),
	})
}
