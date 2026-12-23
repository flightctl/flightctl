package device

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func pendingEnrollmentHookCondition(lastTransition time.Time) domain.Condition {
	return domain.Condition{
		Type:               domain.ConditionTypeDeviceEnrollmentHooks,
		Status:             domain.ConditionStatusFalse,
		Reason:             domain.EnrollmentHooksReasonPending,
		Message:            "waiting for hooks",
		LastTransitionTime: lastTransition,
	}
}

func enrollmentHookStatusWrite(outcome *domain.EnrollmentHookOutcome, version *int64) domain.Device {
	status := domain.NewDeviceStatus()
	status.AgentStatusVersion = version
	if outcome != nil {
		status.EnrollmentHooks = &domain.DeviceEnrollmentHooksStatus{Outcome: outcome}
	}
	return domain.Device{
		ApiVersion: domain.DeviceAPIVersion,
		Kind:       domain.DeviceKind,
		Metadata:   domain.ObjectMeta{Name: lo.ToPtr("foo")},
		Status:     &status,
	}
}

func seedEnrollmentHookDevice(t *testing.T, st *fakeStore, orgId uuid.UUID, condition *domain.Condition, outcome *domain.EnrollmentHookOutcome, version int64) {
	t.Helper()
	status := domain.NewDeviceStatus()
	status.AgentStatusVersion = &version
	status.EnrollmentHooks = &domain.DeviceEnrollmentHooksStatus{
		Snapshot: &domain.EnrollmentHookSnapshot{FailurePolicy: domain.FailurePolicyBlock},
		Outcome:  outcome,
	}
	status.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: true}
	status.Conditions = []domain.Condition{{
		Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusTrue, Reason: "Valid", Message: "spec is valid",
	}, {
		Type: domain.ConditionTypeDeviceLabelsSynced, Status: domain.ConditionStatusTrue, Reason: "Synced", Message: "labels are synced",
	}}
	if condition != nil {
		status.Conditions = append(status.Conditions, *condition)
	}
	_, err := st.device.Create(context.Background(), orgId, &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
		Spec:     &domain.DeviceSpec{},
		Status:   &status,
	}, nil)
	require.NoError(t, err)
}

func TestReplaceDeviceStatusEnrollmentHookOutcome(t *testing.T) {
	transition := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	observedAt := time.Date(2000, 1, 1, 2, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		outcome    domain.EnrollmentHookOutcomeStatus
		wantStatus domain.ConditionStatus
		wantReason string
	}{
		{name: "When the outcome is Succeeded it should set the condition True", outcome: domain.EnrollmentHookOutcomeStatusSucceeded, wantStatus: domain.ConditionStatusTrue, wantReason: domain.EnrollmentHooksReasonSucceeded},
		{name: "When the outcome is Continued it should set the condition True", outcome: domain.EnrollmentHookOutcomeStatusContinued, wantStatus: domain.ConditionStatusTrue, wantReason: domain.EnrollmentHooksReasonContinued},
		{name: "When the outcome is Failed it should set the condition False", outcome: domain.EnrollmentHookOutcomeStatusFailed, wantStatus: domain.ConditionStatusFalse, wantReason: domain.EnrollmentHooksReasonFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			condition := pendingEnrollmentHookCondition(transition)
			seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

			outcome := &domain.EnrollmentHookOutcome{Status: tt.outcome, ObservedAt: observedAt, Message: lo.ToPtr("hooks done")}
			version := int64(201)
			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(outcome, &version), true)
			require.Equal(t, int32(http.StatusOK), status.Code)

			got, err := st.device.Get(ctx, orgId, "foo")
			require.NoError(t, err)
			found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
			require.NotNil(t, found)
			assert.Equal(t, tt.wantStatus, found.Status)
			assert.Equal(t, tt.wantReason, found.Reason)
			assert.Equal(t, "hooks done", found.Message)
			if tt.wantStatus == domain.ConditionStatusTrue {
				assert.True(t, found.LastTransitionTime.After(transition), "a status change should advance the transition time")
			} else {
				assert.True(t, found.LastTransitionTime.Equal(transition), "a reason change should keep the transition time")
			}
			require.NotNil(t, got.Status.EnrollmentHooks)
			require.NotNil(t, got.Status.EnrollmentHooks.Outcome)
			assert.Equal(t, tt.outcome, got.Status.EnrollmentHooks.Outcome.Status)
			assert.True(t, got.Status.EnrollmentHooks.Outcome.ObservedAt.Equal(observedAt))
			require.NotNil(t, got.Status.EnrollmentHooks.Snapshot, "the service-owned snapshot should be preserved")
			require.NotNil(t, got.Status.EnrollmentCredential, "the service-owned credential projection should be preserved")
			assert.True(t, got.Status.EnrollmentCredential.Revoked)
			assert.NotNil(t, domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceSpecValid), "other service conditions should be preserved")
			assert.NotNil(t, domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceLabelsSynced), "other service conditions should be preserved")
			assert.Equal(t, &version, got.Status.AgentStatusVersion)
		})
	}
}

