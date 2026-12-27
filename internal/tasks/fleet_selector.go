package tasks

// Fleet Selector Matching Task
//
// This task handles fleet selector updates and device label changes to maintain
// proper device ownership and fleet assignments.
//
// TODO: Future Improvements
// - Implement batch device updates instead of individual ReplaceDevice calls for better performance
//
// The task ensures:
// 1. Devices that match fleet selectors are assigned the correct owner
// 2. Devices with multiple matching fleets have MultipleOwners condition set
// 3. Orphaned devices (no longer matching any fleet) have their owner removed
//
// We have 2 cases:
// 1. Fleet create/update/delete:
//    Reference kind: Fleet
//    Task description: Iterate devices that match the fleet's selector and set owners/conditions as necessary
// 2. Device create/update (no work needed for delete):
//    Reference kind: Device
//    Task description: Iterate fleets and set the device's owner/conditions as necessary

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

func fleetSelectorMatching(ctx context.Context, orgId uuid.UUID, event domain.Event, deviceSvc deviceservice.Service, fleetSvc fleetservice.Service, log logrus.FieldLogger) error {
	logic := FleetSelectorMatchingLogic{
		log:          log,
		deviceSvc:    deviceSvc,
		fleetSvc:     fleetSvc,
		orgId:        orgId,
		event:        event,
		itemsPerPage: ItemsPerPage,
	}

	var err error

	switch {
	case event.InvolvedObject.Kind == domain.DeviceKind:
		err = logic.DeviceLabelsUpdated(ctx)
	case event.InvolvedObject.Kind == domain.FleetKind:
		err = logic.FleetSelectorUpdated(ctx)
	default:
		err = fmt.Errorf("FleetSelectorMatching called with unexpected kind %s and op %s", event.InvolvedObject.Kind, event.Reason)
	}

	return err
}

const maxOwnerAttempts = 5

// errOwnerConflict means that the owner of the device or the new owner changed.
var errOwnerConflict = errors.New("owner changed")

type FleetSelectorMatchingLogic struct {
	log          logrus.FieldLogger
	deviceSvc    deviceservice.Service
	fleetSvc     fleetservice.Service
	orgId        uuid.UUID
	event        domain.Event
	itemsPerPage int32
}

func NewFleetSelectorMatchingLogic(log logrus.FieldLogger, deviceSvc deviceservice.Service, fleetSvc fleetservice.Service, orgId uuid.UUID, event domain.Event) FleetSelectorMatchingLogic {
	return FleetSelectorMatchingLogic{
		log:          log,
		deviceSvc:    deviceSvc,
		fleetSvc:     fleetSvc,
		orgId:        orgId,
		event:        event,
		itemsPerPage: ItemsPerPage,
	}
}

func (f *FleetSelectorMatchingLogic) SetItemsPerPage(items int32) {
	f.itemsPerPage = items
}

func (f FleetSelectorMatchingLogic) DeviceLabelsUpdated(ctx context.Context) error {
	f.log.Infof("Checking fleet owner due to device label update %s/%s", f.orgId, f.event.InvolvedObject.Name)

	device, status := f.deviceSvc.GetDevice(ctx, f.orgId, f.event.InvolvedObject.Name)
	if status.Code != http.StatusOK {
		if status.Code == http.StatusNotFound {
			return nil
		}
		errorMsg := f.formatCriticalError("device labels update", fmt.Sprintf("failed to get device: %s", status.Message))
		f.log.Errorf("%s", errorMsg)
		return fmt.Errorf("%s", errorMsg)
	}

	// Secondary gate: skip fleet matching for devices whose enrollment hooks
	// have not reached a terminal success state.
	if domain.IsDeviceEnrollmentHooksGated(device) {
		f.log.Infof("Skipping fleet matching for device %s/%s: enrollment hooks gate is active", f.orgId, f.event.InvolvedObject.Name)
		return nil
	}

	// Get the current owner and make sure it's a fleet
	_, isOwnerAFleet, err := getOwnerFleet(device)
	if err != nil {
		errorMsg := f.formatDeviceError(f.event.InvolvedObject.Name, "device labels update", fmt.Sprintf("failed to get owner fleet: %v", err))
		f.log.Warnf("%s", errorMsg)
		return err
	}
	if !isOwnerAFleet {
		// No fleet owner, so nothing to do
		return nil
	}

	if err := f.recomputeDeviceOwnership(ctx, device, f.newFleetList(ctx)); err != nil {
		errorMsg := f.formatDeviceError(f.event.InvolvedObject.Name, "device labels update", fmt.Sprintf("failed to recompute ownership: %v", err))
		f.log.Warnf("%s", errorMsg)
		return errors.New(errorMsg)
	}
	return nil
}

