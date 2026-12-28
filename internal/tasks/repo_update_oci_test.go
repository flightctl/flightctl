package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	deviceendpointservice "github.com/flightctl/flightctl/internal/service/deviceendpoint"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRepositoryOCIChangeEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      domain.ResourceKind
		reason    domain.EventReason
		fields    []domain.ResourceUpdatedDetailsUpdatedFields
		old, next string
		want      []string
	}{
		{"when created use the new location", domain.RepositoryKind, domain.EventReasonResourceCreated, nil, "", "Quay.io:5000/one", []string{"quay.io:5000"}},
		{"when moved use both endpoints", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "quay.io:5000/one", "quay.io:5001/two", []string{"quay.io:5000", "quay.io:5001"}},
		{"When a long Repository path moves it should use both endpoints", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "quay.io:5000/team/" + strings.Repeat("a", 250), "quay.io:5001/team/" + strings.Repeat("b", 250), []string{"quay.io:5000", "quay.io:5001"}},
		{"when namespaced use the one normalized endpoint", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "index.docker.io/one", "docker.io/two", []string{"docker.io"}},
		{"when deleted use the former location", domain.RepositoryKind, domain.EventReasonResourceDeleted, nil, "quay.io:5000/one", "", []string{"quay.io:5000"}},
		{"when one location is malformed use the other", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "/one", "quay.io:5001/two", []string{"quay.io:5001"}},
		{"when only labels change skip", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels}, "a.example", "b.example", nil},
		{"when an update omits updatedFields skip", domain.RepositoryKind, domain.EventReasonResourceUpdated, nil, "a.example", "b.example", nil},
		{"when a delete event has no details skip", domain.RepositoryKind, domain.EventReasonResourceDeleted, nil, "", "", nil},
		{"when a generic spec update has no OCI scopes skip", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "", "", nil},
		{"when deletion failed skip", domain.RepositoryKind, domain.EventReasonResourceDeletionFailed, nil, "a.example", "", nil},
		{"when another kind changes skip", domain.DeviceKind, domain.EventReasonResourceCreated, nil, "", "b.example", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := createTestEvent(tc.kind, tc.reason, "repo")
			if tc.old != "" || tc.next != "" {
				event.Details = &domain.EventDetails{}
				require.NoError(t, event.Details.FromRepositoryChangeDetails(domain.RepositoryChangeDetails{
					UpdatedFields: tc.fields, PreviousOCIScope: lo.EmptyableToPtr(tc.old), NewOCIScope: lo.EmptyableToPtr(tc.next),
				}))
			} else if tc.reason == domain.EventReasonResourceUpdated {
				event.Details = createResourceUpdatedDetails(t, tc.fields...)
			}
			require.Equal(t, tc.want, repositoryOCIChangeEndpoints(event, logrus.New()))
		})
	}
}