func TestReplaceDeviceStatusEnrollmentHookOutcomeIdempotent(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	transition := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	condition := domain.Condition{
		Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue,
		Reason: domain.EnrollmentHooksReasonSucceeded, Message: "done", LastTransitionTime: transition,
	}
	storedOutcome := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	seedEnrollmentHookDevice(t, st, orgId, &condition, storedOutcome, 201)

	repeated := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)}
	version := int64(202)
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(repeated, &version), true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
	require.NotNil(t, found)
	assert.Equal(t, domain.ConditionStatusTrue, found.Status)
	assert.Equal(t, domain.EnrollmentHooksReasonSucceeded, found.Reason)
	assert.True(t, found.LastTransitionTime.Equal(transition), "a repeated outcome should not change the transition time")
	require.NotNil(t, got.Status.EnrollmentHooks)
	require.NotNil(t, got.Status.EnrollmentHooks.Outcome)
	assert.True(t, got.Status.EnrollmentHooks.Outcome.ObservedAt.Equal(repeated.ObservedAt), "the agent-owned outcome should advance")
	assert.Equal(t, &version, got.Status.AgentStatusVersion)
}

func TestReplaceDeviceStatusEnrollmentHookOutcomeIdempotentAfterManualOverride(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	transition := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	condition := domain.Condition{
		Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue,
		Reason: domain.EnrollmentHooksReasonManualOverride, Message: "approved manually", LastTransitionTime: transition,
	}
	storedOutcome := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusFailed, ObservedAt: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	seedEnrollmentHookDevice(t, st, orgId, &condition, storedOutcome, 201)

	repeated := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusFailed, ObservedAt: time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)}
	version := int64(202)
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(repeated, &version), true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
	require.NotNil(t, found)
	assert.Equal(t, domain.EnrollmentHooksReasonManualOverride, found.Reason)
	assert.Equal(t, "approved manually", found.Message)
	assert.True(t, found.LastTransitionTime.Equal(transition))
	require.NotNil(t, got.Status.EnrollmentHooks)
	require.NotNil(t, got.Status.EnrollmentHooks.Outcome)
	assert.True(t, got.Status.EnrollmentHooks.Outcome.ObservedAt.Equal(repeated.ObservedAt))
	assert.Equal(t, &version, got.Status.AgentStatusVersion)
}

func TestReplaceDeviceStatusStaleVersionEvent(t *testing.T) {
	t.Run("When the status version is stale it should not emit a device update event", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		condition := pendingEnrollmentHookCondition(time.Now().UTC())
		seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 300)
		require.Empty(t, ev.created)

		staleVersion := int64(300)
		_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(nil, &staleVersion), true)
		require.Equal(t, int32(http.StatusConflict), status.Code)
		require.Equal(t, domain.StatusReasonStaleStatusVersion, status.Reason)
		require.Empty(t, ev.created)
	})
}

