package periodic_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/quadlet"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

const (
	periodicConsumers = 3
	phaseLabel        = "periodic-outage-phase"
	outageTimeout     = 90 * time.Second
	polling           = testutil.EVENTUALLY_POLLING_250
)

var _ = Describe("Periodic repository outage", Serial, Label("periodic"), func() {
	It("When a repository outage saturates all consumers it should resume periodic work after connectivity returns", func(ctx SpecContext) {
		harness := e2e.GetWorkerHarness()
		harness.SetTestContext(testutil.StartSpecTracerForGinkgo(e2e.GetWorkerContext()))
		providers := setup.GetDefaultProviders()
		host, ok := providers.Infra.(*quadlet.InfraProvider)
		Expect(ok).To(BeTrue())

		testID := harness.GetTestIDFromContext()
		gitRepo := "periodic-git-" + testID
		ociRepo := "periodic-oci-" + testID
		syncName := "periodic-sync-" + testID
		fleetName := "periodic-fleet-" + testID

		By("starting a local registry that can hang or fail repository checks")
		registry := startOutageRegistry()
		DeferCleanup(registry.stop)

		By("running periodic with few consumers and fast repository and ResourceSync schedules")
		configurePeriodic(providers, host)

		By("creating an OCI repository and a ResourceSync-managed Fleet")
		gitConfig := e2e.GitServerConfig{Host: gitServices.GitServer.Host, Port: gitServices.GitServer.Port, User: "user"}
		keyPath, err := gitServices.GetGitSSHPrivateKeyPath()
		Expect(err).ToNot(HaveOccurred())
		key, err := gitServices.GetGitSSHPrivateKey()
		Expect(err).ToNot(HaveOccurred())
		Expect(harness.CreateGitRepositoryOnServer(gitConfig, keyPath, gitRepo)).To(Succeed())
		DeferCleanup(harness.DeleteGitRepositoryOnServer, gitConfig, keyPath, gitRepo)
		Expect(harness.CreateFleetConfigInGitRepo(gitConfig, keyPath, gitRepo, fleetName, phaseFleetSpec("baseline"))).To(Succeed())
		Expect(harness.CreateRepositoryWithValidE2ECredentials(gitServices.GitServer.InternalHost, gitServices.GitServer.InternalPort, gitRepo, key)).To(Succeed())
		var ociSpec v1beta1.RepositorySpec
		Expect(ociSpec.FromOciRepoSpec(v1beta1.OciRepoSpec{
			Type: v1beta1.OciRepoSpecTypeOci, Registry: registry.Listener.Addr().String(), Scheme: lo.ToPtr(v1beta1.Http),
		})).To(Succeed())
		Expect(harness.CreateRepository(ociSpec, v1beta1.ObjectMeta{Name: &ociRepo})).To(Succeed())
		Expect(harness.CreateResourceSyncForRepo(syncName, gitRepo, "main")).To(Succeed())
		DeferCleanup(func() {
			Expect(harness.DeleteResourceSync(syncName)).To(Succeed())
			Expect(harness.DeleteFleetIgnoreNotFound(fleetName)).To(Succeed())
			Expect(harness.CleanUpAllTestResources()).To(Succeed())
		})

		Expect(harness.WaitForRepositoryAccessible(ociRepo, outageTimeout, polling)).To(Succeed())
		Eventually(fleetPhase, outageTimeout, polling).WithArguments(harness, fleetName).Should(Equal("baseline"))
		invocation := periodicInvocation(ctx, host)

		By("hanging repository checks until every consumer is blocked and the shared queue is full")
		registry.mode.Store(registryHanging)
		Eventually(registry.blocked.Load, 15*time.Second, polling).Should(BeEquivalentTo(periodicConsumers))
		Eventually(func() (string, error) {
			return host.GetServiceLogs(ctx, infra.ServicePeriodic, 20)
		}, 15*time.Second, polling).Should(ContainSubstring("channel is full"))
		Expect(harness.CreateFleetConfigInGitRepo(gitConfig, keyPath, gitRepo, fleetName, phaseFleetSpec("outage"))).To(Succeed())

		By("failing the hung checks and verifying the outage is reported")
		registry.stopHanging()
		Expect(harness.WaitForRepositoryNotAccessible(ociRepo, outageTimeout, polling)).To(Succeed())

		By("restoring the registry and verifying periodic work recovers without a service restart")
		registry.mode.Store(registryHealthy)
		Expect(harness.WaitForRepositoryAccessible(ociRepo, outageTimeout, polling)).To(Succeed())
		Eventually(fleetPhase, outageTimeout, polling).WithArguments(harness, fleetName).Should(Equal("outage"))
		Expect(periodicInvocation(ctx, host)).To(Equal(invocation), "recovery must not depend on a periodic service restart")
	})
})

