package device_logs_test

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestDeviceLogs(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Device Logs E2E Suite")
}

var _ = BeforeSuite(func() {
	auxFuture := e2e.StartAuxServicesAsync(context.Background())
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	e2e.SetupWorkerHarnessOrAbort()
	auxFuture.Wait()
})

var _ = BeforeEach(func() {
	workerID := GinkgoParallelProcess()
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()
	ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
	harness.SetTestContext(ctx)

	// Teardown is registered here, as a cleanup rather than an AfterEach, and
	// before the VM is taken: Ginkgo runs every explicit AfterEach ahead of
	// any DeferCleanup, so an AfterEach would delete resources while a spec
	// that dropped to an unprivileged principal has not yet been restored to
	// an administrator -- and the deletes below go through the CLI as whoever
	// is currently logged in. Registering first instead makes this the last
	// cleanup to run, after the nested ones a spec adds: session restore,
	// then binding, then role, then the resources below.
	//
	// Registering before the VM is taken also means a failure in
	// SetupVMFromPoolAndStartAgent is still followed by this cleanup.
	DeferCleanup(func() {
		// The suite context is restored whatever the teardown does, so a
		// failed cleanup does not leave the harness pinned to a finished
		// spec's context.
		defer harness.SetTestContext(suiteCtx)
		harness.PrintAgentLogsIfFailed()
		harness.CaptureDeploymentLogsIfFailed()
		Expect(harness.CleanUpAllTestResources()).To(Succeed())
	})

	// Every spec reads logs from a real agent, so each one starts from a
	// pristine VM with the agent running rather than inheriting whatever the
	// previous spec left in the journal or under the log root.
	Expect(harness.SetupVMFromPoolAndStartAgent(workerID)).To(Succeed())
})