func TestReplaceDeviceStatusEnrollmentHookOutcomeConflicts(t *testing.T) {
	observedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	storedSucceeded := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: observedAt}
	notifyPending := domain.Condition{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusFalse, Reason: domain.EnrollmentHooksReasonNotifyPending}
	manualOverride := domain.Condition{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentHooksReasonManualOverride}
	terminal := domain.Condition{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentHooksReasonSucceeded}
	tests := []struct {
		name      string
		condition *domain.Condition
		stored    *domain.EnrollmentHookOutcome
		outcome   domain.EnrollmentHookOutcomeStatus
	}{
		{name: "When the condition is NotifyPending it should reject the outcome", condition: &notifyPending, outcome: domain.EnrollmentHookOutcomeStatusSucceeded},
		{name: "When the condition is a manual override it should reject the outcome", condition: &manualOverride, outcome: domain.EnrollmentHookOutcomeStatusSucceeded},
		{name: "When a different outcome follows a manual override it should reject it", condition: &manualOverride, stored: storedSucceeded, outcome: domain.EnrollmentHookOutcomeStatusFailed},
		{name: "When the condition is absent it should reject the outcome", condition: nil, outcome: domain.EnrollmentHookOutcomeStatusSucceeded},
		{name: "When a different terminal outcome arrives it should reject it", condition: &terminal, stored: storedSucceeded, outcome: domain.EnrollmentHookOutcomeStatusContinued},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			seedEnrollmentHookDevice(t, st, orgId, tt.condition, tt.stored, 200)

			before, err := st.device.Get(ctx, orgId, "foo")
			require.NoError(t, err)
			outcome := &domain.EnrollmentHookOutcome{Status: tt.outcome, ObservedAt: observedAt}
			version := int64(201)
			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(outcome, &version), true)
			assert.Equal(t, int32(http.StatusConflict), status.Code)
			assert.Equal(t, domain.StatusReasonEnrollmentHookTransitionConflict, status.Reason)

			after, err := st.device.Get(ctx, orgId, "foo")
			require.NoError(t, err)
			assert.Equal(t, before.Status.Conditions, after.Status.Conditions)
			assert.Equal(t, before.Status.EnrollmentHooks, after.Status.EnrollmentHooks, "a rejected outcome should not be stored")
			assert.Equal(t, lo.ToPtr(int64(200)), after.Status.AgentStatusVersion, "a rejected outcome should write nothing")
		})
	}
}

func TestReplaceDeviceStatusIgnoresAgentServiceConditionChanges(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 300)

	version := int64(301)
	write := enrollmentHookStatusWrite(nil, &version)
	write.Status.Conditions = []domain.Condition{{
		Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse, Reason: "Invalid", Message: "agent says invalid",
	}}
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", write, true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	specValid := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceSpecValid)
	require.NotNil(t, specValid)
	assert.Equal(t, domain.ConditionStatusTrue, specValid.Status, "the agent cannot overwrite a service-owned condition")
	assert.Equal(t, "Valid", specValid.Reason)
}

func TestReplaceDeviceStatusEnrollmentHookOutcomeValidation(t *testing.T) {
	tests := []struct {
		name    string
		outcome *domain.EnrollmentHookOutcome
	}{
		{name: "When the outcome status is unknown it should reject the write", outcome: &domain.EnrollmentHookOutcome{Status: "Unknown", ObservedAt: time.Now()}},
		{name: "When the outcome omits observedAt it should reject the write", outcome: &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded}},
		{name: "When the outcome message is too long it should reject the write", outcome: &domain.EnrollmentHookOutcome{
			Status:     domain.EnrollmentHookOutcomeStatusSucceeded,
			ObservedAt: time.Now(),
			Message:    lo.ToPtr(strings.Repeat("a", domain.MaxEnrollmentHookOutcomeMessageLength+1)),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			condition := pendingEnrollmentHookCondition(time.Now().UTC())
			seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

			version := int64(201)
			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(tt.outcome, &version), true)
			assert.Equal(t, int32(http.StatusBadRequest), status.Code)
		})
	}
}

