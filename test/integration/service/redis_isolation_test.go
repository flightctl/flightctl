package service_test

import (
	"net"
	"strconv"

	"github.com/flightctl/flightctl/internal/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
)

var _ = Describe("Service integration fixtures", func() {
	It("When a fixture has outstanding Redis work a second fixture should start isolated", func(ctx SpecContext) {
		openRedis := func(suite *ServiceTestSuite) *redis.Client {
			kv := suite.cfg.KV
			client := redis.NewClient(&redis.Options{
				Addr:     net.JoinHostPort(kv.Hostname, strconv.FormatUint(uint64(kv.Port), 10)),
				Password: kv.Password.Value(),
			})
			DeferCleanup(client.Close)
			return client
		}
		const cacheKey = "fixture-cache"
		const notificationChannel = "fixture-notifications"

		first := NewServiceTestSuite()
		first.Setup()
		firstRedis := openRedis(first)
		Expect(firstRedis.XAdd(ctx, &redis.XAddArgs{Stream: consts.TaskQueue, Values: map[string]string{"work": "first fixture"}}).Err()).To(Succeed())
		Expect(firstRedis.XGroupCreate(ctx, consts.TaskQueue, consts.TaskQueue+"-group", "0").Err()).To(Succeed())
		Expect(first.kvStore.Set(ctx, cacheKey, []byte("first fixture"), 0)).To(Succeed())
		subscriber := firstRedis.Subscribe(ctx, notificationChannel)
		DeferCleanup(subscriber.Close)
		_, err := subscriber.Receive(ctx)
		Expect(err).NotTo(HaveOccurred())

		second := NewServiceTestSuite()
		second.Setup()
		secondRedis := openRedis(second)
		Expect(secondRedis.XLen(ctx, consts.TaskQueue).Result()).To(BeZero())
		cached, err := second.kvStore.Get(ctx, cacheKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(cached).To(BeNil())
		Expect(secondRedis.Publish(ctx, notificationChannel, "second fixture").Result()).To(BeZero())

		Expect(firstRedis.XLen(ctx, consts.TaskQueue).Result()).To(Equal(int64(1)))
		Expect(firstRedis.XInfoGroups(ctx, consts.TaskQueue).Result()).To(HaveLen(1))
		Expect(firstRedis.Publish(ctx, notificationChannel, "first fixture").Result()).To(Equal(int64(1)))
	})
})
