package domain

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/util"
	"github.com/samber/lo"
)

// IsDisconnected() is true if the device never updated status or its last status update is older than disconnectTimeout.
func (d *PrivateDevice) IsDisconnected(disconnectTimeout time.Duration) bool {
	return d == nil || d.Status == nil || d.Status.LastSeen == nil || (d.Status.LastSeen.IsZero() || d.Status.LastSeen.Add(disconnectTimeout).Before(time.Now()))
}

// IsManaged() if the device has its owner field set.
func (d *PrivateDevice) IsManaged() bool {
	return d != nil && d.Metadata.Owner != nil && len(util.DefaultIfNil(d.Metadata.Owner, "")) > 0
}

// IsManagedBy() is true if the device is managed by the given fleet.
func (d *PrivateDevice) IsManagedBy(f *PrivateFleet) bool {
	if f == nil || !d.IsManaged() {
		return false
	}
	return lo.FromPtr(f.Metadata.Name) == strings.TrimPrefix(lo.FromPtr(d.Metadata.Owner), "Fleet/")
}

// IsUpdating() is true if the device's agent reports that it is updating.
func (d *PrivateDevice) IsUpdating() bool {
	return d != nil && d.Status != nil && IsStatusConditionTrue(d.Status.Conditions, ConditionTypeDeviceUpdating)
}

// IsRebooting reports an update reboot, including a rollback reboot reported with a rebooting summary.
func (d *PrivateDevice) IsRebooting() bool {
	if d == nil || d.Status == nil {
		return false
	}
	updatingCondition := FindStatusCondition(d.Status.Conditions, ConditionTypeDeviceUpdating)
	if updatingCondition == nil {
		return false
	}
	return updatingCondition.Status == ConditionStatusTrue &&
		(updatingCondition.Reason == string(UpdateStateRebooting) ||
			(updatingCondition.Reason == string(UpdateStateRollingBack) && d.Status.Summary.Status == DeviceSummaryStatusRebooting))
}

func (d *PrivateDevice) isRenderedVersionUpdated() bool {
	if d == nil || d.Metadata.Annotations == nil {
		// devices without a rendered version cannot be out-of-date
		return true
	}
	if d.Status == nil {
		// devices without status cannot be up to date
		return false
	}
	renderedVersionString, ok := (*d.Metadata.Annotations)[DeviceAnnotationRenderedVersion]
	if !ok {
		// devices without a rendered version cannot be out-of-date
		return true
	}
	return d.Status.Config.RenderedVersion == renderedVersionString
}

func (d *PrivateDevice) isSpecValidConditionUpdated() bool {
	if d == nil {
		// devices without a valid spec cannot be out-of-date
		return true
	}
	if d.Status == nil {
		// devices without status cannot be up to date
		return false
	}
	specValidCondition := FindStatusCondition(d.Status.Conditions, ConditionTypeDeviceSpecValid)
	if specValidCondition == nil {
		// devices without a DeviceSpecValid condition cannot be out-of-date
		return true
	}
	return specValidCondition.Status == ConditionStatusTrue
}

// IsAgentCapabilityBlocked reports whether the service has blocked rendering for this device.
func (d *PrivateDevice) IsAgentCapabilityBlocked() bool {
	return d != nil && d.Status != nil && IsStatusConditionFalse(d.Status.Conditions, ConditionTypeDeviceAgentCompatible)
}

// IsUpdatedToDeviceSpec reports whether the device has applied the current rendered version and its spec is valid and compatible.
func (d *PrivateDevice) IsUpdatedToDeviceSpec() bool {
	return !d.IsAgentCapabilityBlocked() && d.isRenderedVersionUpdated() && d.isSpecValidConditionUpdated()
}

