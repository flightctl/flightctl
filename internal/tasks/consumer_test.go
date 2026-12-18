package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/firmware"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
)

func createTestEventWithDetails(kind domain.ResourceKind, reason domain.EventReason, name string, details *domain.EventDetails) domain.Event {
	event := createTestEvent(kind, reason, name)
	event.Details = details
	return event
}

func createTestEventWithAnnotations(kind domain.ResourceKind, reason domain.EventReason, name string, annotations map[string]string) domain.Event {
	event := createTestEvent(kind, reason, name)
	event.Metadata = domain.ObjectMeta{
		Annotations: &annotations,
	}
	return event
}

func createTestEventWithDetailsAndAnnotations(kind domain.ResourceKind, reason domain.EventReason, name string, details *domain.EventDetails, annotations map[string]string) domain.Event {
	event := createTestEventWithDetails(kind, reason, name, details)
	event.Metadata = domain.ObjectMeta{
		Annotations: &annotations,
	}
	return event
}

func createResourceUpdatedDetails(t *testing.T, updatedFields ...domain.ResourceUpdatedDetailsUpdatedFields) *domain.EventDetails {
	details := domain.EventDetails{}
	err := details.FromResourceUpdatedDetails(domain.ResourceUpdatedDetails{
		UpdatedFields: updatedFields,
	})
	if err != nil {
		t.Fatalf("failed to create resource updated details: %v", err)
	}
	return &details
}

func createFleetRolloutStartedDetails(t *testing.T, strategy domain.FleetRolloutStartedDetailsRolloutStrategy) *domain.EventDetails {
	details := domain.EventDetails{}
	err := details.FromFleetRolloutStartedDetails(domain.FleetRolloutStartedDetails{
		RolloutStrategy: strategy,
	})
	if err != nil {
		t.Fatalf("failed to create fleet rollout started details: %v", err)
	}
	return &details
}

func TestShouldRolloutFleet(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "DeviceUpdatedWithOwnerAndLabels",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Owner, domain.Labels)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithOwnerOnly",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Owner)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithLabelsOnly",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Labels)),
			expected: true,
		},
		{
			name:     "When firmware status changes it should trigger fleet rollout",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.UpdatedFieldStatusFirmware)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithOtherFields",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: false,
		},
		{
			name:     "DeviceUpdatedNoDetails",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1"),
			expected: false,
		},
		{
			name:     "FleetRolloutBatchDispatched",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonFleetRolloutBatchDispatched, "fleet1"),
			expected: true,
		},
		{
			name:     "DeviceCreated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceCreated, "device1"),
			expected: true,
		},
		{
			name:     "FleetRolloutStartedImmediate",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonFleetRolloutStarted, "fleet1", createFleetRolloutStartedDetails(t, domain.None)),
			expected: true,
		},
		{
			name:     "FleetRolloutStartedNotImmediate",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonFleetRolloutStarted, "fleet1", createFleetRolloutStartedDetails(t, "Batched")),
			expected: false,
		},
		{
			name:     "FleetRolloutStartedNoDetails",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonFleetRolloutStarted, "fleet1"),
			expected: false,
		},
		{
			name:     "FleetUpdated",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1"),
			expected: false,
		},
		{
			name:     "RepositoryUpdated",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1"),
			expected: false,
		},
		{
			name:     "PrepareDeltas",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonPrepareDeltas, "fleet1"),
			expected: false,
		},
		{
			name:     "DeltaGenerationCompleted",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDeltaGenerationCompleted, "device1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := shouldRolloutFleet(context.Background(), tt.event, log)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestShouldReconcileDeviceOwnership(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "FleetUpdatedWithSelector",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1", createResourceUpdatedDetails(t, domain.SpecSelector)),
			expected: true,
		},
		{
			name:     "FleetUpdatedWithOtherFields",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1", createResourceUpdatedDetails(t, domain.SpecTemplate)),
			expected: false,
		},
		{
			name:     "FleetUpdatedNoDetails",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1"),
			expected: false,
		},
		{
			name:     "FleetCreated",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceCreated, "fleet1"),
			expected: true,
		},
		{
			name:     "FleetDeleted",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceDeleted, "fleet1"),
			expected: true,
		},
		{
			name:     "DeviceCreated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceCreated, "device1"),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithLabels",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Labels)),
			expected: true,
		},
		{
			name: "DeviceUpdatedWithEnrollmentHooksGateCleared",
			event: createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1",
				createResourceUpdatedDetails(t, domain.UpdatedFieldEnrollmentHooksCondition)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithOtherFields",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: false,
		},
		{
			name:     "RepositoryUpdated",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := shouldReconcileDeviceOwnership(context.Background(), tt.event, log)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestShouldReconcileDeviceLabels(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "When a device is created it should reconcile labels",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceCreated, "device1"),
			expected: true,
		},
		{
			name:     "When a device status changes it should reconcile labels",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDeviceLabelReconciliationRequested, "device1"),
			expected: true,
		},
		{
			name:     "When another resource requests device label reconciliation it should skip it",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonDeviceLabelReconciliationRequested, "fleet1"),
			expected: false,
		},
		{
			name:     "When a device update has no details it should skip status reconciliation",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1"),
			expected: false,
		},
		{
			name:     "When a device update carries details it should not trigger status reconciliation",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Labels)),
			expected: false,
		},
		{
			name:     "When another resource is created it should not reconcile device labels",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceCreated, "fleet1"),
			expected: false,
		},
		{
			name:     "When a device is deleted it should not reconcile labels",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceDeleted, "device1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, shouldReconcileDeviceLabels(context.Background(), tt.event))
		})
	}
}

