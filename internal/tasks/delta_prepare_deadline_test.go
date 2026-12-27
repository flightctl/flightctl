package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/delta_worker/model"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	gomock "go.uber.org/mock/gomock"
)

type fakeDeadlineStore struct {
	waiting   []model.DeltaPrepare
	casTo     map[uuid.UUID]string
	casErr    error
	spanValid bool
}

func (f *fakeDeadlineStore) ListWaitingPastDeadline(ctx context.Context, _ int, _ time.Time) ([]model.DeltaPrepare, error) {
	f.spanValid = trace.SpanFromContext(ctx).SpanContext().IsValid()
	out := make([]model.DeltaPrepare, len(f.waiting))
	copy(out, f.waiting)
	return out, nil
}

func (f *fakeDeadlineStore) CASPrepareStatus(_ context.Context, id uuid.UUID, to string) error {
	if f.casErr != nil {
		return f.casErr
	}
	for i := range f.waiting {
		if f.waiting[i].ID != id {
			continue
		}
		if f.waiting[i].Status != model.DeltaPrepareWaiting && f.waiting[i].Status != model.DeltaPrepareFailing {
			return flterrors.ErrNoRowsUpdated
		}
		f.waiting[i].Status = to
		if f.casTo == nil {
			f.casTo = map[uuid.UUID]string{}
		}
		f.casTo[id] = to
		return nil
	}
	return flterrors.ErrNoRowsUpdated
}

type deadlineEventRecorder struct {
	events []*domain.Event
}

func (e *deadlineEventRecorder) CreateEvent(_ context.Context, _ uuid.UUID, event *domain.Event) {
	if event == nil {
		return
	}
	cp := *event
	e.events = append(e.events, &cp)
}

func (e *deadlineEventRecorder) ListEvents(context.Context, uuid.UUID, domain.ListEventsParams) (*domain.EventList, domain.Status) {
	return nil, domain.StatusOK()
}

func (e *deadlineEventRecorder) DeleteEventsOlderThan(context.Context, time.Time) (int64, domain.Status) {
	return 0, domain.StatusOK()
}

