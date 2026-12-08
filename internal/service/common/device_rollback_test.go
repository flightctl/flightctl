package common

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestTerminalRollbackFailureExplanation(t *testing.T) {
	const (
		rolloutError = "template rendering failed"
		failure      = "OS update failed: disk full; rollback completed"
		base         = "Device could not be updated to the fleet's latest device spec: "
	)
	tests := []struct {
		name         string
		context      *domain.DeviceUpdateContext
		status       domain.ConditionStatus
		reason       string
		message      string
		want         string
		fleetVersion string
		errorVersion string
	}{
		{"When rollback completes it should prefer the agent explanation", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusFalse, string(domain.UpdateStateError), failure, base + failure, "v1", "v1"},
		{"When rollback fails it should prefer the agent explanation", lo.ToPtr(domain.DeviceUpdateContextRollbackFailed), domain.ConditionStatusFalse, string(domain.UpdateStateError), "OS update failed; rollback failed: disk full", base + "OS update failed; rollback failed: disk full", "v1", "v1"},
		{"When rollback times out it should prefer the agent explanation", lo.ToPtr(domain.DeviceUpdateContextRollbackTimedOut), domain.ConditionStatusFalse, string(domain.UpdateStateError), "OS update failed; rollback timed out", base + "OS update failed; rollback timed out", "v1", "v1"},
		{"When a newer fleet template fails it should show the new rollout error", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusFalse, string(domain.UpdateStateError), failure, base + rolloutError, "v2", "v2"},
		{"When an old rollout error remains after the fleet advances it should keep the rollback explanation", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusFalse, string(domain.UpdateStateError), failure, base + failure, "v2", "v1"},
		{"When no outcome is reported it should retain rollout error priority", nil, domain.ConditionStatusFalse, string(domain.UpdateStateError), failure, base + rolloutError, "v1", "v1"},
		{"When an outcome has no message it should retain rollout error priority", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusFalse, string(domain.UpdateStateError), "", base + rolloutError, "v1", "v1"},
		{"When an outcome conflicts with condition status it should remain updating", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusTrue, string(domain.UpdateStateError), failure, failure, "v1", "v1"},
		{"When an outcome conflicts with condition reason it should retain rollout error priority", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), domain.ConditionStatusFalse, string(domain.UpdateStateApplyingUpdate), failure, base + rolloutError, "v1", "v1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{
				domain.DeviceAnnotationTemplateVersion:                 "v1",
				domain.DeviceAnnotationLastRolloutError:                rolloutError,
				domain.DeviceAnnotationLastRolloutErrorTemplateVersion: tt.errorVersion,
			}
			device := &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("device"), Owner: lo.ToPtr("Fleet/test-fleet"), Annotations: &annotations},
				Spec:     &domain.DeviceSpec{},
				Status: &domain.DeviceStatus{
					LastSeen:      lo.ToPtr(time.Now()),
					UpdateContext: tt.context,
					Conditions:    []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: tt.status, Reason: tt.reason, Message: tt.message}},
				},
			}
			fleet := &domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr("test-fleet"), Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: tt.fleetVersion}}}
			UpdateServiceSideStatus(context.Background(), uuid.New(), device, &stubFleetStore{fleet: fleet}, logrus.New())
			if tt.status == domain.ConditionStatusTrue {
				require.Equal(t, domain.DeviceUpdatedStatusUpdating, device.Status.Updated.Status)
			} else {
				require.Equal(t, domain.DeviceUpdatedStatusOutOfDate, device.Status.Updated.Status)
			}
			require.Equal(t, tt.want, lo.FromPtr(device.Status.Updated.Info))
			serialized, err := json.Marshal(device.Status)
			require.NoError(t, err)
			var wire struct {
				Updated struct {
					Info string `json:"info"`
				} `json:"updated"`
			}
			require.NoError(t, json.Unmarshal(serialized, &wire))
			require.Equal(t, tt.want, wire.Updated.Info)
		})
	}
}

func TestStandaloneFailureExplanation(t *testing.T) {
	tests := []struct {
		name    string
		context *domain.DeviceUpdateContext
		message string
	}{
		{"When an update fails it should keep the agent failure explanation", nil, "OS update failed: disk full"},
		{"When rollback completes it should keep the agent result explanation", lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted), "OS update failed: disk full; rollback completed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{domain.DeviceAnnotationRenderedVersion: "v2"}
			device := &domain.Device{
				Metadata: domain.ObjectMeta{Annotations: &annotations},
				Status: &domain.DeviceStatus{
					LastSeen:      lo.ToPtr(time.Now()),
					Config:        domain.DeviceConfigStatus{RenderedVersion: "v1"},
					UpdateContext: tt.context,
					Conditions: []domain.Condition{{
						Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusFalse,
						Reason: string(domain.UpdateStateError), Message: tt.message,
					}},
				},
			}
			UpdateServiceSideStatus(context.Background(), uuid.New(), device, nil, logrus.New())
			require.Equal(t, domain.DeviceUpdatedStatusOutOfDate, device.Status.Updated.Status)
			require.Equal(t, "Device has not been updated to the latest device spec: "+tt.message, lo.FromPtr(device.Status.Updated.Info))
		})
	}
}

func TestRollbackExplanationChangePersistsWithoutStatusChange(t *testing.T) {
	annotations := map[string]string{
		domain.DeviceAnnotationTemplateVersion:                 "v1",
		domain.DeviceAnnotationLastRolloutError:                "new template rendering failed",
		domain.DeviceAnnotationLastRolloutErrorTemplateVersion: "v2",
	}
	device := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device"), Owner: lo.ToPtr("Fleet/test-fleet"), Annotations: &annotations},
		Spec:     &domain.DeviceSpec{},
		Status: &domain.DeviceStatus{
			LastSeen:      lo.ToPtr(time.Now()),
			Updated:       domain.DeviceUpdatedStatus{Status: domain.DeviceUpdatedStatusOutOfDate, Info: lo.ToPtr("old rollback explanation")},
			UpdateContext: lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted),
			Conditions: []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusFalse,
				Reason: string(domain.UpdateStateError), Message: "old rollback explanation"}},
		},
	}
	fleet := &domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr("test-fleet"), Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "v2"}}}
	changed := updateServerSideDeviceUpdatedStatus(device, context.Background(), &stubFleetStore{fleet: fleet}, logrus.New(), uuid.New())
	require.True(t, changed)
	require.Equal(t, domain.DeviceUpdatedStatusOutOfDate, device.Status.Updated.Status)
	require.Contains(t, lo.FromPtr(device.Status.Updated.Info), "new template rendering failed")
}

func TestDisconnectedRollbackHasNoActiveUpdate(t *testing.T) {
	device := &domain.Device{Status: &domain.DeviceStatus{
		LastSeen:      lo.ToPtr(time.Now().Add(-2 * domain.DeviceDisconnectedTimeout)),
		UpdateContext: lo.ToPtr(domain.DeviceUpdateContextRollbackCompleted),
		Conditions: []domain.Condition{{
			Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusFalse,
			Reason: string(domain.UpdateStateError), Message: "OS update failed; rollback completed",
		}},
	}}
	UpdateServiceSideStatus(context.Background(), uuid.New(), device, nil, logrus.New())
	require.Equal(t, domain.DeviceUpdatedStatusUnknown, device.Status.Updated.Status)
	require.Contains(t, lo.FromPtr(device.Status.Updated.Info), "disconnected")
}
