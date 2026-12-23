package worker_client

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type recordingProducer struct {
	payloads [][]byte
}

func (p *recordingProducer) Enqueue(_ context.Context, payload []byte, _ int64) error {
	p.payloads = append(p.payloads, append([]byte(nil), payload...))
	return nil
}

func (p *recordingProducer) Close() {}

type logrusHook struct {
	fn func(*logrus.Entry)
}

func (h *logrusHook) Levels() []logrus.Level { return logrus.AllLevels }
func (h *logrusHook) Fire(e *logrus.Entry) error {
	h.fn(e)
	return nil
}

func TestPublishOrganizationCreated(t *testing.T) {
	ctx := t.Context()
	orgID := uuid.New()
	queueErr := errors.New("queue unavailable")

	t.Run("When the queue is available it should publish an organization creation event", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		provider := queues.NewMockProvider(ctrl)
		producer := &recordingProducer{}
		provider.EXPECT().NewQueueProducer(ctx, consts.TaskQueue).Return(producer, nil)
		require.NoError(t, NewOrganizationCreatedPublisher(provider).PublishOrganizationCreated(ctx, orgID))
		require.Len(t, producer.payloads, 1)
		expected, err := json.Marshal(EventWithOrgId{OrgId: orgID, Event: domain.Event{
			InvolvedObject: domain.ObjectReference{Kind: domain.OrganizationKind, Name: orgID.String()},
			Reason:         domain.EventReasonResourceCreated,
		}})
		require.NoError(t, err)
		require.JSONEq(t, string(expected), string(producer.payloads[0]))
	})

	t.Run("When queue acquisition fails it should report the error and allow a later publication", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		provider := queues.NewMockProvider(ctrl)
		producer := &recordingProducer{}
		gomock.InOrder(
			provider.EXPECT().NewQueueProducer(ctx, consts.TaskQueue).Return(nil, queueErr),
			provider.EXPECT().NewQueueProducer(ctx, consts.TaskQueue).Return(producer, nil),
		)
		publisher := NewOrganizationCreatedPublisher(provider)
		require.ErrorIs(t, publisher.PublishOrganizationCreated(ctx, orgID), queueErr)
		require.NoError(t, publisher.PublishOrganizationCreated(ctx, orgID))
		require.Len(t, producer.payloads, 1)
	})

	t.Run("When enqueue fails it should report the error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		provider := queues.NewMockProvider(ctrl)
		producer := queues.NewMockQueueProducer(ctrl)
		provider.EXPECT().NewQueueProducer(ctx, consts.TaskQueue).Return(producer, nil)
		producer.EXPECT().Enqueue(ctx, gomock.Any(), gomock.Any()).Return(queueErr)
		require.ErrorIs(t, NewOrganizationCreatedPublisher(provider).PublishOrganizationCreated(ctx, orgID), queueErr)
	})

	t.Run("When the organization UUID is nil it should reject the publication", func(t *testing.T) {
		provider := queues.NewMockProvider(gomock.NewController(t))
		require.Error(t, NewOrganizationCreatedPublisher(provider).PublishOrganizationCreated(ctx, uuid.Nil))
	})
}