func TestShouldValidateFleet(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "FleetUpdatedWithTemplate",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1", createResourceUpdatedDetails(t, domain.SpecTemplate)),
			expected: true,
		},
		{
			name:     "FleetUpdatedWithGenericSpec",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "FleetUpdatedWithOtherFields",
			event:    createTestEventWithDetails(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1", createResourceUpdatedDetails(t, domain.SpecSelector)),
			expected: false,
		},
		{
			name:     "FleetUpdatedNoDetails",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1"),
			expected: false,
		},
		{
			name:     "FleetCreated",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceCreated, "fleet1"),
			expected: true,
		},
		{
			name:     "ReferencedRepositoryUpdated",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonReferencedRepositoryUpdated, "fleet1"),
			expected: true,
		},
		{
			name:     "DependencyChangeDetectedOnFleet",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonDependencyChangeDetected, "fleet1"),
			expected: true,
		},
		{
			name:     "DependencyChangeDetectedOnDevice",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDependencyChangeDetected, "device1"),
			expected: false,
		},
		{
			name:     "DeviceUpdated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1"),
			expected: false,
		},
		{
			name:     "RepositoryUpdated",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := shouldValidateFleet(context.Background(), tt.event, log)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestShouldRenderDevice(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "ReferencedRepositoryUpdated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonReferencedRepositoryUpdated, "device1"),
			expected: true,
		},
		{
			name:     "DeviceCreated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1"),
			expected: false,
		},
		{
			name:     "FleetRolloutDeviceSelected",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonFleetRolloutDeviceSelected, "device1"),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithSpecNoDelayAnnotation",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithSpecDelayAnnotationTrue",
			event:    createTestEventWithAnnotations(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", map[string]string{domain.EventAnnotationDelayDeviceRender: "true"}),
			expected: false,
		},
		{
			name:     "DeviceUpdatedWithSpecDelayAnnotationFalse",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithSpecDelayAnnotationOther",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithSpecNoAnnotations",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "DeviceUpdatedWithoutSpec",
			event:    createTestEventWithDetails(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Labels)),
			expected: false,
		},
		{
			name:     "When spec and firmware status change it should honor render delay",
			event:    createTestEventWithDetailsAndAnnotations(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1", createResourceUpdatedDetails(t, domain.Spec, domain.UpdatedFieldStatusFirmware), map[string]string{domain.EventAnnotationDelayDeviceRender: "true"}),
			expected: false,
		},
		{
			name: "When only firmware status changes it should render despite spec delay",
			event: createTestEventWithDetailsAndAnnotations(
				domain.DeviceKind,
				domain.EventReasonResourceUpdated,
				"device1",
				createResourceUpdatedDetails(t, domain.UpdatedFieldStatusFirmware),
				map[string]string{domain.EventAnnotationDelayDeviceRender: "true"},
			),
			expected: true,
		},
		{
			name:     "FleetEvent",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1"),
			expected: false,
		},
		{
			name:     "RepositoryEvent",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1"),
			expected: false,
		},
		{
			name:     "DeviceDecommissioned",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDeviceDecommissioned, "device1"),
			expected: true,
		},
		{
			name:     "DependencyChangeDetectedOnDevice",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDependencyChangeDetected, "device1"),
			expected: true,
		},
		{
			name:     "DependencyChangeDetectedOnFleet",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonDependencyChangeDetected, "fleet1"),
			expected: false,
		},
		{
			name:     "PrepareDeltas",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonPrepareDeltas, "device1"),
			expected: false,
		},
		{
			name:     "DeltaGenerationCompleted",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonDeltaGenerationCompleted, "device1"),
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := shouldRenderDevice(context.Background(), tt.event, log)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestShouldUpdateRepositoryReferers(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "RepositoryUpdatedWithSpec",
			event:    createTestEventWithDetails(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1", createResourceUpdatedDetails(t, domain.Spec)),
			expected: true,
		},
		{
			name:     "RepositoryUpdatedWithOtherFields",
			event:    createTestEventWithDetails(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1", createResourceUpdatedDetails(t, domain.Labels)),
			expected: false,
		},
		{
			name:     "RepositoryUpdatedNoDetails",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceUpdated, "repo1"),
			expected: false,
		},
		{
			name:     "RepositoryCreated",
			event:    createTestEvent(domain.RepositoryKind, domain.EventReasonResourceCreated, "repo1"),
			expected: true,
		},
		{
			name:     "FleetUpdated",
			event:    createTestEvent(domain.FleetKind, domain.EventReasonResourceUpdated, "fleet1"),
			expected: false,
		},
		{
			name:     "DeviceUpdated",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := shouldUpdateRepositoryReferers(context.Background(), tt.event, log)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHasUpdatedFields(t *testing.T) {
	tests := []struct {
		name        string
		details     *domain.EventDetails
		fields      []domain.ResourceUpdatedDetailsUpdatedFields
		expected    bool
		description string
	}{
		{
			name:        "HasMatchingField",
			details:     createResourceUpdatedDetails(t, domain.Spec, domain.Labels),
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels},
			expected:    true,
			description: "Should return true when details contain a matching field",
		},
		{
			name:        "HasMultipleMatchingFields",
			details:     createResourceUpdatedDetails(t, domain.Spec, domain.Labels, domain.Owner),
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels, domain.Owner},
			expected:    true,
			description: "Should return true when details contain multiple matching fields",
		},
		{
			name:        "NoMatchingFields",
			details:     createResourceUpdatedDetails(t, domain.Spec, domain.Labels),
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{domain.Owner},
			expected:    false,
			description: "Should return false when details contain no matching fields",
		},
		{
			name:        "NilDetails",
			details:     nil,
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels},
			expected:    false,
			description: "Should return false when details is nil",
		},
		{
			name:        "EmptyFields",
			details:     createResourceUpdatedDetails(t, domain.Spec),
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{},
			expected:    false,
			description: "Should return false when no fields are specified",
		},
		{
			name:        "EmptyUpdatedFields",
			details:     createResourceUpdatedDetails(t),
			fields:      []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec},
			expected:    false,
			description: "Should return false when details have no updated fields",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := logrus.New()
			result := hasUpdatedFields(tt.details, log, tt.fields...)
			assert.Equal(t, tt.expected, result, tt.description)
		})
	}
}

