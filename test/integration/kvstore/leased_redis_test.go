package kvstore_test

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
)

var _ = Describe("Test Redis servers", func() {
	connect := func(host string, port uint, password domain.SecureString) *redis.Client {
		client := redis.NewClient(&redis.Options{Addr: fmt.Sprintf("%s:%d", host, port), Password: password.Value(), MaxRetries: -1})
		DeferCleanup(client.Close)
		return client
	}
	create := func(ctx context.Context) (*redis.Client, func()) {
		host, port, password, cleanup, err := testdb.CreateTestRedis(ctx, flightlog.InitLogs())
		Expect(err).NotTo(HaveOccurred())
		return connect(host, port, password), cleanup
	}

	// Serial: no other process may take the released server.
	It("When a server was used before it should come back empty and with default settings", Serial, func(ctx SpecContext) {
		first, cleanup := create(ctx)
		address := first.Options().Addr
		Expect(first.Set(ctx, "key", "value", 0).Err()).To(Succeed())
		Expect(first.ConfigSet(ctx, "maxmemory-policy", "allkeys-lru").Err()).To(Succeed())
		Expect(first.Do(ctx, "CLIENT", "PAUSE", 60000, "WRITE").Err()).To(Succeed())
		subscription := first.Subscribe(ctx, "channel")
		DeferCleanup(subscription.Close)
		_, err := subscription.Receive(ctx)
		Expect(err).NotTo(HaveOccurred())
		cleanup()

		// Processes that have finished may have released other servers. Hold those until the used one comes back.
		second, cleanup := create(ctx)
		DeferCleanup(cleanup)
		for range 8 {
			if second.Options().Addr == address {
				break
			}
			second, cleanup = create(ctx)
			DeferCleanup(cleanup)
		}
		Expect(second.Options().Addr).To(Equal(address))
		Expect(second.DBSize(ctx).Val()).To(BeZero())
		Expect(second.ConfigGet(ctx, "maxmemory-policy").Val()).To(HaveKeyWithValue("maxmemory-policy", "noeviction"))
		Expect(second.Set(ctx, "key", "value", 0).Err()).To(Succeed(), "writes should no longer be paused")
	})

	It("When a server saves a snapshot it should not appear in another server", func(ctx SpecContext) {
		first, cleanupFirst := create(ctx)
		DeferCleanup(cleanupFirst)
		Expect(first.Set(ctx, "snapshot-key", "value", 0).Err()).To(Succeed())
		Expect(first.Save(ctx).Err()).To(Succeed())

		second, cleanupSecond := create(ctx)
		DeferCleanup(cleanupSecond)
		Expect(second.Options().Addr).NotTo(Equal(first.Options().Addr))
		Expect(second.Exists(ctx, "snapshot-key").Val()).To(BeZero())
	})

	It("When a lease ends it should reject clients using the old credentials", func(ctx SpecContext) {
		first, cleanup := create(ctx)
		address := first.Options().Addr
		oldPassword := first.Options().Password
		Expect(oldPassword).NotTo(BeEmpty())
		cleanup()

		stale := redis.NewClient(&redis.Options{Addr: address, Password: oldPassword, MaxRetries: -1})
		DeferCleanup(stale.Close)
		err := stale.Ping(ctx).Err()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("WRONGPASS"))

		second, cleanupSecond := create(ctx)
		DeferCleanup(cleanupSecond)
		Expect(second.Options().Password).NotTo(Equal(oldPassword))
	})

	It("When two servers are in use at the same time it should keep them apart", func(ctx SpecContext) {
		first, cleanupFirst := create(ctx)
		DeferCleanup(cleanupFirst)
		second, cleanupSecond := create(ctx)
		DeferCleanup(cleanupSecond)
		suite := connect(redisHost, redisPort, redisPassword)

		Expect(first.Set(ctx, "key", "value", 0).Err()).To(Succeed())
		for _, other := range []*redis.Client{second, suite} {
			Expect(other.Options().Addr).NotTo(Equal(first.Options().Addr))
			Expect(other.Exists(ctx, "key").Val()).To(BeZero())
		}
	})
})
