package service_test

import (
	"context"
	"sync/atomic"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/healthchecker"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

// interruptedHeartbeats saves the first batches with a cancelled context, so that the store fails.
type interruptedHeartbeats struct {
	deviceservice.Service
	remaining atomic.Int32
}

func (s *interruptedHeartbeats) HealthcheckDevices(ctx context.Context, orgID uuid.UUID, names []string) error {
	if s.remaining.Add(-1) >= 0 {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return s.Service.HealthcheckDevices(cancelled, orgID, names)
	}
	return s.Service.HealthcheckDevices(ctx, orgID, names)
}

var _ = Describe("Device heartbeats", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})

	DescribeTable("When a batch of heartbeats is complete it should update when the devices were last seen",
		func(failedBatches int32) {
			start := time.Now().UTC().Truncate(time.Microsecond)
			longAgo := start.Add(-time.Hour)
			for _, name := range []string{"beating-1", "beating-2", "silent"} {
				_, status := suite.Device.CreateDevice(suite.Ctx, suite.OrgID, api.Device{
					ApiVersion: api.DeviceAPIVersion,
					Kind:       api.DeviceKind,
					Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
					Spec:       &api.DeviceSpec{},
				})
				Expect(status.Code).To(Equal(int32(201)), status.Message)
				Expect(suite.SetDeviceLastSeen(name, longAgo)).To(Succeed())
			}

			// The API server shares one health checker per process. Use a separate one, so that this
			// spec does not depend on the server's lifetime.
			ctx, cancel := context.WithCancel(suite.Ctx)
			DeferCleanup(cancel)
			devices := &interruptedHeartbeats{Service: deviceservice.WrapWithTracing(suite.Device)}
			devices.remaining.Store(failedBatches)
			var checks healthchecker.HealthChecksType
			checks.Initialize(ctx, devices, suite.Log)

			lastSeen := func(g Gomega, name string) time.Time {
				seen, err := suite.DeviceStore.GetLastSeen(suite.Ctx, suite.OrgID, name)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(seen).ToNot(BeNil())
				return seen.UTC()
			}
			// Enough heartbeats complete a batch, which is saved at once instead of at the next interval.
			Eventually(func(g Gomega) {
				for range 250 {
					g.Expect(checks.Instance().Add(suite.Ctx, suite.OrgID, "beating-1")).To(Succeed())
					g.Expect(checks.Instance().Add(suite.Ctx, suite.OrgID, "beating-2")).To(Succeed())
				}
				g.Expect(lastSeen(g, "beating-1")).To(BeTemporally(">=", start))
				g.Expect(lastSeen(g, "beating-2")).To(BeTemporally(">=", start))
			}, "10s", "10ms").Should(Succeed())
			Expect(devices.remaining.Load()).To(BeNumerically("<", 0))
			Expect(lastSeen(Default, "silent")).To(BeTemporally("==", longAgo))
		},
		Entry("in the first batch", int32(0)),
		Entry("in the next batch after a failed one", int32(1)),
	)
})
