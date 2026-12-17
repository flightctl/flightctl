package device

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestObserveAgentStatusWriteRecordsResultAndReason(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	observeAgentStatusWrite(agentStatusWriteResultAccepted, "")
	observeAgentStatusWrite(agentStatusWriteResultAccepted, agentStatusWriteReasonLegacyNoStatusVersion)
	observeAgentStatusWrite(agentStatusWriteResultAccepted, agentStatusWriteReasonLegacyStatusPatch)
	observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonStaleStatusVersion)
	observeAgentStatusWrite(agentStatusWriteResultRejected, agentStatusWriteReasonEnrollmentHookTransitionConflict)

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))

	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != agentStatusWriteMetricName {
				continue
			}
			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok, "expected an int64 sum, got %T", instrument.Data)
			for _, point := range sum.DataPoints {
				result, _ := point.Attributes.Value(attribute.Key("result"))
				reason, _ := point.Attributes.Value(attribute.Key("reason"))
				counts[result.AsString()+"/"+reason.AsString()] += point.Value
			}
		}
	}
	require.Equal(t, map[string]int64{
		"accepted/":                                    1,
		"accepted/legacy_no_status_version":            1,
		"accepted/legacy_status_patch":                 1,
		"rejected/stale_status_version":                1,
		"rejected/enrollment_hook_transition_conflict": 1,
	}, counts)
}

func TestPatchDeviceStatusRecordsAdapterMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 200)

	patch := patchEnrollmentHookStatus(enrollmentHooksConditionPath(t, st, orgId), domain.ConditionStatusTrue, domain.EnrollmentHooksReasonSucceeded, "hooks completed")
	_, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, true)
	require.Equal(t, int32(http.StatusOK), status.Code, status.Message)

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != agentStatusWriteMetricName {
				continue
			}
			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range sum.DataPoints {
				result, _ := point.Attributes.Value(attribute.Key("result"))
				reason, _ := point.Attributes.Value(attribute.Key("reason"))
				counts[result.AsString()+"/"+reason.AsString()] += point.Value
			}
		}
	}
	require.Equal(t, int64(1), counts["accepted/legacy_status_patch"])
}

func TestReplaceDeviceStatusRecordsWriteMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	condition := pendingEnrollmentHookCondition(time.Now().UTC())
	seedEnrollmentHookDevice(t, st, orgId, &condition, nil, 300)

	staleVersion := int64(300)
	_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(nil, &staleVersion), true)
	require.Equal(t, int32(http.StatusConflict), status.Code)
	require.Equal(t, domain.StatusReasonStaleStatusVersion, status.Reason)

	_, status = svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(nil, nil), true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	succeeded := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusSucceeded, ObservedAt: time.Now().UTC()}
	nextVersion := int64(301)
	_, status = svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(succeeded, &nextVersion), true)
	require.Equal(t, int32(http.StatusOK), status.Code)

	conflicting := &domain.EnrollmentHookOutcome{Status: domain.EnrollmentHookOutcomeStatusFailed, ObservedAt: time.Now().UTC()}
	conflictVersion := int64(302)
	_, status = svc.ReplaceDeviceStatus(ctx, orgId, "foo", enrollmentHookStatusWrite(conflicting, &conflictVersion), true)
	require.Equal(t, int32(http.StatusConflict), status.Code)
	require.Equal(t, domain.StatusReasonEnrollmentHookTransitionConflict, status.Reason)

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != agentStatusWriteMetricName {
				continue
			}
			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range sum.DataPoints {
				result, _ := point.Attributes.Value(attribute.Key("result"))
				reason, _ := point.Attributes.Value(attribute.Key("reason"))
				counts[result.AsString()+"/"+reason.AsString()] += point.Value
			}
		}
	}
	require.Equal(t, int64(1), counts["rejected/stale_status_version"])
	require.Equal(t, int64(1), counts["accepted/legacy_no_status_version"])
	require.Equal(t, int64(1), counts["accepted/"])
	require.Equal(t, int64(1), counts["rejected/enrollment_hook_transition_conflict"])
}
