//go:build firmware_e2e

package firmware_updater_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	optInEnv   = "E2E_UPDATER_CATALOG"
	releaseEnv = "E2E_UPDATER_CATALOG_RELEASE"
	chartEnv   = "E2E_UPDATER_CATALOG_CHART"
)

func TestFirmwareUpdaterCatalog(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Firmware Updater Catalog E2E Suite")
}

var _ = BeforeSuite(func() {
	if os.Getenv(optInEnv) != "1" {
		Skip("Firmware updater catalog e2e requires an opted-in dedicated Helm deployment")
	}
	config, _ := GinkgoConfiguration()
	Expect(config.ParallelTotal).To(Equal(1), "the dedicated catalog suite requires one Ginkgo process")
	for _, name := range []string{
		releaseEnv, chartEnv, infra.EnvKubeConfig, infra.EnvE2EKubeContext,
		infra.EnvE2ENamespace, "FLIGHTCTL_INTERNAL_NS", infra.EnvE2EAPIEndpoint,
	} {
		Expect(strings.TrimSpace(os.Getenv(name))).NotTo(BeEmpty(), "set %s for the dedicated deployment", name)
	}

	chart := os.Getenv(chartEnv)
	Expect(filepath.IsAbs(chart)).To(BeTrue(), "%s must be an absolute chart path", chartEnv)
	_, err := os.Stat(filepath.Join(chart, "Chart.yaml"))
	Expect(err).NotTo(HaveOccurred())
	_, err = exec.LookPath("helm")
	Expect(err).NotTo(HaveOccurred())

	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	Expect(setup.GetDefaultProviders().UpdaterCatalog).NotTo(BeNil(), "the catalog suite requires a Helm deployment")
	e2e.SetupWorkerHarnessOrAbort()
})

var _ = BeforeEach(func() {
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()
	// The harness's SetTestContext registers raw panic and AVC log output.
	// Use this suite's scoped diagnostics so credential canaries stay private.
	harness.Context = util.StartSpecTracerForGinkgo(suiteCtx)

	_, err := login.LoginToAPIWithToken(harness)
	Expect(err).NotTo(HaveOccurred())
	Expect(harness.SetupVMFromPoolAndStartAgent(GinkgoParallelProcess())).To(Succeed())
})

var _ = AfterEach(func() {
	harness := e2e.GetWorkerHarness()
	defer func() { harness.Context = e2e.GetWorkerContext() }()

	if CurrentSpecReport().Failed() && harness.VM != nil {
		// Raw agent and deployment logs can contain the credential canary.
		// Report only the bounded receipt fields needed to diagnose delivery.
		if view, err := readRetainedPolicy(harness); err == nil {
			GinkgoWriter.Printf("Retained firmware policy revision=%d digest=%s\n", view.Revision, view.Digest)
		}
	}
	Expect(harness.CleanUpAllTestResources()).To(Succeed())
})
