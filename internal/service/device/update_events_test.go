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

func TestWhenStageEventWasPersistedItShouldNotEmitASecondCoarseUpdatingEvent(t *testing.T) {
	before := testStageDevice("", "1.5.0")
	before.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
	before.Status.Conditions = nil
	after := testStageDevice("Preparing", "1.5.0")
	events := &fakeEvents{}
	ctx := context.WithValue(context.Background(), coarseUpdateEventHandledKey{}, true)
	EmitDeviceUpdatedEvent(ctx, events, logrus.New(), domain.DeviceKind, uuid.New(), "device", before, after, false, nil)
	for _, event := range events.created {
		require.NotEqual(t, domain.EventReasonDeviceContentUpdating, event.Reason)
	}
	require.NotEmpty(t, events.created)
}

func TestActiveUpdateStage(t *testing.T) {
	tests := []struct {
		name, reason, version, want string
		directionSupported          *bool
	}{
		{"When preparing it should report Downloading", "Preparing", "1.4.0", "Downloading", nil},
		{"When ready it should report Staged", "ReadyToUpdate", "1.5.0", "Staged", nil},
		{"When applying it should report Applying", "ApplyingUpdate", "1.5.0", "Applying", nil},
		{"When a current agent reports direction it should report Rebooting", "Rebooting", "1.5.0", "Rebooting", new(true)},
		{"When an RC agent reports direction it should report Rebooting", "Rebooting", "v1.5.0-rc1", "Rebooting", new(true)},
		{"When a legacy agent omits direction it should not claim Rebooting", "Rebooting", "1.4.0", "", nil},
		{"When a current agent omits direction it should not claim Rebooting", "Rebooting", "1.5.0", "", nil},
		{"When direction is false it should not claim Rebooting", "Rebooting", "1.5.0", "", new(false)},
		{"When rolling back it should report Rolling back", "RollingBack", "1.5.0", "Rolling back", nil},
		{"When a reason is unsupported it should leave the stage unknown", "Retrying", "1.5.0", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			device := testStageDevice(tc.reason, tc.version)
			device.Status.SystemInfo.RebootDirectionSupported = tc.directionSupported
			require.Equal(t, tc.want, activeUpdateStage(device))
		})
	}
}

func TestWhenAgentReportsDirectionSupportItShouldRecordForwardRebooting(t *testing.T) {
	for _, version := range []string{"v1.5.0-rc1", "1.4.0"} {
		t.Run(version, func(t *testing.T) {
			before := testStageDevice("ApplyingUpdate", version)
			after := testStageDevice("Rebooting", version, true)
			update := acceptedUpdateEvent(before, after)
			require.NotNil(t, update)
			require.Equal(t, domain.EventReasonDeviceContentUpdating, update.Reason)
			require.Equal(t, "Update stage: Applying -> Rebooting", update.Details)
		})
	}
}

func TestWhenAgentOmitsDirectionSupportItShouldRecordUnavailableStage(t *testing.T) {
	before := testStageDevice("ApplyingUpdate", "1.4.0")
	after := testStageDevice("Rebooting", "1.4.0")
	update := acceptedUpdateEvent(before, after)
	require.NotNil(t, update)
	require.Equal(t, domain.EventReasonDeviceContentUpdating, update.Reason)
	require.Equal(t, "Update stage: Stage unavailable", update.Details)
}

func TestWhenUpdateStartsWithoutSupportedStageItShouldRecordUnavailableOnce(t *testing.T) {
	before := testStageDevice("", "1.4.0")
	before.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
	before.Status.Conditions = nil
	after := testStageDevice("Rebooting", "1.4.0")

	update := acceptedUpdateEvent(before, after)
	require.NotNil(t, update)
	require.Equal(t, domain.EventReasonDeviceContentUpdating, update.Reason)
	require.Equal(t, "Update stage: Stage unavailable", update.Details)
	require.Nil(t, acceptedUpdateEvent(after, after))
}

