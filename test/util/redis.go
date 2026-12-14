package util

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
)

// StartSpecRedis starts a Redis instance for one spec. Register component cleanup
// after this call so Ginkgo stops clients and workers before removing Redis.
func StartSpecRedis(ctx context.Context, log *logrus.Logger) (string, uint, domain.SecureString) {
	ginkgo.GinkgoHelper()
	host, port, password, cleanup, err := testdb.CreateTestRedis(ctx, log)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	ginkgo.DeferCleanup(cleanup)
	return host, port, password
}
