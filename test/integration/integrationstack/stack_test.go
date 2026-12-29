package integrationstack

import (
	"context"
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestIntegrationStack(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Integration Stack Suite")
}

var _ = Describe("Recorded integration stack", func() {
	It("When the configured Redis password changes it should not reuse the recorded stack", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		Expect(EnsureRunning(ctx)).To(Succeed())
		Expect(useRecordedStack(ctx)).To(BeTrue(), "the stack should accept the configured Redis password")

		oldPassword, wasSet := os.LookupEnv("KV_PASSWORD")
		Expect(os.Setenv("KV_PASSWORD", RedisPassword()+"-changed")).To(Succeed())
		DeferCleanup(func() {
			if wasSet {
				_ = os.Setenv("KV_PASSWORD", oldPassword)
			} else {
				_ = os.Unsetenv("KV_PASSWORD")
			}
		})
		Expect(useRecordedStack(ctx)).To(BeFalse(), "the stack accepted a different Redis password")
	})
})
