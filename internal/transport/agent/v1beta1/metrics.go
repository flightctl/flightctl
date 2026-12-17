package agenttransportv1beta1

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	agentStatusReadMeterName = "flightctl.transport.agent"
	// The Prometheus exporter appends _total to counter instruments, so the
	// exported series is flightctl_agent_status_read_total.
	agentStatusReadMetricName = "flightctl_agent_status_read"

	agentStatusReadResultSuccess      = "success"
	agentStatusReadResultNotFound     = "not_found"
	agentStatusReadResultUnauthorized = "unauthorized"
	agentStatusReadResultError        = "error"
)

// observeAgentStatusRead records the outcome of an agent device status read.
// It uses the global meter provider, so the call is a no-op when metrics are
// not configured.
func observeAgentStatusRead(result string) {
	counter, err := otel.Meter(agentStatusReadMeterName).Int64Counter(
		agentStatusReadMetricName,
		metric.WithDescription("Total number of agent device status reads by result."),
	)
	if err != nil {
		return
	}
	counter.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("result", result),
	))
}