func TestEmitEvent_QueueRouting(t *testing.T) {
	orgID := uuid.New()
	tests := []struct {
		name      string
		reason    domain.EventReason
		withDelta bool
		wantTask  int
		wantDelta int
	}{
		{
			name:      "When PrepareDeltas with delta publisher it should enqueue on the delta producer only",
			reason:    domain.EventReasonPrepareDeltas,
			withDelta: true,
			wantTask:  0,
			wantDelta: 1,
		},
		{
			name:      "When PrepareDeltas without delta publisher it should enqueue on neither producer",
			reason:    domain.EventReasonPrepareDeltas,
			withDelta: false,
			wantTask:  0,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationCompleted it should enqueue on the TaskQueue producer only",
			reason:    domain.EventReasonDeltaGenerationCompleted,
			withDelta: true,
			wantTask:  1,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationComplete without completion publisher it should enqueue on neither producer",
			reason:    domain.EventReasonDeltaGenerationComplete,
			withDelta: true,
			wantTask:  0,
			wantDelta: 0,
		},
		{
			name:      "When EnrollmentCredentialRevoked it should enqueue on the TaskQueue producer",
			reason:    domain.EventReasonEnrollmentCredentialRevoked,
			withDelta: true,
			wantTask:  1,
			wantDelta: 0,
		},
		{
			name:      "When FleetRolloutStarted it should enqueue on the TaskQueue producer",
			reason:    domain.EventReasonFleetRolloutStarted,
			withDelta: true,
			wantTask:  1,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationProgress it should enqueue on neither producer",
			reason:    domain.EventReasonDeltaGenerationProgress,
			withDelta: true,
			wantTask:  0,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationSucceeded it should enqueue on neither producer",
			reason:    domain.EventReasonDeltaGenerationSucceeded,
			withDelta: true,
			wantTask:  0,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationFailed it should enqueue on neither producer",
			reason:    domain.EventReasonDeltaGenerationFailed,
			withDelta: true,
			wantTask:  0,
			wantDelta: 0,
		},
		{
			name:      "When DeltaGenerationRejected it should enqueue on neither producer",
			reason:    domain.EventReasonDeltaGenerationRejected,
			withDelta: true,
			wantTask:  0,
			wantDelta: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taskProd := &recordingProducer{}
			deltaProd := &recordingProducer{}
			log := logrus.New()
			log.SetLevel(logrus.ErrorLevel)

			opts := []ClientOption{}
			if tt.withDelta {
				opts = append(opts, WithDeltaPublisher(deltaProd))
			}
			client := NewWorkerClient(taskProd, log, opts...)
			client.EmitEvent(context.Background(), orgID, &domain.Event{Reason: tt.reason})

			require.Len(t, taskProd.payloads, tt.wantTask)
			require.Len(t, deltaProd.payloads, tt.wantDelta)

			payloads := taskProd.payloads
			if tt.wantDelta > 0 {
				payloads = deltaProd.payloads
			}
			if len(payloads) == 0 {
				return
			}
			var got EventWithOrgId
			require.NoError(t, json.Unmarshal(payloads[0], &got))
			require.Equal(t, orgID, got.OrgId)
			require.Equal(t, tt.reason, got.Event.Reason)
		})
	}
}

func TestEmitEvent_WhenDeltaGenerationCompleteWithCompletionPublisherItShouldEnqueueOnCompletionProducerOnly(t *testing.T) {
	taskProd := &recordingProducer{}
	deltaProd := &recordingProducer{}
	completionProd := &recordingProducer{}
	orgID := uuid.New()
	log := logrus.New()
	log.SetLevel(logrus.ErrorLevel)

	client := NewWorkerClient(
		taskProd,
		log,
		WithDeltaPublisher(deltaProd),
		WithDeltaCompletionPublisher(completionProd),
	)
	client.EmitEvent(context.Background(), orgID, &domain.Event{Reason: domain.EventReasonDeltaGenerationComplete})

	require.Empty(t, taskProd.payloads)
	require.Empty(t, deltaProd.payloads)
	require.Len(t, completionProd.payloads, 1)

	var got EventWithOrgId
	require.NoError(t, json.Unmarshal(completionProd.payloads[0], &got))
	require.Equal(t, orgID, got.OrgId)
	require.Equal(t, domain.EventReasonDeltaGenerationComplete, got.Event.Reason)
}

func TestEmitEvent_WhenPrepareDeltasWithoutDeltaPublisherItShouldWarn(t *testing.T) {
	taskProd := &recordingProducer{}
	log := logrus.New()
	log.SetLevel(logrus.WarnLevel)
	var warnings []string
	log.AddHook(&logrusHook{fn: func(e *logrus.Entry) {
		if e.Level == logrus.WarnLevel {
			warnings = append(warnings, e.Message)
		}
	}})

	client := NewWorkerClient(taskProd, log)
	client.EmitEvent(context.Background(), uuid.New(), &domain.Event{Reason: domain.EventReasonPrepareDeltas})

	require.Empty(t, taskProd.payloads)
	require.NotEmpty(t, warnings)
}
