package device

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func testTerminalDevice(contextValue *domain.DeviceUpdateContext, message string) *domain.Device {
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Status: &domain.DeviceStatus{
			Updated:       domain.DeviceUpdatedStatus{Status: domain.DeviceUpdatedStatusOutOfDate},
			UpdateContext: contextValue,
			Conditions: []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusFalse,
				Reason: string(domain.UpdateStateError), Message: message}},
		},
	}
}

func TestWhenOutcomeEventWasPersistedItShouldNotEmitASecondFailureEvent(t *testing.T) {
	before := testStageDevice("RollingBack", "1.5.0")
	after := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackFailed), "rollback failed")
	events := &fakeEvents{}
	ctx := context.WithValue(context.Background(), updateEventPersistedKey{}, true)
	EmitDeviceUpdatedEvent(ctx, events, logrus.New(), domain.DeviceKind, uuid.New(), "device", before, after, false, nil)
	for _, event := range events.created {
		require.NotEqual(t, domain.EventReasonDeviceUpdateFailed, event.Reason)
	}
	require.NotEmpty(t, events.created)
}

func TestAcceptedTerminalUpdateOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		context    *domain.DeviceUpdateContext
	}{
		{name: "When an update fails it should record the explanation", want: "Device update failed: disk full"},
		{name: "When rollback completes it should record completion", context: lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), want: "Requested update failed; rollback completed: disk full"},
		{name: "When rollback fails it should record failure", context: lo.ToPtr(domain.DeviceUpdateContextRollbackFailed), want: "Requested update failed; rollback failed: disk full"},
		{name: "When rollback times out it should record the reported timeout", context: lo.ToPtr(domain.DeviceUpdateContextRollbackTimedOut), want: "Requested update failed; rollback timed out: disk full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testStageDevice("RollingBack", "1.5.0")
			after := testTerminalDevice(tc.context, "disk full")
			update := acceptedUpdateEvent(before, after)
			require.NotNil(t, update)
			require.Equal(t, domain.EventReasonDeviceUpdateFailed, update.Reason)
			require.Equal(t, tc.want, update.Details)
			require.Nil(t, acceptedUpdateEvent(after, testTerminalDevice(tc.context, "new message")))
		})
	}
}

func TestWhenTerminalOutcomeIsReportedItShouldDeduplicateByAttempt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		beforeStatus domain.DeviceUpdatedStatusType
		newAttempt   bool
		wantEvent    bool
	}{
		{name: "When a terminal outcome reconnects it should record the accepted transition", beforeStatus: domain.DeviceUpdatedStatusUnknown, wantEvent: true},
		{name: "When the same terminal outcome is reported again it should not repeat the event", beforeStatus: domain.DeviceUpdatedStatusOutOfDate},
		{name: "When a new attempt has the same outcome it should record another event", beforeStatus: domain.DeviceUpdatedStatusOutOfDate, newAttempt: true, wantEvent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback finished")
			before.Status.Updated.Status = tc.beforeStatus
			before.Status.Conditions[0].LastTransitionTime = time.Now().UTC()
			after := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback finished")
			after.Status.Conditions[0].LastTransitionTime = before.Status.Conditions[0].LastTransitionTime
			if tc.newAttempt {
				after.Status.Conditions[0].LastTransitionTime = after.Status.Conditions[0].LastTransitionTime.Add(time.Second)
			}
			if tc.wantEvent {
				require.NotNil(t, acceptedUpdateEvent(before, after))
			} else {
				require.Nil(t, acceptedUpdateEvent(before, after))
			}
		})
	}
}