func TestDispatchOCIRepositoryFanOut(t *testing.T) {
	queueErr := errors.New("queue unavailable")
	for _, tc := range []struct {
		name       string
		after      string
		pageSize   int
		deliveries int
		delay      time.Duration
		continueAt string
		deliverErr error
		enqueueErr error
	}{
		{name: "When a page is full it should enqueue the next cursor", pageSize: 100, deliveries: 100, continueAt: "device-099"},
		{name: "When time runs low it should yield within the page", pageSize: 4, deliveries: 3, delay: 1600 * time.Millisecond, continueAt: "device-002"},
		{name: "When a continuation finishes it should skip named referers and stop", after: "device-098", pageSize: 1, deliveries: 1},
		{name: "When a device cannot be queued it should retry the input cursor", after: "device-098", pageSize: 2, deliveries: 1, deliverErr: queueErr},
		{name: "When a continuation cannot be queued it should retry the input cursor", after: "device-098", pageSize: 4, deliveries: 3, delay: 1600 * time.Millisecond, continueAt: "device-101", enqueueErr: queueErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				targets, devices := deviceendpointservice.NewMockService(ctrl), deviceservice.NewMockService(ctrl)
				repos, events := repositoryservice.NewMockService(ctrl), eventservice.NewMockService(ctrl)
				publisher, consumer := queues.NewMockQueueProducer(ctrl), queues.NewMockQueueConsumer(ctrl)
				orgID, created := uuid.New(), time.Now().UTC()
				event := createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo")
				event.Metadata.CreationTimestamp = &created
				event.Details = &domain.EventDetails{}
				require.NoError(t, event.Details.FromRepositoryChangeDetails(domain.RepositoryChangeDetails{
					UpdatedFields:    []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec},
					PreviousOCIScope: lo.ToPtr("quay.io:5000/team"), NewOCIScope: lo.ToPtr("quay.io:5001/app"),
				}))
				message := worker_client.EventWithOrgId{OrgId: orgID, Event: event, OCIRepositoryAfter: tc.after}
				payload, err := json.Marshal(message)
				require.NoError(t, err)

				start := 0
				if tc.after != "" {
					start = 99
				} else {
					repos.EXPECT().GetRepositoryFleetReferences(gomock.Any(), orgID, "repo").Return(&domain.FleetList{}, domain.StatusOK())
					repos.EXPECT().GetRepositoryDeviceReferences(gomock.Any(), orgID, "repo").Return(&domain.DeviceList{}, domain.StatusOK())
				}
				page := make([]domain.ObjectReference, tc.pageSize)
				for i := range page {
					page[i] = domain.ObjectReference{Kind: domain.DeviceKind, Name: fmt.Sprintf("device-%03d", start+i), Uid: lo.ToPtr(uuid.NewString())}
				}
				var previousCtx context.Context
				checkContext := func(ctx context.Context) {
					deadline, bounded := ctx.Deadline()
					require.True(t, bounded)
					require.True(t, deadline.Before(created.Add(EventProcessingTimeout)))
					require.NoError(t, ctx.Err())
					if previousCtx != nil {
						require.ErrorIs(t, previousCtx.Err(), context.Canceled)
					}
					previousCtx = ctx
				}
				targets.EXPECT().ListOCIDevices(gomock.Any(), orgID, []string{"quay.io:5000", "quay.io:5001"}, tc.after, 100).
					DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ []string, _ string, _ int) ([]domain.ObjectReference, error) {
						checkContext(ctx)
						return page, nil
					})
				for _, device := range page[:tc.deliveries] {
					devices.EXPECT().RequestOCIRepositoryReconcile(gomock.Any(), orgID, device).
						DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ domain.ObjectReference) error {
							checkContext(ctx)
							time.Sleep(tc.delay)
							return tc.deliverErr
						})
				}
				var calls []any
				if tc.continueAt != "" {
					next := message
					next.OCIRepositoryAfter = tc.continueAt
					nextPayload, err := json.Marshal(next)
					require.NoError(t, err)
					calls = append(calls, publisher.EXPECT().Enqueue(gomock.Any(), nextPayload, created.UnixMicro()).
						DoAndReturn(func(ctx context.Context, _ []byte, _ int64) error {
							checkContext(ctx)
							return tc.enqueueErr
						}))
				}
				var completionErr any
				failed := tc.deliverErr != nil || tc.enqueueErr != nil
				if failed {
					completionErr = gomock.Cond(func(value any) bool {
						err, ok := value.(error)
						return ok && err != nil
					})
					events.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any())
				}
				calls = append(calls, consumer.EXPECT().Complete(gomock.Any(), "entry", payload, completionErr).Return(nil))
				gomock.InOrder(calls...)
				d := TaskConsumer{DeviceEndpointSvc: targets, DeviceSvc: devices, RepositorySvc: repos, EventSvc: events, QueuePublisher: publisher}
				err = d.dispatch()(context.Background(), payload, "entry", consumer, logrus.New())
				if failed {
					require.ErrorContains(t, err, queueErr.Error())
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}
