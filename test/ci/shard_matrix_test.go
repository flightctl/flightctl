package ci_test

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/test/ci"
	"github.com/stretchr/testify/require"
)

// The specs are assigned to shards by one job and run by another. A shard that
// the first one plans for and the second one never starts would silently drop
// its specs.
func TestEveryPlannedShardRuns(t *testing.T) {
	wf, err := ci.LoadWorkflow(ci.PRE2ETestingWorkflow)
	require.NoError(t, err)
	discover, ok := wf.Job("discover-e2e-tests")
	require.True(t, ok)
	run, ok := wf.Job("e2e-tests")
	require.True(t, ok)

	planned := map[any]any{}
	for _, entry := range discover.Strategy.Matrix.Include {
		planned[entry["label_filter"]] = entry["ginkgo_total_nodes"]
	}
	require.NotEmpty(t, planned)

	for _, entry := range run.Strategy.Matrix.Include {
		filter := entry["label_filter"].(string)
		t.Run("When the filter is "+filter+" it should start every planned shard", func(t *testing.T) {
			total := entry["ginkgo_total_nodes"].(int)
			require.Equal(t, planned[filter], total)

			var nodes, want []int
			require.NoError(t, json.Unmarshal([]byte(entry["ginkgo_nodes"].(string)), &nodes))
			for node := 1; node <= total; node++ {
				want = append(want, node)
			}
			require.Equal(t, want, nodes)
		})
		// A second entry for the same filter then fails too.
		delete(planned, filter)
	}
	require.Empty(t, planned, "filters whose shards never start")
}
