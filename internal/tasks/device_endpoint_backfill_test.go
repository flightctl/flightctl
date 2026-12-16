package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var (
	backfillTestCutoff = time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	backfillTestConfig = config.DeviceEndpointBackfillConfig{PageSize: 25, TimeBudget: 10 * time.Second}
)

func TestRegisterDeviceEndpointBackfillWorker(t *testing.T) {
	for _, tt := range []struct {
		name    string
		applied bool
		status  domain.Status
	}{
		{"When the worker first starts it should record compatibility", true, domain.StatusOK()},
		{"When the marker already exists startup should succeed", false, domain.StatusOK()},
		{"When the marker cannot be saved startup should report the error", false, domain.StatusInternalServerError("db unavailable")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cp := checkpointservice.NewMockService(gomock.NewController(t))
			cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillWorkerKey, nil, []byte("true")).DoAndReturn(
				func(ctx context.Context, _, _ string, _, _ []byte) (bool, domain.Status) {
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					return tt.applied, tt.status
				})
			err := RegisterDeviceEndpointBackfillWorker(t.Context(), cp)
			if tt.status == domain.StatusOK() {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "db unavailable")
			}
		})
	}
}

func TestDeviceEndpointBackfillCutoff(t *testing.T) {
	for _, tt := range []struct {
		name          string
		compatible    bool
		schemaErr     error
		competingInit bool
	}{
		{name: "When an older worker is still running it should skip admission"},
		{name: "When the endpoint schema is missing it should skip admission", compatible: true, schemaErr: errors.New("missing endpoint table")},
		{name: "When the schema and worker are ready it should record the cutoff", compatible: true},
		{name: "When another org initializes first it should use the winning cutoff", compatible: true, competingInit: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cp := checkpointservice.NewMockService(ctrl)
			devices := deviceservice.NewMockService(ctrl)
			orgID := uuid.Nil
			key := "org/" + orgID.String()
			missing := domain.StatusResourceNotFound("Checkpoint", "missing")
			winner := backfillTestCutoff.Add(-time.Second)
			cutoff := backfillTestCutoff
			workerStatus := missing
			if tt.compatible {
				workerStatus = domain.StatusOK()
			}
			calls := []any{
				cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key).Return(nil, missing),
				cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillCutoffKey).Return(nil, missing),
				cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillWorkerKey).Return([]byte("true"), workerStatus),
			}
			if tt.compatible && tt.schemaErr == nil {
				calls = append(calls,
					cp.EXPECT().GetDatabaseTime(gomock.Any()).Return(cutoff, domain.StatusOK()),
					cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillCutoffKey, nil, marshalBackfillTest(t, cutoff)).Return(!tt.competingInit, domain.StatusOK()))
				if tt.competingInit {
					cutoff = winner
					calls = append(calls, cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillCutoffKey).Return(marshalBackfillTest(t, winner), domain.StatusOK()))
				}
				calls = append(calls,
					devices.EXPECT().ListDevices(gomock.Any(), orgID, backfillTestListParams(cutoff, nil), nil).Return(&domain.DeviceList{}, domain.StatusOK()),
					cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key, nil, []byte(`{"complete":true}`)).Return(true, domain.StatusOK()))
			}
			gomock.InOrder(calls...)
			checked := false
			backfill, err := NewDeviceEndpointBackfill(devices, cp, events.NewMockService(ctrl), func(context.Context) error {
				checked = true
				return tt.schemaErr
			}, backfillTestConfig)
			require.NoError(t, err)
			err = backfill.RunBatch(t.Context(), orgID)
			require.ErrorIs(t, err, tt.schemaErr)
			require.Equal(t, tt.compatible, checked)
		})
	}
}

