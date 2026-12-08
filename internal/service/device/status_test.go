package device

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
)

func TestManagedDeviceTerminalRollbackExplanation(t *testing.T) {
	annotations := map[string]string{domain.DeviceAnnotationTemplateVersion: "v1", domain.DeviceAnnotationLastRolloutError: "old rollout error", domain.DeviceAnnotationLastRolloutErrorTemplateVersion: "v2"}
	fleet := &domain.Fleet{Metadata: domain.ObjectMeta{Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "v1"}}}
	device := &domain.Device{
		Metadata: domain.ObjectMeta{Annotations: &annotations},
		Status: &domain.DeviceStatus{
			UpdateContext: lo.ToPtr(domain.DeviceUpdateContextRollbackFailed),
			Conditions: []domain.Condition{{
				Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusFalse,
				Reason: string(domain.UpdateStateError), Message: "OS update failed; rollback failed: disk full",
			}},
		},
	}
	assert.Equal(t, "Device could not be updated to the fleet's latest device spec: OS update failed; rollback failed: disk full", managedDeviceOutOfDateMessage(device, fleet))
	(*fleet.Metadata.Annotations)[domain.FleetAnnotationTemplateVersion] = "v2"
	assert.Equal(t, "Device could not be updated to the fleet's latest device spec: old rollout error", managedDeviceOutOfDateMessage(device, fleet))
	annotations[domain.DeviceAnnotationLastRolloutErrorTemplateVersion] = "v1"
	assert.Equal(t, "Device could not be updated to the fleet's latest device spec: OS update failed; rollback failed: disk full", managedDeviceOutOfDateMessage(device, fleet))
	device.Status.UpdateContext = nil
	assert.Equal(t, "Device could not be updated to the fleet's latest device spec: old rollout error", managedDeviceOutOfDateMessage(device, fleet))
}

func TestRollbackExplanationChangeUpdatesManagedStatus(t *testing.T) {
	annotations := map[string]string{domain.DeviceAnnotationTemplateVersion: "v1", domain.DeviceAnnotationLastRolloutError: "new template rendering failed", domain.DeviceAnnotationLastRolloutErrorTemplateVersion: "v2"}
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
	fleetData := &domain.Fleet{Metadata: domain.ObjectMeta{Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "v2"}}}
	fleets := fleet.NewMockService(gomock.NewController(t))
	fleets.EXPECT().GetFleet(gomock.Any(), gomock.Any(), "test-fleet", domain.GetFleetParams{}).Return(fleetData, domain.Status{Code: http.StatusOK})
	changed := updateServerSideDeviceUpdatedStatus(device, context.Background(), fleets, logrus.New(), uuid.New())
	assert.True(t, changed)
	assert.Equal(t, domain.DeviceUpdatedStatusOutOfDate, device.Status.Updated.Status)
	assert.Contains(t, lo.FromPtr(device.Status.Updated.Info), "new template rendering failed")
}

