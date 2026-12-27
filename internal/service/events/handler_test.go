package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// fakeEventStore is a small in-memory implementation of internal/store/event.Store.
type fakeEventStore struct {
	events    []domain.Event
	createErr error
}

func (f *fakeEventStore) InitialMigration(ctx context.Context) error { return nil }

func (f *fakeEventStore) Create(ctx context.Context, orgId uuid.UUID, event *domain.Event) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.events = append(f.events, *event)
	return nil
}

func (f *fakeEventStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.EventList, error) {
	return &domain.EventList{Items: f.events}, nil
}

func (f *fakeEventStore) DeleteOlderThan(ctx context.Context, cutoffTime time.Time) (int64, error) {
	return 0, nil
}

// fakeWorkerClient records every EmitEvent call for assertions.
type fakeWorkerClient struct {
	emitted []*domain.Event
}

func (f *fakeWorkerClient) EmitEvent(ctx context.Context, orgId uuid.UUID, event *domain.Event) {
	f.emitted = append(f.emitted, event)
}

type cancelingReliableWorkerClient struct {
	attempts   int
	cancel     context.CancelFunc
	publishErr error
}

func (f *cancelingReliableWorkerClient) EmitEvent(context.Context, uuid.UUID, *domain.Event) {}

func (f *cancelingReliableWorkerClient) EmitEventWithError(context.Context, uuid.UUID, *domain.Event) error {
	f.attempts++
	if f.attempts == 1 {
		f.cancel()
	}
	return f.publishErr
}

func newTestHandler() (*ServiceHandler, *fakeEventStore, *fakeWorkerClient) {
	fakeStore := &fakeEventStore{}
	fakeWorker := &fakeWorkerClient{}
	h := NewServiceHandler(fakeStore, fakeWorker, logrus.New())
	return h, fakeStore, fakeWorker
}

func compareEventReasons(t *testing.T, expected []domain.EventReason, events []domain.Event) {
	t.Helper()
	require.Len(t, events, len(expected))
	for i, event := range events {
		require.Equal(t, expected[i], event.Reason)
	}
}

func TestCreateEvent(t *testing.T) {
	t.Run("When event is nil it should no-op", func(t *testing.T) {
		h, fakeStore, fakeWorker := newTestHandler()
		h.CreateEvent(context.Background(), uuid.New(), nil)
		require.Empty(t, fakeStore.events)
		require.Empty(t, fakeWorker.emitted)
	})

	t.Run("When the store succeeds it should persist the event and notify the worker client", func(t *testing.T) {
		h, fakeStore, fakeWorker := newTestHandler()
		orgId := uuid.New()
		event := domain.GetBaseEvent(context.Background(), domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev1"}, domain.EventReasonResourceCreated, "created", nil)
		h.CreateEvent(context.Background(), orgId, event)
		require.Len(t, fakeStore.events, 1)
		require.Len(t, fakeWorker.emitted, 1)
	})

	t.Run("When the store fails it should not notify the worker client", func(t *testing.T) {
		h, fakeStore, fakeWorker := newTestHandler()
		fakeStore.createErr = errors.New("db down")
		orgId := uuid.New()
		event := domain.GetBaseEvent(context.Background(), domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev1"}, domain.EventReasonResourceCreated, "created", nil)
		h.CreateEvent(context.Background(), orgId, event)
		require.Empty(t, fakeStore.events)
		require.Empty(t, fakeWorker.emitted)
	})

	t.Run("When the workerClient is nil it should still persist the event", func(t *testing.T) {
		fakeStore := &fakeEventStore{}
		h := NewServiceHandler(fakeStore, nil, logrus.New())
		orgId := uuid.New()
		event := domain.GetBaseEvent(context.Background(), domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev1"}, domain.EventReasonResourceCreated, "created", nil)
		h.CreateEvent(context.Background(), orgId, event)
		require.Len(t, fakeStore.events, 1)
	})
}

func TestCreateEventWithRetry_WhenContextCanceledDuringBackoffItStopsBeforeNextAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	worker := &cancelingReliableWorkerClient{
		cancel:     cancel,
		publishErr: errors.New("queue unavailable"),
	}
	h := NewServiceHandler(&fakeEventStore{}, worker, logrus.New())
	event := domain.GetBaseEvent(ctx, domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev1"}, domain.EventReasonResourceUpdated, "updated", nil)

	err := h.CreateEventWithRetry(ctx, uuid.New(), event)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, worker.attempts)
}

func TestHandleGenericResourceDeletedEvents(t *testing.T) {
	t.Run("When err is nil it should emit a deletion-success event", func(t *testing.T) {
		h, fakeStore, _ := newTestHandler()
		h.HandleGenericResourceDeletedEvents(context.Background(), uuid.New(), domain.ObjectReference{Kind: domain.FleetKind, Name: "f1", Uid: lo.ToPtr("fleet-uid")}, nil)
		compareEventReasons(t, []domain.EventReason{domain.EventReasonResourceDeleted}, fakeStore.events)
		require.Equal(t, lo.ToPtr("fleet-uid"), fakeStore.events[0].InvolvedObject.Uid)
	})

	t.Run("When err is non-nil it should emit a deletion-failure event", func(t *testing.T) {
		h, fakeStore, _ := newTestHandler()
		h.HandleGenericResourceDeletedEvents(context.Background(), uuid.New(), domain.ObjectReference{Kind: domain.FleetKind, Name: "f1", Uid: lo.ToPtr("fleet-uid")}, errors.New("boom"))
		compareEventReasons(t, []domain.EventReason{domain.EventReasonResourceDeletionFailed}, fakeStore.events)
		require.Equal(t, lo.ToPtr("fleet-uid"), fakeStore.events[0].InvolvedObject.Uid)
	})
}