// IsUpdatedToFleetSpec() is true if the IsUpdatedToDeviceSpec() and
// device spec's current rendered version matches its fleet's rendered version.
func (d *PrivateDevice) IsUpdatedToFleetSpec(f *PrivateFleet) bool {
	if !d.IsManagedBy(f) {
		// a device cannot be up to date relative to a fleet it is not managed by
		return false
	}
	if d.Metadata.Annotations == nil || f.Metadata.Annotations == nil {
		return false
	}
	fleetTemplateVersion, ok := (*f.Metadata.Annotations)[FleetAnnotationTemplateVersion]
	if !ok {
		return false
	}
	deviceTemplateVersion, ok := (*d.Metadata.Annotations)[DeviceAnnotationRenderedTemplateVersion]
	if !ok {
		return false
	}
	return d.IsUpdatedToDeviceSpec() && deviceTemplateVersion == fleetTemplateVersion
}

func (d *PrivateDevice) Version() string {
	if d == nil || d.Metadata.Annotations == nil {
		return ""
	}
	deviceVersion, ok := (*d.Metadata.Annotations)[DeviceAnnotationRenderedVersion]
	if !ok {
		return ""
	}
	return deviceVersion
}

// SpecHash returns the rendered spec hash from the device annotations.
// This hash represents the substantive spec content and does not change
// when only console sessions are added.
func (d *PrivateDevice) SpecHash() string {
	if d == nil || d.Metadata.Annotations == nil {
		return ""
	}
	hash, ok := (*d.Metadata.Annotations)[DeviceAnnotationRenderedSpecHash]
	if !ok {
		return ""
	}
	return hash
}

// GetConsoles returns the list of DeviceConsole objects, or an empty list if the field is nil.
func (rd PrivateDeviceSpec) GetConsoles() []DeviceConsole {
	if rd.Consoles == nil {
		return []DeviceConsole{}
	}
	return *rd.Consoles
}

// GetLogSessions returns the list of DeviceLogSession objects, or an empty list if the field is nil.
func (rd PrivateDeviceSpec) GetLogSessions() []DeviceLogSession {
	if rd.LogSessions == nil {
		return []DeviceLogSession{}
	}
	return *rd.LogSessions
}

// GetAnnotation returns the value of the given annotation from the fleet and whether it exists.
func (f *PrivateFleet) GetAnnotation(annotation string) (string, bool) {
	if f == nil {
		return "", false
	}
	return util.GetFromMap(lo.FromPtr(f.Metadata.Annotations), annotation)
}

// IsRolloutNew returns true if the fleet has a new rollout (deploying template version annotation exists on newFleet but not on oldFleet).
func (f *PrivateFleet) IsRolloutNew(oldFleet *PrivateFleet) bool {
	if f == nil {
		return false
	}
	var existsOldFleet bool
	if oldFleet != nil {
		_, existsOldFleet = oldFleet.GetAnnotation(FleetAnnotationDeployingTemplateVersion)
	}
	_, existsNewFleet := f.GetAnnotation(FleetAnnotationDeployingTemplateVersion)
	return !existsOldFleet && existsNewFleet
}

// IsRolloutBatchCompleted returns true if the fleet rollout batch is completed, and the completion report.
func (f *PrivateFleet) IsRolloutBatchCompleted(oldFleet *PrivateFleet) (bool, *RolloutBatchCompletionReport) {
	if f == nil {
		return false, nil
	}
	var existsOldFleet bool
	var oldReport string

	if oldFleet != nil {
		oldReport, existsOldFleet = oldFleet.GetAnnotation(FleetAnnotationLastBatchCompletionReport)
	}

	newReport, existsNewFleet := f.GetAnnotation(FleetAnnotationLastBatchCompletionReport)
	if !existsNewFleet {
		return false, nil
	}

	if existsOldFleet && oldReport == newReport {
		return false, nil
	}

	report := RolloutBatchCompletionReport{}
	if err := json.Unmarshal([]byte(newReport), &report); err != nil {
		return false, nil
	}

	return true, &report
}
