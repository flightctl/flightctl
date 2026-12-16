package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
)

const (
	// EventReasonDeviceEndpointBackfillBatch identifies an internal scan wake-up on the task queue.
	EventReasonDeviceEndpointBackfillBatch domain.EventReason = "DeviceEndpointBackfillBatch"

	deviceEndpointBackfillResourceKey = "oci:endpoint-backfill"
	deviceEndpointBackfillConsumer    = "device-endpoint-backfill"
	deviceEndpointBackfillKey         = "oci-v1"

	deviceEndpointBackfillPageSize        = 100
	deviceEndpointBackfillWorkTimeout     = EventProcessingTimeout - 3*time.Second
	deviceEndpointBackfillDeliveryTimeout = 2 * time.Second
	deviceEndpointBackfillSaveReserve     = 2 * time.Second
	deviceEndpointBackfillEnqueueTimeout  = time.Second
)

type deviceEndpointBackfillCheckpoint struct {
	Cutoff   time.Time         `json:"cutoff"`
	After    *domain.DeviceKey `json:"after,omitempty"`
	Complete bool              `json:"complete"`
}

// DeviceEndpointBackfill schedules normal renders for devices that predate a stored cutoff.
type DeviceEndpointBackfill struct {
	devices     deviceservice.Service
	checkpoints checkpointservice.Service
	events      events.Service
	publisher   queues.QueueProducer
}

func NewDeviceEndpointBackfill(devices deviceservice.Service, checkpoints checkpointservice.Service, eventService events.Service, publisher queues.QueueProducer) (*DeviceEndpointBackfill, error) {
	if devices == nil || checkpoints == nil || eventService == nil || publisher == nil {
		return nil, errors.New("endpoint backfill requires device and checkpoint services, event delivery and a queue publisher")
	}
	return &DeviceEndpointBackfill{devices: devices, checkpoints: checkpoints, events: eventService, publisher: publisher}, nil
}

// EnqueueIfNeeded admits the scan with a durable cutoff and wakes it if incomplete.
func (b *DeviceEndpointBackfill) EnqueueIfNeeded(ctx context.Context) error {
	cp, previous, err := loadDeviceEndpointBackfillCheckpoint(ctx, b.checkpoints)
	if err != nil {
		return err
	}
	if previous != nil {
		if cp.Complete {
			return nil
		}
		return enqueueDeviceEndpointBackfill(ctx, b.publisher)
	}

	cutoff, status := b.checkpoints.GetDatabaseTime(ctx)
	if err := common.ApiStatusToErr(status); err != nil {
		return fmt.Errorf("get device backfill cutoff: %w", err)
	}
	applied, err := b.saveCheckpoint(ctx, nil, deviceEndpointBackfillCheckpoint{Cutoff: cutoff.UTC()})
	if err != nil {
		return err
	}
	if !applied {
		return resumeDeviceEndpointBackfill(ctx, b.checkpoints, b.publisher)
	}
	return enqueueDeviceEndpointBackfill(ctx, b.publisher)
}

func resumeDeviceEndpointBackfill(ctx context.Context, checkpoints checkpointservice.Service, publisher queues.QueueProducer) error {
	cp, previous, err := loadDeviceEndpointBackfillCheckpoint(ctx, checkpoints)
	if err != nil || previous == nil || cp.Complete {
		return err
	}
	return enqueueDeviceEndpointBackfill(ctx, publisher)
}

func loadDeviceEndpointBackfillCheckpoint(ctx context.Context, checkpoints checkpointservice.Service) (deviceEndpointBackfillCheckpoint, []byte, error) {
	var cp deviceEndpointBackfillCheckpoint
	data, status := checkpoints.GetCheckpoint(ctx, deviceEndpointBackfillConsumer, deviceEndpointBackfillKey)
	if status.Code == http.StatusNotFound {
		return cp, nil, nil
	}
	if err := common.ApiStatusToErr(status); err != nil {
		return cp, nil, fmt.Errorf("load device backfill checkpoint: %w", err)
	}
	if err := json.Unmarshal(data, &cp); err != nil {
		return cp, nil, fmt.Errorf("decode device backfill checkpoint: %w", err)
	}
	if cp.Cutoff.IsZero() {
		return cp, nil, errors.New("device backfill checkpoint is missing its cutoff")
	}
	return cp, data, nil
}