// MockConsumer implements queues.QueueConsumer for testing
type MockConsumer struct {
	mock.Mock
}

// Compile-time check that MockConsumer satisfies queues.QueueConsumer
var _ queues.QueueConsumer = (*MockConsumer)(nil)

func (m *MockConsumer) Consume(ctx context.Context, handler queues.ConsumeHandler) error {
	args := m.Called(ctx, handler)
	return args.Error(0)
}

func (m *MockConsumer) Complete(ctx context.Context, entryID string, body []byte, processingErr error) error {
	args := m.Called(ctx, entryID, body, processingErr)
	return args.Error(0)
}

func (m *MockConsumer) Close() {
	m.Called()
}

func TestDispatchTasks_EnrollmentHookNotifyUsesWorkerContext(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	orgId := uuid.New()
	erName := "test-device"
	log := logrus.New()
	mockConsumer := &MockConsumer{}
	mockDeviceSvc := deviceservice.NewMockService(ctrl)

	eventWithOrgId := worker_client.EventWithOrgId{
		OrgId: orgId,
		Event: domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.EnrollmentRequestKind,
				Name: erName,
			},
			Reason: domain.EventReasonEnrollmentRequestApproved,
		},
	}
	payload, err := json.Marshal(eventWithOrgId)
	require.NoError(t, err)

	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.MatchedBy(func(e error) bool { return e == nil })).Return(nil)

	// Device with no enrollment-hooks snapshot: notify returns after GetDevice.
	// Assert the context deadline is the notify budget (~10m), not the 10s event timeout.
	mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, erName).
		DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ string) (*domain.Device, domain.Status) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "notify context should have a deadline")
			remaining := time.Until(deadline)
			assert.Greater(t, remaining, EventProcessingTimeout,
				"deadline remaining %v looks like the per-event timeout; dispatch should pass workerCtx", remaining)
			assert.InDelta(t, EnrollmentHookNotifyProcessingTimeout.Seconds(), remaining.Seconds(), 5.0,
				"deadline remaining should be ~%v (notify processing timeout)", EnrollmentHookNotifyProcessingTimeout)
			return &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(erName)},
				Status:   &domain.DeviceStatus{},
			}, domain.StatusOK()
		})

	handler := TaskConsumer{DeviceSvc: mockDeviceSvc}.dispatch()
	err = handler(context.Background(), payload, "entry-123", mockConsumer, log)
	require.NoError(t, err)
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_WithNilMetrics(t *testing.T) {
	ctx := context.Background()
	log := logrus.New()

	mockConsumer := &MockConsumer{}

	// Create a simple valid payload that won't trigger any task processing
	orgId := uuid.New()
	eventWithOrgId := worker_client.EventWithOrgId{
		OrgId: orgId,
		Event: domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: string(domain.RepositoryKind), // Repository events with this reason won't trigger tasks
				Name: "test-repo",
			},
			Reason: domain.EventReasonResourceDeleted, // This combination won't trigger any tasks
		},
	}
	payload, err := json.Marshal(eventWithOrgId)
	require.NoError(t, err)

	// Mock consumer complete (processingErr must be nil)
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.MatchedBy(func(e error) bool { return e == nil })).Return(nil)

	// Create dispatcher with nil metrics
	handler := TaskConsumer{}.dispatch()

	// Execute handler
	err = handler(ctx, payload, "entry-123", mockConsumer, log)

	// Should not fail with nil metrics
	assert.NoError(t, err)
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_WithNilMetrics_SuccessfulProcessing(t *testing.T) {
	ctx := context.Background()
	log := logrus.New()

	mockConsumer := &MockConsumer{}

	// Create a simple valid payload that won't trigger any task processing
	orgId := uuid.New()
	eventWithOrgId := worker_client.EventWithOrgId{
		OrgId: orgId,
		Event: domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: string(domain.FleetKind), // Using FleetKind with ResourceUpdated won't trigger tasks
				Name: "test-fleet",
			},
			Reason: domain.EventReasonResourceUpdated,
		},
	}
	payload, err := json.Marshal(eventWithOrgId)
	require.NoError(t, err)

	// Mock consumer complete (processingErr must be nil)
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.MatchedBy(func(e error) bool { return e == nil })).Return(nil)

	// Create dispatcher with nil metrics
	handler := TaskConsumer{}.dispatch()

	// Execute handler
	err = handler(ctx, payload, "entry-123", mockConsumer, log)

	// Should complete successfully
	assert.NoError(t, err)
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_FleetValidationAcknowledgesInvalidConfigAndRetriesOperationalErrors(t *testing.T) {
	tests := []struct {
		name             string
		repositoryStatus domain.Status
		lookupRepository bool
		wantQueueRetry   bool
	}{
		{
			name: "When Fleet configuration is invalid it should acknowledge the event",
		},
		{
			name:             "When referenced repository is missing it should acknowledge the event",
			repositoryStatus: domain.StatusResourceNotFound(domain.RepositoryKind, "repo-1"),
			lookupRepository: true,
		},
		{
			name:             "When repository lookup fails it should retry the event",
			repositoryStatus: domain.StatusInternalServerError("repository store unavailable"),
			lookupRepository: true,
			wantQueueRetry:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleetName := "test-fleet"
			fleet := createTestFleet(fleetName, nil)
			configs := []domain.ConfigProviderSpec{{}}
			if tt.lookupRepository {
				configs = []domain.ConfigProviderSpec{makeGitConfigItem(t, "repo-config", "repo-1", "main")}
			}
			fleet.Spec.Template.Spec.Config = &configs
			orgID := uuid.New()

			mockFleetSvc := fleetservice.NewMockService(ctrl)
			mockRepositorySvc := repositoryservice.NewMockService(ctrl)
			mockEventSvc := eventservice.NewMockService(ctrl)
			mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgID, fleetName, gomock.Any()).Return(fleet, domain.StatusOK())
			mockFleetSvc.EXPECT().ReplaceFleetRepositoryRefsIfCurrent(gomock.Any(), orgID, fleetName, gomock.Any(), gomock.Any()).Return(firmware.RepositoryRefsReplaced, domain.StatusOK())
			mockFleetSvc.EXPECT().UpdateFleetConditions(gomock.Any(), orgID, fleetName, gomock.Any()).Return(domain.StatusOK())
			if tt.lookupRepository {
				mockRepositorySvc.EXPECT().GetRepository(gomock.Any(), orgID, "repo-1").Return(nil, tt.repositoryStatus)
			}
			if tt.wantQueueRetry {
				mockEventSvc.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any())
			}

			eventWithOrgID := worker_client.EventWithOrgId{
				OrgId: orgID,
				Event: createTestEvent(domain.FleetKind, domain.EventReasonDependencyChangeDetected, fleetName),
			}
			payload, err := json.Marshal(eventWithOrgID)
			require.NoError(t, err)

			mockConsumer := &MockConsumer{}
			var queueErr error
			mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.Anything).
				Run(func(args mock.Arguments) {
					queueErr, _ = args.Get(3).(error)
				}).Return(nil).Once()

			handler := TaskConsumer{
				FleetSvc:      mockFleetSvc,
				RepositorySvc: mockRepositorySvc,
				EventSvc:      mockEventSvc,
			}.dispatch()
			err = handler(context.Background(), payload, "entry-123", mockConsumer, logrus.New())

			if tt.wantQueueRetry {
				require.Error(t, err)
				require.Error(t, queueErr)
				assert.ErrorContains(t, err, "repository store unavailable")
			} else {
				require.NoError(t, err)
				assert.NoError(t, queueErr)
			}
			mockConsumer.AssertExpectations(t)
		})
	}
}

