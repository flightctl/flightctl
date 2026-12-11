package catalogcollector_test

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	suiteCtx context.Context

	// suiteAuthProvider is the identity provider every API server in this
	// suite trusts. The Flight Control API server authenticates every request,
	// so the collector and the harness both present the token it accepts.
	suiteAuthProvider *testAuthProvider
)

func TestCatalogCollectorSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Catalog Collector Integration Suite")
}

var _ = BeforeSuite(func() {
	suiteCtx = testutil.InitSuiteTracerForGinkgo("Catalog Collector Integration Suite")
	Expect(integrationstack.EnsureRunning(suiteCtx)).To(Succeed())

	suiteAuthProvider = startTestAuthProvider()
})

var _ = AfterSuite(func() {
	if suiteAuthProvider != nil {
		suiteAuthProvider.Close()
	}
})
