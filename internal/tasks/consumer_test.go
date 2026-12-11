package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/metrics/worker"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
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

func TestDispatchTasksRetriesStaleOCISelection(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgID := uuid.New()
	const name = "revision-retry"
	event := createTestEventWithAnnotations(domain.DeviceKind, domain.EventReasonDeltaGenerationCompleted, name,
		map[string]string{domain.EventAnnotationDeltaGeneration: "5"})
	payload, err := json.Marshal(worker_client.EventWithOrgId{OrgId: orgID, Event: event})
	require.NoError(t, err)
	devices := deviceservice.NewMockService(ctrl)
	repos := repositoryservice.NewMockService(ctrl)
	device := &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), Generation: lo.ToPtr(int64(5))}, Spec: &domain.DeviceSpec{}}
	consumer := &MockConsumer{}
	consumer.On("Complete", mock.Anything, "attempt-1", payload,
		mock.MatchedBy(func(err error) bool { return errors.Is(err, flterrors.ErrOCIRepositoryRevisionConflict) })).Return(nil).Once()
	consumer.On("Complete", mock.Anything, "attempt-2", payload, nil).Return(nil).Once()
	logic := NewDeviceRenderLogic(logrus.New(), devices, repos, nil, nil, newTestKVStore(), &config.Config{})
	metrics := worker.NewWorkerCollector(t.Context(), logrus.New(), &config.Config{}, nil)
	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics)
	handler := TaskConsumer{DeviceRenderer: logic, EventSvc: eventservice.NewMockService(ctrl), WorkerMetrics: metrics}.dispatch()
	for _, tc := range []struct {
		entry    string
		revision int64
		result   domain.Status
	}{
		{"attempt-1", 0, domain.NewFailureStatus(409, "StaleOCIRepositoryRevision", "selection inputs changed")},
		{"attempt-2", 1, domain.StatusOK()},
	} {
		options := deviceservice.RenderedDeviceOptions{
			ExpectedGeneration: lo.ToPtr(int64(5)), ExpectedOwner: lo.ToPtr(""),
			ExpectedOCIRepositoryRevision: lo.ToPtr(tc.revision), OCIRepositoryAssociations: lo.ToPtr([]string(nil)),
		}
		gomock.InOrder(
			devices.EXPECT().GetDevice(gomock.Any(), orgID, name).Return(device, domain.StatusOK()),
			repos.EXPECT().GetOCIRepositoryRevision(gomock.Any(), orgID).Return(tc.revision, domain.StatusOK()),
			devices.EXPECT().ReplaceDeviceRepositoryRefsIfCurrent(gomock.Any(), orgID, name, int64(5), device.Spec).Return(common.RepositoryRefsReplaced, domain.StatusOK()),
			repos.EXPECT().GetOCIRepositoryRevision(gomock.Any(), orgID).Return(tc.revision, domain.StatusOK()),
			devices.EXPECT().UpdateRenderedDevice(gomock.Any(), orgID, name, gomock.Any(), gomock.Any(), "", gomock.Any(), "", gomock.Any(), false, gomock.Any(), options).Return(tc.result),
		)
		err := handler(t.Context(), payload, tc.entry, consumer, logrus.New())
		if deviceservice.IsOCIRepositoryRevisionConflict(tc.result) {
			require.ErrorIs(t, err, flterrors.ErrOCIRepositoryRevisionConflict)
		} else {
			require.NoError(t, err)
		}
	}
	consumer.AssertExpectations(t)
	require.NoError(t, promtest.GatherAndCompare(registry, strings.NewReader(`
# HELP flightctl_worker_messages_processed_total Total number of messages processed by final outcome
# TYPE flightctl_worker_messages_processed_total counter
flightctl_worker_messages_processed_total{status="queued_for_retry"} 1
flightctl_worker_messages_processed_total{status="success"} 1
`), "flightctl_worker_messages_processed_total"))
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
			mockFleetSvc.EXPECT().ReplaceFleetRepositoryRefsIfCurrent(gomock.Any(), orgID, fleetName, gomock.Any(), gomock.Any()).Return(common.RepositoryRefsReplaced, domain.StatusOK())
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
