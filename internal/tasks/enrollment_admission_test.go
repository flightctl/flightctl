package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	enrollmentservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestEnrollmentAdmissionDispatch(t *testing.T) {
	for _, kind := range []string{domain.EnrollmentRequestKind, domain.EnrollmentApprovalPolicyKind} {
		for _, reason := range []domain.EventReason{domain.EventReasonResourceCreated, domain.EventReasonResourceUpdated, domain.EventReasonResourceDeleted} {
			t.Run("When dispatching "+kind+" "+string(reason)+" it should handle only relevant events", func(t *testing.T) {
				ctrl := gomock.NewController(t)
				service := enrollmentservice.NewMockService(ctrl)
				publisher := queues.NewMockQueueProducer(ctrl)
				orgID := uuid.New()
				event := domain.Event{InvolvedObject: domain.ObjectReference{Kind: kind, Name: "request"}, Reason: reason}
				payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: event})
				require.NoError(t, err)
				reconciles := kind != domain.EnrollmentRequestKind || reason != domain.EventReasonResourceDeleted
				handled := false
				if reconciles {
					if kind == domain.EnrollmentApprovalPolicyKind {
						list := service.EXPECT().ListPendingEnrollmentRequests(gomock.Any(), orgID, "", enrollmentAdmissionPageSize).
							DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string, _ int) ([]string, error) {
								_, hasDeadline := ctx.Deadline()
								require.True(t, hasDeadline)
								return []string{"affected-er"}, nil
							})
						queued := publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
							var message worker_client.EventWithOrgId
							require.NoError(t, json.Unmarshal(payload, &message))
							require.Equal(t, orgID, message.OrgId)
							require.Equal(t, domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: "affected-er"}, message.Event.InvolvedObject)
							require.Equal(t, eventReasonEnrollmentAdmissionRequested, message.Event.Reason)
							handled = true
							return nil
						})
						gomock.InOrder(list, queued)
					} else {
						service.EXPECT().TryAutoApproveEnrollmentRequest(gomock.Any(), orgID, "request").Do(func(context.Context, uuid.UUID, string) {
							handled = true
						}).Return(nil)
					}
				}
				consumer := &MockConsumer{}
				consumer.On("Complete", mock.Anything, "entry", payload, nil).Run(func(mock.Arguments) {
					require.Equal(t, reconciles, handled)
				}).Return(nil).Once()
				err = (TaskConsumer{EnrollmentRequestSvc: service, QueuePublisher: publisher}).dispatch()(t.Context(), payload, "entry", consumer, logrus.New())
				require.NoError(t, err)
				consumer.AssertExpectations(t)
			})
		}
	}
}

func TestEnrollmentPolicyAdmissionQueuesOnePage(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := enrollmentservice.NewMockService(ctrl)
	publisher := queues.NewMockQueueProducer(ctrl)
	consumer := TaskConsumer{EnrollmentRequestSvc: service, QueuePublisher: publisher}
	orgID := uuid.New()
	message := worker_client.EventWithOrgId{OrgId: orgID, Event: domain.Event{
		Reason:         domain.EventReasonResourceUpdated,
		InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentApprovalPolicyKind, Name: "policy"},
	}}
	names := make([]string, enrollmentAdmissionPageSize)
	for i := range names {
		names[i] = fmt.Sprintf("request-%03d", i)
	}
	service.EXPECT().ListPendingEnrollmentRequests(gomock.Any(), orgID, "", enrollmentAdmissionPageSize).Return(names, nil)
	queued := make([]worker_client.EventWithOrgId, 0, len(names)+1)
	publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, payload []byte, _ int64) error {
		var task worker_client.EventWithOrgId
		require.NoError(t, json.Unmarshal(payload, &task))
		queued = append(queued, task)
		return nil
	}).Times(len(names) + 1)

	require.NoError(t, consumer.reconcileEnrollmentAdmission(t.Context(), message))
	require.Len(t, queued, len(names)+1)
	for i, name := range names {
		require.Equal(t, orgID, queued[i].OrgId)
		require.Equal(t, domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: name}, queued[i].Event.InvolvedObject)
	}
	continuation := queued[len(names)]
	require.Equal(t, orgID, continuation.OrgId)
	require.Equal(t, message.Event.InvolvedObject, continuation.Event.InvolvedObject)
	require.Equal(t, names[len(names)-1], continuation.EnrollmentAdmissionAfter)
	require.True(t, shouldReevaluateEnrollment(continuation.Event))
	service.EXPECT().ListPendingEnrollmentRequests(gomock.Any(), orgID, names[len(names)-1], enrollmentAdmissionPageSize).Return(nil, nil)
	require.NoError(t, consumer.reconcileEnrollmentAdmission(t.Context(), continuation))
}

func TestEnrollmentAdmissionDispatchRetriesFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	event := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: "request"}, Reason: domain.EventReasonResourceUpdated}
	payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: event})
	require.NoError(t, err)
	service := enrollmentservice.NewMockService(ctrl)
	service.EXPECT().TryAutoApproveEnrollmentRequest(gomock.Any(), orgID, "request").Return(errors.New("admission persistence unavailable"))
	events := eventservice.NewMockService(ctrl)
	events.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any()).Times(1)
	consumer := &MockConsumer{}
	consumer.On("Complete", mock.Anything, "entry", payload, mock.Anything).Run(func(args mock.Arguments) {
		require.ErrorContains(t, args.Get(3).(error), "admission persistence unavailable")
	}).Return(nil).Once()
	err = (TaskConsumer{EnrollmentRequestSvc: service, EventSvc: events}).dispatch()(context.Background(), payload, "entry", consumer, logrus.New())
	require.ErrorContains(t, err, "admission persistence unavailable")
	consumer.AssertExpectations(t)
}

func TestEnrollmentAdmissionDispatchSkipsWhenSignerUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	event := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.EnrollmentRequestKind, Name: "request"}, Reason: domain.EventReasonResourceUpdated}
	payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: event})
	require.NoError(t, err)
	service := enrollmentservice.NewMockService(ctrl)
	consumer := &MockConsumer{}
	consumer.On("Complete", mock.Anything, "entry", payload, nil).Return(nil).Once()

	err = (TaskConsumer{EnrollmentRequestSvc: service, EnrollmentAdmissionDisabled: true}).dispatch()(t.Context(), payload, "entry", consumer, logrus.New())

	require.NoError(t, err)
	consumer.AssertExpectations(t)
}

func TestEnrollmentScheduling(t *testing.T) {
	for _, kind := range []string{domain.EnrollmentRequestKind, domain.EnrollmentApprovalPolicyKind, domain.DeviceKind, domain.CertificateSigningRequestKind} {
		for _, reason := range []domain.EventReason{domain.EventReasonResourceCreated, domain.EventReasonResourceUpdated, domain.EventReasonResourceDeleted, domain.EventReasonEnrollmentRequestApproved} {
			t.Run("When receiving "+kind+" "+string(reason)+" it should schedule only relevant changes", func(t *testing.T) {
				expected := (kind == domain.EnrollmentRequestKind && (reason == domain.EventReasonResourceCreated || reason == domain.EventReasonResourceUpdated)) || (kind == domain.EnrollmentApprovalPolicyKind && reason != domain.EventReasonEnrollmentRequestApproved)
				require.Equal(t, expected, shouldReevaluateEnrollment(domain.Event{InvolvedObject: domain.ObjectReference{Kind: kind}, Reason: reason}))
			})
		}
	}
}