// Iterate devices that match the fleet's selector and set owners/conditions as necessary
func (f FleetSelectorMatchingLogic) FleetSelectorUpdated(ctx context.Context) error {
	f.log.Infof("Checking fleet owner due to fleet selector update %s/%s", f.orgId, f.event.InvolvedObject.Name)

	fleets := f.newFleetList(ctx)

	// A deletion of the fleet leaves its name in the devices, also if a fleet
	// with this name exists again.
	owner := *util.SetResourceOwner(domain.FleetKind, f.event.InvolvedObject.Name)
	unlinkedErr := f.recomputeDevices(ctx, fmt.Sprintf("metadata.owner=%s,!metadata.ownerUid", owner), fleets)

	// Validate and get fleet
	result := f.validateAndGetFleet(ctx, fleets)
	if result.Error != nil {
		return errors.Join(unlinkedErr, result.Error)
	}

	// Process fleet selector updates (only if fleet exists)
	var stats ProcessingStats
	if result.Fleet != nil {
		stats = f.processFleetSelectorUpdate(ctx, result.Fleet, fleets)
	}

	if stats.TotalErrors > 0 {
		return errors.Join(unlinkedErr, fmt.Errorf("fleet selector processing completed with %d errors out of %d devices processed", stats.TotalErrors, stats.TotalDevicesProcessed))
	}

	return unlinkedErr
}

// fleetList reads the fleets of the organization when they are first needed.
type fleetList struct {
	fetch  func() ([]domain.Fleet, error)
	loaded bool
	fleets []domain.Fleet
	err    error
}

func (f FleetSelectorMatchingLogic) newFleetList(ctx context.Context) *fleetList {
	return &fleetList{fetch: func() ([]domain.Fleet, error) { return f.fetchAllFleets(ctx) }}
}

func (l *fleetList) get() ([]domain.Fleet, error) {
	if !l.loaded {
		l.fleets, l.err = l.fetch()
		l.loaded = true
	}
	return l.fleets, l.err
}

// expire makes the next get read the fleets again.
func (l *fleetList) expire() { l.loaded = false }

// FleetValidationResult holds the result of fleet validation
type FleetValidationResult struct {
	Fleet *domain.Fleet
	Error error
}

// validateAndGetFleet validates the fleet exists and returns it, or handles deletion cases
func (f FleetSelectorMatchingLogic) validateAndGetFleet(ctx context.Context, fleets *fleetList) FleetValidationResult {
	fleet, status := f.fleetSvc.GetFleet(ctx, f.orgId, f.event.InvolvedObject.Name, domain.GetFleetParams{})
	if status.Code != http.StatusOK {
		if status.Code == http.StatusNotFound {
			// Case 1: Fleet was deleted - its devices have been processed, but this can also resolve multiple owners
			f.log.Infof("Fleet %s was deleted, re-examining devices with multiple owners", f.event.InvolvedObject.Name)
			return FleetValidationResult{Fleet: nil, Error: f.resolveMultipleOwners(ctx, fleets)}
		}
		errorMsg := f.formatCriticalError("fleet selector update", fmt.Sprintf("failed to get fleet: %s", status.Message))
		f.log.Errorf("%s", errorMsg)
		return FleetValidationResult{Fleet: nil, Error: fmt.Errorf("%s", errorMsg)}
	}

	// empty selector matches no devices - treat as if fleet was deleted
	if len(getMatchLabelsSafe(fleet)) == 0 {
		f.log.Infof("Fleet %s has empty selector (matches no devices), clearing device ownership", f.event.InvolvedObject.Name)
		err := errors.Join(f.recomputeDevices(ctx, ownedBy(fleet), fleets), f.resolveMultipleOwners(ctx, fleets))
		return FleetValidationResult{Fleet: nil, Error: err}
	}

	return FleetValidationResult{Fleet: fleet, Error: nil}
}

