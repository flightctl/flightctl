package fleet

import (
	"context"
	"reflect"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

// EmitFleetRolloutStartedEvent emits the FleetRolloutStarted event. Exported because
// internal/service/templateversion triggers a fleet rollout as part of deploying a template
// version and needs to emit this fleet-owned event without depending on a shared events hub
// for fleet-specific decisions.
func EmitFleetRolloutStartedEvent(ctx context.Context, eventsService events.Service, orgId uuid.UUID, templateVersionName string, fleet domain.ObjectReference, immediateRollout bool) {
	event := common.GetFleetRolloutStartedEvent(ctx, templateVersionName, fleet, immediateRollout, false)
	if event != nil {
		eventsService.CreateEvent(ctx, orgId, event)
	}
}

// EmitFleetUpdatedEvent handles all fleet-related event emission logic for a fleet
// create/update/delete.
func EmitFleetUpdatedEvent(ctx context.Context, eventsService events.Service, log logrus.FieldLogger, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	var (
		oldFleet, newFleet *domain.Fleet
		ok                 bool
		event              *domain.Event
	)
	if oldFleet, newFleet, ok = common.CastResources[domain.Fleet](oldResource, newResource); !ok {
		return
	}

	object := common.ResourceReference(domain.FleetKind, name, newResource, oldResource)
	if err != nil {
		status := common.StoreErrorToApiStatus(err, created, domain.FleetKind, &name)
		event = common.GetResourceCreatedOrUpdatedFailureEvent(ctx, created, object, status, nil)
	} else {
		// Compute ResourceUpdatedDetails at service level
		var updateDetails *domain.ResourceUpdatedDetails
		if !created && oldFleet != nil && newFleet != nil {
			updateDetails = common.ComputeResourceUpdatedDetails(oldFleet.Metadata, newFleet.Metadata)
			if updateDetails != nil && lo.Contains(updateDetails.UpdatedFields, domain.Spec) {
				// Replace the generic spec field with specific paths for template or
				// selector changes, unless delta generation enablement also changed.
				deltaGenerationEnabledChanged := fleetDeltaGenerationEnabled(oldFleet) != fleetDeltaGenerationEnabled(newFleet)
				removeSpec := false
				if !util.DeepEqualWithUnionHandling(reflect.ValueOf(oldFleet.Spec.Template), reflect.ValueOf(newFleet.Spec.Template)) {
					updateDetails.UpdatedFields = append(updateDetails.UpdatedFields, domain.SpecTemplate)
					removeSpec = true
				}
				if !reflect.DeepEqual(oldFleet.Spec.Selector, newFleet.Spec.Selector) {
					updateDetails.UpdatedFields = append(updateDetails.UpdatedFields, domain.SpecSelector)
					removeSpec = true
				}
				if removeSpec && !deltaGenerationEnabledChanged {
					updateDetails.UpdatedFields = lo.Filter(updateDetails.UpdatedFields, func(field domain.ResourceUpdatedDetailsUpdatedFields, _ int) bool {
						return field != domain.Spec
					})
				}
			}
		}
		event = common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, created, object, updateDetails, log, nil)
	}

	// Emit a created/updated event (if nil, no event is emitted)
	eventsService.CreateEvent(ctx, orgId, event)

	// Emit fleet validation events if applicable
	emitFleetValidEvents(ctx, eventsService, orgId, object, oldFleet, newFleet)

	// Guard against nil newFleet (e.g., in delete operations)
	if newFleet == nil {
		return
	}

	deployingTemplateVersion, exists := newFleet.GetAnnotation(domain.FleetAnnotationDeployingTemplateVersion)
	if !exists {
		return
	}

	// Emit fleet rollout events if applicable
	emitFleetRolloutNewEvent(ctx, eventsService, orgId, object, oldFleet, newFleet)
	emitFleetRolloutBatchCompletedEvent(ctx, eventsService, orgId, object, deployingTemplateVersion, oldFleet, newFleet)
	emitFleetRolloutCompletedEvent(ctx, eventsService, orgId, object, deployingTemplateVersion, oldFleet, newFleet)
	emitFleetRolloutFailedEvent(ctx, eventsService, orgId, object, deployingTemplateVersion, oldFleet, newFleet)
}

func fleetDeltaGenerationEnabled(fleet *domain.Fleet) bool {
	if fleet == nil || fleet.Spec.RolloutPolicy == nil {
		return true
	}
	deltaGeneration := fleet.Spec.RolloutPolicy.DeltaGeneration
	return deltaGeneration == nil || deltaGeneration.GenerateDelta == nil || *deltaGeneration.GenerateDelta
}