func TestReplaceDeviceStatusAgentStatusVersionValidation(t *testing.T) {
	tests := []struct {
		name    string
		version int64
	}{
		{name: "When the version is zero it should reject the write", version: 0},
		{name: "When the version is negative it should reject the write", version: -1},
		{name: "When the version exceeds the maximum it should reject the write", version: domain.MaxAgentStatusVersion + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			condition := pendingEnrollmentHookCondition(time.Now().UTC())
			seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(nil, &tt.version), true)
			assert.Equal(t, int32(http.StatusBadRequest), status.Code)
		})
	}
}

func TestReplaceDeviceStatusApplicationSummaryStashVersionValidation(t *testing.T) {
	tests := []struct {
		name    string
		version int64
	}{
		{name: "When the stash version is zero it should reject the write", version: 0},
		{name: "When the stash version is negative it should reject the write", version: -1},
		{name: "When the stash version exceeds the maximum it should reject the write", version: domain.MaxAgentStatusVersion + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			condition := pendingEnrollmentHookCondition(time.Now().UTC())
			seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

			write := enrollmentHookStatusWrite(nil, nil)
			write.Status.LastReportedApplicationsSummaryVersion = &tt.version
			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", write, true)
			assert.Equal(t, int32(http.StatusBadRequest), status.Code)
		})
	}
}

func TestReplaceDeviceStatusStaleStatusVersion(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 300)

	for _, version := range []int64{299, 300} {
		write := enrollmentHookStatusWrite(nil, &version)
		write.Status.Os.Image = "quay.io/example/os:rejected"
		_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", write, true)
		assert.Equal(t, int32(http.StatusConflict), status.Code, "version %d should be rejected", version)
		assert.Equal(t, domain.StatusReasonStaleStatusVersion, status.Reason)
	}

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	assert.Equal(t, lo.ToPtr(int64(300)), got.Status.AgentStatusVersion)
	assert.NotEqual(t, "quay.io/example/os:rejected", got.Status.Os.Image)
}

func TestReplaceDeviceStatusKeepsConcurrentEnrollmentOutcome(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgID := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgID, &condition, nil, 200)
	outcome := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Now().UTC()}

	st.device.beforeMutate = func(int) {
		stored := st.device.devices["foo"]
		stored.Status.EnrollmentHooks.Outcome = outcome
		stored.Status.AgentStatusVersion = lo.ToPtr(int64(201))
		cond := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
		cond.Status = domain.ConditionStatusTrue
		cond.Reason = domain.EnrollmentHooksReasonSucceeded
	}

	_, status := svc.ReplaceDeviceStatus(ctx, orgID, "foo", enrollmentHookStatusWrite(nil, lo.ToPtr(int64(202))), true)
	require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
	stored, err := st.device.Get(ctx, orgID, "foo")
	require.NoError(t, err)
	assert.Equal(t, outcome, stored.Status.EnrollmentHooks.Outcome)
	assert.Equal(t, lo.ToPtr(int64(202)), stored.Status.AgentStatusVersion)
}

func TestReplaceDeviceStatusLegacyWritePreservesVersion(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 101)

	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(nil, nil), true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	assert.Equal(t, lo.ToPtr(int64(101)), got.Status.AgentStatusVersion, "a legacy write should keep the stored version")
}