// ProcessingStats holds the results of fleet selector processing
type ProcessingStats struct {
	TotalDevicesProcessed int
	TotalErrors           int
}

// processFleetSelectorUpdate handles all the fleet selector processing steps
func (f FleetSelectorMatchingLogic) processFleetSelectorUpdate(ctx context.Context, fleet *domain.Fleet, fleets *fleetList) ProcessingStats {
	var stats ProcessingStats

	// Case 2: Handle devices previously owned by this fleet but no longer match
	devicesProcessed, errors := f.handleOrphanedDevices(ctx, fleet, fleets)
	stats.TotalDevicesProcessed += devicesProcessed
	stats.TotalErrors += errors

	// Case 3: Handle devices now matching this fleet that have no owner or multipleowners condition
	devicesProcessed, errors = f.handleDevicesMatchingFleet(ctx, fleet, fleets)
	stats.TotalDevicesProcessed += devicesProcessed
	stats.TotalErrors += errors

	// Case 4: Re-examine all devices with multipleowners condition set
	devicesProcessed, errors = f.handleDevicesWithMultipleOwnersCondition(ctx, fleets)
	stats.TotalDevicesProcessed += devicesProcessed
	stats.TotalErrors += errors

	return stats
}

// recomputeDevices recomputes the owner of all devices that a field selector finds.
func (f FleetSelectorMatchingLogic) recomputeDevices(ctx context.Context, fieldSelector string, fleets *fleetList) error {
	listParams := domain.ListDevicesParams{
		FieldSelector: &fieldSelector,
		Limit:         lo.ToPtr(f.itemsPerPage),
	}

	failed := 0
	for {
		devices, status := f.deviceSvc.ListDevices(ctx, f.orgId, listParams, nil)
		if status.Code != http.StatusOK {
			return fmt.Errorf("failed to list devices of fleet %s: %s", f.event.InvolvedObject.Name, status.Message)
		}

		for _, device := range devices.Items {
			if domain.IsDeviceEnrollmentHooksGated(&device) {
				f.log.Infof("Skipping ownership recomputation for device %s/%s: enrollment hooks gate is active", f.orgId, lo.FromPtr(device.Metadata.Name))
				continue
			}
			if err := f.recomputeDeviceOwnership(ctx, &device, fleets); err != nil {
				f.log.Errorf("failed to recompute ownership for device %s/%s: %v", f.orgId, *device.Metadata.Name, err)
				failed++
			}
		}

		if devices.Metadata.Continue == nil {
			break
		}
		listParams.Continue = devices.Metadata.Continue
	}
	if failed != 0 {
		return fmt.Errorf("failed to recompute ownership for %d devices", failed)
	}
	return nil
}

func (f FleetSelectorMatchingLogic) resolveMultipleOwners(ctx context.Context, fleets *fleetList) error {
	if _, failed := f.handleDevicesWithMultipleOwnersCondition(ctx, fleets); failed != 0 {
		return fmt.Errorf("failed to recompute ownership for %d devices with multiple owners", failed)
	}
	return nil
}

func fleetRef(fleet *domain.Fleet) domain.OwnerRef {
	return domain.OwnerRef{Kind: domain.FleetKind, Name: lo.FromPtr(fleet.Metadata.Name), UID: lo.FromPtr(fleet.Metadata.Uid)}
}