const (
	registryHealthy int32 = iota
	registryHanging
	registryFailing
)

// outageRegistry is reachable from the deployment host, unlike a loopback httptest server.
type outageRegistry struct {
	*httptest.Server
	mode    atomic.Int32
	blocked atomic.Int32
	release chan struct{}
}

func startOutageRegistry() *outageRegistry {
	listener, err := net.Listen("tcp", net.JoinHostPort(auxiliary.GetHostIP(), "0"))
	Expect(err).ToNot(HaveOccurred())
	r := &outageRegistry{release: make(chan struct{})}
	r.Server = &httptest.Server{Listener: listener, Config: &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second}}
	r.Start()
	return r
}

func (r *outageRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch r.mode.Load() {
	case registryHealthy:
		w.WriteHeader(http.StatusOK)
		return
	case registryHanging:
		r.blocked.Add(1)
		defer r.blocked.Add(-1)
		select {
		case <-r.release:
		case <-req.Context().Done():
		}
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// stopHanging releases blocked checks with a failure response.
func (r *outageRegistry) stopHanging() {
	if r.mode.Swap(registryFailing) == registryHanging {
		close(r.release)
	}
}

func (r *outageRegistry) stop() {
	r.stopHanging()
	r.Close()
}

// configurePeriodic applies test settings and restores the original configuration on cleanup.
func configurePeriodic(providers *infra.Providers, host *quadlet.InfraProvider) {
	original, err := host.GetStandaloneServiceConfig()
	Expect(err).ToNot(HaveOccurred())
	var cfg map[string]any
	Expect(yaml.Unmarshal([]byte(original), &cfg)).To(Succeed())
	cfg["periodic"] = map[string]any{
		"consumers": periodicConsumers,
		"tasks": map[string]any{
			"repositoryTester": map[string]any{"schedule": map[string]any{"interval": "500ms"}},
			"resourceSync":     map[string]any{"schedule": map[string]any{"interval": "1s"}},
		},
	}
	updated, err := yaml.Marshal(cfg)
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(restartPeriodicWithConfig, providers, host, original)
	restartPeriodicWithConfig(providers, host, string(updated))
}

func restartPeriodicWithConfig(providers *infra.Providers, host *quadlet.InfraProvider, config string) {
	Expect(host.SetStandaloneServiceConfig(config)).To(Succeed())
	Expect(providers.Lifecycle.Restart(infra.ServicePeriodic)).To(Succeed())
	Expect(providers.Lifecycle.WaitForReady(infra.ServicePeriodic, 2*time.Minute)).To(Succeed())
}

func phaseFleetSpec(phase string) v1beta1.FleetSpec {
	return v1beta1.FleetSpec{Selector: &v1beta1.LabelSelector{MatchLabels: &map[string]string{phaseLabel: phase}}}
}

func fleetPhase(harness *e2e.Harness, name string) (string, error) {
	fleet, err := harness.GetFleet(name)
	if err != nil {
		return "", err
	}
	return lo.FromPtr(lo.FromPtr(fleet.Spec.Selector).MatchLabels)[phaseLabel], nil
}

// periodicInvocation changes whenever systemd restarts the periodic service.
func periodicInvocation(ctx context.Context, host *quadlet.InfraProvider) string {
	unit := quadlet.GetServiceInfo(infra.ServicePeriodic).SystemdUnit
	out, err := host.RunCommandContext(ctx, "systemctl", "show", unit, "--property=InvocationID", "--value")
	Expect(err).ToNot(HaveOccurred())
	Expect(strings.TrimSpace(out)).ToNot(BeEmpty())
	return strings.TrimSpace(out)
}