func TestWhenDeviceReconnectsItShouldNotRepeatTheSameStageEvent(t *testing.T) {
	for _, tc := range []struct {
		name, reason, version string
	}{
		{name: "When a known stage reconnects it should not repeat the event", reason: "Preparing", version: "1.5.0"},
		{name: "When an unavailable stage reconnects it should not repeat the event", reason: "Rebooting", version: "1.4.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testStageDevice(tc.reason, tc.version)
			before.Status.Updated.Status = domain.DeviceUpdatedStatusUnknown
			before.Status.Conditions[0].LastTransitionTime = time.Now().UTC()
			after := testStageDevice(tc.reason, tc.version)
			after.Status.Conditions[0].LastTransitionTime = before.Status.Conditions[0].LastTransitionTime
			require.Nil(t, acceptedUpdateEvent(before, after))

			after.Status.Conditions[0].LastTransitionTime = after.Status.Conditions[0].LastTransitionTime.Add(time.Second)
			require.NotNil(t, acceptedUpdateEvent(before, after))
		})
	}
}

func TestWhenDeviceReconnectsItShouldNotEmitASecondCoarseUpdateEvent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		device     *domain.Device
		wantStatus domain.DeviceUpdatedStatusType
		newAttempt bool
	}{
		{name: "When an active stage reconnects it should keep the existing event", device: testStageDevice("Preparing", "1.5.0"), wantStatus: domain.DeviceUpdatedStatusUpdating},
		{name: "When a terminal outcome reconnects it should keep the existing event", device: testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback completed"), wantStatus: domain.DeviceUpdatedStatusOutOfDate},
		{name: "When a new stage attempt follows reconnect it should record a new event", device: testStageDevice("Preparing", "1.5.0"), wantStatus: domain.DeviceUpdatedStatusUpdating, newAttempt: true},
		{name: "When a new terminal attempt follows reconnect it should record a new event", device: testTerminalDevice(lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "rollback completed"), wantStatus: domain.DeviceUpdatedStatusOutOfDate, newAttempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			orgID := uuid.New()
			st, eventService, svc := newTestHandler()
			initial := tc.device
			initial.Spec = &domain.DeviceSpec{}
			initial.Status.LastSeen = lo.ToPtr(time.Now())
			initial.Status.Config.RenderedVersion = "old"
			initial.Metadata.Annotations = &map[string]string{domain.DeviceAnnotationRenderedVersion: "desired"}
			initial.Status.Conditions[0].LastTransitionTime = time.Now().UTC()
			initial.Status.Updated.Status = domain.DeviceUpdatedStatusUnknown
			_, err := st.device.Create(ctx, orgID, initial, nil)
			require.NoError(t, err)

			incoming := tc.device
			incoming.Status.Updated.Status = domain.DeviceUpdatedStatusUnknown
			if tc.newAttempt {
				incoming.Status.Conditions[0].LastTransitionTime = incoming.Status.Conditions[0].LastTransitionTime.Add(time.Second)
			}
			result, status := svc.ReplaceDeviceStatus(ctx, orgID, "device", *incoming, false)
			require.Equal(t, int32(http.StatusOK), status.Code)
			require.Equal(t, tc.wantStatus, result.Status.Updated.Status)
			if tc.newAttempt {
				require.Len(t, eventService.persisted, 1)
			} else {
				require.Empty(t, eventService.persisted)
			}
			for _, event := range eventService.created {
				require.NotEqual(t, domain.EventReasonDeviceContentUpdating, event.Reason)
				require.NotEqual(t, domain.EventReasonDeviceUpdateFailed, event.Reason)
			}
		})
	}
}

func TestWhenStageChangesDuringDisconnectItShouldRecordTheNewStage(t *testing.T) {
	before := testStageDevice("ReadyToUpdate", "1.5.0")
	before.Status.Updated.Status = domain.DeviceUpdatedStatusUnknown
	before.Status.Conditions[0].LastTransitionTime = time.Now().UTC()
	after := testStageDevice("ApplyingUpdate", "1.5.0")
	after.Status.Conditions[0].LastTransitionTime = before.Status.Conditions[0].LastTransitionTime

	update := acceptedUpdateEvent(before, after)
	require.NotNil(t, update)
	require.Equal(t, "Update stage: Applying", update.Details)
}