func TestDispatchTasks_DeviceLabelReconciliationRetriesConfigurationFailures(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	eventWithOrgID := worker_client.EventWithOrgId{
		OrgId: orgID,
		Event: createTestEvent(domain.DeviceKind, domain.EventReasonDeviceLabelReconciliationRequested, "device1"),
	}
	payload, err := json.Marshal(eventWithOrgID)
	require.NoError(t, err)

	mockEventSvc := eventservice.NewMockService(ctrl)
	mockEventSvc.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any()).Times(1)
	mockConsumer := &MockConsumer{}
	var queueErr error
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.Anything).
		Run(func(args mock.Arguments) {
			queueErr, _ = args.Get(3).(error)
		}).Return(nil).Once()

	handler := TaskConsumer{EventSvc: mockEventSvc}.dispatch()
	err = handler(context.Background(), payload, "entry-123", mockConsumer, logrus.New())
	require.ErrorContains(t, err, "device label reconciliation is not configured")
	require.ErrorContains(t, queueErr, "device label reconciliation is not configured")
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_DeviceLabelReconciliationCompletesAfterReconcilerReturns(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	service := labelsyncmappingservice.NewMockService(ctrl)
	outcomes := []labelsyncmappingservice.MappingOutcome{{MappingID: uuid.New()}}
	postWriteChecksComplete := false
	service.EXPECT().ReconcileDeviceLabels(gomock.Any(), orgID, "device1").DoAndReturn(
		func(context.Context, uuid.UUID, string) (labelsyncmappingservice.ReconciliationResult, error) {
			postWriteChecksComplete = true
			return labelsyncmappingservice.ReconciliationResult{MappingOutcomes: outcomes}, nil
		},
	)
	eventWithOrgID := worker_client.EventWithOrgId{
		OrgId: orgID,
		Event: createTestEvent(domain.DeviceKind, domain.EventReasonDeviceLabelReconciliationRequested, "device1"),
	}
	payload, err := json.Marshal(eventWithOrgID)
	require.NoError(t, err)
	mockConsumer := &MockConsumer{}
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, nil).Run(func(mock.Arguments) {
		require.True(t, postWriteChecksComplete, "event completed before the label reconciliation post-write checks returned")
	}).Return(nil).Once()

	handler := TaskConsumer{LabelSyncMappingSvc: service}.dispatch()
	err = handler(context.Background(), payload, "entry-123", mockConsumer, logrus.New())
	require.NoError(t, err)
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_DeviceLabelReconciliationRetriesReconciliationErrors(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	mappingID := uuid.New()
	mappingErr := errors.New("mapping evaluation failed")
	reconcileErr := errors.New("reconciliation conflict")
	outcomes := []labelsyncmappingservice.MappingOutcome{{MappingID: mappingID, Err: mappingErr}}
	service := labelsyncmappingservice.NewMockService(ctrl)
	service.EXPECT().ReconcileDeviceLabels(gomock.Any(), orgID, "device1").Return(
		labelsyncmappingservice.ReconciliationResult{MappingOutcomes: outcomes}, reconcileErr,
	)

	eventWithOrgID := worker_client.EventWithOrgId{
		OrgId: orgID,
		Event: createTestEvent(domain.DeviceKind, domain.EventReasonDeviceLabelReconciliationRequested, "device1"),
	}
	payload, err := json.Marshal(eventWithOrgID)
	require.NoError(t, err)
	mockEventSvc := eventservice.NewMockService(ctrl)
	mockEventSvc.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any()).Times(1)
	mockConsumer := &MockConsumer{}
	var queueErr error
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.Anything).
		Run(func(args mock.Arguments) {
			queueErr, _ = args.Get(3).(error)
		}).Return(nil).Once()

	handler := TaskConsumer{EventSvc: mockEventSvc, LabelSyncMappingSvc: service}.dispatch()
	err = handler(context.Background(), payload, "entry-123", mockConsumer, logrus.New())
	require.ErrorContains(t, err, "reconciliation conflict")
	require.ErrorContains(t, queueErr, "reconciliation conflict")
	mockConsumer.AssertExpectations(t)
}

