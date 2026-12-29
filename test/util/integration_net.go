package util

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/test/util/testdb"
)

// IntegrationRedisPassword returns the Redis password for integration tests.
// There is no shared Redis server: each test suite gets its own from testdb.CreateTestRedis() and
// uses the returned host and port.
func IntegrationRedisPassword() domain.SecureString {
	return testdb.IntegrationRedisPassword()
}
