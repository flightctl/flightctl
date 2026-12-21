package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestStatusVersionCollector(t *testing.T) {
	collector := NewStatusVersionCollector()
	collector.Observe(4294967297)
	require.Equal(t, float64(4294967297), testutil.ToFloat64(collector))
}