func TestUpdateServerSideDeviceStatus_PostRestoreState(t *testing.T) {
	// This test validates the critical post-restore state where ALL three conditions must be true:
	// 1. awaitingReconnect annotation = "true"
	// 2. lastSeen = zero time (cleared by restore)
	// 3. status summary = AwaitingReconnect
	//
	// This ensures that after restore, the AwaitingReconnect status takes precedence over
	// disconnection logic (which would normally trigger due to zero lastSeen time)

	tests := []struct {
		name                    string
		hasAwaitingAnnotation   bool
		lastSeenTime            time.Time
		hasResourceErrors       bool
		hasResourceDegradations bool
		isRebooting             bool
		expectedStatus          domain.DeviceSummaryStatusType
		expectedInfo            string
	}{
		{
			name:                  "Post-restore state: annotation=true, lastSeen=zero, should be AwaitingReconnect",
			hasAwaitingAnnotation: true,
			lastSeenTime:          time.Time{}, // Zero time (cleared by restore)
			expectedStatus:        domain.DeviceSummaryStatusAwaitingReconnect,
			expectedInfo:          common.DeviceStatusInfoAwaitingReconnect,
		},
		{
			name:                  "Post-restore with resource errors: annotation should still take precedence",
			hasAwaitingAnnotation: true,
			lastSeenTime:          time.Time{}, // Zero time
			hasResourceErrors:     true,
			expectedStatus:        domain.DeviceSummaryStatusAwaitingReconnect, // Should override resource errors
			expectedInfo:          common.DeviceStatusInfoAwaitingReconnect,
		},
		{
			name:                    "Post-restore with resource degradations: annotation should still take precedence",
			hasAwaitingAnnotation:   true,
			lastSeenTime:            time.Time{}, // Zero time
			hasResourceDegradations: true,
			expectedStatus:          domain.DeviceSummaryStatusAwaitingReconnect, // Should override resource degradations
			expectedInfo:            common.DeviceStatusInfoAwaitingReconnect,
		},
		{
			name:                  "Post-restore with rebooting: annotation should still take precedence",
			hasAwaitingAnnotation: true,
			lastSeenTime:          time.Time{}, // Zero time
			isRebooting:           true,
			expectedStatus:        domain.DeviceSummaryStatusAwaitingReconnect, // Should override rebooting
			expectedInfo:          common.DeviceStatusInfoAwaitingReconnect,
		},
		{
			name:                  "Without awaiting annotation: should be disconnected due to zero lastSeen",
			hasAwaitingAnnotation: false,
			lastSeenTime:          time.Time{},                       // Zero time
			expectedStatus:        domain.DeviceSummaryStatusUnknown, // Should be disconnected
		},
		{
			name:                  "With awaiting annotation but recent lastSeen: should still be AwaitingReconnect",
			hasAwaitingAnnotation: true,
			lastSeenTime:          time.Now(), // Recent time
			expectedStatus:        domain.DeviceSummaryStatusAwaitingReconnect,
			expectedInfo:          common.DeviceStatusInfoAwaitingReconnect,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup device with post-restore state
			annotations := make(map[string]string)
			if tt.hasAwaitingAnnotation {
				annotations[domain.DeviceAnnotationAwaitingReconnect] = "true"
			}

			device := &domain.Device{
				Metadata: domain.ObjectMeta{
					Name:        lo.ToPtr("test-device"),
					Annotations: &annotations,
				},
				Status: &domain.DeviceStatus{
					LastSeen: func() *time.Time {
						if tt.lastSeenTime.IsZero() {
							return nil
						}
						return lo.ToPtr(tt.lastSeenTime)
					}(),
					Summary: domain.DeviceSummaryStatus{
						Status: domain.DeviceSummaryStatusOnline, // Initial status (will be overridden)
						Info:   lo.ToPtr("Initial info"),
					},
					Resources: domain.DeviceResourceStatus{
						Cpu:    domain.DeviceResourceStatusHealthy,
						Memory: domain.DeviceResourceStatusHealthy,
						Disk:   domain.DeviceResourceStatusHealthy,
					},
					Conditions: []domain.Condition{},
				},
			}

			// Set up resource errors/degradations if needed
			if tt.hasResourceErrors {
				device.Status.Resources.Cpu = domain.DeviceResourceStatusCritical
			}
			if tt.hasResourceDegradations {
				device.Status.Resources.Memory = domain.DeviceResourceStatusWarning
			}

			// Set up rebooting condition if needed
			if tt.isRebooting {
				rebootCondition := domain.Condition{
					Type:   domain.ConditionTypeDeviceUpdating,
					Status: domain.ConditionStatusTrue,
					Reason: string(domain.UpdateStateRebooting),
				}
				domain.SetStatusCondition(&device.Status.Conditions, rebootCondition)
			}

			// Call the function under test
			initialStatus := device.Status.Summary.Status
			changed := updateServerSideDeviceStatus(device)

			// Verify the status was set correctly
			assert.Equal(t, tt.expectedStatus, device.Status.Summary.Status, "Status should match expected")

			if tt.expectedInfo != "" {
				assert.NotNil(t, device.Status.Summary.Info, "Info should not be nil")
				assert.Equal(t, tt.expectedInfo, *device.Status.Summary.Info, "Info should match expected")
			}

			// Verify changed flag is correct
			expectedChanged := initialStatus != tt.expectedStatus
			assert.Equal(t, expectedChanged, changed, "Changed flag should be correct")
		})
	}
}