func TestReplaceDeviceStatusFromUserAPIStripsAgentOwnedFields(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	outcome := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Now().UTC()}
	write := enrollmentHookStatusWrite(outcome, lo.ToPtr(int64(1)))
	write.Status.Os.Image = "user-image"
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", write, false)
	require.Equal(t, int32(http.StatusOK), status.Code, status.Message)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	assert.Equal(t, lo.ToPtr(int64(200)), got.Status.AgentStatusVersion, "a user status write must not move the agent version")
	require.NotNil(t, got.Status.EnrollmentHooks)
	assert.Nil(t, got.Status.EnrollmentHooks.Outcome, "a user status write must not report a hook outcome")
	found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
	require.NotNil(t, found)
	assert.Equal(t, domain.ConditionStatusFalse, found.Status)
	assert.Equal(t, domain.EnrollmentHooksReasonPending, found.Reason)
}

func TestReplaceDeviceStatusRevalidatesHookOutcomeAgainstFreshState(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	// Simulate an operator manual override landing after the pre-read but
	// before the conditional write applies.
	st.device.beforeMutate = func(int) {
		stored := st.device.devices["foo"]
		cond := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
		require.NotNil(t, cond)
		cond.Status = domain.ConditionStatusTrue
		cond.Reason = domain.EnrollmentHooksReasonManualOverride
	}

	outcome := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Now().UTC()}
	version := int64(201)
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(outcome, &version), true)
	assert.Equal(t, int32(http.StatusConflict), status.Code)
	assert.Equal(t, domain.StatusReasonEnrollmentHookTransitionConflict, status.Reason)

	stored := st.device.devices["foo"]
	found := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
	require.NotNil(t, found)
	assert.Equal(t, domain.EnrollmentHooksReasonManualOverride, found.Reason, "the manual override should remain authoritative")
	assert.Equal(t, lo.ToPtr(int64(200)), stored.Status.AgentStatusVersion)
}

func enrollmentHooksConditionPath(t *testing.T, st *fakeStore, orgId uuid.UUID) string {
	t.Helper()
	device, err := st.device.Get(context.Background(), orgId, "foo")
	require.NoError(t, err)
	for index, condition := range device.Status.Conditions {
		if condition.Type == domain.ConditionTypeDeviceEnrollmentHooks {
			return fmt.Sprintf("/status/conditions/%d", index)
		}
	}
	t.Fatal("device has no EnrollmentHooks condition")
	return ""
}

// patchEnrollmentHookStatus builds the condition update a 1.4 agent sends.
func patchEnrollmentHookStatus(conditionPath string, status domain.ConditionStatus, reason, message string) domain.PatchRequest {
	var conditionType any = domain.ConditionTypeDeviceEnrollmentHooks
	var conditionStatus any = status
	var conditionReason any = reason
	var conditionMessage any = message
	return domain.PatchRequest{
		{Op: "test", Path: conditionPath + "/type", Value: &conditionType},
		{Op: "replace", Path: conditionPath + "/status", Value: &conditionStatus},
		{Op: "replace", Path: conditionPath + "/reason", Value: &conditionReason},
		{Op: "replace", Path: conditionPath + "/message", Value: &conditionMessage},
	}
}

