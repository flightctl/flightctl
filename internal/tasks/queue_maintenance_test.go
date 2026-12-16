package tasks_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type queueMaintenanceRecordingProvider struct {
	timeoutCalls    []queueMaintenanceTimeoutCall
	timeoutHandlers map[string]func(string, []byte, time.Duration) error
	retryCalls      []string
}

type queueMaintenanceTimeoutCall struct {
	queueName string
	timeout   time.Duration
}

func (p *queueMaintenanceRecordingProvider) NewQueueConsumer(context.Context, string) (queues.QueueConsumer, error) {
	return nil, nil
}

func (p *queueMaintenanceRecordingProvider) NewQueueProducer(context.Context, string) (queues.QueueProducer, error) {
	return nil, nil
}

func (p *queueMaintenanceRecordingProvider) NewPubSubPublisher(context.Context, string) (queues.PubSubPublisher, error) {
	return nil, nil
}

func (p *queueMaintenanceRecordingProvider) NewPubSubSubscriber(context.Context, string) (queues.PubSubSubscriber, error) {
	return nil, nil
}

func (p *queueMaintenanceRecordingProvider) ProcessTimedOutMessages(_ context.Context, queueName string, timeout time.Duration, handler func(string, []byte, time.Duration) error) (int, error) {
	if p.timeoutHandlers == nil {
		p.timeoutHandlers = make(map[string]func(string, []byte, time.Duration) error)
	}
	p.timeoutCalls = append(p.timeoutCalls, queueMaintenanceTimeoutCall{queueName: queueName, timeout: timeout})
	p.timeoutHandlers[queueName] = handler
	return 0, nil
}

func (p *queueMaintenanceRecordingProvider) RetryFailedMessages(_ context.Context, queueName string, _ queues.RetryConfig, _ func(string, []byte, int) error) (int, error) {
	p.retryCalls = append(p.retryCalls, queueName)
	return 0, nil
}

func (p *queueMaintenanceRecordingProvider) Stop()                             {}
func (p *queueMaintenanceRecordingProvider) Wait()                             {}
func (p *queueMaintenanceRecordingProvider) CheckHealth(context.Context) error { return nil }
func (p *queueMaintenanceRecordingProvider) GetLatestProcessedTimestamp(context.Context) (time.Time, error) {
	return time.Time{}, nil
}
func (p *queueMaintenanceRecordingProvider) AdvanceCheckpointAndCleanup(context.Context) error {
	return nil
}
func (p *queueMaintenanceRecordingProvider) SetCheckpointTimestamp(context.Context, time.Time) error {
	return nil
}

func TestQueueRecoveryResumesEndpointBackfill(t *testing.T) {
	for _, tt := range []struct {
		name       string
		checkpoint string
		wake       bool
		fail       bool
	}{
		{name: "When no backfill started it should leave admission to worker startup"},
		{name: "When backfill is complete it should skip the wake-up", checkpoint: `{"cutoff":"2026-01-02T03:04:05Z","complete":true}`},
		{name: "When backfill is incomplete it should wake the scan before ending recovery", checkpoint: `{"cutoff":"2026-01-02T03:04:05Z","complete":false}`, wake: true},
		{name: "When the wake-up fails it should leave recovery pending", checkpoint: `{"cutoff":"2026-01-02T03:04:05Z","complete":false}`, wake: true, fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			provider := queues.NewMockProvider(ctrl)
			for _, name := range []string{consts.TaskQueue, consts.DeviceLabelSyncTaskQueue, consts.DeltaGenerationTaskQueue, consts.DeltaGenerationCompletionQueue} {
				provider.EXPECT().ProcessTimedOutMessages(gomock.Any(), name, gomock.Any(), gomock.Any()).Return(0, nil)
				provider.EXPECT().RetryFailedMessages(gomock.Any(), name, gomock.Any(), gomock.Any()).Return(0, nil)
			}
			cp := checkpointservice.NewMockService(ctrl)
			notFound := domain.StatusResourceNotFound("Checkpoint", "global_checkpoint")
			steps := []any{
				provider.EXPECT().AdvanceCheckpointAndCleanup(gomock.Any()).Return(queues.ErrCheckpointMissing),
				cp.EXPECT().GetCheckpoint(gomock.Any(), consts.CheckpointConsumerTaskQueue, consts.CheckpointKeyGlobal).Return(nil, notFound),
			}
			status := domain.StatusOK()
			if tt.checkpoint == "" {
				status = notFound
			}
			steps = append(steps, cp.EXPECT().GetCheckpoint(gomock.Any(), "device-endpoint-backfill", "oci-v1").Return([]byte(tt.checkpoint), status))
			if tt.wake {
				publisher := queues.NewMockQueueProducer(ctrl)
				var publishErr error
				if tt.fail {
					publishErr = errors.New("queue unavailable")
				}
				steps = append(steps, provider.EXPECT().NewQueueProducer(gomock.Any(), consts.TaskQueue).Return(publisher, nil),
					publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, body []byte, _ int64) error {
						var message worker_client.EventWithOrgId
						require.NoError(t, json.Unmarshal(body, &message))
						require.Equal(t, tasks.EventReasonDeviceEndpointBackfillBatch, message.Event.Reason)
						return publishErr
					}))
			}
			if !tt.fail {
				steps = append(steps, provider.EXPECT().SetCheckpointTimestamp(gomock.Any(), time.Time{}).Return(nil),
					provider.EXPECT().AdvanceCheckpointAndCleanup(gomock.Any()).Return(nil))
			}
			gomock.InOrder(steps...)
			provider.EXPECT().GetLatestProcessedTimestamp(gomock.Any()).Return(time.Time{}, nil)
			task := tasks.NewQueueMaintenanceTask(logrus.New(), cp, nil, nil, time.Minute, time.Minute, provider, nil, nil)
			require.NoError(t, task.Execute(t.Context()))
		})
	}
}