func TestDispatchTasks_DeviceLabelOwnershipFailureSkipsRollout(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	event := createTestEventWithDetails(
		domain.DeviceKind,
		domain.EventReasonResourceUpdated,
		"device1",
		createResourceUpdatedDetails(t, domain.Labels),
	)
	eventWithOrgID := worker_client.EventWithOrgId{OrgId: orgID, Event: event}
	payload, err := json.Marshal(eventWithOrgID)
	require.NoError(t, err)

	deviceSvc := deviceservice.NewMockService(ctrl)
	deviceSvc.EXPECT().GetDevice(gomock.Any(), orgID, "device1").
		Return(nil, domain.StatusInternalServerError("selector store unavailable")).Times(1)
	fleetSvc := fleetservice.NewMockService(ctrl)
	eventSvc := eventservice.NewMockService(ctrl)
	eventSvc.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any()).Times(1)

	mockConsumer := &MockConsumer{}
	var completedErr error
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, mock.Anything).
		Run(func(args mock.Arguments) {
			completedErr, _ = args.Get(3).(error)
		}).Return(nil).Once()

	handler := TaskConsumer{
		DeviceSvc: deviceSvc,
		FleetSvc:  fleetSvc,
		EventSvc:  eventSvc,
	}.dispatch()
	err = handler(context.Background(), payload, "entry-123", mockConsumer, logrus.New())
	require.ErrorContains(t, err, "fleetSelectorMatching")
	require.ErrorContains(t, err, "selector store unavailable")
	require.ErrorContains(t, completedErr, "selector store unavailable")
	mockConsumer.AssertExpectations(t)
}