func TestUpdateServerSideApplicationStatus_PreservesDeviceStatus(t *testing.T) {
	tests := []struct {
		name                string
		deviceSummaryStatus domain.ApplicationsSummaryStatusType
		deviceSummaryInfo   string
		appStatus           domain.ApplicationStatusType
		expectedStatus      domain.ApplicationsSummaryStatusType
		expectedInfo        string
	}{
		{
			name:                "Preserves Degraded status from device",
			deviceSummaryStatus: domain.ApplicationsSummaryStatusDegraded,
			deviceSummaryInfo:   "app1 is in status Degraded",
			appStatus:           domain.ApplicationStatusRunning,
			expectedStatus:      domain.ApplicationsSummaryStatusDegraded,
			expectedInfo:        "app1 is in status Degraded",
		},
		{
			name:                "Preserves Error status from device",
			deviceSummaryStatus: domain.ApplicationsSummaryStatusError,
			deviceSummaryInfo:   "app1 is in status Error",
			appStatus:           domain.ApplicationStatusError,
			expectedStatus:      domain.ApplicationsSummaryStatusError,
			expectedInfo:        "app1 is in status Error",
		},
		{
			name:                "Preserves Healthy status from device",
			deviceSummaryStatus: domain.ApplicationsSummaryStatusHealthy,
			deviceSummaryInfo:   "",
			appStatus:           domain.ApplicationStatusRunning,
			expectedStatus:      domain.ApplicationsSummaryStatusHealthy,
			expectedInfo:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := &domain.Device{
				Metadata: domain.ObjectMeta{
					Name: lo.ToPtr("test-device"),
				},
				Status: &domain.DeviceStatus{
					LastSeen: lo.ToPtr(time.Now()),
					ApplicationsSummary: domain.DeviceApplicationsSummaryStatus{
						Status: tt.deviceSummaryStatus,
						Info:   lo.ToPtr(tt.deviceSummaryInfo),
					},
					Applications: []domain.DeviceApplicationStatus{
						{Name: "app1", Status: tt.appStatus},
					},
				},
			}

			updateServerSideApplicationStatus(device)

			assert.Equal(t, tt.expectedStatus, device.Status.ApplicationsSummary.Status, "Status should be preserved from device")
			if tt.expectedInfo != "" {
				assert.NotNil(t, device.Status.ApplicationsSummary.Info)
				assert.Equal(t, tt.expectedInfo, *device.Status.ApplicationsSummary.Info, "Info should be preserved from device")
			}
		})
	}
}

func TestRollbackRebootServerSummaries(t *testing.T) {
	tests := []struct {
		name       string
		reason     string
		summary    domain.DeviceSummaryStatusType
		wantDevice domain.DeviceSummaryStatusType
		wantApp    domain.ApplicationsSummaryStatusType
	}{
		{name: "When rollback is rebooting it should show reboot summaries", reason: string(domain.UpdateStateRollingBack), summary: domain.DeviceSummaryStatusRebooting, wantDevice: domain.DeviceSummaryStatusRebooting, wantApp: domain.ApplicationsSummaryStatusDegraded},
		{name: "When rollback is ordinary work it should not show reboot summaries", reason: string(domain.UpdateStateRollingBack), summary: domain.DeviceSummaryStatusOnline, wantDevice: domain.DeviceSummaryStatusOnline, wantApp: domain.ApplicationsSummaryStatusHealthy},
		{name: "When forward reboot is active it should show reboot summaries", reason: string(domain.UpdateStateRebooting), summary: domain.DeviceSummaryStatusRebooting, wantDevice: domain.DeviceSummaryStatusRebooting, wantApp: domain.ApplicationsSummaryStatusDegraded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := &domain.Device{Status: &domain.DeviceStatus{
				LastSeen:            lo.ToPtr(time.Now()),
				Summary:             domain.DeviceSummaryStatus{Status: tt.summary},
				ApplicationsSummary: domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusHealthy},
				Applications:        []domain.DeviceApplicationStatus{{Name: "app1", Status: domain.ApplicationStatusRunning}},
				Conditions:          []domain.Condition{{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: tt.reason}},
			}}

			updateServerSideDeviceStatus(device)
			updateServerSideApplicationStatus(device)
			assert.Equal(t, tt.wantDevice, device.Status.Summary.Status)
			assert.Equal(t, tt.wantApp, device.Status.ApplicationsSummary.Status)
		})
	}
}
