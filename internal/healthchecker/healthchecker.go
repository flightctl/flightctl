package healthchecker

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
)

const (
	saveInterval         = 15 * time.Second
	maxPendingNames      = 1500
	heartbeatChannelSize = 5000
)

// DeviceHealthchecker persists device heartbeats.
type DeviceHealthchecker interface {
	Healthcheck(ctx context.Context, orgId uuid.UUID, names []string) error
}

type Healthchecker struct {
	log     logrus.FieldLogger
	devices DeviceHealthchecker
	input   chan heartbeatRequest
}

func New(devices DeviceHealthchecker, log logrus.FieldLogger) (*Healthchecker, error) {
	if devices == nil {
		return nil, fmt.Errorf("health checker requires a device store")
	}
	return &Healthchecker{
		log:     log,
		devices: devices,
		input:   make(chan heartbeatRequest, heartbeatChannelSize),
	}, nil
}

// Start runs the health checker. The returned function stops it and waits for any writes to finish.
func (h *Healthchecker) Start(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.work(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

type heartbeatRequest struct {
	orgId uuid.UUID
	name  string
}

func (h *Healthchecker) save(ctx context.Context, orgId uuid.UUID, names []string) {
	if len(names) == 0 {
		return
	}
	ctx, span := startSpan(ctx, "HealthcheckDevice")
	defer span.End()
	err := h.devices.Healthcheck(ctx, orgId, names)
	if err != nil {
		h.log.Errorf("HealthcheckDevice failed for %s: %v", orgId, err)
	}
}

func (h *Healthchecker) work(ctx context.Context) {
	h.log.Info("starting healthcheck worker")
	defer h.log.Info("healthcheck worker stopped")
	pending := make(map[uuid.UUID][]string)

	ticker := time.NewTicker(saveInterval)
	defer ticker.Stop()
	for {
		select {
		case req := <-h.input:
			pending[req.orgId] = append(pending[req.orgId], req.name)
			if len(pending[req.orgId]) < maxPendingNames {
				continue
			}
		case <-ticker.C:
		case <-ctx.Done():
			h.log.Info("Healthcheck worker context cancelled, stopping")
			return
		}
		for orgId := range pending {
			h.save(ctx, orgId, pending[orgId])
		}
		pending = make(map[uuid.UUID][]string)
		ticker.Reset(saveInterval)
	}
}

func (h *Healthchecker) Add(ctx context.Context, orgId uuid.UUID, name string) error {
	select {
	case h.input <- heartbeatRequest{orgId: orgId, name: name}:
	default:
		h.log.Errorf("Healthcheck channel is full, dropping request for %s in org %s", name, orgId)
		return fmt.Errorf("healthcheck channel is full, dropping request for %s in org %s", name, orgId)
	}
	return nil
}

func startSpan(ctx context.Context, method string) (context.Context, trace.Span) {
	return tracing.StartSpan(ctx, "flightctl/healthcheck", method)
}