func TestWhenOutcomeEventInsertFailsItShouldRejectTheTerminalStatus(t *testing.T) {
	orgID := uuid.New()
	st := newFakeStore()
	st.device.devices["device"] = testStageDevice("RollingBack", "1.5.0")
	eventService := events.NewMockService(gomock.NewController(t))
	h := &DeviceServiceHandler{deviceStore: st.device, events: eventService}
	insertFailure := errors.New("event insert failed")
	var attempts int
	eventService.EXPECT().PersistEvent(gomock.Any(), orgID, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, event *domain.Event) error {
		attempts++
		require.Equal(t, domain.EventReasonDeviceUpdateFailed, event.Reason)
		if attempts == 1 {
			return insertFailure
		}
		return nil
	}).Times(2)

	write := func(ctx context.Context) (bool, error) {
		incoming := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback finished")
		_, _, persisted, err := h.writeStatusWithUpdateEvent(ctx, orgID, "device", func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
			return st.device.UpdateStatus(txCtx, orgID, incoming, nil)
		})
		return persisted, err
	}

	persisted, err := write(context.Background())
	require.ErrorIs(t, err, insertFailure)
	require.False(t, persisted)
	require.Equal(t, "RollingBack", st.device.devices["device"].Status.Conditions[0].Reason)
	persisted, err = write(context.Background())
	require.NoError(t, err)
	require.True(t, persisted)
	require.Equal(t, string(domain.UpdateStateError), st.device.devices["device"].Status.Conditions[0].Reason)
	persisted, err = write(context.Background())
	require.NoError(t, err)
	require.False(t, persisted)
	require.Equal(t, 2, attempts)
}

func TestWhenOutcomeEventInsertFailsStatusPutAndPatchShouldKeepTheActiveStage(t *testing.T) {
	for _, usePatch := range []bool{false, true} {
		ctx := context.Background()
		orgID := uuid.New()
		st, eventService, svc := newTestHandler()
		initial := testStageDevice("RollingBack", "1.5.0")
		initial.Status.LastSeen = lo.ToPtr(time.Now())
		initial.Status.Config.RenderedVersion = "old"
		initial.Metadata.Annotations = &map[string]string{domain.DeviceAnnotationRenderedVersion: "desired"}
		initial.Spec = &domain.DeviceSpec{}
		_, err := st.device.Create(ctx, orgID, initial, nil)
		require.NoError(t, err)
		terminal := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback finished")
		terminal.Status.LastSeen = lo.ToPtr(time.Now())
		terminal.Status.Config.RenderedVersion = "old"
		if usePatch {
			terminal.Status.UpdateContext = nil
		}
		insertFailure := errors.New("event insert failed")
		eventService.persistErr = insertFailure
		var status domain.Status
		if usePatch {
			patch := domain.PatchRequest{{Op: domain.PatchOpReplace, Path: "/status/conditions", Value: terminal.Status.Conditions}}
			_, status = svc.PatchDeviceStatus(ctx, orgID, "device", patch, false)
		} else {
			_, status = svc.ReplaceDeviceStatus(ctx, orgID, "device", *terminal, false)
		}
		require.Equal(t, int32(http.StatusInternalServerError), status.Code)
		require.Equal(t, "RollingBack", st.device.devices["device"].Status.Conditions[0].Reason)
		require.Empty(t, eventService.persisted)
	}
}

func TestWhenServerRecalculationOutcomeEventInsertFailsItShouldKeepThePreviousStatus(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	st, eventService, svc := newTestHandler()
	initial := testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackTimedOut), "rollback timed out")
	initial.Status.Updated.Status = domain.DeviceUpdatedStatusUpdating
	initial.Status.LastSeen = lo.ToPtr(time.Now())
	initial.Status.Config.RenderedVersion = "old"
	initial.Metadata.Annotations = &map[string]string{domain.DeviceAnnotationRenderedVersion: "desired"}
	initial.Spec = &domain.DeviceSpec{}
	_, err := st.device.Create(ctx, orgID, initial, nil)
	require.NoError(t, err)
	eventService.persistErr = errors.New("event insert failed")
	err = svc.ForceUpdateServerSideDeviceStatus(ctx, orgID, "device")
	require.Error(t, err)
	require.Equal(t, domain.DeviceUpdatedStatusUpdating, st.device.devices["device"].Status.Updated.Status)
	require.Empty(t, eventService.persisted)
	eventService.persistErr = nil
	err = svc.ForceUpdateServerSideDeviceStatus(ctx, orgID, "device")
	require.NoError(t, err)
	require.Equal(t, domain.DeviceUpdatedStatusOutOfDate, st.device.devices["device"].Status.Updated.Status)
	require.Len(t, eventService.persisted, 1)
	require.Contains(t, eventService.persisted[0].Message, "rollback timed out")
}
