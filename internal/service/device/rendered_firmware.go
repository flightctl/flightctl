package device

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/service/common"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

// AgentRenderedDevice contains the full rendered Device and its authorized private transport.
type AgentRenderedDevice struct {
	Device            *domain.Device
	FirmwareTransport json.RawMessage
}

type AgentRenderedDeviceParams struct {
	domain.GetRenderedDeviceParams
	FirmwareBootID         *string
	FirmwareReportSequence *int64
}

// GetAgentRenderedDevice reauthorizes private transport for an authenticated Device.
func (h *DeviceServiceHandler) GetAgentRenderedDevice(ctx context.Context, orgId uuid.UUID, name string, params AgentRenderedDeviceParams) (*AgentRenderedDevice, domain.Status) {
	result, _, status := h.getAgentRenderedDevice(ctx, orgId, name, params, false)
	return result, status
}

func (h *DeviceServiceHandler) GetAgentRenderedDeviceWithFirmwarePolicyCheck(ctx context.Context, orgId uuid.UUID, name string, params AgentRenderedDeviceParams) (*AgentRenderedDevice, bool, domain.Status) {
	return h.getAgentRenderedDevice(ctx, orgId, name, params, true)
}

func (h *DeviceServiceHandler) getAgentRenderedDevice(ctx context.Context, orgId uuid.UUID, name string, params AgentRenderedDeviceParams, checkFirmwarePolicy bool) (*AgentRenderedDevice, bool, domain.Status) {
	identity, ok := ctx.Value(consts.IdentityCtxKey).(interface {
		IsAgent() bool
		GetUsername() string
		GetOrgID() string
	})
	if !ok || !identity.IsAgent() || identity.GetUsername() != name {
		return nil, false, domain.StatusUnauthorized("authenticated device identity does not match request")
	}
	if identity.GetOrgID() != orgId.String() {
		return nil, false, domain.StatusForbidden("authenticated organization does not match request")
	}
	var snapshot *devicestore.RenderedSnapshot
	device, policyRequired, status := h.getRenderedDevice(ctx, orgId, name, params.GetRenderedDeviceParams, checkFirmwarePolicy, func(ctx context.Context, org uuid.UUID, name string, knownVersion *string, _ string) (*domain.Device, error) {
		var err error
		snapshot, err = h.deviceStore.GetRenderedSnapshot(ctx, org, name, knownVersion)
		if err != nil {
			return nil, err
		}
		return snapshot.Device, nil
	})
	if status.Code != http.StatusOK || device == nil {
		return nil, policyRequired, status
	}
	result := &AgentRenderedDevice{Device: device}
	// Console-only responses are projections of the full Device snapshot.
	if device.Spec == nil || device.Spec.Firmware == nil {
		return result, policyRequired, status
	}
	if snapshot == nil || device != snapshot.Device || rejectDecommissionedDevice(device) != nil {
		device := *result.Device
		spec := *device.Spec
		spec.Firmware = nil
		device.Spec = &spec
		result.Device = &device
		return result, policyRequired, status
	}
	if device.Version() == "" || !matchesAcquisitionReport(storedFirmwareStatus(device), params) {
		return nil, policyRequired, domain.StatusConflict("firmware acquisition is held for this Device")
	}
	ready, err := h.acquisitionReady(ctx, orgId, name, device)
	if err != nil {
		return nil, policyRequired, domain.StatusServiceUnavailable(err.Error())
	}
	if !ready {
		return nil, policyRequired, domain.StatusConflict("firmware acquisition is held for this Device")
	}
	current, err := common.ResolveFirmwareTransport(ctx, orgId, h.descriptors, h.getRepository, device.Spec.Firmware)
	if errors.Is(err, common.ErrFirmwareTransportBackendUnavailable) {
		return nil, policyRequired, domain.StatusServiceUnavailable(err.Error())
	}
	if err != nil {
		return nil, policyRequired, domain.StatusConflict("firmware Repository transport is unavailable")
	}
	bound, err := snapshot.DecryptFirmware(ctx)
	if err != nil {
		return nil, policyRequired, domain.StatusInternalServerError("could not read the admitted firmware transport")
	}
	var admitted common.FirmwareTransportSnapshot
	if json.Unmarshal(bound, &admitted) != nil || !matchesFirmwareTransport(&admitted, current) {
		return nil, policyRequired, domain.StatusConflict("firmware Repository transport requires a current render")
	}
	result.FirmwareTransport = current.Binding
	return result, policyRequired, status
}

