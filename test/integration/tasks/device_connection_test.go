package tasks_test

import (
	"context"
	"fmt"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var _ = Describe("DeviceConnection", func() {
	var (
		log            *logrus.Logger
		ctx            context.Context
		orgId          uuid.UUID
		deviceStore    devicestore.Store
		cfg            *config.Config
		dbName         string
		db             *gorm.DB
		workerClient   *worker_client.MockWorkerClient
		ctrl           *gomock.Controller
		connectionTask *tasks.DeviceConnection
		kvStore        kvstore.KVStore
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		orgId = store.NullOrgId
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		deviceStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		newDeviceStore := devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		fleetStore := fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		eventStore := eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
		ctrl = gomock.NewController(GinkgoT())
		kvStore, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		workerClient = worker_client.NewMockWorkerClient(ctrl)
		Expect(err).ToNot(HaveOccurred())
		eventsSvc := events.NewServiceHandler(eventStore, workerClient, log)
		deviceSvc := deviceservice.NewDeviceServiceHandler(newDeviceStore, nil, fleetStore, eventsSvc, kvStore, "", log)
		connectionTask = tasks.NewDeviceConnection(log, deviceSvc)
	})

	// Helper function to set device lastSeen directly in the database
	setDeviceLastSeen := func(deviceName string, lastSeen time.Time) error {
		result := db.WithContext(ctx).Model(&model.DeviceTimestamp{}).Where("org_id = ? AND name = ?", orgId, deviceName).Updates(map[string]interface{}{
			"last_seen": lastSeen,
		})
		return result.Error
	}

	AfterEach(func() {
		if kvStore != nil {
			kvStore.Close()
		}
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
		ctrl.Finish()
	})

	Context("when there are no devices", func() {
		It("should complete successfully without errors", func() {
			connectionTask.Poll(ctx, orgId)
			// Should not panic or error
		})
	})

	Context("when devices are connected", func() {
		BeforeEach(func() {
			// Create devices that have checked in recently
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("connected-device-%d", i)
				testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

				// Get the device and update its status
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())

				// Set device status to online
				device.Status.Summary.Status = api.DeviceSummaryStatusOnline
				_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				// Set a recent last seen time directly in the database
				recentTime := time.Now().Add(-1 * time.Minute)
				err = setDeviceLastSeen(deviceName, recentTime)
				Expect(err).ToNot(HaveOccurred())
			}
		})

		It("should not mark connected devices as unknown", func() {
			connectionTask.Poll(ctx, orgId)

			// Check that all devices remain online
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("connected-device-%d", i)
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
			}
		})
	})

	Context("when devices are disconnected", func() {
		BeforeEach(func() {
			// Create devices that haven't checked in for a while
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("disconnected-device-%d", i)
				testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

				// Get the device and update its status
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())

				// Set device status to online
				device.Status.Summary.Status = api.DeviceSummaryStatusOnline
				device.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
				device.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
				_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				// Set an old last seen time directly in the database (more than DeviceDisconnectedTimeout ago)
				oldTime := time.Now().Add(-10 * time.Minute)
				err = setDeviceLastSeen(deviceName, oldTime)
				Expect(err).ToNot(HaveOccurred())
			}
		})

		It("should mark disconnected devices as unknown", func() {
			// Each changed status emits the status reconciliation event and the focused disconnect event.
			workerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(6)
			connectionTask.Poll(ctx, orgId)

			// Check that all devices are marked as unknown
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("disconnected-device-%d", i)
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusUnknown))
				Expect(device.Status.Summary.Info).ToNot(BeNil())
				Expect(*device.Status.Summary.Info).To(ContainSubstring("Device is disconnected"))
				Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusUnknown))
			}
		})
	})

	Context("when a disconnected device reconnects", func() {
		const deviceName = "reconnect-device"

		BeforeEach(func() {
			testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

			device, err := deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())

			device.Status.Summary.Status = api.DeviceSummaryStatusOnline
			device.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
			device.Status.ApplicationsSummary = api.DeviceApplicationsSummaryStatus{
				Status: api.ApplicationsSummaryStatusHealthy,
				Info:   lo.ToPtr("Device's application workloads are healthy."),
			}
			device.Status.Applications = []api.DeviceApplicationStatus{{Name: "app1", Status: api.ApplicationStatusRunning}}
			device.Status.AgentStatusVersion = lo.ToPtr(int64(7))
			_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil,
				devicestore.WithApplicationSummaryStashValue(&domain.ApplicationSummaryStash{
					Summary: &api.DeviceApplicationsSummaryStatus{
						Status: api.ApplicationsSummaryStatusHealthy,
						Info:   lo.ToPtr("Device's application workloads are healthy."),
					},
					Version: lo.ToPtr(int64(7)),
				}))
			Expect(err).ToNot(HaveOccurred())

			Expect(setDeviceLastSeen(deviceName, time.Now().Add(-10*time.Minute))).To(Succeed())
		})

		It("When a disconnected device reconnects it should restore the agent-reported application summary", func() {
			workerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

			connectionTask.Poll(ctx, orgId)

			device, err := deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusUnknown))
			Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusUnknown))
			_, stash, err := deviceStore.GetWithTimestampAndStash(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(stash).ToNot(BeNil())
			Expect(stash.Summary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
			Expect(lo.FromPtr(stash.Version)).To(Equal(int64(7)))

			Expect(setDeviceLastSeen(deviceName, time.Now().Add(-1*time.Minute))).To(Succeed())
			connectionTask.Poll(ctx, orgId)

			device, err = deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
			Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
			Expect(lo.FromPtr(device.Status.ApplicationsSummary.Info)).To(Equal("Device's application workloads are healthy."))
			_, stash, err = deviceStore.GetWithTimestampAndStash(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(stash).To(BeNil())
		})
	})

	Context("when there are mixed connected and disconnected devices", func() {
		BeforeEach(func() {
			// Create connected devices
			for i := 1; i <= 2; i++ {
				deviceName := fmt.Sprintf("connected-%d", i)
				testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

				// Get the device and update its status
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())

				device.Status.Summary.Status = api.DeviceSummaryStatusOnline
				device.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
				device.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
				_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				// Set a recent last seen time directly in the database
				recentTime := time.Now().Add(-1 * time.Minute)
				err = setDeviceLastSeen(deviceName, recentTime)
				Expect(err).ToNot(HaveOccurred())
			}

			// Create disconnected devices
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("disconnected-%d", i)
				testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

				// Get the device and update its status
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())

				device.Status.Summary.Status = api.DeviceSummaryStatusOnline
				device.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
				device.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
				_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())

				// Set an old last seen time directly in the database
				oldTime := time.Now().Add(-10 * time.Minute)
				err = setDeviceLastSeen(deviceName, oldTime)
				Expect(err).ToNot(HaveOccurred())
			}
		})

		It("should only mark disconnected devices as unknown", func() {
			// Each changed status emits the status reconciliation event and the focused disconnect event.
			workerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(6)
			connectionTask.Poll(ctx, orgId)

			// Check connected devices remain online
			for i := 1; i <= 2; i++ {
				deviceName := fmt.Sprintf("connected-%d", i)
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
				Expect(device.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusUpToDate))
				Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
			}

			// Check disconnected devices are marked as unknown
			for i := 1; i <= 3; i++ {
				deviceName := fmt.Sprintf("disconnected-%d", i)
				device, err := deviceStore.Get(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusUnknown))
				Expect(device.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusUnknown))
			}
		})
	})

	Context("with edge case timing", func() {
		BeforeEach(func() {
			// Create a device that's right at the disconnection threshold
			deviceName := "threshold-device"
			testutil.CreateTestDevice(ctx, deviceStore, orgId, deviceName, nil, nil, nil)

			// Get the device and update its status
			device, err := deviceStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())

			// Set device status to online
			device.Status.Summary.Status = api.DeviceSummaryStatusOnline
			_, _, err = deviceStore.UpdateStatus(ctx, orgId, device, nil)
			Expect(err).ToNot(HaveOccurred())

			// Set last seen to exactly the disconnection timeout directly in the database
			thresholdTime := time.Now().Add(-api.DeviceDisconnectedTimeout)
			err = setDeviceLastSeen(deviceName, thresholdTime)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should handle devices at the disconnection threshold correctly", func() {
			workerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			connectionTask.Poll(ctx, orgId)

			device, err := deviceStore.Get(ctx, orgId, "threshold-device")
			Expect(err).ToNot(HaveOccurred())
			// Due to timing precision, this could go either way, but should not error
			Expect(device.Status.Summary.Status).To(BeElementOf(api.DeviceSummaryStatusOnline, api.DeviceSummaryStatusUnknown))
		})
	})

	Context("when field selector is used for optimization", func() {
		BeforeEach(func() {
			// Create a mix of devices with different last seen times
			// Recent device
			testutil.CreateTestDevice(ctx, deviceStore, orgId, "recent-device", nil, nil, nil)
			recentDevice, err := deviceStore.Get(ctx, orgId, "recent-device")
			Expect(err).ToNot(HaveOccurred())
			recentDevice.Status.Summary.Status = api.DeviceSummaryStatusOnline
			recentDevice.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
			recentDevice.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
			_, _, err = deviceStore.UpdateStatus(ctx, orgId, recentDevice, nil)
			Expect(err).ToNot(HaveOccurred())

			// Set a recent last seen time directly in the database
			recentTime := time.Now().Add(-1 * time.Minute)
			err = setDeviceLastSeen("recent-device", recentTime)
			Expect(err).ToNot(HaveOccurred())

			// Old device
			testutil.CreateTestDevice(ctx, deviceStore, orgId, "old-device", nil, nil, nil)
			oldDevice, err := deviceStore.Get(ctx, orgId, "old-device")
			Expect(err).ToNot(HaveOccurred())
			oldDevice.Status.Summary.Status = api.DeviceSummaryStatusOnline
			oldDevice.Status.Updated.Status = api.DeviceUpdatedStatusUpToDate
			oldDevice.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
			_, _, err = deviceStore.UpdateStatus(ctx, orgId, oldDevice, nil)
			Expect(err).ToNot(HaveOccurred())

			// Set an old last seen time directly in the database
			oldTime := time.Now().Add(-10 * time.Minute)
			err = setDeviceLastSeen("old-device", oldTime)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should use field selector to efficiently query only disconnected devices", func() {
			// The single changed status emits both the status reconciliation and focused event.
			workerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(2)
			connectionTask.Poll(ctx, orgId)

			// Recent device should remain online
			recentDevice, err := deviceStore.Get(ctx, orgId, "recent-device")
			Expect(err).ToNot(HaveOccurred())
			Expect(recentDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
			Expect(recentDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusUpToDate))
			Expect(recentDevice.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))

			// Old device should be marked as unknown
			oldDevice, err := deviceStore.Get(ctx, orgId, "old-device")
			Expect(err).ToNot(HaveOccurred())
			Expect(oldDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusUnknown))
			Expect(oldDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusUnknown))
			Expect(oldDevice.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusUnknown))
		})
	})
})
