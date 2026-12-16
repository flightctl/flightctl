package tasks_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	"github.com/flightctl/flightctl/internal/store/model"
	orgstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
)

var _ = Describe("Device endpoint backfill", func() {
	It("resumes at the accepted prefix after a publish failure and lost wake, and skips completed scans on restart", func() {
		ctx, log := suiteCtx, logrus.New()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed()) })
		index := deviceendpoint.NewStore(db)
		By("checking that the index requires both migrated relations")
		Expect(index.CheckReady(ctx)).To(Succeed())
		adminCfg, adminDatabase := *cfg, *cfg.Database
		adminDatabase.User = testdb.IntegrationPostgresAdminUser()
		adminDatabase.Password = testdb.IntegrationPostgresAdminPassword()
		adminCfg.Database = &adminDatabase
		admin, err := testdb.OpenMinimalAdminDB(&adminCfg, log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { testdb.CloseDB(admin) })
		Expect(admin.WithContext(ctx).Exec("ALTER TABLE device_endpoint_discoveries RENAME TO pending_endpoint_discoveries").Error).To(Succeed())
		Expect(index.CheckReady(ctx)).To(MatchError(ContainSubstring("device_endpoint_discoveries")))
		Expect(admin.WithContext(ctx).Exec("ALTER TABLE pending_endpoint_discoveries RENAME TO device_endpoint_discoveries").Error).To(Succeed())
		Expect(index.CheckReady(ctx)).To(Succeed())

		otherOrg := uuid.New()
		_, err = orgstore.NewOrganizationStore(db).Create(ctx, &model.Organization{ID: otherOrg, ExternalID: otherOrg.String(), DisplayName: "Other org"})
		Expect(err).NotTo(HaveOccurred())
		devices := devicestore.NewDeviceStore(db, log)
		create := func(orgID uuid.UUID, name string, spec *domain.DeviceSpec) {
			GinkgoHelper()
			_, err := devices.Create(ctx, orgID, &domain.Device{Metadata: domain.ObjectMeta{Name: &name}, Spec: spec}, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		var wanted []domain.DeviceKey
		for i := range 101 {
			name := fmt.Sprintf("device-%03d", i)
			create(uuid.Nil, name, &domain.DeviceSpec{})
			wanted = append(wanted, domain.DeviceKey{OrgID: uuid.Nil, Name: name})
		}
		last := domain.DeviceKey{OrgID: otherOrg, Name: "device-000"}
		create(last.OrgID, last.Name, &domain.DeviceSpec{})
		wanted = append(wanted, last)
		create(uuid.Nil, "device-005-no-spec", nil)
		Expect(db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ? AND name = ?", uuid.Nil, "device-005-no-spec").Update("spec", nil).Error).To(Succeed())
		create(uuid.Nil, "device-005-deleted", &domain.DeviceSpec{})
		Expect(db.WithContext(ctx).Where("org_id = ? AND name = ?", uuid.Nil, "device-005-deleted").Delete(&model.Device{}).Error).To(Succeed())

		ctrl := gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		var accepted []domain.DeviceKey
		var wakes []domain.Event
		var failLast bool
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
			var msg worker_client.EventWithOrgId
			Expect(json.Unmarshal(payload, &msg)).To(Succeed())
			switch msg.Event.Reason {
			case tasks.EventReasonDeviceEndpointBackfillBatch:
				wakes = append(wakes, msg.Event)
			case domain.EventReasonDependencyChangeDetected:
				key := domain.DeviceKey{OrgID: msg.OrgId, Name: msg.Event.InvolvedObject.Name}
				if failLast && key == last {
					return errors.New("publish interrupted")
				}
				accepted = append(accepted, key)
			}
			return nil
		}).AnyTimes()
		eventStore := eventstore.NewEventStore(db, log)
		delivery := events.NewServiceHandler(eventStore, worker_client.NewWorkerClient(producer, log), log)
		deviceSvc := deviceservice.NewDeviceServiceHandler(devices, nil, nil, delivery, nil, "", log)
		eventSvc := eventservice.NewServiceHandler(eventStore, delivery)
		newTask := func() (*tasks.DeviceEndpointBackfill, checkpointservice.Service) {
			GinkgoHelper()
			checkpoints := checkpointservice.NewServiceHandler(checkpointstore.NewCheckpointStore(db, log))
			backfill, err := tasks.NewDeviceEndpointBackfill(deviceSvc, checkpoints, delivery, producer)
			Expect(err).NotTo(HaveOccurred())
			return backfill, checkpoints
		}
		backfill, _ := newTask()
		Expect(backfill.EnqueueIfNeeded(ctx)).To(Succeed())
		Expect(wakes).To(HaveLen(1))
		create(otherOrg, "device-001-new", &domain.DeviceSpec{})

		dispatch := func(backfill *tasks.DeviceEndpointBackfill, wake domain.Event) {
			GinkgoHelper()
			runDeviceTaskEvent(ctx, uuid.Nil, wake, tasks.TaskConsumer{
				EndpointBackfill: backfill, EventSvc: eventSvc, EnrollmentRequestSvc: enrollmentrequestservice.NewMockService(ctrl),
			}, ctrl)
		}
		dispatch(backfill, wakes[0])
		Expect(accepted).To(Equal(wanted[:100]))
		Expect(wakes).To(HaveLen(2))
		failLast = true
		Expect(backfill.RunBatch(ctx)).To(MatchError(ContainSubstring("publish interrupted")))
		Expect(accepted).To(Equal(wanted[:101]))
		Expect(wakes).To(HaveLen(2))

		By("restarting from the saved cursor and recovering a lost internal wake")
		restarted, checkpoints := newTask()
		Expect(restarted.EnqueueIfNeeded(ctx)).To(Succeed())
		Expect(wakes).To(HaveLen(3))
		wakes = nil
		provider := queues.NewMockProvider(ctrl)
		for _, name := range []string{consts.TaskQueue, consts.DeviceLabelSyncTaskQueue, consts.DeltaGenerationTaskQueue, consts.DeltaGenerationCompletionQueue} {
			provider.EXPECT().ProcessTimedOutMessages(gomock.Any(), name, gomock.Any(), gomock.Any()).Return(0, nil)
			provider.EXPECT().RetryFailedMessages(gomock.Any(), name, gomock.Any(), gomock.Any()).Return(0, nil)
		}
		gomock.InOrder(
			provider.EXPECT().AdvanceCheckpointAndCleanup(gomock.Any()).Return(queues.ErrCheckpointMissing),
			provider.EXPECT().NewQueueProducer(gomock.Any(), consts.TaskQueue).Return(producer, nil),
			provider.EXPECT().SetCheckpointTimestamp(gomock.Any(), time.Time{}).Return(nil),
			provider.EXPECT().AdvanceCheckpointAndCleanup(gomock.Any()).Return(nil),
		)
		provider.EXPECT().GetLatestProcessedTimestamp(gomock.Any()).Return(time.Time{}, nil)
		maintenance := tasks.NewQueueMaintenanceTask(log, checkpoints, eventSvc, nil, time.Minute, time.Minute, provider, nil, nil)
		Expect(maintenance.Execute(ctx)).To(Succeed())
		Expect(wakes).To(HaveLen(1))
		// Capture the checkpoint a concurrent delivery would have loaded before we finish.
		previous, status := checkpoints.GetCheckpoint(ctx, "device-endpoint-backfill", "oci-v1")
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK))
		failLast = false
		dispatch(restarted, wakes[0])
		Expect(accepted).To(Equal(wanted))

		persisted, err := eventStore.List(ctx, last.OrgID, store.ListParams{Limit: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(persisted.Items).To(HaveLen(2), "the failed handoff and its retry both persist normal render events")
		for _, event := range persisted.Items {
			Expect(event.InvolvedObject.Name).To(Equal(last.Name))
			Expect(event.Reason).To(Equal(domain.EventReasonDependencyChangeDetected))
		}
		completed, status := checkpoints.GetCheckpoint(ctx, "device-endpoint-backfill", "oci-v1")
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK))
		Expect(string(completed)).To(ContainSubstring(`"complete":true`))
		applied, status := checkpoints.CompareAndSetCheckpoint(ctx, "device-endpoint-backfill", "oci-v1", previous, previous)
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK))
		Expect(applied).To(BeFalse(), "a stale writer cannot clear completion")
		restarted, _ = newTask()
		Expect(restarted.EnqueueIfNeeded(ctx)).To(Succeed())
		dispatch(restarted, wakes[0])
		Expect(wakes).To(HaveLen(1))
		Expect(accepted).To(Equal(wanted))
	})
})