func ownedBy(fleet *domain.Fleet) string {
	return "metadata.ownerUid=" + lo.FromPtr(fleet.Metadata.Uid)
}

// Case 3: Handle devices now matching this fleet that have no owner or multipleowners condition
func (f FleetSelectorMatchingLogic) handleDevicesMatchingFleet(ctx context.Context, fleet *domain.Fleet, fleets *fleetList) (int, int) {
	f.log.Infof("Handling devices now matching fleet %s", f.event.InvolvedObject.Name)

	// Get devices that match this fleet's selector
	listParams := domain.ListDevicesParams{
		LabelSelector: labelSelectorFromLabelMap(getMatchLabelsSafe(fleet)),
		Limit:         lo.ToPtr(f.itemsPerPage),
	}

	devicesProcessed, errors := 0, 0
	for {
		// Check for context cancellation in long-running loops
		if ctx.Err() != nil {
			f.log.Warnf("Context cancelled during matching fleet devices processing, stopping early. Processed %d devices so far", devicesProcessed)
			return devicesProcessed, errors
		}

		devices, status := f.deviceSvc.ListDevices(ctx, f.orgId, listParams, nil)
		if status.Code != http.StatusOK {
			f.log.Errorf("Critical system error: failed to list devices matching fleet: %s", status.Message)
			errors++
			break
		}

		for _, device := range devices.Items {
			// Check for context cancellation in long-running loops
			if ctx.Err() != nil {
				f.log.Warnf("Context cancelled during device processing, stopping early. Processed %d devices so far", devicesProcessed)
				return devicesProcessed, errors
			}

			// Primary gate: skip devices whose enrollment hooks have not
			// reached a terminal success state.
			if domain.IsDeviceEnrollmentHooksGated(&device) {
				f.log.Infof("Skipping fleet matching for device %s/%s: enrollment hooks gate is active", f.orgId, lo.FromPtr(device.Metadata.Name))
				continue
			}

			// Get the device's current owner for comparison
			currentOwner := lo.FromPtr(device.Metadata.Owner)

			// Check current multiple owners condition status
			currentHasMultipleOwners := false
			if device.Status != nil {
				if cond := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceMultipleOwners); cond != nil {
					currentHasMultipleOwners = cond.Status == domain.ConditionStatusTrue
				}
			}

			// Process device to recompute ownership
			_, err := fleets.get()
			if err != nil {
				f.log.Errorf("Critical system error: failed to fetch all fleets while processing device %s: %v", lo.FromPtr(device.Metadata.Name), err)
				errors++
				return devicesProcessed, errors
			}
			err = f.recomputeDeviceOwnership(ctx, &device, fleets)
			if err != nil {
				f.log.Warnf("Device-specific error: failed to recompute ownership for device %s (labels: %v, current owner: %s): %v",
					lo.FromPtr(device.Metadata.Name),
					lo.FromPtr(device.Metadata.Labels),
					currentOwner,
					err)
				errors++
				continue
			}

			// Check if the device's ownership or multiple owners condition actually changed
			newOwner := lo.FromPtr(device.Metadata.Owner)
			newHasMultipleOwners := false

			// Get the updated status from the device object (no need to fetch from DB)
			if device.Status != nil {
				if cond := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceMultipleOwners); cond != nil {
					newHasMultipleOwners = cond.Status == domain.ConditionStatusTrue
				}
			}

			// Only count as processed if something actually changed
			if currentOwner != newOwner || currentHasMultipleOwners != newHasMultipleOwners {
				devicesProcessed++
			}
		}

		if devices.Metadata.Continue == nil {
			break
		}
		listParams.Continue = devices.Metadata.Continue
	}

	return devicesProcessed, errors
}

// hasLabels returns true if the device has labels assigned to it
func (f FleetSelectorMatchingLogic) hasLabels(device *domain.Device) bool {
	return device.Metadata.Labels != nil && len(*device.Metadata.Labels) != 0
}

