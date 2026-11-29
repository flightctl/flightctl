package disruption_budget

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

const (
	DisruptionBudgetReconcilationInterval = 30 * time.Second
	maxItemsToRender                      = 1000
	DisruptionBudgetTaskName              = "rollout-device-selection"
)

type Reconciler interface {
	Reconcile(ctx context.Context, orgID uuid.UUID)
}

type reconciler struct {
	deviceSvc deviceservice.Service
	fleetSvc  fleetservice.Service
	eventSvc  eventservice.Service
	log       logrus.FieldLogger
}

type groupCounts struct {
	totalCount         int64
	connectedCount     int64
	busyConnectedCount int64
	key                map[string]any
}

func NewReconciler(deviceSvc deviceservice.Service, fleetSvc fleetservice.Service, eventSvc eventservice.Service, log logrus.FieldLogger) Reconciler {
	return &reconciler{
		deviceSvc: deviceSvc,
		fleetSvc:  fleetSvc,
		eventSvc:  eventSvc,
		log:       log,
	}
}

func intValue(m map[string]any, key string) (int64, error) {
	v, exists := util.GetFromMap(m, key)
	if !exists {
		return 0, fmt.Errorf("key %s doesn't exists in map", key)
	}
	intVal, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("value %v has type %T, not int64", v, v)
	}
	return intVal, nil
}

func collectDeviceBudgetCounts(counts []map[string]any, groupBy []string) ([]*groupCounts, error) {
	var ret []*groupCounts
	for _, m := range counts {
		totalCount, err := intValue(m, "total")
		if err != nil {
			return nil, err
		}
		connectedCount, err := intValue(m, "connected")
		if err != nil {
			return nil, err
		}
		busyConnectedCount, err := intValue(m, "busy_connected")
		if err != nil {
			return nil, err
		}
		ret = append(ret, &groupCounts{
			totalCount:         totalCount,
			connectedCount:     connectedCount,
			busyConnectedCount: busyConnectedCount,
			key:                lo.SliceToMap(groupBy, func(k string) (string, any) { return k, m[k] }),
		})
	}
	return ret, nil
}

func (r *reconciler) getFleetCounts(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) ([]*groupCounts, error) {
	groupBy := lo.FromPtr(fleet.Spec.RolloutPolicy.DisruptionBudget.GroupBy)

	listParams := domain.ListDevicesParams{
		FieldSelector: lo.ToPtr(fmt.Sprintf("metadata.owner=%s", util.ResourceOwner(domain.FleetKind, lo.FromPtr(fleet.Metadata.Name)))),
	}
	counts, status := r.deviceSvc.CountDevicesByLabels(ctx, orgId, listParams, nil, groupBy)
	if status.Code != http.StatusOK {
		return nil, common.ApiStatusToErr(status)
	}
	return collectDeviceBudgetCounts(counts, groupBy)
}

func (r *reconciler) reconcileSelectionDevices(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet, key map[string]any, numToRender int) error {
	annotations := lo.FromPtr(fleet.Metadata.Annotations)
	if annotations == nil {
		return fmt.Errorf("annotations don't exist")
	}
	templateVersionName, exists := annotations[domain.FleetAnnotationTemplateVersion]
	if !exists {
		return fmt.Errorf("template version doesn't exist")
	}

	// The query should get only devices that are ready for rendering
	// but have not been rendered yet.  It means that the annotation 'device-controller/templateVersion'
	// is equal to the expected template version but the annotation 'device-controller/renderedTemplateVersion'
	// should not equal to the template version.
	annotationSelector := selector.NewAnnotationSelectorOrDie(strings.Join([]string{
		domain.MatchExpression{
			Key:      domain.DeviceAnnotationTemplateVersion,
			Operator: domain.In,
			Values:   lo.ToPtr([]string{templateVersionName}),
		}.String(),
		domain.MatchExpression{
			Key:      domain.DeviceAnnotationRenderedTemplateVersion,
			Operator: domain.NotIn,
			Values:   lo.ToPtr([]string{templateVersionName}),
		}.String(),
	}, ","))
	listParams := domain.ListDevicesParams{
		FieldSelector: lo.ToPtr(fmt.Sprintf("metadata.owner=%s", util.ResourceOwner(domain.FleetKind, lo.FromPtr(fleet.Metadata.Name)))),
	}
	if len(key) > 0 {
		// The list of labels is converted to MatchExpressions.  In case that the label does not exist
		// (nil value), then the query requests explicitly that the label should not exist.
		var labelSelectorParts []string
		for k, v := range key {
			switch val := v.(type) {
			case nil:
				labelSelectorParts = append(labelSelectorParts, domain.MatchExpression{
					Key:      k,
					Operator: domain.DoesNotExist,
				}.String())
			case string:
				labelSelectorParts = append(labelSelectorParts, domain.MatchExpression{
					Key:      k,
					Operator: domain.In,
					Values:   lo.ToPtr([]string{val}),
				}.String())
			default:
				return fmt.Errorf("unexpected type %T for label %s", v, k)
			}
		}
		listParams.LabelSelector = lo.ToPtr(strings.Join(labelSelectorParts, ","))
	}
	remaining := lo.Ternary(numToRender > 0, numToRender, math.MaxInt)
	for {
		listParams.Limit = lo.ToPtr(int32(math.Min(float64(remaining), float64(maxItemsToRender))))
		devices, status := r.deviceSvc.ListDevices(ctx, orgId, listParams, annotationSelector)
		if status.Code != http.StatusOK {
			return common.ApiStatusToErr(status)
		}
		selected := 0
		for _, d := range devices.Items {
			// A device that cannot consume the fleet's one-time schedule remains
			// blocked, but must not consume a disruption-budget slot needed by a
			// compatible device later in the result set.
			if domain.DeviceSpecHasOneTimeWindows(d.Spec) && !domain.DeviceStatusSupportsOneTimeWindows(d.Status) {
				r.log.Infof("%v/%s: skipping rollout selection because the device does not support one-time maintenance windows", orgId, lo.FromPtr(d.Metadata.Name))
				continue
			}
			r.log.Infof("%v/%s: sending device to rendering", orgId, lo.FromPtr(d.Metadata.Name))
			r.eventSvc.CreateEvent(ctx, orgId, common.GetFleetRolloutDeviceSelectedEvent(ctx, lo.FromPtr(d.Metadata.Name), lo.FromPtr(fleet.Metadata.Name), templateVersionName))
			selected++
		}
		remaining -= selected
		if devices.Metadata.Continue == nil || remaining == 0 {
			break
		}
		listParams.Continue = devices.Metadata.Continue
	}
	return nil
}

