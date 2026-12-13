package device

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"slices"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

type FirmwareTransportParams struct {
	RenderedVersion        string
	FirmwareBootID         string
	FirmwareReportSequence int64
	Repositories           []string
}

// GetFirmwareTransport reauthorizes an enrolled Device's selected sources for one download.
func (h *DeviceServiceHandler) GetFirmwareTransport(ctx context.Context, orgId uuid.UUID, name string, params FirmwareTransportParams) (json.RawMessage, domain.Status) {
	identity, ok := ctx.Value(consts.IdentityCtxKey).(interface {
		IsAgent() bool
		GetUsername() string
		GetOrgID() string
	})
	if !ok || !identity.IsAgent() || identity.GetUsername() != name {
		return nil, domain.StatusUnauthorized("authenticated device identity does not match request")
	}
	if identity.GetOrgID() != orgId.String() {
		return nil, domain.StatusForbidden("authenticated organization does not match request")
	}
	if params.RenderedVersion == "" || params.FirmwareBootID == "" || params.FirmwareReportSequence <= 0 || len(params.Repositories) == 0 {
		return nil, domain.StatusBadRequest("invalid firmware acquisition request")
	}
	snapshot, err := h.deviceStore.GetRenderedSnapshot(ctx, orgId, name, nil)
	if errors.Is(err, flterrors.ErrNoRenderedVersion) {
		return nil, domain.StatusConflict("firmware acquisition is held for this Device")
	}
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &name)
	}
	target := snapshot.Device
	if target == nil || target.Spec == nil || target.Spec.Firmware == nil ||
		target.Version() != params.RenderedVersion || rejectDecommissionedDevice(target) != nil ||
		domain.IsDeviceEnrollmentHooksGated(target) || domain.DeviceHasPendingFleetRenderHold(target) ||
		domain.DeviceHasPendingOneTimeWindowsRenderHold(target) ||
		!matchesAcquisitionReport(storedFirmwareStatus(target), params) {
		return nil, domain.StatusConflict("firmware acquisition is held for this Device")
	}
	ready, err := h.acquisitionReady(ctx, orgId, name, target)
	if err != nil {
		return nil, domain.StatusServiceUnavailable(err.Error())
	}
	if !ready {
		return nil, domain.StatusConflict("firmware acquisition is held for this Device")
	}
	current, err := common.ResolveFirmwareTransport(ctx, orgId, h.descriptors, h.getRepository, target.Spec.Firmware)
	if errors.Is(err, common.ErrFirmwareTransportBackendUnavailable) {
		return nil, domain.StatusServiceUnavailable(err.Error())
	}
	if err != nil {
		return nil, domain.StatusConflict("firmware Repository transport is unavailable")
	}
	bound, err := snapshot.DecryptFirmware(ctx)
	if err != nil {
		return nil, domain.StatusInternalServerError("could not read the admitted firmware transport")
	}
	var admitted common.FirmwareTransportSnapshot
	if json.Unmarshal(bound, &admitted) != nil || !matchesFirmwareTransport(&admitted, current) {
		return nil, domain.StatusConflict("firmware Repository transport requires a current render")
	}
	selected, err := selectFirmwareTransport(current.Binding, params.Repositories)
	if err != nil {
		return nil, domain.StatusConflict("selected firmware Repository is unavailable")
	}
	return selected, domain.StatusOK()
}

func selectFirmwareTransport(data json.RawMessage, names []string) (json.RawMessage, error) {
	binding, err := firmwaretransport.Decode(data)
	if err != nil {
		return nil, err
	}
	binding.Sources = slices.DeleteFunc(binding.Sources, func(source firmwaretransport.Source) bool {
		return !slices.Contains(names, source.Repository)
	})
	if len(binding.Sources) != len(names) {
		return nil, errors.New("invalid selected firmware Repository set")
	}
	return firmwaretransport.Canonicalize(binding)
}

func matchesAcquisitionReport(report *domain.FirmwareStatus, params FirmwareTransportParams) bool {
	return report != nil && report.BootID != "" && lo.FromPtr(report.ReportSequence) > 0 &&
		params.FirmwareBootID == report.BootID && params.FirmwareReportSequence == lo.FromPtr(report.ReportSequence)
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
