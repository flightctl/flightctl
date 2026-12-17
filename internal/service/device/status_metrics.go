package device

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	agentStatusWriteMeterName = "flightctl.service.device"
	// The Prometheus exporter appends _total to counter instruments, so the
	// exported series is flightctl_agent_status_write_total.
	agentStatusWriteMetricName = "flightctl_agent_status_write"

	agentStatusWriteResultAccepted = "accepted"
	agentStatusWriteResultRejected = "rejected"

	agentStatusWriteReasonStaleStatusVersion               = "stale_status_version"
	agentStatusWriteReasonEnrollmentHookTransitionConflict = "enrollment_hook_transition_conflict"
	agentStatusWriteReasonLegacyNoStatusVersion            = "legacy_no_status_version"
	agentStatusWriteReasonLegacyStatusPatch                = "legacy_status_patch"
)

// observeAgentStatusWrite records the outcome of an agent device status write.
// It uses the global meter provider, so the call is a no-op when metrics are
// not configured.
func observeAgentStatusWrite(result, reason string) {
	counter, err := otel.Meter(agentStatusWriteMeterName).Int64Counter(
		agentStatusWriteMetricName,
		metric.WithDescription("Total number of agent device status writes by result and reason."),
	)
	if err != nil {
		return
	}
	counter.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("result", result),
		attribute.String("reason", reason),
	))
}