func emitFleetRolloutNewEvent(ctx context.Context, eventsService events.Service, orgId uuid.UUID, fleet domain.ObjectReference, oldFleet, newFleet *domain.Fleet) {
	if newFleet == nil {
		return
	}
	if !newFleet.IsRolloutNew(oldFleet) {
		return
	}
	eventsService.CreateEvent(ctx, orgId, common.GetFleetRolloutNewEvent(ctx, fleet))
}

func emitFleetRolloutBatchCompletedEvent(ctx context.Context, eventsService events.Service, orgId uuid.UUID, fleet domain.ObjectReference, deployingTemplateVersion string, oldFleet, newFleet *domain.Fleet) {
	if newFleet == nil {
		return
	}
	batchCompleted, report := newFleet.IsRolloutBatchCompleted(oldFleet)
	if !batchCompleted {
		return
	}
	eventsService.CreateEvent(ctx, orgId, common.GetFleetRolloutBatchCompletedEvent(ctx, fleet, deployingTemplateVersion, report))

	if report.BatchName == domain.FinalImplicitBatchName {
		eventsService.CreateEvent(ctx, orgId, common.GetFleetRolloutCompletedEvent(ctx, fleet, deployingTemplateVersion))
	}
}

func emitFleetValidEvents(ctx context.Context, eventsService events.Service, orgId uuid.UUID, fleet domain.ObjectReference, oldFleet, newFleet *domain.Fleet) {
	if newFleet == nil || newFleet.Status == nil {
		return
	}

	// Get old and new conditions
	var oldConditions []domain.Condition
	if oldFleet != nil && oldFleet.Status != nil {
		oldConditions = oldFleet.Status.Conditions
	}
	newConditions := newFleet.Status.Conditions

	oldCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeFleetValid)
	newCondition := domain.FindStatusCondition(newConditions, domain.ConditionTypeFleetValid)

	if newCondition == nil {
		return
	}

	// Check if the condition has changed
	if !common.HasConditionChanged(oldCondition, newCondition) {
		return
	}

	// Emit events based on the condition status
	if newCondition.Status == domain.ConditionStatusTrue {
		eventsService.CreateEvent(ctx, orgId, common.GetFleetSpecValidEvent(ctx, fleet))
	} else {
		// Fleet became invalid
		message := "Unknown"
		if newCondition.Message != "" {
			message = newCondition.Message
		}
		eventsService.CreateEvent(ctx, orgId, common.GetFleetSpecInvalidEvent(ctx, fleet, message))
	}
}

func emitFleetRolloutCompletedEvent(ctx context.Context, eventsService events.Service, orgId uuid.UUID, fleet domain.ObjectReference, deployingTemplateVersion string, oldFleet, newFleet *domain.Fleet) {
	if newFleet == nil || newFleet.Status == nil {
		return
	}
	newCondition := domain.FindStatusCondition(newFleet.Status.Conditions, domain.ConditionTypeFleetRolloutInProgress)
	if newCondition == nil || newCondition.Reason != domain.RolloutInactiveReason {
		return
	}
	var oldConditions []domain.Condition
	if oldFleet != nil && oldFleet.Status != nil {
		oldConditions = oldFleet.Status.Conditions
	}
	oldCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeFleetRolloutInProgress)
	if oldCondition != nil && oldCondition.Reason == domain.RolloutInactiveReason {
		return
	}

	eventsService.CreateEvent(ctx, orgId, common.GetFleetRolloutCompletedEvent(ctx, fleet, deployingTemplateVersion))
}

func emitFleetRolloutFailedEvent(ctx context.Context, eventsService events.Service, orgId uuid.UUID, fleet domain.ObjectReference, deployingTemplateVersion string, oldFleet, newFleet *domain.Fleet) {
	if newFleet == nil || newFleet.Status == nil {
		return
	}
	newCondition := domain.FindStatusCondition(newFleet.Status.Conditions, domain.ConditionTypeFleetRolloutInProgress)
	if newCondition == nil || newCondition.Reason != domain.RolloutSuspendedReason {
		return
	}
	var oldConditions []domain.Condition
	if oldFleet != nil && oldFleet.Status != nil {
		oldConditions = oldFleet.Status.Conditions
	}
	oldCondition := domain.FindStatusCondition(oldConditions, domain.ConditionTypeFleetRolloutInProgress)
	if oldCondition != nil && oldCondition.Reason == domain.RolloutSuspendedReason {
		return
	}

	eventsService.CreateEvent(ctx, orgId, common.GetFleetRolloutFailedEvent(ctx, fleet, deployingTemplateVersion, newCondition.Message))
}