func TestDispatchOrganizationCreated(t *testing.T) {
	orgID := uuid.New()
	event := func(id, kind, name string, reason domain.EventReason) string {
		return fmt.Sprintf(`{"orgId":%q,"event":{"involvedObject":{"kind":%q,"name":%q},"reason":%q}}`, id, kind, name, reason)
	}
	valid := event(orgID.String(), domain.OrganizationKind, orgID.String(), domain.EventReasonResourceCreated)
	writeErr := errors.New("sensitive storage detail")
	readErr := errors.New("sensitive source detail")
	ackErr := errors.New("ack unavailable")
	quayAuth := seedTestAuth("other")
	redHatAuth := seedTestAuth("redhat")
	secret := &corev1.Secret{Data: map[string][]byte{"auth": fmt.Appendf(nil,
		`{"auths":{"quay.io":{"username":%q,"password":%q},"registry.redhat.io":{"username":%q,"password":%q}}}`,
		quayAuth.Username, quayAuth.Password, redHatAuth.Username, redHatAuth.Password,
	)}}
	for _, tc := range []struct {
		name     string
		body     string
		reads    int
		disabled bool
		readErr  error
		writeErr error
		ackErr   error
	}{
		{name: "When inserted it should read once and seed each registry", body: valid, reads: 1},
		{name: "When replayed it should reread the source and use the create-only operation again", body: valid, reads: 2},
		{name: "When the source fails it should acknowledge without retry", body: valid, reads: 1, readErr: readErr},
		{name: "When one write fails it should still seed the other registry and acknowledge without retry", body: valid, reads: 1, writeErr: writeErr},
		{name: "When acknowledgement fails it should return the acknowledgement error", body: valid, reads: 1, ackErr: ackErr},
		{name: "When disabled it should acknowledge without reading or writing", body: valid, disabled: true},
		{name: "When the UUID is missing it should acknowledge without seeding", body: `{"event":{"involvedObject":{"kind":"Organization"},"reason":"ResourceCreated"}}`},
		{name: "When the UUID is invalid it should acknowledge without seeding", body: event("sensitive storage detail", domain.OrganizationKind, orgID.String(), domain.EventReasonResourceCreated)},
		{name: "When the UUID is nil it should acknowledge without seeding", body: event(uuid.Nil.String(), domain.OrganizationKind, uuid.Nil.String(), domain.EventReasonResourceCreated)},
		{name: "When the organization and resource identities differ it should acknowledge without seeding", body: event(orgID.String(), domain.OrganizationKind, uuid.NewString(), domain.EventReasonResourceCreated)},
		{name: "When another kind is created it should not seed even when the IDs match", body: event(orgID.String(), "UnknownKind", orgID.String(), domain.EventReasonResourceCreated)},
		{name: "When an organization is updated it should not seed", body: event(orgID.String(), domain.OrganizationKind, orgID.String(), domain.EventReasonResourceUpdated)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			repos := repositoryservice.NewMockService(ctrl)
			consumer := queues.NewMockQueueConsumer(ctrl)
			log, hook := logtest.NewNullLogger()
			k8s := k8sclient.NewMockK8SClient(ctrl)
			cfg := &config.Config{RegistryCredentials: &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{
				Enabled: !tc.disabled, Registries: []string{"quay.io", "registry.redhat.io"},
				Source: config.RegistrySeedSource{SecretRef: &config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: "auth"}},
			}}}
			handler := TaskConsumer{RepositorySvc: repos, Cfg: cfg, K8sClient: k8s}.dispatch()
			payload := []byte(tc.body)
			for range max(tc.reads, 1) {
				var calls []any
				if tc.reads > 0 {
					calls = append(calls, k8s.EXPECT().GetSecret(gomock.Any(), "install", "pull-secret").Return(secret, tc.readErr))
					if tc.readErr == nil {
						calls = append(calls,
							repos.EXPECT().CreateInstallationRegistrySeed(gomock.Any(), orgID, "quay.io", quayAuth).Return(tc.writeErr),
							repos.EXPECT().CreateInstallationRegistrySeed(gomock.Any(), orgID, "registry.redhat.io", redHatAuth).Return(nil),
						)
					}
				}
				gomock.InOrder(append(calls, consumer.EXPECT().Complete(gomock.Any(), "entry-org", payload, nil).Return(tc.ackErr))...)
				require.ErrorIs(t, handler(t.Context(), payload, "entry-org", consumer, log), tc.ackErr)
			}
			if tc.writeErr != nil {
				require.NotNil(t, hook.LastEntry())
				require.Equal(t, logrus.Fields{"orgId": orgID, "registry": "quay.io"}, hook.LastEntry().Data)
			}
			for _, entry := range hook.AllEntries() {
				line, err := entry.String()
				require.NoError(t, err)
				require.NotContains(t, line, writeErr.Error())
				require.NotContains(t, line, readErr.Error())
				require.NotContains(t, line, quayAuth.Password)
			}
		})
	}
}