func TestPatchDeviceStatusEnrollmentHookOutcome(t *testing.T) {
	transition := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		outcome    domain.EnrollmentHookOutcomeStatus
		wantStatus domain.ConditionStatus
		wantReason string
	}{
		{name: "When a 1.4 patch reports Succeeded it should record the outcome and advance the transition time", outcome: domain.EnrollmentHookOutcomeStatusSucceeded, wantStatus: domain.ConditionStatusTrue, wantReason: domain.EnrollmentHooksReasonSucceeded},
		{name: "When a 1.4 patch reports Continued it should record the outcome and advance the transition time", outcome: domain.EnrollmentHookOutcomeStatusContinued, wantStatus: domain.ConditionStatusTrue, wantReason: domain.EnrollmentHooksReasonContinued},
		{name: "When a 1.4 patch reports Failed it should record the outcome and keep the transition time", outcome: domain.EnrollmentHookOutcomeStatusFailed, wantStatus: domain.ConditionStatusFalse, wantReason: domain.EnrollmentHooksReasonFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			condition := pendingEnrollmentHookCondition(transition)
			seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

			started := time.Now()
			patch := patchEnrollmentHookStatus(enrollmentHooksConditionPath(t, st, orgId), tt.wantStatus, tt.wantReason, "hooks reported")
			_, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, true)
			require.Equal(t, int32(http.StatusOK), status.Code, status.Message)

			got, err := st.device.Get(ctx, orgId, "foo")
			require.NoError(t, err)
			found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
			require.NotNil(t, found)
			assert.Equal(t, tt.wantStatus, found.Status)
			assert.Equal(t, tt.wantReason, found.Reason)
			assert.Equal(t, "hooks reported", found.Message)
			if tt.wantStatus == domain.ConditionStatusTrue {
				assert.True(t, found.LastTransitionTime.After(transition), "a status change should advance the transition time")
			} else {
				assert.True(t, found.LastTransitionTime.Equal(transition), "a reason change should keep the transition time")
			}

			require.NotNil(t, got.Status.EnrollmentHooks)
			require.NotNil(t, got.Status.EnrollmentHooks.Outcome)
			assert.Equal(t, tt.outcome, got.Status.EnrollmentHooks.Outcome.Status)
			assert.False(t, got.Status.EnrollmentHooks.Outcome.ObservedAt.IsZero(), "the adapter should record when the server received the outcome")
			assert.False(t, got.Status.EnrollmentHooks.Outcome.ObservedAt.Before(started), "the adapter should record the server receive time")
			require.NotNil(t, got.Status.EnrollmentHooks.Snapshot, "the service-owned snapshot should be preserved")
		})
	}
}

func TestPatchDeviceStatusEnrollmentHookOutcomeBoundsLegacyMessage(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	message := strings.Repeat("é", domain.MaxEnrollmentHookOutcomeMessageLength+1)
	patch := patchEnrollmentHookStatus(enrollmentHooksConditionPath(t, st, orgId), domain.ConditionStatusTrue, domain.EnrollmentHooksReasonSucceeded, message)
	_, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, true)
	require.Equal(t, int32(http.StatusOK), status.Code, status.Message)

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	require.NotNil(t, got.Status.EnrollmentHooks)
	require.NotNil(t, got.Status.EnrollmentHooks.Outcome)
	require.NotNil(t, got.Status.EnrollmentHooks.Outcome.Message)
	assert.Equal(t, domain.MaxEnrollmentHookOutcomeMessageLength, utf8.RuneCountInString(*got.Status.EnrollmentHooks.Outcome.Message))

	var image any = "quay.io/example/os:next"
	osPatch := domain.PatchRequest{{Op: "replace", Path: "/status/os/image", Value: &image}}
	_, status = svc.PatchDeviceStatus(ctx, orgId, "foo", osPatch, true)
	require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
}

func TestPatchDeviceStatusEnrollmentHookSnapshotIsImmutable(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	var failurePolicy any = domain.FailurePolicyContinue
	patch := domain.PatchRequest{
		{Op: "replace", Path: "/status/enrollmentHooks/snapshot/failurePolicy", Value: &failurePolicy},
	}
	_, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, true)
	assert.Equal(t, int32(http.StatusBadRequest), status.Code)
	assert.Contains(t, status.Message, "status.enrollmentHooks.snapshot is immutable")
}

func TestPatchDeviceStatusEnrollmentHookOutcomeRejectsArbitraryModification(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC))
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	patch := patchEnrollmentHookStatus(enrollmentHooksConditionPath(t, st, orgId), domain.ConditionStatusTrue, domain.EnrollmentHooksReasonManualOverride, "forged")
	_, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, true)
	require.Equal(t, int32(http.StatusBadRequest), status.Code)
	require.Contains(t, status.Message, "EnrollmentHooks condition cannot be modified via status patch")

	got, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	found := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceEnrollmentHooks)
	require.NotNil(t, found)
	assert.Equal(t, domain.ConditionStatusFalse, found.Status)
	assert.Equal(t, domain.EnrollmentHooksReasonPending, found.Reason)
	require.NotNil(t, got.Status.EnrollmentHooks)
	assert.Nil(t, got.Status.EnrollmentHooks.Outcome, "a rejected patch should not record an outcome")
}

