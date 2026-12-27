package device_selection

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

type RolloutDeviceSelector interface {
	HasMoreSelections(ctx context.Context) (bool, error)
	CurrentSelection(ctx context.Context) (Selection, error)
	Advance(ctx context.Context) error
	Reset(ctx context.Context) error
	IsRolloutNew() bool
	IsDefinitionUpdated() (bool, error)
	OnNewRollout(ctx context.Context) error
	UnmarkRolloutSelection(ctx context.Context) error
}

type Selection interface {
	Devices(ctx context.Context) (*domain.DeviceList, error)
	Approve(ctx context.Context) error
	IsApproved() bool
	IsRolledOut(ctx context.Context) (bool, error)
	MayApproveAutomatically() (bool, error)
	IsComplete(ctx context.Context) (bool, error)
	SetCompletionReport(ctx context.Context) error
	OnRollout(ctx context.Context) error
	OnSuspended(ctx context.Context) error
	OnFinish(ctx context.Context) error
}

func getUpdateTimeout(defaultUpdateTimeoutStr *domain.Duration) (time.Duration, error) {
	timeout := DefaultUpdateTimeout

	if defaultUpdateTimeoutStr != nil {
		d, err := time.ParseDuration(*defaultUpdateTimeoutStr)
		if err != nil {
			return 0, fmt.Errorf("failed to parse duration %s: %w", *defaultUpdateTimeoutStr, err)
		}
		if d != 0 {
			timeout = d
		}
	}
	return timeout, nil
}

func NewRolloutDeviceSelector(deviceSelection *domain.RolloutDeviceSelection, defaultUpdateTimeoutStr *domain.Duration, deviceSvc deviceservice.Service, fleetSvc fleetservice.Service, orgId uuid.UUID, fleet *domain.Fleet, templateVersionName string, log logrus.FieldLogger) (RolloutDeviceSelector, error) {

	updateTimeout, err := getUpdateTimeout(defaultUpdateTimeoutStr)
	if err != nil {
		return nil, err
	}
	selectorInterface, err := deviceSelection.ValueByDiscriminator()
	if err != nil {
		return nil, err
	}
	switch v := selectorInterface.(type) {
	case domain.BatchSequence:
		return newBatchSequenceSelector(v, updateTimeout, deviceSvc, fleetSvc, orgId, fleet, templateVersionName, log), nil
	default:
		return nil, fmt.Errorf("unexpected selector %T", selectorInterface)
	}
}

func cleanupRollout(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet, deviceSvc deviceservice.Service, fleetSvc fleetservice.Service) (bool, error) {
	fleetName := lo.FromPtr(fleet.Metadata.Name)
	annotationsToDelete := []string{
		domain.FleetAnnotationBatchNumber,
		domain.FleetAnnotationLastBatchCompletionReport,
		domain.FleetAnnotationRolloutApproved,
		domain.FleetAnnotationRolloutApprovalMethod,
		domain.FleetAnnotationDeployingTemplateVersion,
		domain.FleetAnnotationDeviceSelectionConfigDigest,
	}
	if lo.NoneBy(annotationsToDelete, func(ann string) bool {
		return lo.HasKey(lo.CoalesceMapOrEmpty(lo.FromPtr(fleet.Metadata.Annotations)), ann)
	}) {
		return false, nil
	}

	if status := deviceSvc.UnmarkDevicesRolloutSelection(ctx, orgId, domain.UIDOf(&fleet.Metadata)); status.Code != http.StatusOK {
		return false, common.ApiStatusToErr(status)
	}
	if status := fleetSvc.UpdateFleetAnnotations(ctx, orgId, fleetName, nil, annotationsToDelete); status.Code != http.StatusOK {
		return false, common.ApiStatusToErr(status)
	}
	return true, nil
}