func TestWhenAStageEventWriteFailsItShouldRollBackTheStatusAndRetryWithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	st := newFakeStore()
	st.device.devices["device"] = testStageDevice("ApplyingUpdate", "1.5.0")
	eventService := events.NewMockService(gomock.NewController(t))
	h := &DeviceServiceHandler{deviceStore: st.device, events: eventService}
	insertFailure := errors.New("event store unavailable")
	var messages []string
	var attempts int
	eventService.EXPECT().PersistEvent(gomock.Any(), orgID, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, event *domain.Event) error {
		attempts++
		if attempts == 2 {
			return insertFailure
		}
		messages = append(messages, event.Message)
		return nil
	}).Times(3)

	write := func(reason string) (bool, error) {
		incoming := testStageDevice(reason, "1.5.0")
		_, _, persisted, _, err := h.writeStatusWithUpdateEvent(ctx, orgID, "device", func(txCtx context.Context) (*domain.Device, *domain.Device, error) {
			return st.device.UpdateStatus(txCtx, orgID, incoming, nil)
		})
		return persisted, err
	}

	persisted, err := write("Preparing")
	require.NoError(t, err)
	require.True(t, persisted)
	persisted, err = write("Preparing")
	require.NoError(t, err)
	require.False(t, persisted)
	persisted, err = write("ReadyToUpdate")
	require.ErrorIs(t, err, insertFailure)
	require.False(t, persisted)
	require.Equal(t, "Preparing", st.device.devices["device"].Status.Conditions[0].Reason)
	persisted, err = write("ReadyToUpdate")
	require.NoError(t, err)
	require.True(t, persisted)
	require.Equal(t, "ReadyToUpdate", st.device.devices["device"].Status.Conditions[0].Reason)
	require.Equal(t, []string{"Update stage: Applying -> Downloading", "Update stage: Downloading -> Staged"}, messages)
}

func TestWhenAStageEventInsertFailsStatusPutAndPatchShouldKeepTheLastAcceptedStage(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	st, eventService, svc := newTestHandler()
	initial := testStageDevice("Preparing", "1.5.0")
	initial.Status.LastSeen = lo.ToPtr(time.Now())
	initial.Spec = &domain.DeviceSpec{}
	_, err := st.device.Create(ctx, orgID, initial, nil)
	require.NoError(t, err)

	insertFailure := errors.New("event insert failed")
	eventService.persistErr = insertFailure
	incoming := testStageDevice("ReadyToUpdate", "1.5.0")
	incoming.Status.LastSeen = lo.ToPtr(time.Now())
	_, status := svc.ReplaceDeviceStatus(ctx, orgID, "device", *incoming, false)
	require.Equal(t, int32(http.StatusInternalServerError), status.Code)
	require.Equal(t, "Preparing", st.device.devices["device"].Status.Conditions[0].Reason)
	require.Empty(t, eventService.persisted)

	eventService.persistErr = nil
	_, status = svc.ReplaceDeviceStatus(ctx, orgID, "device", *incoming, false)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, "ReadyToUpdate", st.device.devices["device"].Status.Conditions[0].Reason)
	require.Len(t, eventService.persisted, 1)

	patch := domain.PatchRequest{{Op: domain.PatchOpReplace, Path: "/status/conditions", Value: []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: string(domain.UpdateStateApplyingUpdate)}}}}
	eventService.persistErr = insertFailure
	_, status = svc.PatchDeviceStatus(ctx, orgID, "device", patch, false)
	require.Equal(t, int32(http.StatusInternalServerError), status.Code)
	require.Equal(t, "ReadyToUpdate", st.device.devices["device"].Status.Conditions[0].Reason)
	require.Len(t, eventService.persisted, 1)

	eventService.persistErr = nil
	_, status = svc.PatchDeviceStatus(ctx, orgID, "device", patch, false)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, "ApplyingUpdate", st.device.devices["device"].Status.Conditions[0].Reason)
	require.Len(t, eventService.persisted, 2)
}

func testStageDevice(reason string, version string, directionSupported ...bool) *domain.Device {
	status := domain.NewDeviceStatus()
	status.Updated.Status = domain.DeviceUpdatedStatusUpdating
	status.SystemInfo.AgentVersion = version
	if len(directionSupported) > 0 {
		status.SystemInfo.RebootDirectionSupported = &directionSupported[0]
	}
	status.Conditions = []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: reason}}
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Status:   &status,
	}
}