// handleUnlabeledDevice handles the necessary logic for processing a device that has no labels
func (f FleetSelectorMatchingLogic) handleUnlabeledDevice(ctx context.Context, device *domain.Device) error {
	// remove owner if it exists
	if lo.FromPtr(device.Metadata.Owner) != "" {
		err := f.updateDeviceOwner(ctx, device, nil)
		if err != nil {
			return err
		}
	}
	// Set MultipleOwners condition to false (matching fleets == empty)
	return f.setDeviceMultipleOwnersCondition(ctx, device, []string{})
}

// recomputeDeviceOwnership assigns a device to the fleet that matches it. If its
// owner or a fleet changes in the meantime, it reads both again.
func (f FleetSelectorMatchingLogic) recomputeDeviceOwnership(ctx context.Context, device *domain.Device, fleets *fleetList) error {
	for attempt := 1; ; attempt++ {
		err := f.assignDevice(ctx, device, fleets)
		if !errors.Is(err, errOwnerConflict) || attempt == maxOwnerAttempts {
			return err
		}
		fleets.expire()
		current, status := f.deviceSvc.GetDevice(ctx, f.orgId, *device.Metadata.Name)
		if status.Code == http.StatusNotFound {
			return nil
		}
		if status.Code != http.StatusOK {
			return common.ApiStatusToErr(status)
		}
		if domain.IsDeviceEnrollmentHooksGated(current) {
			return nil
		}
		*device = *current
	}
}

func (f FleetSelectorMatchingLogic) assignDevice(ctx context.Context, device *domain.Device, fleets *fleetList) error {
	if !f.hasLabels(device) {
		return f.handleUnlabeledDevice(ctx, device)
	}

	allFleets, err := fleets.get()
	if err != nil {
		return err
	}
	matchingFleets := findMatchingFleets(*device.Metadata.Labels, allFleets)

	owner, err := domain.OwnerOf(&device.Metadata)
	if err != nil {
		return err
	}
	if owner != nil && owner.Kind != domain.FleetKind {
		owner = nil
	}

	newOwner := owner
	switch len(matchingFleets) {
	case 0:
		newOwner = nil
	case 1:
		newOwner = &matchingFleets[0]
	default:
		// Several fleets match - do not choose one, but keep a fleet that was
		// deleted and created again.
		if owner != nil && owner.UID == "" {
			if same, ok := lo.Find(matchingFleets, func(fleet domain.OwnerRef) bool { return fleet.Name == owner.Name }); ok {
				newOwner = &same
			}
		}
	}
	if lo.FromPtr(newOwner) != lo.FromPtr(owner) {
		if err := f.updateDeviceOwner(ctx, device, newOwner); err != nil {
			return err
		}
	}
	return f.setDeviceMultipleOwnersCondition(ctx, device, lo.Map(matchingFleets, func(fleet domain.OwnerRef, _ int) string { return fleet.Name }))
}

func (f FleetSelectorMatchingLogic) setDeviceMultipleOwnersCondition(ctx context.Context, device *domain.Device, matchingFleets []string) error {
	newConditionMessage := createMultipleOwnersConditionMessage(matchingFleets)
	currentConditionMessage := ""

	if device.Status != nil {
		if cond := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceMultipleOwners); cond != nil {
			currentConditionMessage = cond.Message
		}
	}

	// Always update the condition if the message changed or if we have multiple fleets now
	shouldUpdateCondition := currentConditionMessage != newConditionMessage

	if shouldUpdateCondition {
		condition := domain.Condition{Type: domain.ConditionTypeDeviceMultipleOwners, Status: domain.ConditionStatusFalse}
		if len(matchingFleets) > 1 {
			condition.Status = domain.ConditionStatusTrue
			condition.Reason = "MultipleOwners"
			condition.Message = newConditionMessage
		}

		status := f.deviceSvc.SetDeviceServiceConditions(ctx, f.orgId, *device.Metadata.Name, []domain.Condition{condition})
		if status.Code != http.StatusOK {
			return common.ApiStatusToErr(status)
		}

		// Update the device object in-place to reflect the new condition state
		if device.Status == nil {
			device.Status = &domain.DeviceStatus{}
		}
		domain.SetStatusCondition(&device.Status.Conditions, condition)
	}

	return nil
}

