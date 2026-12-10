package periodic_test

import (
	"context"
	"fmt"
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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
		registry, err := startOutageRegistry()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(registry.stop)

		By("running periodic with few consumers and fast repository and ResourceSync schedules")
		Expect(configurePeriodic(providers, host)).To(Succeed())

		By("creating an OCI repository and a ResourceSync-managed Fleet")
		gitConfig := e2e.GitServerConfig{Host: gitServices.GitServer.Host, Port: gitServices.GitServer.Port, User: "user"}
		keyPath, err := gitServices.GetGitSSHPrivateKeyPath()
		Expect(err).ToNot(HaveOccurred())
		key, err := gitServices.GetGitSSHPrivateKey()
		Expect(err).ToNot(HaveOccurred())
		Expect(harness.CreateGitRepositoryOnServer(gitConfig, keyPath, gitRepo)).To(Succeed())
		DeferCleanup(harness.DeleteGitRepositoryOnServer, gitConfig, keyPath, gitRepo)
		Expect(harness.CreateFleetConfigInGitRepo(gitConfig, keyPath, gitRepo, fleetName, phaseFleetSpec("baseline"))).To(Succeed())
		// Cleanups run in reverse, so the ResourceSync is deleted before the Fleet it manages.
		DeferCleanup(harness.CleanUpAllTestResources)
		DeferCleanup(harness.DeleteFleetIgnoreNotFound, fleetName)
		DeferCleanup(harness.DeleteResourceSync, syncName)
		Expect(harness.CreateRepositoryWithValidE2ECredentials(gitServices.GitServer.InternalHost, gitServices.GitServer.InternalPort, gitRepo, key)).To(Succeed())
		var ociSpec v1beta1.RepositorySpec
		Expect(ociSpec.FromOciRepoSpec(v1beta1.OciRepoSpec{
			Type: v1beta1.OciRepoSpecTypeOci, Registry: registry.Listener.Addr().String(), Scheme: lo.ToPtr(v1beta1.Http),
		})).To(Succeed())
		Expect(harness.CreateRepository(ociSpec, v1beta1.ObjectMeta{Name: &ociRepo})).To(Succeed())
		Expect(harness.CreateResourceSyncForRepo(syncName, gitRepo, "main")).To(Succeed())

		Expect(harness.WaitForRepositoryAccessible(ociRepo, outageTimeout, polling)).To(Succeed())
		Eventually(fleetPhase, outageTimeout, polling).WithArguments(harness, fleetName).Should(Equal("baseline"))
		invocation, err := periodicInvocation(ctx, host)
		Expect(err).ToNot(HaveOccurred())

		By("hanging repository checks until every consumer is blocked and the shared queue is full")
		registry.mode.Store(registryHanging)
		Eventually(registry.blocked.Load, 15*time.Second, polling).Should(BeEquivalentTo(periodicConsumers))
		// Only queue-full errors from this periodic run, logged after every consumer is blocked, count.
		queueFullErrors := func() (int, error) {
			out, err := host.RunCommandContext(ctx, "journalctl", "_SYSTEMD_INVOCATION_ID="+invocation, "--no-pager")
			return strings.Count(out, "channel is full"), err
		}
		before, err := queueFullErrors()
		Expect(err).ToNot(HaveOccurred())
		Eventually(queueFullErrors, 15*time.Second, polling).Should(BeNumerically(">", before))
		// No consumer is free once the queue is full, so extra blocked checks mean the consumer limit was ignored.
		Expect(registry.blocked.Load()).To(BeEquivalentTo(periodicConsumers))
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

// startOutageRegistry starts a healthy registry on the auxiliary host IP.
func startOutageRegistry() (*outageRegistry, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(auxiliary.GetHostIP(), "0"))
	if err != nil {
		return nil, fmt.Errorf("listen for outage registry: %w", err)
	}
	r := &outageRegistry{release: make(chan struct{})}
	r.Server = &httptest.Server{Listener: listener, Config: &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second}}
	r.Start()
	return r, nil
}

// ServeHTTP answers 200 when healthy, holds requests until release when hanging, and answers 503 otherwise.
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

// stop releases any blocked checks and shuts the registry down.
func (r *outageRegistry) stop() {
	r.stopHanging()
	r.Close()
}

// configurePeriodic applies test settings and restores the original configuration on cleanup.
func configurePeriodic(providers *infra.Providers, host *quadlet.InfraProvider) error {
	original, err := host.GetStandaloneServiceConfig()
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(original), &cfg); err != nil {
		return fmt.Errorf("parse standalone service config: %w", err)
	}
	// Override only what the test needs; other periodic settings stay as deployed.
	for _, s := range []struct {
		value any
		path  []string
	}{
		{int64(periodicConsumers), []string{"periodic", "consumers"}},
		{"500ms", []string{"periodic", "tasks", "repositoryTester", "schedule", "interval"}},
		{"1s", []string{"periodic", "tasks", "resourceSync", "schedule", "interval"}},
	} {
		if err := unstructured.SetNestedField(cfg, s.value, s.path...); err != nil {
			return fmt.Errorf("set %s: %w", strings.Join(s.path, "."), err)
		}
	}
	updated, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal standalone service config: %w", err)
	}
	DeferCleanup(restartPeriodicWithConfig, providers, host, original)
	return restartPeriodicWithConfig(providers, host, string(updated))
}

// restartPeriodicWithConfig writes the standalone service config and restarts periodic so it takes effect.
func restartPeriodicWithConfig(providers *infra.Providers, host *quadlet.InfraProvider, config string) error {
	if err := host.SetStandaloneServiceConfig(config); err != nil {
		return err
	}
	if err := providers.Lifecycle.Restart(infra.ServicePeriodic); err != nil {
		return err
	}
	return providers.Lifecycle.WaitForReady(infra.ServicePeriodic, 2*time.Minute)
}

// phaseFleetSpec returns a Fleet spec whose selector label records the test phase.
func phaseFleetSpec(phase string) v1beta1.FleetSpec {
	return v1beta1.FleetSpec{Selector: &v1beta1.LabelSelector{MatchLabels: &map[string]string{phaseLabel: phase}}}
}

// fleetPhase returns the phase label from the Fleet's selector.
func fleetPhase(harness *e2e.Harness, name string) (string, error) {
	fleet, err := harness.GetFleet(name)
	if err != nil {
		return "", err
	}
	return lo.FromPtr(lo.FromPtr(fleet.Spec.Selector).MatchLabels)[phaseLabel], nil
}

// periodicInvocation changes whenever systemd restarts the periodic service.
func periodicInvocation(ctx context.Context, host *quadlet.InfraProvider) (string, error) {
	unit := quadlet.GetServiceInfo(infra.ServicePeriodic).SystemdUnit
	out, err := host.RunCommandContext(ctx, "systemctl", "show", unit, "--property=InvocationID", "--value")
	if err != nil {
		return "", err
	}
	invocation := strings.TrimSpace(out)
	if invocation == "" {
		return "", fmt.Errorf("%s has no InvocationID", unit)
	}
	return invocation, nil
}
