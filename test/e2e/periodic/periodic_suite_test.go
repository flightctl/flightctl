package periodic_test

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var gitServices *auxiliary.Services

func TestPeriodic(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Periodic E2E Suite")
}

var _ = BeforeSuite(func() {
	infra.SkipIfNotQuadlet("periodic outage coverage reconfigures the Quadlet periodic service")
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	_, _, err := e2e.SetupWorkerHarnessWithoutVM()
	Expect(err).ToNot(HaveOccurred())
	gitServices, err = auxiliary.StartServices(context.Background(), []auxiliary.Service{auxiliary.ServiceGitServer})
	Expect(err).ToNot(HaveOccurred())
})

var _ = AfterSuite(func() {
	if gitServices != nil {
		gitServices.Cleanup(context.Background())
	}
})