func (r *reconciler) reconcileFleet(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) error {
	r.log.Infof("disruption budget: starting reconciling fleet %v/%s", orgId, lo.FromPtr(fleet.Metadata.Name))
	defer r.log.Infof("disruption budget: finished reconciling fleet %v/%s", orgId, lo.FromPtr(fleet.Metadata.Name))

	if fleet.Spec.RolloutPolicy == nil || fleet.Spec.RolloutPolicy.DisruptionBudget == nil {
		if err := r.reconcileSelectionDevices(ctx, orgId, fleet, nil, 0); err != nil {
			return fmt.Errorf("reconcileSelectionDevices: %w", err)
		}
		return nil
	}
	maxUnavailable := fleet.Spec.RolloutPolicy.DisruptionBudget.MaxUnavailable
	minAvailable := fleet.Spec.RolloutPolicy.DisruptionBudget.MinAvailable
	if maxUnavailable == nil && minAvailable == nil {
		return fmt.Errorf("both maxUnavailable and minAvailable for fleet %s are nil", lo.FromPtr(fleet.Metadata.Name))
	}
	counts, err := r.getFleetCounts(ctx, orgId, fleet)
	if err != nil {
		return fmt.Errorf("getFleetCounts: %w", err)
	}
	for _, count := range counts {
		unavailable := int(count.busyConnectedCount)
		available := int(count.connectedCount - count.busyConnectedCount)
		numToRender := math.MaxInt
		if maxUnavailable != nil {
			numToRender = util.Min(numToRender, lo.FromPtr(maxUnavailable)-unavailable)
		}
		if minAvailable != nil {
			numToRender = util.Min(numToRender, available-util.Min(lo.FromPtr(minAvailable), int(count.totalCount-1)))
		}
		if numToRender > 0 {
			if err = r.reconcileSelectionDevices(ctx, orgId, fleet, count.key, numToRender); err != nil {
				return fmt.Errorf("reconcileSelectionDevices: %w", err)
			}
		}
	}
	return nil
}

func (r *reconciler) Reconcile(ctx context.Context, orgID uuid.UUID) {
	fleetList, status := r.fleetSvc.ListDisruptionBudgetFleets(ctx, orgID)
	if status.Code != http.StatusOK {
		r.log.WithError(common.ApiStatusToErr(status)).Error("Failed to query disruption budget fleets")
		return
	}
	for i := range fleetList.Items {
		fleet := &fleetList.Items[i]
		annotations := lo.FromPtr(fleet.Metadata.Annotations)
		if annotations == nil {
			continue
		}
		_, exists := annotations[domain.FleetAnnotationTemplateVersion]
		if !exists {
			continue
		}
		if err := r.reconcileFleet(ctx, orgID, fleet); err != nil {
			r.log.WithError(err).Errorf("reconcile fleet %v/%s", orgID, lo.FromPtr(fleet.Metadata.Name))
		}
	}
}