func seedTestAuth(password string) domain.DockerAuth {
	return domain.DockerAuth{AuthType: domain.OciAuthTypeDocker, Username: "seed-user", Password: password + "-seed-secret"}
}

func TestDispatchTasks_WithNilMetrics_InvalidPayload(t *testing.T) {
	ctx := context.Background()
	log := logrus.New()

	mockConsumer := &MockConsumer{}

	// Invalid JSON payload
	payload := []byte("invalid json")

	// Mock consumer complete - should complete successfully (no error) for parsing failures
	mockConsumer.On("Complete", mock.Anything, "entry-123", payload, nil).Return(nil)

	// Create dispatcher with nil metrics
	handler := TaskConsumer{}.dispatch()

	// Execute handler
	err := handler(ctx, payload, "entry-123", mockConsumer, log)

	// Should return no error (parsing errors are not retryable)
	assert.NoError(t, err)
	mockConsumer.AssertExpectations(t)
}

func TestShouldEnrollmentHookNotify(t *testing.T) {
	tests := []struct {
		name     string
		event    domain.Event
		expected bool
	}{
		{
			name:     "When EnrollmentRequestApproved it should return true",
			event:    createTestEvent(domain.EnrollmentRequestKind, domain.EventReasonEnrollmentRequestApproved, "device1"),
			expected: true,
		},
		{
			name:     "When ResourceCreated on device it should return false",
			event:    createTestEvent(domain.DeviceKind, domain.EventReasonResourceCreated, "device1"),
			expected: false,
		},
		{
			name:     "When ResourceUpdated on enrollment request it should return false",
			event:    createTestEvent(domain.EnrollmentRequestKind, domain.EventReasonResourceUpdated, "er1"),
			expected: false,
		},
		{
			name:     "When EnrollmentRequestApprovalFailed it should return false",
			event:    createTestEvent(domain.EnrollmentRequestKind, domain.EventReasonEnrollmentRequestApprovalFailed, "device1"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldEnrollmentHookNotify(tt.event)
			assert.Equal(t, tt.expected, result)
		})
	}
}