func TestQueueMaintenanceTaskWhenMaintainingQueuesItShouldUseEachQueueLease(t *testing.T) {
	provider := &queueMaintenanceRecordingProvider{}
	task := tasks.NewQueueMaintenanceTask(
		logrus.New(),
		nil,
		nil,
		nil,
		15*time.Minute,
		12*time.Minute,
		provider,
		nil,
		nil,
	)

	require.NoError(t, task.Execute(context.Background()))
	require.Equal(t, []queueMaintenanceTimeoutCall{
		{queueName: consts.TaskQueue, timeout: tasks.EventProcessingTimeout},
		{queueName: consts.DeviceLabelSyncTaskQueue, timeout: tasks.EventProcessingTimeout},
		{queueName: consts.DeltaGenerationTaskQueue, timeout: tasks.EventProcessingTimeout},
		{queueName: consts.DeltaGenerationCompletionQueue, timeout: 13 * time.Minute},
	}, provider.timeoutCalls)
	require.Equal(t, []string{
		consts.TaskQueue,
		consts.DeviceLabelSyncTaskQueue,
		consts.DeltaGenerationTaskQueue,
		consts.DeltaGenerationCompletionQueue,
	}, provider.retryCalls)
}

func TestQueueMaintenanceTaskWhenDeltaJobHasLongerFleetTimeoutItShouldLeaveMessagePending(t *testing.T) {
	provider := &queueMaintenanceRecordingProvider{}
	controller := gomock.NewController(t)
	eventSvc := eventservice.NewMockService(controller)
	eventSvc.EXPECT().CreateEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	task := tasks.NewQueueMaintenanceTask(
		logrus.New(),
		nil,
		eventSvc,
		nil,
		15*time.Minute,
		10*time.Minute,
		provider,
		nil,
		nil,
	)
	require.NoError(t, task.Execute(context.Background()))

	payload, err := json.Marshal(worker_client.EventWithOrgId{
		OrgId: uuid.New(),
		Event: domain.Event{
			Reason:  domain.EventReasonGenerateDelta,
			Message: `{"imageRepository":"repo","sourceDigest":"sha256:source","targetDigest":"sha256:target","timeout":"1h"}`,
		},
	})
	require.NoError(t, err)

	err = provider.timeoutHandlers[consts.DeltaGenerationTaskQueue]("delta-entry", payload, 30*time.Minute)
	require.ErrorIs(t, err, queues.ErrMessageNotTimedOut)
}

func TestQueueMaintenanceTaskWhenDeltaJobHasShorterFleetTimeoutItShouldUseDeploymentLease(t *testing.T) {
	provider := &queueMaintenanceRecordingProvider{}
	controller := gomock.NewController(t)
	eventSvc := eventservice.NewMockService(controller)
	eventSvc.EXPECT().CreateEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	task := tasks.NewQueueMaintenanceTask(
		logrus.New(),
		nil,
		eventSvc,
		nil,
		15*time.Minute,
		10*time.Minute,
		provider,
		nil,
		nil,
	)
	require.NoError(t, task.Execute(context.Background()))

	payload, err := json.Marshal(worker_client.EventWithOrgId{
		OrgId: uuid.New(),
		Event: domain.Event{
			Reason:  domain.EventReasonGenerateDelta,
			Message: `{"imageRepository":"repo","sourceDigest":"sha256:source","targetDigest":"sha256:target","timeout":"1m"}`,
		},
	})
	require.NoError(t, err)

	err = provider.timeoutHandlers[consts.DeltaGenerationTaskQueue]("delta-entry", payload, 2*time.Minute)
	require.ErrorIs(t, err, queues.ErrMessageNotTimedOut)
}

func TestQueueMaintenanceTaskWhenRevocationTaskRunsItShouldUseRevocationLease(t *testing.T) {
	provider := &queueMaintenanceRecordingProvider{}
	controller := gomock.NewController(t)
	eventSvc := eventservice.NewMockService(controller)
	eventSvc.EXPECT().CreateEvent(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	task := tasks.NewQueueMaintenanceTask(
		logrus.New(),
		nil,
		eventSvc,
		nil,
		15*time.Minute,
		10*time.Minute,
		provider,
		nil,
		nil,
	)
	require.NoError(t, task.Execute(context.Background()))

	payload, err := json.Marshal(worker_client.EventWithOrgId{
		OrgId: uuid.New(),
		Event: domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.CertificateSigningRequestKind,
				Name: "credential",
			},
			Reason: domain.EventReasonEnrollmentCredentialRevoked,
		},
	})
	require.NoError(t, err)

	err = provider.timeoutHandlers[consts.TaskQueue]("revocation-entry", payload, tasks.EnrollmentCredentialRevocationProcessingTimeout-time.Second)
	require.ErrorIs(t, err, queues.ErrMessageNotTimedOut)
}
