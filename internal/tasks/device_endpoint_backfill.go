package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

const (
	deviceEndpointBackfillResourceKey = "oci:endpoint-backfill"
	deviceEndpointBackfillConsumer    = "device-endpoint-backfill/oci-v2"
	deviceEndpointBackfillWorkerKey   = "worker-compatible"
	deviceEndpointBackfillCutoffKey   = "cutoff"

	deviceEndpointBackfillDeliveryTimeout = 2 * time.Second
)

type deviceEndpointBackfillCheckpoint struct {
	Continue *string `json:"continue,omitempty"`
	Complete bool    `json:"complete"`
}

// DeviceEndpointBackfill schedules normal renders for devices that predate a stored cutoff.
type DeviceEndpointBackfill struct {
	devices         deviceservice.Service
	checkpoints     checkpointservice.Service
	events          events.Service
	checkIndexReady func(context.Context) error
	config          config.DeviceEndpointBackfillConfig
}

func NewDeviceEndpointBackfill(devices deviceservice.Service, checkpoints checkpointservice.Service, eventService events.Service, checkIndexReady func(context.Context) error, cfg config.DeviceEndpointBackfillConfig) (*DeviceEndpointBackfill, error) {
	if devices == nil || checkpoints == nil || eventService == nil || checkIndexReady == nil {
		return nil, errors.New("endpoint backfill requires device and checkpoint services, event delivery and an index readiness check")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &DeviceEndpointBackfill{devices: devices, checkpoints: checkpoints, events: eventService, checkIndexReady: checkIndexReady, config: cfg}, nil
}

// RegisterDeviceEndpointBackfillWorker records that a compatible renderer has started.
func RegisterDeviceEndpointBackfillWorker(ctx context.Context, checkpoints checkpointservice.Service) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, status := checkpoints.CompareAndSetCheckpoint(ctx, deviceEndpointBackfillConsumer, deviceEndpointBackfillWorkerKey, nil, []byte("true"))
	if err := common.ApiStatusToErr(status); err != nil {
		return fmt.Errorf("register worker compatibility for device endpoint backfill: %w", err)
	}
	return nil
}

// RunBatch advances one organization through the contiguous prefix of accepted events.
func (b *DeviceEndpointBackfill) RunBatch(ctx context.Context, orgID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, b.config.TimeBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	workCtx, cancelWork := context.WithDeadline(ctx, deadline.Add(-config.DeviceEndpointBackfillSaveReserve))
	defer cancelWork()

	key := "org/" + orgID.String()
	previous, err := b.readCheckpoint(workCtx, key)
	if err != nil {
		return err
	}
	var cp deviceEndpointBackfillCheckpoint
	if previous != nil {
		if err := json.Unmarshal(previous, &cp); err != nil {
			return fmt.Errorf("decode device endpoint backfill progress: %w", err)
		}
		if cp.Complete {
			return nil
		}
	}
	cutoff, err := b.loadCutoff(workCtx)
	if err != nil || cutoff.IsZero() {
		return err
	}
	page, status := b.devices.ListDevices(workCtx, orgID, domain.ListDevicesParams{
		Continue:      cp.Continue,
		Limit:         lo.ToPtr(b.config.PageSize),
		FieldSelector: lo.ToPtr("metadata.creationTimestamp<=" + cutoff.UTC().Format(time.RFC3339Nano)),
	}, nil)
	if err := common.ApiStatusToErr(status); err != nil {
		return fmt.Errorf("list devices for endpoint backfill: %w", err)
	}

	accepted, deliveryErr := b.deliverPage(workCtx, orgID, page.Items)
	if accepted == len(page.Items) {
		cp.Continue = page.Metadata.Continue
		cp.Complete = cp.Continue == nil
	} else if accepted == 0 {
		return deliveryErr
	} else {
		// A name continuation includes the named device when it still matches the list.
		remaining := int64(len(page.Items)-accepted) + lo.FromPtr(page.Metadata.RemainingItemCount)
		cp.Continue = store.BuildContinueString([]string{*page.Items[accepted].Metadata.Name}, remaining)
	}
	_, saveErr := b.saveCheckpoint(ctx, key, previous, cp)
	return errors.Join(deliveryErr, saveErr)
}

func (b *DeviceEndpointBackfill) deliverPage(ctx context.Context, orgID uuid.UUID, devices []domain.Device) (int, error) {
	for i, device := range devices {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		name := *device.Metadata.Name
		deliveryCtx, cancel := context.WithTimeout(ctx, deviceEndpointBackfillDeliveryTimeout)
		event := common.GetDependencyChangeDetectedEvent(deliveryCtx, domain.ReferenceTo(domain.DeviceKind, &device.Metadata), deviceEndpointBackfillResourceKey, "")
		err := b.events.CreateEventWithRetry(deliveryCtx, orgID, event)
		cancel()
		if err != nil {
			return i, fmt.Errorf("enqueue endpoint backfill render for %s/%s: %w", orgID, name, err)
		}
	}
	return len(devices), nil
}

func (b *DeviceEndpointBackfill) loadCutoff(ctx context.Context) (time.Time, error) {
	data, err := b.readCheckpoint(ctx, deviceEndpointBackfillCutoffKey)
	if err != nil {
		return time.Time{}, err
	}
	if data == nil {
		marker, err := b.readCheckpoint(ctx, deviceEndpointBackfillWorkerKey)
		if err != nil || marker == nil {
			return time.Time{}, err
		}
		if err := b.checkIndexReady(ctx); err != nil {
			return time.Time{}, fmt.Errorf("check endpoint index readiness for backfill: %w", err)
		}
		cutoff, status := b.checkpoints.GetDatabaseTime(ctx)
		if err := common.ApiStatusToErr(status); err != nil {
			return time.Time{}, fmt.Errorf("get device endpoint backfill cutoff: %w", err)
		}
		applied, err := b.saveCheckpoint(ctx, deviceEndpointBackfillCutoffKey, nil, cutoff.UTC())
		if err != nil || applied {
			return cutoff, err
		}
		data, err = b.readCheckpoint(ctx, deviceEndpointBackfillCutoffKey)
		if err != nil {
			return time.Time{}, err
		}
	}
	var cutoff time.Time
	if err := json.Unmarshal(data, &cutoff); err != nil {
		return time.Time{}, fmt.Errorf("decode device endpoint backfill cutoff: %w", err)
	}
	if cutoff.IsZero() {
		return time.Time{}, errors.New("device endpoint backfill cutoff is zero")
	}
	return cutoff, nil
}

func (b *DeviceEndpointBackfill) readCheckpoint(ctx context.Context, key string) ([]byte, error) {
	data, status := b.checkpoints.GetCheckpoint(ctx, deviceEndpointBackfillConsumer, key)
	if status.Code == http.StatusNotFound {
		return nil, nil
	}
	if err := common.ApiStatusToErr(status); err != nil {
		return nil, fmt.Errorf("read device endpoint backfill checkpoint %s: %w", key, err)
	}
	return data, nil
}

func (b *DeviceEndpointBackfill) saveCheckpoint(ctx context.Context, key string, previous []byte, value any) (bool, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return false, fmt.Errorf("encode device endpoint backfill checkpoint %s: %w", key, err)
	}
	applied, status := b.checkpoints.CompareAndSetCheckpoint(ctx, deviceEndpointBackfillConsumer, key, previous, data)
	if err := common.ApiStatusToErr(status); err != nil {
		return false, fmt.Errorf("save device endpoint backfill checkpoint %s: %w", key, err)
	}
	return applied, nil
}
