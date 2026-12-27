package delta_worker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	deltaconfig "github.com/flightctl/flightctl/internal/delta_worker/config"
	deltatasks "github.com/flightctl/flightctl/internal/delta_worker/tasks"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/worker_client"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

var (
	suiteCtx      context.Context
	redisHost     string
	redisPort     uint
	redisPassword domain.SecureString
	redisClient   *redis.Client
	redisCleanup  func()
)

func TestDeltaWorker(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Delta Worker Suite")
}

var _ = BeforeSuite(func() {
	suiteCtx = testutil.InitSuiteTracerForGinkgo("Delta Worker Suite")
	Expect(integrationstack.EnsureRunning(suiteCtx)).To(Succeed())
	DeferCleanup(testdb.UseBackgroundClones())

	var err error
	redisHost, redisPort, redisPassword, redisCleanup, err = testdb.CreateTestRedis(
		suiteCtx, flightlog.InitLogs())
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	if redisCleanup != nil {
		redisCleanup()
	}
})

var _ = Describe("Delta worker consumers", func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		log      *logrus.Logger
		provider queues.Provider
	)

	BeforeEach(func() {
		provider = nil
		redisClient = nil
		baseCtx := testutil.StartSpecTracerForGinkgo(suiteCtx)
		ctx, cancel = context.WithCancel(baseCtx)
		log = flightlog.InitLogs()

		redisClient = redis.NewClient(&redis.Options{
			Addr:     fmt.Sprintf("%s:%d", redisHost, redisPort),
			Password: string(redisPassword),
			DB:       0,
		})
		Expect(redisClient.FlushDB(ctx).Err()).To(Succeed())

		processID := fmt.Sprintf("delta-worker-test-%s", uuid.New().String())
		var err error
		provider, err = queues.NewRedisProvider(ctx, log, processID, redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		if cancel != nil {
			cancel()
		}
		if provider != nil {
			provider.Stop()
			provider.Wait()
		}
		if redisClient != nil {
			Expect(redisClient.Close()).To(Succeed())
		}
	})

	When("LaunchConsumers is running", func() {
		It("should consume and ack PrepareDeltas on DeltaGenerationTaskQueue", func() {
			cfg := &deltaconfig.DeltaGenerationConfig{MaxConcurrentDeltaGenerations: 1}
			Expect(deltatasks.LaunchConsumers(ctx, provider, cfg, nil, log, nil)).To(Succeed())

			payload := prepareDeltasPayload()
			producer, err := provider.NewQueueProducer(ctx, consts.DeltaGenerationTaskQueue)
			Expect(err).ToNot(HaveOccurred())
			defer producer.Close()
			Expect(producer.Enqueue(ctx, payload, time.Now().UnixMicro())).To(Succeed())

			Eventually(func() int64 {
				return streamLen(ctx, consts.DeltaGenerationTaskQueue)
			}, 10*time.Second, 100*time.Millisecond).Should(Equal(int64(0)))
		})

		It("should not consume the same payload from TaskQueue", func() {
			cfg := &deltaconfig.DeltaGenerationConfig{MaxConcurrentDeltaGenerations: 1}
			Expect(deltatasks.LaunchConsumers(ctx, provider, cfg, nil, log, nil)).To(Succeed())

			payload := prepareDeltasPayload()
			probeProducer, err := provider.NewQueueProducer(ctx, consts.DeltaGenerationTaskQueue)
			Expect(err).ToNot(HaveOccurred())
			defer probeProducer.Close()
			Expect(probeProducer.Enqueue(ctx, payload, time.Now().UnixMicro())).To(Succeed())
			Eventually(func() int64 {
				return streamLen(ctx, consts.DeltaGenerationTaskQueue)
			}, 10*time.Second, 100*time.Millisecond).Should(BeZero())

			producer, err := provider.NewQueueProducer(ctx, consts.TaskQueue)
			Expect(err).ToNot(HaveOccurred())
			defer producer.Close()
			Expect(producer.Enqueue(ctx, payload, time.Now().UnixMicro())).To(Succeed())

			Consistently(func() int64 {
				return streamLen(ctx, consts.TaskQueue)
			}, 2*time.Second, 100*time.Millisecond).Should(Equal(int64(1)))
		})
	})
})

func prepareDeltasPayload() []byte {
	GinkgoHelper()
	body, err := json.Marshal(worker_client.EventWithOrgId{
		OrgId: uuid.New(),
		Event: domain.Event{Reason: domain.EventReasonPrepareDeltas},
	})
	Expect(err).ToNot(HaveOccurred())
	return body
}

func streamLen(ctx context.Context, queueName string) int64 {
	GinkgoHelper()
	n, err := redisClient.XLen(ctx, queueName).Result()
	Expect(err).ToNot(HaveOccurred())
	return n
}
