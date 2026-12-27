package tasks_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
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
	It("waits for the upgraded worker and schema, then resumes per organization at the accepted prefix across ticks and restarts", func() {
		ctx, log := suiteCtx, logrus.New()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "", store.InitDBForTest)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed()) })
		index := deviceendpoint.NewStore(db)
		checkpoints := checkpointservice.NewServiceHandler(checkpointstore.NewCheckpointStore(db, log))
		otherOrg := uuid.New()
		_, err = orgstore.NewOrganizationStore(db).Create(ctx, &model.Organization{ID: otherOrg, ExternalID: otherOrg.String(), DisplayName: "Other org"})
		Expect(err).NotTo(HaveOccurred())
		devices := devicestore.NewDeviceStore(db, log)
		create := func(orgID uuid.UUID, name string) {
			GinkgoHelper()
			_, err := devices.Create(ctx, orgID, &domain.Device{Metadata: domain.ObjectMeta{Name: &name}, Spec: &domain.DeviceSpec{}}, nil)
			Expect(err).NotTo(HaveOccurred())
		}
		const pageSize = 3
		var wanted []string
		for i := range pageSize + 3 {
			name := fmt.Sprintf("device-%03d", i)
			create(uuid.Nil, name)
			wanted = append(wanted, name)
		}
		create(otherOrg, "device-000")
		create(uuid.Nil, "device-001-no-spec")
		Expect(db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ? AND name = ?", uuid.Nil, "device-001-no-spec").Update("spec", nil).Error).To(Succeed())
		create(uuid.Nil, "device-001-deleted")
		Expect(db.WithContext(ctx).Where("org_id = ? AND name = ?", uuid.Nil, "device-001-deleted").Delete(&model.Device{}).Error).To(Succeed())

		ctrl := gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		accepted := make(map[uuid.UUID][]string)
		var blocked string
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
			var msg worker_client.EventWithOrgId
			Expect(json.Unmarshal(payload, &msg)).To(Succeed())
			Expect(msg.Event.Reason).To(Equal(domain.EventReasonDependencyChangeDetected))
			name := msg.Event.InvolvedObject.Name
			if msg.OrgId == uuid.Nil && name == blocked {
				return errors.New("publish interrupted")
			}
			accepted[msg.OrgId] = append(accepted[msg.OrgId], name)
			return nil
		}).AnyTimes()
		eventStore := eventstore.NewEventStore(db, log)
		delivery := events.NewServiceHandler(eventStore, worker_client.NewWorkerClient(producer, log), log)
		deviceSvc := deviceservice.NewDeviceServiceHandler(devices, nil, nil, delivery, nil, "", log)
		settings := cfg.GetDeviceEndpointBackfillConfig()
		settings.PageSize = pageSize
		newTask := func() *tasks.DeviceEndpointBackfill {
			GinkgoHelper()
			progress := checkpointservice.NewServiceHandler(checkpointstore.NewCheckpointStore(db, log))
			backfill, err := tasks.NewDeviceEndpointBackfill(deviceSvc, progress, delivery, index.CheckReady, settings)
			Expect(err).NotTo(HaveOccurred())
			return backfill
		}
		backfill := newTask()

		By("waiting for the worker even when the schema is ready")
		Expect(index.CheckReady(ctx)).To(Succeed())
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(Succeed())
		Expect(accepted).To(BeEmpty())

		By("waiting for the schema even when the worker is compatible")
		adminCfg, adminDatabase := *cfg, *cfg.Database
		adminDatabase.User = testdb.IntegrationPostgresAdminUser()
		adminDatabase.Password = testdb.IntegrationPostgresAdminPassword()
		adminCfg.Database = &adminDatabase
		admin, err := testdb.OpenMinimalAdminDB(&adminCfg, log)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { testdb.CloseDB(admin) })
		Expect(admin.WithContext(ctx).Exec("ALTER TABLE device_endpoint_discoveries RENAME TO pending_endpoint_discoveries").Error).To(Succeed())
		Expect(tasks.RegisterDeviceEndpointBackfillWorker(ctx, checkpoints)).To(Succeed())
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(MatchError(ContainSubstring("device_endpoint_discoveries")))
		Expect(accepted).To(BeEmpty())
		Expect(admin.WithContext(ctx).Exec("ALTER TABLE pending_endpoint_discoveries RENAME TO device_endpoint_discoveries").Error).To(Succeed())

		By("paging the eligible default-org devices and sharing its cutoff with other orgs")
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(Succeed())
		Expect(accepted[uuid.Nil]).To(Equal(wanted[:pageSize]))
		create(uuid.Nil, "device-003-new")
		create(otherOrg, "device-001-new")
		blocked = "device-004"
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(MatchError(ContainSubstring("publish interrupted")))
		Expect(accepted[uuid.Nil]).To(Equal(wanted[:pageSize+1]))
		Expect(backfill.RunBatch(ctx, otherOrg)).To(Succeed())
		Expect(accepted[otherOrg]).To(Equal([]string{"device-000"}))

		By("resuming subsequent ticks without a wake or a restart")
		for range queues.DefaultRetryConfig().MaxRetries + 1 {
			Expect(backfill.RunBatch(ctx, uuid.Nil)).To(MatchError(ContainSubstring("publish interrupted")))
			Expect(accepted[uuid.Nil]).To(Equal(wanted[:pageSize+1]))
		}
		blocked = "device-005"
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(MatchError(ContainSubstring("publish interrupted")))
		Expect(accepted[uuid.Nil]).To(Equal(wanted[:pageSize+2]))

		By("restarting with a partially accepted page")
		backfill = newTask()
		blocked = ""
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(Succeed())
		Expect(accepted[uuid.Nil]).To(Equal(wanted))

		persisted, err := eventStore.List(ctx, uuid.Nil, store.ListParams{Limit: 200})
		Expect(err).NotTo(HaveOccurred())
		var blockedAttempts int
		for _, event := range persisted.Items {
			Expect(event.Reason).To(Equal(domain.EventReasonDependencyChangeDetected))
			if event.InvolvedObject.Name == "device-004" {
				blockedAttempts++
			}
		}
		Expect(blockedAttempts).To(Equal(queues.DefaultRetryConfig().MaxRetries+3), "failed handoffs and their retry persist ordinary render events")

		By("leaving completed orgs alone when the periodic processor restarts")
		backfill = newTask()
		Expect(backfill.RunBatch(ctx, uuid.Nil)).To(Succeed())
		Expect(backfill.RunBatch(ctx, otherOrg)).To(Succeed())
		Expect(accepted).To(Equal(map[uuid.UUID][]string{uuid.Nil: wanted, otherOrg: {"device-000"}}))
	})
})