func TestDeltaPrepareDeadlinePoll(t *testing.T) {
	orgId := uuid.New()
	log := logrus.New()
	log.SetLevel(logrus.ErrorLevel)

	t.Run("When polling it should pass a valid tracing span to the store", func(t *testing.T) {
		previousTracerProvider := otel.GetTracerProvider()
		tracerProvider := sdktrace.NewTracerProvider()
		otel.SetTracerProvider(tracerProvider)
		t.Cleanup(func() {
			otel.SetTracerProvider(previousTracerProvider)
			_ = tracerProvider.Shutdown(context.Background())
		})

		store := &fakeDeadlineStore{}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store}
		task.Poll(context.Background())

		require.True(t, store.spanValid)
	})

	t.Run("When a waiting prepare is past deadline it should CAS-fail and emit FleetRolloutStarted", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		fleetSvc := fleetservice.NewMockService(ctrl)
		deviceSvc := deviceservice.NewMockService(ctrl)
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{
				Name:        lo.ToPtr("fleet-1"),
				Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "tv-1"},
			},
			Spec:   domain.FleetSpec{},
			Status: &domain.FleetStatus{},
		}
		fleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, "fleet-1", gomock.Any()).Return(fleet, domain.StatusOK()).AnyTimes()
		fleetSvc.EXPECT().UpdateFleetAnnotations(gomock.Any(), orgId, "fleet-1", gomock.Any(), gomock.Any()).Return(domain.StatusOK())
		fleetSvc.EXPECT().ReplaceFleetStatus(gomock.Any(), orgId, "fleet-1", gomock.Any()).Return(fleet, domain.StatusOK())
		deviceSvc.EXPECT().SetOutOfDate(gomock.Any(), orgId, gomock.Any()).Return(nil)
		tvSvc := templateversionservice.NewMockService(ctrl)
		tvSvc.EXPECT().GetLatestTemplateVersion(gomock.Any(), orgId, "fleet-1").Return(&domain.TemplateVersion{Metadata: domain.ObjectMeta{Name: lo.ToPtr("tv-1")}}, domain.StatusOK()).AnyTimes()
		rec := &deadlineEventRecorder{}
		prep := model.DeltaPrepare{
			ID:              uuid.New(),
			OrgID:           orgId,
			Kind:            domain.FleetKind,
			Name:            "fleet-1",
			TemplateVersion: lo.ToPtr("tv-1"),
			Status:          model.DeltaPrepareWaiting,
			Deadline:        lo.ToPtr(time.Now().Add(-time.Minute)),
		}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{prep}}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store, fleetSvc: fleetSvc, deviceSvc: deviceSvc, tvSvc: tvSvc, eventSvc: rec}

		task.Poll(context.Background())
		assert.Equal(t, model.DeltaPrepareFailed, store.waiting[0].Status)
		require.Len(t, rec.events, 1)
		assert.Equal(t, domain.EventReasonFleetRolloutStarted, rec.events[0].Reason)
	})

	t.Run("When the list is empty it should not emit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rec := &deadlineEventRecorder{}
		task := &DeltaPrepareDeadline{
			log:        log,
			deltaStore: &fakeDeadlineStore{},
			fleetSvc:   fleetservice.NewMockService(ctrl),
			deviceSvc:  deviceservice.NewMockService(ctrl),
			eventSvc:   rec,
		}
		task.Poll(context.Background())
		assert.Empty(t, rec.events)
	})

	t.Run("When live TV is stale it should CAS-fail without emit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		fleetSvc := fleetservice.NewMockService(ctrl)
		deviceSvc := deviceservice.NewMockService(ctrl)
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{
				Name:        lo.ToPtr("fleet-1"),
				Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "tv-2"},
			},
			Spec: domain.FleetSpec{},
		}
		fleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, "fleet-1", gomock.Any()).Return(fleet, domain.StatusOK()).AnyTimes()
		tvSvc := templateversionservice.NewMockService(ctrl)
		tvSvc.EXPECT().GetLatestTemplateVersion(gomock.Any(), orgId, "fleet-1").Return(&domain.TemplateVersion{Metadata: domain.ObjectMeta{Name: lo.ToPtr("tv-2")}}, domain.StatusOK())
		rec := &deadlineEventRecorder{}
		prep := model.DeltaPrepare{
			ID:              uuid.New(),
			OrgID:           orgId,
			Kind:            domain.FleetKind,
			Name:            "fleet-1",
			TemplateVersion: lo.ToPtr("tv-1"),
			Status:          model.DeltaPrepareWaiting,
		}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{prep}}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store, fleetSvc: fleetSvc, deviceSvc: deviceSvc, tvSvc: tvSvc, eventSvc: rec}
		task.Poll(context.Background())
		assert.Equal(t, model.DeltaPrepareFailed, store.waiting[0].Status)
		assert.Empty(t, rec.events)
	})

	t.Run("When the fleet was created again it should CAS-fail without emit", func(t *testing.T) {
		tvSvc := templateversionservice.NewMockService(gomock.NewController(t))
		tvSvc.EXPECT().GetLatestTemplateVersion(gomock.Any(), orgId, "fleet-1").Return(&domain.TemplateVersion{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("tv-1"), OwnerUid: lo.ToPtr(uuid.NewString())},
		}, domain.StatusOK())
		rec := &deadlineEventRecorder{}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{{
			ID:              uuid.New(),
			OrgID:           orgId,
			Kind:            domain.FleetKind,
			Name:            "fleet-1",
			ObjectUID:       lo.ToPtr(uuid.New()),
			TemplateVersion: lo.ToPtr("tv-1"),
			Status:          model.DeltaPrepareWaiting,
		}}}

		(&DeltaPrepareDeadline{log: log, deltaStore: store, tvSvc: tvSvc, eventSvc: rec}).Poll(context.Background())

		assert.Equal(t, model.DeltaPrepareFailed, store.waiting[0].Status)
		assert.Empty(t, rec.events)
	})

	t.Run("When a device prepare is past deadline it should clear device status and emit completion", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		deviceSvc := deviceservice.NewMockService(ctrl)
		generation := int64(7)
		deviceSvc.EXPECT().ClearDeltaPreparingIfCurrent(gomock.Any(), orgId, "device-1", gomock.Any(), generation).Return(true, domain.StatusOK())
		rec := &deadlineEventRecorder{}
		prep := model.DeltaPrepare{
			ID:                    uuid.New(),
			OrgID:                 orgId,
			Kind:                  domain.DeviceKind,
			Name:                  "device-1",
			SourceResourceVersion: 12,
			Generation:            &generation,
			Status:                model.DeltaPrepareWaiting,
		}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{prep}}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store, deviceSvc: deviceSvc, eventSvc: rec}

		task.Poll(context.Background())
		assert.Equal(t, model.DeltaPrepareFailed, store.waiting[0].Status)
		require.Len(t, rec.events, 1)
		assert.Equal(t, domain.EventReasonDeltaGenerationCompleted, rec.events[0].Reason)
		require.NotNil(t, rec.events[0].Metadata.Annotations)
		assert.Equal(t, "7", (*rec.events[0].Metadata.Annotations)[domain.EventAnnotationDeltaGeneration])
	})

	t.Run("When a device prepare has a stale generation it should not emit completion", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		deviceSvc := deviceservice.NewMockService(ctrl)
		deviceSvc.EXPECT().ClearDeltaPreparingIfCurrent(gomock.Any(), orgId, "device-1", gomock.Any(), int64(6)).Return(false, domain.StatusOK())
		rec := &deadlineEventRecorder{}
		prep := model.DeltaPrepare{
			ID:                    uuid.New(),
			OrgID:                 orgId,
			Kind:                  domain.DeviceKind,
			Name:                  "device-1",
			SourceResourceVersion: 12,
			Generation:            lo.ToPtr(int64(6)),
			Status:                model.DeltaPrepareWaiting,
		}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{prep}}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store, deviceSvc: deviceSvc, eventSvc: rec}

		task.Poll(context.Background())
		assert.Equal(t, model.DeltaPrepareFailed, store.waiting[0].Status)
		assert.Empty(t, rec.events)
	})

	t.Run("When the failure claim loses its CAS it should not emit", func(t *testing.T) {
		rec := &deadlineEventRecorder{}
		prep := model.DeltaPrepare{ID: uuid.New(), OrgID: orgId, Kind: domain.DeviceKind, Name: "device-1", Status: model.DeltaPrepareWaiting}
		store := &fakeDeadlineStore{waiting: []model.DeltaPrepare{prep}, casErr: flterrors.ErrNoRowsUpdated}
		task := &DeltaPrepareDeadline{log: log, deltaStore: store, eventSvc: rec}

		task.Poll(context.Background())
		assert.Equal(t, model.DeltaPrepareWaiting, store.waiting[0].Status)
		assert.Empty(t, rec.events)
	})
}