func matchesAcquisitionReport(report *domain.FirmwareStatus, params AgentRenderedDeviceParams) bool {
	return report != nil && report.BootID != "" && lo.FromPtr(report.ReportSequence) > 0 &&
		lo.FromPtr(params.FirmwareBootID) == report.BootID &&
		lo.FromPtr(params.FirmwareReportSequence) == lo.FromPtr(report.ReportSequence)
}

func (h *DeviceServiceHandler) acquisitionReady(ctx context.Context, orgId uuid.UUID, name string, device *domain.Device) (bool, error) {
	if len(h.acquisition) == 0 || h.descriptors == nil || device.Spec == nil || device.Spec.Firmware == nil || rejectDecommissionedDevice(device) != nil {
		return false, nil
	}
	report := storedFirmwareStatus(device)
	if !reportsAcquisitionReady(report) || report.BootID == "" || report.ObservedAt.IsZero() || lo.FromPtr(report.ReportSequence) <= 0 {
		return false, nil
	}
	target := device.Spec.Firmware
	profile := acquisitionTargetProfile(report.Support)
	if profile == "" {
		return false, nil
	}
	approved, err := h.descriptors.LookupRelease(ctx, target.Updater.Name, target.Updater.Version)
	if err != nil {
		return false, common.ErrFirmwareTransportBackendUnavailable
	}
	if approved == nil || !approved.Approved || !approved.AcquisitionContinuation || approved.Protocol != 1 || len(approved.DescriptorJSON) == 0 {
		return false, nil
	}
	digest := firmwarepolicy.Hash(approved.DescriptorJSON)
	allowed := slices.ContainsFunc(h.acquisition, func(a firmwarepolicy.AcquisitionAuthorization) bool {
		return a.Organization == orgId.String() && a.Device == name && a.Profile == profile &&
			a.ProfileRevision == lo.FromPtr(report.Support.ProfileRevision) && a.DescriptorDigest == digest
	})
	return allowed && slices.ContainsFunc(report.Support.Updaters, func(u domain.FirmwareSupportedUpdater) bool {
		return u.Name == target.Updater.Name && u.Version == target.Updater.Version && u.Protocol == approved.Protocol &&
			u.BuildDigest == approved.BuildDigest && u.SchemaDigest == approved.SchemaDigest && lo.FromPtr(u.DescriptorDigest) == digest
	}), nil
}

func acquisitionTargetProfile(support *domain.FirmwareSupportStatus) string {
	profile := lo.FromPtr(support.Profile)
	if lo.FromPtr(support.ProfileRevision) == "" {
		return ""
	}
	return profile
}

func (h *DeviceServiceHandler) renderFirmwareTransport(ctx context.Context, orgId uuid.UUID, name string, device *domain.Device) (json.RawMessage, bool, error) {
	ready, err := h.acquisitionReady(ctx, orgId, name, device)
	if err != nil {
		h.logFirmwareTransportUnavailable(name, "firmware acquisition readiness could not be checked")
		return nil, false, err
	}
	if !ready {
		return nil, false, err
	}
	snapshot, err := common.ResolveFirmwareTransport(ctx, orgId, h.descriptors, h.getRepository, device.Spec.Firmware)
	if errors.Is(err, common.ErrFirmwareTransportBackendUnavailable) {
		h.logFirmwareTransportUnavailable(name, "firmware transport authorization backend is unavailable")
		return nil, false, err
	}
	if err != nil {
		h.logFirmwareTransportUnavailable(name, "firmware Repository transport is unavailable")
		return nil, false, nil
	}
	data, err := json.Marshal(snapshot)
	return data, err == nil, err
}

func (h *DeviceServiceHandler) logFirmwareTransportUnavailable(name, message string) {
	if h.log != nil {
		h.log.WithField("device", name).Warn(message)
	}
}

func matchesFirmwareTransport(admitted, current *common.FirmwareTransportSnapshot) bool {
	if admitted.IntentDigest != current.IntentDigest || admitted.DescriptorDigest != current.DescriptorDigest ||
		!slices.EqualFunc(admitted.Repositories, current.Repositories, func(a, b common.FirmwareRepoRevision) bool {
			return a.Name == b.Name && a.CreatedAt.Equal(b.CreatedAt) && a.Generation == b.Generation && a.Version == b.Version
		}) {
		return false
	}
	binding, err := firmwaretransport.Decode(admitted.Binding)
	if err != nil {
		return false
	}
	canonical, err := firmwaretransport.Canonicalize(binding)
	if err != nil {
		return false
	}
	admittedDigest := sha256.Sum256(canonical)
	currentDigest := sha256.Sum256(current.Binding)
	return subtle.ConstantTimeCompare(admittedDigest[:], currentDigest[:]) == 1
}