func TestPatchDeviceStatusKeepsStatusVersion(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgID := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgID, &condition, nil, 200)

	patch := domain.PatchRequest{{Op: domain.PatchOpRemove, Path: "/status/agentStatusVersion"}}
	_, status := svc.PatchDeviceStatus(ctx, orgID, "foo", patch, true)
	require.Equal(t, int32(http.StatusBadRequest), status.Code)
	stored, err := st.device.Get(ctx, orgID, "foo")
	require.NoError(t, err)
	assert.Equal(t, lo.ToPtr(int64(200)), stored.Status.AgentStatusVersion)
}

func TestPatchDeviceStatusRejectsReportSequence(t *testing.T) {
	tests := []struct {
		name string
		op   domain.PatchRequestOp
	}{
		{name: "When a patch adds reportSequence it should reject it", op: domain.PatchOpAdd},
		{name: "When a patch replaces reportSequence it should reject it", op: domain.PatchOpReplace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newStatusFixture(t, outstandingFirmwareStatus(t))
			var sequence int64 = 2
			patch := domain.PatchRequest{{Op: tt.op, Path: "/status/firmware/reportSequence", Value: &sequence}}

			_, status := f.svc.PatchDeviceStatus(context.Background(), f.orgId, "foo", patch, true)
			require.Equal(t, int32(http.StatusBadRequest), status.Code, status.Message)
			require.Contains(t, status.Message, "reportSequence")
		})
	}
}

func TestPreserveApplicationSummaryStash(t *testing.T) {
	t.Run("When the device status is nil it should not panic", func(t *testing.T) {
		device := &domain.Device{}
		restore := preserveApplicationSummaryStash(device, true)
		require.NotPanics(t, restore)
	})

	t.Run("When a stash existed it should restore it", func(t *testing.T) {
		stashed := &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusHealthy}
		device := &domain.Device{Status: &domain.DeviceStatus{
			LastReportedApplicationsSummary:        stashed,
			LastReportedApplicationsSummaryVersion: lo.ToPtr(int64(7)),
		}}
		restore := preserveApplicationSummaryStash(device, true)
		device.Status.LastReportedApplicationsSummary = &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusDegraded}
		device.Status.LastReportedApplicationsSummaryVersion = lo.ToPtr(int64(9))
		restore()
		assert.Equal(t, stashed, device.Status.LastReportedApplicationsSummary)
		assert.Equal(t, int64(7), lo.FromPtr(device.Status.LastReportedApplicationsSummaryVersion))
	})

	t.Run("When no stash existed it should keep a stash created during the write", func(t *testing.T) {
		device := &domain.Device{Status: &domain.DeviceStatus{}}
		restore := preserveApplicationSummaryStash(device, true)
		device.Status.LastReportedApplicationsSummary = &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusDegraded}
		restore()
		assert.Equal(t, domain.ApplicationsSummaryStatusDegraded, device.Status.LastReportedApplicationsSummary.Status)
		assert.Nil(t, device.Status.LastReportedApplicationsSummaryVersion)
	})

	t.Run("When preserve is false it should leave the stash untouched", func(t *testing.T) {
		device := &domain.Device{Status: &domain.DeviceStatus{
			LastReportedApplicationsSummary: &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusHealthy},
		}}
		restore := preserveApplicationSummaryStash(device, false)
		device.Status.LastReportedApplicationsSummary = nil
		restore()
		assert.Nil(t, device.Status.LastReportedApplicationsSummary)
	})
}
