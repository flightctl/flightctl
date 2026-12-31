package registry_seed_test

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	registry *auxiliary.Registry
	harness  *e2e.Harness
)

// TestRegistrySeed runs the installation credential seeding E2E suite.
func TestRegistrySeed(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Registry Credential Seeding E2E Suite")
}

var _ = BeforeSuite(func() {
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	auxFuture := e2e.StartAuxServicesAsyncWith(context.Background(), auxiliary.ServiceRegistry)
	e2e.SetupWorkerHarnessOrAbort()
	registry = auxFuture.Wait().Registry
})

var _ = BeforeEach(func() {
	harness = e2e.GetWorkerHarness()
	// A fresh login keeps the harness pointed at the API of the environment under
	// test; without it a client config from a previous run against another
	// deployment silently serves stale organizations.
	_, err := login.LoginToAPIWithTokenWithRetry(harness, util.DURATION_TIMEOUT)
	Expect(err).NotTo(HaveOccurred())
	harness.SetTestContext(util.StartSpecTracerForGinkgo(e2e.GetWorkerContext()))
})

var _ = AfterEach(func() {
	defer harness.SetTestContext(e2e.GetWorkerContext())
	Expect(harness.CleanUpAllTestResources()).To(Succeed())
})
