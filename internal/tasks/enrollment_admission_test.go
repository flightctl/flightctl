package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	enrollmentservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestEnrollmentAdmissionDispatch(t *testing.T) {
	for _, kind := range []string{domain.EnrollmentRequestKind, domain.EnrollmentApprovalPolicyKind} {
		for _, reason := range []domain.EventReason{domain.EventReasonResourceCreated, domain.EventReasonResourceUpdated, domain.EventReasonResourceDeleted} {
			t.Run("When dispatching "+kind+" "+string(reason)+" it should preserve scope and acknowledge after reevaluation", func(t *testing.T) {
				service := enrollmentservice.NewMockService(gomock.NewController(t))
				orgID := uuid.New()
				event := domain.Event{InvolvedObject: domain.ObjectReference{Kind: kind, Name: "request"}, Reason: reason}
				payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: event})
				require.NoError(t, err)
				reconciles := kind != domain.EnrollmentRequestKind || reason != domain.EventReasonResourceDeleted
				evaluated := false
				if reconciles {
					calls := make([]any, 0, 2)
					name := "request"
					if kind == domain.EnrollmentApprovalPolicyKind {
						name = "affected-er"
						calls = append(calls, service.EXPECT().ListPendingEnrollmentRequests(gomock.Any(), orgID, "", 100).
							DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string, _ int) ([]string, error) {
								_, hasDeadline := ctx.Deadline()
								require.False(t, hasDeadline)
								return []string{"affected-er"}, nil
							}))
					}
					calls = append(calls, service.EXPECT().TryAutoApproveEnrollmentRequest(gomock.Any(), orgID, name).Do(func(context.Context, uuid.UUID, string) {
						evaluated = true
					}).Return(nil))
					gomock.InOrder(calls...)
				}
				consumer := &MockConsumer{}
				consumer.On("Complete", mock.Anything, "entry", payload, nil).Run(func(mock.Arguments) {
					require.Equal(t, reconciles, evaluated)
				}).Return(nil).Once()
				err = (TaskConsumer{EnrollmentRequestSvc: service}).dispatch()(context.Background(), payload, "entry", consumer, logrus.New())
				require.NoError(t, err)
				consumer.AssertExpectations(t)
			})
		}
	}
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
