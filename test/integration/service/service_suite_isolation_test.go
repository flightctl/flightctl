package service_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
)

var _ = Describe("Service suite isolation", func() {
	It("When an earlier spec leaves a message on the task queue it should not reach the next spec", func() {
		withProvider := func(suite *ServiceTestSuite, use func(ctx context.Context, provider queues.Provider)) {
			GinkgoHelper()
			ctx, cancel := context.WithCancel(suite.Ctx)
			provider, err := queues.NewRedisProvider(ctx, suite.Log, "suite-isolation-"+uuid.NewString(), redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				cancel()
				provider.Stop()
				provider.Wait()
			}()
			use(ctx, provider)
		}
		enqueue := func(ctx context.Context, provider queues.Provider, message string) {
			GinkgoHelper()
			producer, err := provider.NewQueueProducer(ctx, consts.TaskQueue)
			Expect(err).NotTo(HaveOccurred())
			Expect(producer.Enqueue(ctx, []byte(message), time.Now().UnixMicro())).To(Succeed())
		}

		earlier := NewServiceTestSuite()
		earlier.Setup()
		DeferCleanup(earlier.Teardown)
		withProvider(earlier, func(ctx context.Context, provider queues.Provider) {
			enqueue(ctx, provider, "leftover")
		})

		next := NewServiceTestSuite()
		next.Setup()
		DeferCleanup(next.Teardown)
		withProvider(next, func(ctx context.Context, provider queues.Provider) {
			enqueue(ctx, provider, "fresh")

			received := make(chan string, 2)
			consumer, err := provider.NewQueueConsumer(ctx, consts.TaskQueue)
			Expect(err).NotTo(HaveOccurred())
			Expect(consumer.Consume(ctx, func(ctx context.Context, payload []byte, entryID string, consumer queues.QueueConsumer, _ logrus.FieldLogger) error {
				received <- string(payload)
				return consumer.Complete(ctx, entryID, payload, nil)
			})).To(Succeed())

			// The queue is ordered, so a leftover message would arrive first.
			var first string
			Eventually(received, 10*time.Second).Should(Receive(&first))
			Expect(first).To(Equal("fresh"))
		})
	})
})
