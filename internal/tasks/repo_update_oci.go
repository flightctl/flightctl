package tasks

import (
	"context"
	"fmt"
	"slices"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryconfig"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	deviceendpointservice "github.com/flightctl/flightctl/internal/service/deviceendpoint"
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
		if err != nil {
			log.Warn("Ignoring malformed OCI Repository lifecycle event details")
			return nil
		}
		if details.DetailType != domain.RepositoryLifecycle {
			return nil
		}
		if event.Reason == domain.EventReasonResourceCreated {
			locations = []string{lo.FromPtr(details.NewOCIScope)}
		} else {
			locations = []string{lo.FromPtr(details.PreviousOCIScope)}
		}
	case domain.EventReasonResourceUpdated:
		details, err := event.Details.AsRepositoryUpdatedDetails()
		if err != nil {
			log.Warn("Ignoring malformed OCI Repository update event details")
			return nil
		}
		if details.DetailType != domain.RepositoryUpdated || !slices.Contains(details.UpdatedFields, domain.Spec) {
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

func repositoryOCIUpdate(ctx context.Context, orgID uuid.UUID, endpoints []string, targets deviceendpointservice.Service, devices deviceservice.Service) error {
	for after := ""; ; {
		lookupCtx, cancelLookup := context.WithTimeout(ctx, EventProcessingTimeout)
		page, err := targets.ListOCIDeviceNames(lookupCtx, orgID, endpoints, after, ociRepositoryTargetPageSize)
		cancelLookup()
		if err != nil {
			return fmt.Errorf("list devices for OCI Repository change: %w", err)
		}
		for _, name := range page {
			deliveryCtx, cancelDelivery := context.WithTimeout(ctx, EventProcessingTimeout)
			err := devices.RequestOCIRepositoryReconcile(deliveryCtx, orgID, name)
			cancelDelivery()
			if err != nil {
				return fmt.Errorf("request OCI reconciliation for device %q: %w", name, err)
			}
		}
		if len(page) < ociRepositoryTargetPageSize {
			return nil
		}
		after = page[len(page)-1]
	}
}
