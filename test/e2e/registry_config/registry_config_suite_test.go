package registry_config_test

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// TestRegistryConfig runs the delivered registry configuration E2E suite.
func TestRegistryConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Registry Configuration E2E Suite")
}

var registry *auxiliary.Registry

var _ = BeforeSuite(func() {
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	aux := e2e.StartAuxServicesAsyncWith(context.Background(), auxiliary.ServiceRegistry)
	e2e.SetupWorkerHarnessOrAbort()
	registry = aux.Wait().Registry
})

var _ = BeforeEach(func() {
	harness := e2e.GetWorkerHarness()
	harness.SetTestContext(util.StartSpecTracerForGinkgo(e2e.GetWorkerContext()))
	// Specs start the agent after setting up any local accounts or service overrides.
	Expect(harness.SetupVMFromPool(GinkgoParallelProcess())).To(Succeed())
})

var _ = AfterEach(func() {
	harness := e2e.GetWorkerHarness()
	defer harness.SetTestContext(e2e.GetWorkerContext())
	Expect(harness.CleanUpAllTestResources()).To(Succeed())
})