func TestDeviceEndpointBackfillProgress(t *testing.T) {
	nextPage := store.BuildContinueString([]string{"delta"}, 12)
	for _, tt := range []struct {
		name      string
		devices   []string
		next      *string
		failAt    string
		wantToken *string
		writeErr  bool
		stale     bool
		completed bool
	}{
		{name: "When a page is accepted it should save the list continuation", devices: []string{"alpha", "beta", "gamma"}, next: nextPage, wantToken: nextPage},
		{name: "When the final page is accepted it should mark the org complete", devices: []string{"alpha"}},
		{name: "When the remaining devices are gone it should mark the org complete"},
		{name: "When the second delivery fails it should resume at that device", devices: []string{"alpha", "beta", "gamma"}, next: nextPage, failAt: "beta", wantToken: store.BuildContinueString([]string{"beta"}, 14)},
		{name: "When the first delivery fails it should keep the prior checkpoint", devices: []string{"alpha"}, failAt: "alpha"},
		{name: "When persistence fails it should report an error", devices: []string{"alpha"}, writeErr: true},
		{name: "When a stale tick loses the conditional write it should leave the winner's state alone", devices: []string{"alpha"}, stale: true},
		{name: "When the org is already complete it should skip the device list", completed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cp := checkpointservice.NewMockService(ctrl)
			devices := deviceservice.NewMockService(ctrl)
			delivery := events.NewMockService(ctrl)
			orgID := uuid.New()
			key := "org/" + orgID.String()
			prior := store.BuildContinueString([]string{"alpha"}, 15)
			previous := marshalBackfillTest(t, deviceEndpointBackfillCheckpoint{Continue: prior, Complete: tt.completed})
			calls := []any{cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key).Return(previous, domain.StatusOK())}
			if !tt.completed {
				calls = append(calls, cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillCutoffKey).Return(marshalBackfillTest(t, backfillTestCutoff), domain.StatusOK()))
				page := &domain.DeviceList{Items: lo.Map(tt.devices, func(name string, _ int) domain.Device {
					return domain.Device{Metadata: domain.ObjectMeta{Name: &name}}
				})}
				page.Metadata.Continue = tt.next
				if tt.next != nil {
					page.Metadata.RemainingItemCount = lo.ToPtr(int64(12))
				}
				calls = append(calls, devices.EXPECT().ListDevices(gomock.Any(), orgID, backfillTestListParams(backfillTestCutoff, prior), nil).Return(page, domain.StatusOK()))
				for _, name := range tt.devices {
					calls = append(calls, expectBackfillRender(t, delivery, orgID, name, name == tt.failAt))
					if name == tt.failAt {
						break
					}
				}
				if tt.failAt == "" || tt.failAt != tt.devices[0] {
					next := deviceEndpointBackfillCheckpoint{Continue: tt.wantToken, Complete: tt.wantToken == nil}
					status := domain.StatusOK()
					if tt.writeErr {
						status = domain.StatusInternalServerError("db unavailable")
					}
					calls = append(calls, cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key, previous, marshalBackfillTest(t, next)).Return(!tt.stale && !tt.writeErr, status))
				}
			}
			gomock.InOrder(calls...)
			backfill, err := NewDeviceEndpointBackfill(devices, cp, delivery, func(context.Context) error {
				t.Fatal("a stored cutoff or completed org should bypass readiness checks")
				return nil
			}, backfillTestConfig)
			require.NoError(t, err)
			err = backfill.RunBatch(t.Context(), orgID)
			switch {
			case tt.failAt != "":
				require.ErrorContains(t, err, "queue unavailable")
			case tt.writeErr:
				require.ErrorContains(t, err, "db unavailable")
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestDeviceEndpointBackfillSavesProgressAfterDeliveryDeadline(t *testing.T) {
	ctrl := gomock.NewController(t)
	cp := checkpointservice.NewMockService(ctrl)
	devices := deviceservice.NewMockService(ctrl)
	delivery := events.NewMockService(ctrl)
	orgID := uuid.New()
	key := "org/" + orgID.String()
	page := &domain.DeviceList{Items: []domain.Device{
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr("alpha")}},
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr("beta")}},
	}}
	gomock.InOrder(
		cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key).Return(nil, domain.StatusResourceNotFound("Checkpoint", key)),
		cp.EXPECT().GetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, deviceEndpointBackfillCutoffKey).Return(marshalBackfillTest(t, backfillTestCutoff), domain.StatusOK()),
		devices.EXPECT().ListDevices(gomock.Any(), orgID, backfillTestListParams(backfillTestCutoff, nil), nil).Return(page, domain.StatusOK()),
		expectBackfillRender(t, delivery, orgID, "alpha", false),
		delivery.EXPECT().CreateEventWithRetry(gomock.Any(), orgID, gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, event *domain.Event) error {
			require.Equal(t, "beta", event.InvolvedObject.Name)
			<-ctx.Done()
			return ctx.Err()
		}),
		cp.EXPECT().CompareAndSetCheckpoint(gomock.Any(), deviceEndpointBackfillConsumer, key, nil, marshalBackfillTest(t, deviceEndpointBackfillCheckpoint{
			Continue: store.BuildContinueString([]string{"beta"}, 1),
		})).DoAndReturn(func(ctx context.Context, _, _ string, _, _ []byte) (bool, domain.Status) {
			require.NoError(t, ctx.Err(), "checkpoint write retains its own time budget")
			return true, domain.StatusOK()
		}),
	)
	cfg := backfillTestConfig
	cfg.TimeBudget = config.DeviceEndpointBackfillSaveReserve + 500*time.Millisecond
	backfill, err := NewDeviceEndpointBackfill(devices, cp, delivery, func(context.Context) error { return nil }, cfg)
	require.NoError(t, err)
	require.ErrorIs(t, backfill.RunBatch(t.Context(), orgID), context.DeadlineExceeded)
}

func backfillTestListParams(cutoff time.Time, cursor *string) domain.ListDevicesParams {
	return domain.ListDevicesParams{Continue: cursor, Limit: lo.ToPtr(backfillTestConfig.PageSize), FieldSelector: lo.ToPtr("metadata.creationTimestamp<=" + cutoff.Format(time.RFC3339Nano))}
}

func marshalBackfillTest(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

func expectBackfillRender(t *testing.T, svc *events.MockService, orgID uuid.UUID, name string, fail bool) *gomock.Call {
	t.Helper()
	return svc.EXPECT().CreateEventWithRetry(gomock.Any(), orgID, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, event *domain.Event) error {
		require.Equal(t, domain.EventReasonDependencyChangeDetected, event.Reason)
		require.Equal(t, domain.DeviceKind, event.InvolvedObject.Kind)
		require.Equal(t, name, event.InvolvedObject.Name)
		details, err := event.Details.AsDependencyChangeDetectedDetails()
		require.NoError(t, err)
		require.Equal(t, deviceEndpointBackfillResourceKey, details.ResourceKey)
		require.Empty(t, details.Fingerprint)
		if fail {
			return errors.New("queue unavailable")
		}
		return nil
	})
}
