package periodic_test

import (
	"context"
	"net/http"
	"testing"
	"time"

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
	harness, _, err := e2e.SetupWorkerHarnessWithoutVM()
	Expect(err).ToNot(HaveOccurred())
	// Earlier suites restart flightctl-api, and systemd reports it active before the gateway can reach it.
	Eventually(func() (int, error) {
		resp, err := harness.Client.ListRepositoriesWithResponse(harness.Context, nil)
		if err != nil {
			return 0, err
		}
		return resp.StatusCode(), nil
	}, 2*time.Minute, time.Second).Should(Equal(http.StatusOK), "API should be reachable through the gateway")
	gitServices, err = auxiliary.StartServices(context.Background(), []auxiliary.Service{auxiliary.ServiceGitServer})
	Expect(err).ToNot(HaveOccurred())
})

var _ = AfterSuite(func() {
	if gitServices != nil {
		gitServices.Cleanup(context.Background())
	}
})
