package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

const (
	ociRepositoryTargetPageSize = 100
	// Leave time for acknowledgment before queue maintenance reclaims the delivery.
	ociRepositoryWorkTimeout     = EventProcessingTimeout - 3*time.Second
	ociRepositoryLookupTimeout   = 2 * time.Second
	ociRepositoryDeliveryTimeout = 2 * time.Second
	ociRepositoryEnqueueTimeout  = time.Second
)

func repositoryOCIChangeEndpoints(event domain.Event, log logrus.FieldLogger) []string {
	if event.InvolvedObject.Kind != domain.RepositoryKind || event.Details == nil {
		return nil
	}
	details, err := event.Details.AsRepositoryChangeDetails()
	if err != nil {
		log.Warn("Ignoring malformed OCI Repository change event details")
		return nil
	}
	if details.DetailType != domain.RepositoryChange {
		return nil
	}
	var locations []string
	switch event.Reason {
	case domain.EventReasonResourceCreated:
		locations = []string{lo.FromPtr(details.NewOCIScope)}
	case domain.EventReasonResourceDeleted:
		locations = []string{lo.FromPtr(details.PreviousOCIScope)}
	case domain.EventReasonResourceUpdated:
		if !slices.Contains(details.UpdatedFields, domain.Spec) {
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

func (d TaskConsumer) reconcileOCIRepositoryChange(ctx context.Context, message worker_client.EventWithOrgId, endpoints []string) error {
	ctx, cancel := context.WithTimeout(ctx, ociRepositoryWorkTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	after := message.OCIRepositoryAfter
	lookupCtx, cancelLookup := context.WithTimeout(ctx, ociRepositoryLookupTimeout)
	page, err := d.DeviceEndpointSvc.ListOCIDevices(lookupCtx, message.OrgId, endpoints, after, ociRepositoryTargetPageSize)
	cancelLookup()
	if err != nil {
		return fmt.Errorf("list devices for OCI Repository change: %w", err)
	}
	for _, device := range page {
		// Reserve time to enqueue a continuation after the last successful delivery.
		if time.Until(deadline) < ociRepositoryDeliveryTimeout+ociRepositoryEnqueueTimeout {
			if after == message.OCIRepositoryAfter {
				return fmt.Errorf("insufficient time for OCI Repository fan-out to advance: %w", context.DeadlineExceeded)
			}
			return d.enqueueOCIRepositoryContinuation(ctx, message, after)
		}
		deliveryCtx, cancelDelivery := context.WithTimeout(ctx, ociRepositoryDeliveryTimeout)
		err := d.DeviceSvc.RequestOCIRepositoryReconcile(deliveryCtx, message.OrgId, device)
		cancelDelivery()
		if err != nil {
			return fmt.Errorf("request OCI reconciliation for device %q: %w", device.Name, err)
		}
		after = device.Name
	}
	if len(page) == ociRepositoryTargetPageSize {
		return d.enqueueOCIRepositoryContinuation(ctx, message, after)
	}
	return nil
}

func (d TaskConsumer) enqueueOCIRepositoryContinuation(ctx context.Context, message worker_client.EventWithOrgId, after string) error {
	if d.QueuePublisher == nil {
		return errors.New("OCI Repository fan-out queue publisher is not configured")
	}
	message.OCIRepositoryAfter = after
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("marshal OCI Repository fan-out continuation: %w", err)
	}
	timestamp := time.Now()
	if created := message.Event.Metadata.CreationTimestamp; created != nil {
		timestamp = *created
	}
	enqueueCtx, cancel := context.WithTimeout(ctx, ociRepositoryEnqueueTimeout)
	defer cancel()
	if err := d.QueuePublisher.Enqueue(enqueueCtx, payload, timestamp.UnixMicro()); err != nil {
		return fmt.Errorf("enqueue OCI Repository fan-out continuation: %w", err)
	}
	return nil
}