// Update a device's owner, which in effect updates the fleet (may require rollout to the device)
func (f FleetSelectorMatchingLogic) updateDeviceOwner(ctx context.Context, device *domain.Device, newOwner *domain.OwnerRef) error {
	// do not update decommissioning devices
	if device.Spec != nil && device.Spec.Decommissioning != nil {
		f.log.Debugf("Skipping update of device owner for decommissioned device: %s", device.Metadata.Name)
		return nil
	}

	owner, err := domain.OwnerOf(&device.Metadata)
	if err != nil {
		return err
	}
	f.log.Infof("Updating fleet of device %s from %s to %s", *device.Metadata.Name, describeOwner(owner), describeOwner(newOwner))
	// SetDeviceOwner (unlike ReplaceDevice) doesn't require our resourceVersion to match and
	// never touches Spec/Labels/Annotations, so it can't race with agent status heartbeats
	// or clobber a spec that's being concurrently rendered/rolled out for this device.
	_, status := f.deviceSvc.SetDeviceOwner(ctx, f.orgId, *device.Metadata.Name, owner, newOwner)
	if status.Code == http.StatusConflict {
		return fmt.Errorf("%w: %s", errOwnerConflict, status.Message)
	}
	if err := common.ApiStatusToErr(status); err != nil {
		return err
	}
	return f.deviceSvc.UpdateServerSideDeviceStatus(ctx, f.orgId, *device.Metadata.Name)
}

func describeOwner(owner *domain.OwnerRef) string {
	if owner == nil {
		return "<none>"
	}
	return fmt.Sprintf("%s (%s)", owner.Name, lo.CoalesceOrEmpty(owner.UID, "deleted"))
}

func (f FleetSelectorMatchingLogic) fetchAllFleets(ctx context.Context) ([]domain.Fleet, error) {
	var fleets []domain.Fleet
	fleetListParams := domain.ListFleetsParams{Limit: lo.ToPtr(f.itemsPerPage)}
	for {
		fleetBatch, status := f.fleetSvc.ListFleets(ctx, f.orgId, fleetListParams)
		if status.Code != http.StatusOK {
			return nil, fmt.Errorf("failed fetching fleets: %s", status.Message)
		}

		fleets = append(fleets, fleetBatch.Items...)
		if fleetBatch.Metadata.Continue == nil {
			break
		}
		fleetListParams.Continue = fleetBatch.Metadata.Continue
	}
	return fleets, nil
}

func createMultipleOwnersConditionMessage(matchingFleets []string) string {
	if len(matchingFleets) > 1 {
		// this message is used to determine whether an update occurs or not, so do a quick sort on a copy to ensure
		// stable updates without mutating the caller args
		fleets := append([]string{}, matchingFleets...)
		sort.Strings(fleets)
		return strings.Join(fleets, ",")
	} else {
		return ""
	}
}

func getMatchLabelsSafe(fleet *domain.Fleet) map[string]string {
	if fleet.Spec.Selector != nil {
		return lo.FromPtr(fleet.Spec.Selector.MatchLabels)
	}
	return map[string]string{}
}

func labelSelectorFromLabelMap(labels map[string]string) *string {
	var parts []string
	if len(labels) == 0 {
		return nil
	}
	for k, v := range labels {
		parts = append(parts, fmt.Sprintf("%s=%s", k, v))
	}
	return lo.ToPtr(strings.Join(parts, ","))
}

