package encryption_test

import (
	"context"
	"testing"
	"time"

	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// loginRetryTimeout is how long to retry login during recovery restarts.
	// The API pod may report Ready in K8s before the process accepts TLS connections.
	loginRetryTimeout = 2 * time.Minute
	// loginProbeTimeout is how long to retry login at the start of each spec before
	// triggering recovery. Kept short so a crash-loop is detected quickly without
	// burning 2 minutes per spec on a broken cluster.
	loginProbeTimeout = 30 * time.Second
)

var (
	auxSvcs *auxiliary.Services
	// originalServiceConfig is the API service config captured at suite start before
	// any test mutations. The recovery path uses it to restore services to a known-good
	// state without synthesizing an encryption block that may reference key files that
	// don't exist on this deployment.
	originalServiceConfig string
)

func TestEncryption(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Encryption at Rest E2E Suite")
}

var _ = SynchronizedBeforeSuite(func() []byte {
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())

	ctx := context.Background()

	// Start shared services once for the shard; other procs reuse them.
	svcs, err := auxiliary.StartServices(ctx, []auxiliary.Service{
		auxiliary.ServiceKeycloak,
		auxiliary.ServiceGitServer,
		auxiliary.ServicePrometheus,
	})
	Expect(err).ToNot(HaveOccurred(), "failed to start auxiliary services")
	Expect(svcs.Keycloak.URL).ToNot(BeEmpty(), "Keycloak URL must not be empty")

	_, _, err = e2e.SetupWorkerHarnessWithoutVM()
	Expect(err).ToNot(HaveOccurred(), "failed to setup worker harness")

	originalServiceConfig = captureOriginalServiceConfig()

	harness := e2e.GetWorkerHarness()
	if _, loginErr := login.LoginToAPIWithTokenWithRetry(harness, loginRetryTimeout); loginErr != nil {
		GinkgoWriter.Printf("BeforeSuite: initial login failed (%v); attempting recovery by restoring original service config\n", loginErr)
		Expect(recoverServicesToOriginalConfig()).To(Succeed(), "recovery: restore original service config")
		Expect(restartServicesAndWait()).To(Succeed(), "recovery: restart services after config restore")
		_, err = login.LoginToAPIWithTokenWithRetry(harness, loginRetryTimeout)
		Expect(err).ToNot(HaveOccurred(), "bootstrap admin login failed after recovery")
	}
	cleanUpStableEncryptionResources(harness)
	return []byte(originalServiceConfig)
}, func(data []byte) {
	originalServiceConfig = string(data)
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())

	ctx := context.Background()
	var err error
	auxSvcs, err = auxiliary.StartServices(ctx, []auxiliary.Service{
		auxiliary.ServiceKeycloak,
		auxiliary.ServiceGitServer,
		auxiliary.ServicePrometheus,
	})
	Expect(err).ToNot(HaveOccurred(), "failed to start auxiliary services")

	_, _, err = e2e.SetupWorkerHarnessWithoutVM()
	Expect(err).ToNot(HaveOccurred(), "failed to setup worker harness")
})

var _ = BeforeEach(func() {
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
	harness.SetTestContext(ctx)

	// Probe with a short timeout first. If the API is down (e.g. a previous test
	// crashed it with a bad encryption config), trigger the same recovery as
	// BeforeSuite rather than waiting 2 minutes per spec.
	if _, loginErr := login.LoginToAPIWithTokenWithRetry(harness, loginProbeTimeout); loginErr != nil {
		GinkgoWriter.Printf("BeforeEach: login probe failed (%v); attempting recovery by restoring original service config\n", loginErr)
		Expect(recoverServicesToOriginalConfig()).To(Succeed(), "recovery: restore original service config")
		Expect(restartServicesAndWait()).To(Succeed(), "recovery: restart services after config restore")
		_, err := login.LoginToAPIWithTokenWithRetry(harness, loginRetryTimeout)
		Expect(err).ToNot(HaveOccurred(), "restore admin login before spec (after recovery)")
	}
	// Always clean up stable resources that may have been left by a previous crashed spec.
	// enc-rot-ap-stable uses the same issuer+clientId as S4 and S8; if it persists after a
	// crash (AfterAll ran with the API down and could not delete it), subsequent specs get
	// a 409 even when the API is healthy and the recovery branch above is not entered.
	cleanUpStableEncryptionResources(harness)
})

var _ = AfterEach(func() {
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	harness.PrintAgentLogsIfFailed()
	harness.CaptureDeploymentLogsIfFailed()

	err := harness.CleanUpAllTestResources()
	Expect(err).ToNot(HaveOccurred(), "cleanup test resources")

	harness.SetTestContext(suiteCtx)
})

var _ = AfterSuite(func() {
	if auxSvcs != nil {
		auxSvcs.Cleanup(context.Background())
	}
})

func init() {
	SetDefaultEventuallyTimeout(testutil.DURATION_TIMEOUT)
	SetDefaultEventuallyPollingInterval(testutil.EVENTUALLY_POLLING_250)
}
