package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestDeviceEndpointBackfillAdmission(t *testing.T) {
	for _, tt := range []struct {
		name    string
		missing bool
		lostCAS bool
		done    bool
		wake    bool
	}{
		{name: "When the scan is new it should persist the cutoff before enqueueing", missing: true, wake: true},
		{name: "When another worker initialized the scan it should keep its cutoff", missing: true, lostCAS: true, wake: true},
		{name: "When the scan is incomplete it should enqueue a wake-up", wake: true},
		{name: "When the scan is complete it should leave the queue alone", done: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cp := checkpointservice.NewMockService(ctrl)
			publisher := queues.NewMockQueueProducer(ctrl)
			backfill, err := NewDeviceEndpointBackfill(deviceservice.NewMockService(ctrl), cp, events.NewMockService(ctrl), publisher)
			require.NoError(t, err)
			cutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			value := backfillCheckpointJSON(t, deviceEndpointBackfillCheckpoint{Cutoff: cutoff, Complete: tt.done})
			var calls []any
			if tt.missing {
				calls = []any{
					cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey).Return(nil, domain.Status{Code: http.StatusNotFound}),
					cp.EXPECT().GetDatabaseTime(gomock.Any()).Return(cutoff, domain.StatusOK()),
					cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey, []byte(nil), value).Return(!tt.lostCAS, domain.StatusOK()),
				}
				if tt.lostCAS {
					winner := backfillCheckpointJSON(t, deviceEndpointBackfillCheckpoint{Cutoff: cutoff.Add(-time.Second)})
					calls = append(calls, cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey).Return(winner, domain.StatusOK()))
				}
			} else {
				calls = append(calls, cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey).Return(value, domain.StatusOK()))
			}
			if tt.wake {
				calls = append(calls, expectBackfillWake(t, publisher, nil))
			}
			gomock.InOrder(calls...)
			require.NoError(t, backfill.EnqueueIfNeeded(t.Context()))
		})
	}
}

func TestDeviceEndpointBackfillBatch(t *testing.T) {
	for _, tt := range []struct {
		name         string
		count        int
		accepted     int
		deliveryErr  bool
		writeErr     bool
		lostCAS      bool
		wakeErr      bool
		done         bool
		missing      bool
		wake         bool
		budgetTooLow bool
	}{
		{name: "When a full page is delivered it should advance the cursor and enqueue the next page", count: deviceEndpointBackfillPageSize, accepted: deviceEndpointBackfillPageSize, wake: true},
		{name: "When the last page is delivered it should mark the scan complete", count: 1, accepted: 1},
		{name: "When the last full page has no successor it should mark the scan complete"},
		{name: "When delivery fails it should save only the accepted prefix", count: 3, accepted: 1, deliveryErr: true},
		{name: "When the first delivery fails it should keep the previous cursor", count: 3, deliveryErr: true},
		{name: "When a stale batch loses the conditional update it should leave continuation to the winner", count: deviceEndpointBackfillPageSize, accepted: deviceEndpointBackfillPageSize, lostCAS: true},
		{name: "When checkpoint persistence fails it should report the error", count: 1, accepted: 1, writeErr: true},
		{name: "When continuation enqueue fails it should report the error after recording the cursor", count: deviceEndpointBackfillPageSize, accepted: deviceEndpointBackfillPageSize, wake: true, wakeErr: true},
		{name: "When the batch has insufficient time to deliver it should preserve the cursor and retry", count: 1, budgetTooLow: true},
		{name: "When the checkpoint is complete it should ignore a duplicate batch", done: true},
		{name: "When a wake arrives before admission it should leave the checkpoint alone", missing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cp := checkpointservice.NewMockService(ctrl)
			devices := deviceservice.NewMockService(ctrl)
			eventSvc := events.NewMockService(ctrl)
			publisher := queues.NewMockQueueProducer(ctrl)
			backfill, err := NewDeviceEndpointBackfill(devices, cp, eventSvc, publisher)
			require.NoError(t, err)
			cursor := &domain.DeviceKey{OrgID: uuid.Nil, Name: "previous-device"}
			state := deviceEndpointBackfillCheckpoint{Cutoff: time.Now().UTC(), After: cursor, Complete: tt.done}
			previous := backfillCheckpointJSON(t, state)
			status := domain.StatusOK()
			if tt.missing {
				status = domain.Status{Code: http.StatusNotFound}
			}
			cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey).Return(previous, status)
			if !tt.done && !tt.missing {
				page := make([]domain.DeviceKey, tt.count)
				for i := range page {
					page[i] = domain.DeviceKey{OrgID: uuid.New(), Name: "device"}
				}
				devices.EXPECT().ListDeviceKeysForEndpointBackfill(gomock.Any(), state.Cutoff, state.After, deviceEndpointBackfillPageSize).Return(page, nil)
				if tt.accepted > 0 {
					for _, device := range page[:tt.accepted] {
						expectBackfillRender(t, eventSvc, device, nil)
					}
					state.After = &page[tt.accepted-1]
				}
				if tt.deliveryErr {
					expectBackfillRender(t, eventSvc, page[tt.accepted], errors.New("queue unavailable"))
				}
				if tt.accepted > 0 || tt.count == 0 {
					state.Complete = tt.count < deviceEndpointBackfillPageSize && tt.accepted == tt.count
					status := domain.StatusOK()
					if tt.writeErr {
						status = domain.StatusInternalServerError("database unavailable")
					}
					cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillKey, previous, backfillCheckpointJSON(t, state)).Return(!tt.lostCAS && !tt.writeErr, status)
				}
				if tt.wake {
					var err error
					if tt.wakeErr {
						err = errors.New("queue unavailable")
					}
					expectBackfillWake(t, publisher, err)
				}
			}
			ctx := t.Context()
			if tt.budgetTooLow {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			err = backfill.RunBatch(ctx)
			if tt.deliveryErr || tt.writeErr || tt.wakeErr || tt.budgetTooLow {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func backfillCheckpointJSON(t *testing.T, cp deviceEndpointBackfillCheckpoint) []byte {
	t.Helper()
	data, err := json.Marshal(cp)
	require.NoError(t, err)
	return data
}

func expectBackfillWake(t *testing.T, publisher *queues.MockQueueProducer, publishErr error) *gomock.Call {
	t.Helper()
	return publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, body []byte, _ int64) error {
		var work worker_client.EventWithOrgId
		require.NoError(t, json.Unmarshal(body, &work))
		require.Equal(t, EventReasonDeviceEndpointBackfillBatch, work.Event.Reason)
		return publishErr
	})
}

func expectBackfillRender(t *testing.T, eventSvc *events.MockService, device domain.DeviceKey, publishErr error) {
	t.Helper()
	eventSvc.EXPECT().CreateEventWithRetry(gomock.Any(), device.OrgID, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, event *domain.Event) error {
		require.Equal(t, domain.EventReasonDependencyChangeDetected, event.Reason)
		require.Equal(t, domain.DeviceKind, event.InvolvedObject.Kind)
		require.Equal(t, device.Name, event.InvolvedObject.Name)
		details, err := event.Details.AsDependencyChangeDetectedDetails()
		require.NoError(t, err)
		require.Equal(t, deviceEndpointBackfillResourceKey, details.ResourceKey)
		require.Empty(t, details.Fingerprint)
		return publishErr
	})
}