func findMatchingFleets(labels map[string]string, fleets []domain.Fleet) []domain.OwnerRef {
	// Find all fleets with a selector that the device matches
	var matchingFleets []domain.OwnerRef
	for _, fleet := range fleets {
		if util.LabelsMatchLabelSelector(labels, getMatchLabelsSafe(&fleet)) {
			matchingFleets = append(matchingFleets, fleetRef(&fleet))
		}
	}
	return matchingFleets
}

// Helper methods for consistent error formatting
func (f FleetSelectorMatchingLogic) formatCriticalError(operation, message string) string {
	return fmt.Sprintf("Critical system error during %s: %s", operation, message)
}

func (f FleetSelectorMatchingLogic) formatDeviceError(deviceName, operation, message string) string {
	return fmt.Sprintf("Device-specific error for %s during %s: %s", deviceName, operation, message)
}

// Wrapper methods that return device counts and error counts
func (f FleetSelectorMatchingLogic) handleOrphanedDevices(ctx context.Context, fleet *domain.Fleet, fleets *fleetList) (int, int) {
	f.log.Infof("Handling devices previously owned by fleet %s but no longer match", f.event.InvolvedObject.Name)

	// Get devices owned by this fleet that no longer match its selector
	labelsMap := getMatchLabelsSafe(fleet)

	// Build selector for devices that DON'T match the fleet's labels
	var keys, values []string
	for k, v := range labelsMap {
		keys = append(keys, k)
		values = append(values, v)
	}

	// Construct selector: devices that don't match AND are owned by this fleet
	listParams := domain.ListDevicesParams{
		Limit:         lo.ToPtr(f.itemsPerPage),
		LabelSelector: lo.ToPtr(fmt.Sprintf("(%s) != (%s)", strings.Join(keys, ","), strings.Join(values, ","))),
		FieldSelector: lo.ToPtr(ownedBy(fleet)),
	}

	devicesProcessed, errors := 0, 0
	for {
		// Check for context cancellation in long-running loops
		if ctx.Err() != nil {
			f.log.Warnf("Context cancelled during orphaned devices processing, stopping early. Processed %d devices so far", devicesProcessed)
			return devicesProcessed, errors
		}

		devices, status := f.deviceSvc.ListDevices(ctx, f.orgId, listParams, nil)
		if status.Code != http.StatusOK {
			f.log.Errorf("Critical system error: failed to list orphaned devices: %s", status.Message)
			errors++
			break
		}

		for _, device := range devices.Items {
			// Check for context cancellation in long-running loops
			if ctx.Err() != nil {
				f.log.Warnf("Context cancelled during device processing, stopping early. Processed %d devices so far", devicesProcessed)
				return devicesProcessed, errors
			}

			if domain.IsDeviceEnrollmentHooksGated(&device) {
				f.log.Infof("Skipping ownership recomputation for device %s/%s: enrollment hooks gate is active", f.orgId, lo.FromPtr(device.Metadata.Name))
				continue
			}

			devicesProcessed++
			// Recompute matching fleets for this orphaned device
			_, err := fleets.get()
			if err != nil {
				f.log.Errorf("Critical system error: failed to fetch all fleets while processing orphaned device %s: %v", lo.FromPtr(device.Metadata.Name), err)
				return devicesProcessed, errors + 1
			}
			err = f.recomputeDeviceOwnership(ctx, &device, fleets)
			if err != nil {
				f.log.Warnf("Device-specific error: failed to recompute ownership for orphaned device %s (labels: %v, current owner: %s): %v",
					lo.FromPtr(device.Metadata.Name),
					lo.FromPtr(device.Metadata.Labels),
					lo.FromPtr(device.Metadata.Owner),
					err)
				errors++
			}
		}

		if devices.Metadata.Continue == nil {
			break
		}
		listParams.Continue = devices.Metadata.Continue
	}

	return devicesProcessed, errors
}

