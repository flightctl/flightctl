package eap

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	TIMEOUT = time.Minute
	POLLING = time.Second
)

var simulators []*exec.Cmd

// TestEAP runs the Enrollment Approval Policy e2e suite.
func TestEAP(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Enrollment Approval Policy E2E Suite")
}

var _ = BeforeSuite(func() {
	auxFuture := e2e.StartAuxServicesAsync(context.Background())
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	_, _, err := e2e.SetupWorkerHarnessWithoutVM()
	Expect(err).NotTo(HaveOccurred())
	auxFuture.Wait()
})

var _ = BeforeEach(func() {
	workerID := GinkgoParallelProcess()
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	GinkgoWriter.Printf("🔄 [BeforeEach] Worker %d: Setting up test\n", workerID)

	simulators = nil
	ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
	harness.SetTestContext(ctx)

	_, err := login.LoginToAPIWithToken(harness)
	Expect(err).NotTo(HaveOccurred())

	GinkgoWriter.Printf("✅ [BeforeEach] Worker %d: Test setup completed\n", workerID)
})

var _ = AfterEach(func() {
	workerID := GinkgoParallelProcess()
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	GinkgoWriter.Printf("🔄 [AfterEach] Worker %d: Cleaning up test resources\n", workerID)

	harness.PrintAgentLogsIfFailed()
	harness.CaptureDeploymentLogsIfFailed()

	for _, simulator := range simulators {
		if err := harness.StopDeviceSimulator(simulator, 30*time.Second); err != nil {
			GinkgoWriter.Printf("stopping simulator: %v\n", err)
		}
	}
	simulators = nil

	err := harness.CleanUpAllTestResources()
	Expect(err).NotTo(HaveOccurred())

	harness.SetTestContext(suiteCtx)

	GinkgoWriter.Printf("✅ [AfterEach] Worker %d: Test cleanup completed\n", workerID)
})
