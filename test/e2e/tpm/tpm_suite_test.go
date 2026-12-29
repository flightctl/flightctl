package tpm

import (
	"testing"
	"time"

	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestTPM(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "TPM E2E Suite")
}

const (
	TIMEOUT      = time.Minute
	LONG_TIMEOUT = 10 * time.Minute
	POLLING      = 250 * time.Millisecond
	LONG_POLLING = 10 * time.Second
)

const realTPMDevice = "/dev/tpm0"

var hasRealTPM bool

func init() {
	SetDefaultEventuallyTimeout(TIMEOUT)
	SetDefaultEventuallyPollingInterval(POLLING)
}

var _ = SynchronizedBeforeSuite(func() []byte {
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	e2e.SetupWorkerHarnessOrAbort()

	hasRealTPM = e2e.HostHasTPMDevice(realTPMDevice)

	// The swtpm CA files are produced by the worker's VM pool, so inject them
	// only after that setup has completed. This runs once per shard, and
	// Ginkgo starts the per-process setup only after it completes, so no TPM
	// spec can run while the API is being restarted.
	Expect(InjectTPMCerts(e2e.GetWorkerContext(), hasRealTPM)).To(Succeed())
	if hasRealTPM {
		return []byte("true")
	}
	return []byte("false")
}, func(data []byte) {
	hasRealTPM = string(data) == "true"
	Expect(setup.EnsureDefaultProviders(nil)).To(Succeed())
	if GinkgoParallelProcess() != 1 {
		e2e.SetupWorkerHarnessOrAbort()
	}
})
