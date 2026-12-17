package agenttransportv1beta1

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestObserveAgentStatusReadRecordsResult(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	for _, result := range []string{
		agentStatusReadResultSuccess,
		agentStatusReadResultNotFound,
		agentStatusReadResultUnauthorized,
		agentStatusReadResultError,
	} {
		observeAgentStatusRead(result)
	}

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != agentStatusReadMetricName {
				continue
			}
			sum, ok := instrument.Data.(metricdata.Sum[int64])
			require.True(t, ok, "expected an int64 sum, got %T", instrument.Data)
			for _, point := range sum.DataPoints {
				result, _ := point.Attributes.Value(attribute.Key("result"))
				counts[result.AsString()] += point.Value
			}
		}
	}
	require.Equal(t, map[string]int64{
		"success":      1,
		"not_found":    1,
		"unauthorized": 1,
		"error":        1,
	}, counts)
}