func (f FleetSelectorMatchingLogic) handleDevicesWithMultipleOwnersCondition(ctx context.Context, fleets *fleetList) (int, int) {
	f.log.Infof("Re-examining all devices with multipleowners condition")

	devicesProcessed, errors := 0, 0

	// Use store-level pagination - start with empty continue
	listParams := store.ListParams{Limit: int(f.itemsPerPage)}

	for {
		// Check for context cancellation in long-running loops
		if ctx.Err() != nil {
			f.log.Warnf("Context cancelled during multiple owners condition processing, stopping early. Processed %d devices so far", devicesProcessed)
			return devicesProcessed, errors
		}

		// Use the specialized service method for querying by service condition
		devices, status := f.deviceSvc.ListDevicesByServiceCondition(ctx, f.orgId, string(domain.ConditionTypeDeviceMultipleOwners), string(domain.ConditionStatusTrue), listParams)
		if status.Code != http.StatusOK {
			f.log.Errorf("Critical system error: failed to list devices with multiple owners condition: %s", status.Message)
			return devicesProcessed, errors + 1
		}

		if len(devices.Items) == 0 {
			break // No more devices to process
		}

		for _, device := range devices.Items {
			// Check for context cancellation in long-running loops
			if ctx.Err() != nil {
				f.log.Warnf("Context cancelled during device processing, stopping early. Processed %d devices so far", devicesProcessed)
				return devicesProcessed, errors
			}

			if domain.IsDeviceEnrollmentHooksGated(&device) {
				f.log.Infof("Skipping ownership recomputation for device %s/%s: enrollment hooks gate is active", f.orgId, lo.FromPtr(device.Metadata.Name))
				continue
			}

			// Get the device's current state for comparison
			currentOwner := lo.FromPtr(device.Metadata.Owner)
			currentHasMultipleOwners := false
			currentConditionMessage := ""

			if device.Status != nil {
				if cond := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceMultipleOwners); cond != nil {
					currentHasMultipleOwners = cond.Status == domain.ConditionStatusTrue
					currentConditionMessage = cond.Message
				}
			}

			// Recompute ownership for this device
			_, err := fleets.get()
			if err != nil {
				f.log.Errorf("Critical system error: failed to fetch all fleets while processing device with multiple owners condition %s: %v", lo.FromPtr(device.Metadata.Name), err)
				errors++
				continue
			}
			err = f.recomputeDeviceOwnership(ctx, &device, fleets)
			if err != nil {
				f.log.Warnf("Device-specific error: failed to recompute ownership for device with multiple owners condition %s (labels: %v, current owner: %s): %v",
					lo.FromPtr(device.Metadata.Name),
					lo.FromPtr(device.Metadata.Labels),
					currentOwner,
					err)
				errors++
				continue
			}

			// Check if anything actually changed
			newOwner := lo.FromPtr(device.Metadata.Owner)
			newHasMultipleOwners := false
			newConditionMessage := ""

			// Get the updated status from the device object (no need to fetch from DB)
			if device.Status != nil {
				if cond := domain.FindStatusCondition(device.Status.Conditions, domain.ConditionTypeDeviceMultipleOwners); cond != nil {
					newHasMultipleOwners = cond.Status == domain.ConditionStatusTrue
					newConditionMessage = cond.Message
				}
			}

			// Only count as processed if something actually changed
			if currentOwner != newOwner || currentHasMultipleOwners != newHasMultipleOwners || currentConditionMessage != newConditionMessage {
				devicesProcessed++
			}
		}

		// Check if there are more pages
		if devices.Metadata.Continue == nil {
			break // No more pages
		}

		// Convert the API-level continue token back to store-level format for next iteration
		nextContinue, err := store.ParseContinueString(devices.Metadata.Continue)
		if err != nil {
			f.log.Errorf("Failed to parse continue token: %v", err)
			errors++
			break
		}
		listParams.Continue = nextContinue
	}

	f.log.Infof("Re-examined %d devices with multipleowners condition", devicesProcessed)
	return devicesProcessed, errors
}