func (b *DeviceEndpointBackfill) saveCheckpoint(ctx context.Context, previous []byte, cp deviceEndpointBackfillCheckpoint) (bool, error) {
	data, err := json.Marshal(cp)
	if err != nil {
		return false, fmt.Errorf("encode device backfill checkpoint: %w", err)
	}
	applied, status := b.checkpoints.CompareAndSetCheckpoint(ctx, deviceEndpointBackfillConsumer, deviceEndpointBackfillKey, previous, data)
	if err := common.ApiStatusToErr(status); err != nil {
		return false, fmt.Errorf("save device backfill checkpoint: %w", err)
	}
	return applied, nil
}

// RunBatch delivers a bounded page and advances progress only through accepted events.
func (b *DeviceEndpointBackfill) RunBatch(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, deviceEndpointBackfillWorkTimeout)
	defer cancel()
	cp, previous, err := loadDeviceEndpointBackfillCheckpoint(ctx, b.checkpoints)
	if err != nil || previous == nil || cp.Complete {
		return err
	}
	page, err := b.devices.ListDeviceKeysForEndpointBackfill(ctx, cp.Cutoff, cp.After, deviceEndpointBackfillPageSize)
	if err != nil {
		return fmt.Errorf("list devices for endpoint backfill: %w", err)
	}
	accepted, deliveryErr := b.deliverPage(ctx, page)
	if accepted == 0 && len(page) > 0 {
		if deliveryErr != nil {
			return deliveryErr
		}
		return fmt.Errorf("insufficient time to advance device backfill: %w", context.DeadlineExceeded)
	}
	if accepted > 0 {
		cp.After = &page[accepted-1]
	}
	cp.Complete = accepted == len(page) && len(page) < deviceEndpointBackfillPageSize
	applied, err := b.saveCheckpoint(ctx, previous, cp)
	if err != nil {
		return errors.Join(deliveryErr, err)
	}
	if !applied {
		return nil
	}
	if deliveryErr != nil || cp.Complete {
		return deliveryErr
	}
	return enqueueDeviceEndpointBackfill(ctx, b.publisher)
}

func (b *DeviceEndpointBackfill) deliverPage(ctx context.Context, page []domain.DeviceKey) (int, error) {
	deadline, _ := ctx.Deadline()
	for i, key := range page {
		if time.Until(deadline) < deviceEndpointBackfillDeliveryTimeout+deviceEndpointBackfillSaveReserve {
			return i, nil
		}
		deliveryCtx, cancel := context.WithTimeout(ctx, deviceEndpointBackfillDeliveryTimeout)
		event := common.GetDependencyChangeDetectedEvent(deliveryCtx, domain.DeviceKind, key.Name, deviceEndpointBackfillResourceKey, "")
		err := b.events.CreateEventWithRetry(deliveryCtx, key.OrgID, event)
		cancel()
		if err != nil {
			return i, fmt.Errorf("enqueue endpoint backfill render for %s/%s: %w", key.OrgID, key.Name, err)
		}
	}
	return len(page), nil
}

func enqueueDeviceEndpointBackfill(ctx context.Context, publisher queues.QueueProducer) error {
	ctx, cancel := context.WithTimeout(ctx, deviceEndpointBackfillEnqueueTimeout)
	defer cancel()
	event := domain.GetBaseEvent(ctx, domain.OrganizationKind, deviceEndpointBackfillConsumer, EventReasonDeviceEndpointBackfillBatch, "Schedule endpoint backfill renders", nil)
	body, err := json.Marshal(worker_client.EventWithOrgId{OrgId: org.DefaultID, Event: *event})
	if err != nil {
		return fmt.Errorf("marshal device endpoint backfill batch: %w", err)
	}
	if err := publisher.Enqueue(ctx, body, time.Now().UnixMicro()); err != nil {
		return fmt.Errorf("enqueue device endpoint backfill batch: %w", err)
	}
	return nil
}
