package tasks

import (
	"context"
	"fmt"
	"slices"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceendpointservice "github.com/flightctl/flightctl/internal/service/deviceendpoint"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

const ociRepositoryTargetPageSize = 100

func repositoryOCIChangeEndpoints(event domain.Event, log logrus.FieldLogger) []string {
	if event.InvolvedObject.Kind != domain.RepositoryKind || event.Details == nil {
		return nil
	}
	var locations []string
	switch event.Reason {
	case domain.EventReasonResourceCreated, domain.EventReasonResourceDeleted:
		details, err := event.Details.AsRepositoryLifecycleDetails()
		if err != nil || details.DetailType != domain.RepositoryLifecycle {
			return nil
		}
		if event.Reason == domain.EventReasonResourceCreated {
			locations = []string{lo.FromPtr(details.NewOCIScope)}
		} else {
			locations = []string{lo.FromPtr(details.PreviousOCIScope)}
		}
	case domain.EventReasonResourceUpdated:
		details, err := event.Details.AsRepositoryUpdatedDetails()
		if err != nil || details.DetailType != domain.RepositoryUpdated || !slices.Contains(details.UpdatedFields, domain.Spec) {
			return nil
		}
		locations = []string{lo.FromPtr(details.PreviousOCIScope), lo.FromPtr(details.NewOCIScope)}
	default:
		return nil
	}

	var endpoints []string
	for _, location := range locations {
		if location == "" {
			continue
		}
		endpoint, err := registryconfig.RepositoryScopeEndpoint(location)
		if err != nil {
			log.Warn("Ignoring invalid OCI Repository scope in change event")
			continue
		}
		if !slices.Contains(endpoints, endpoint) {
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}

func repositoryOCIUpdate(ctx context.Context, orgID uuid.UUID, endpoints []string, targets deviceendpointservice.Service, delivery events.Service) error {
	for after := ""; ; {
		page, err := queueOCIRepositoryTargetPage(ctx, orgID, endpoints, after, targets, delivery)
		if err != nil || len(page) < ociRepositoryTargetPageSize {
			return err
		}
		after = page[len(page)-1]
	}
}

func queueOCIRepositoryTargetPage(ctx context.Context, orgID uuid.UUID, endpoints []string, after string, targets deviceendpointservice.Service, delivery events.Service) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, EventProcessingTimeout)
	defer cancel()
	page, err := targets.ListOCIDeviceNames(ctx, orgID, endpoints, after, ociRepositoryTargetPageSize)
	if err != nil {
		return nil, fmt.Errorf("list devices for OCI Repository change: %w", err)
	}
	for _, name := range page {
		event := common.GetDependencyChangeDetectedEvent(ctx, domain.DeviceKind, name, domain.OCIRepositoryChangeResourceKey, "")
		if err := delivery.PersistEvent(ctx, orgID, event); err != nil {
			return nil, fmt.Errorf("persist OCI render event for device %q: %w", name, err)
		}
		if err := delivery.PublishEvent(ctx, orgID, event); err != nil {
			return nil, fmt.Errorf("publish OCI render event for device %q: %w", name, err)
		}
	}
	return page, nil
}
