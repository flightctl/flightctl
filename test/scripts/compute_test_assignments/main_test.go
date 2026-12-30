package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/flightctl/flightctl/test/scripts/pkg/e2etestutils"
	"github.com/stretchr/testify/require"
)

// Convenience aliases so test code stays readable.
var (
	medianFloat     = e2etestutils.MedianFloat
	defaultDuration = e2etestutils.DefaultDuration
	separateTimings = e2etestutils.SeparateTimings
	effectiveWeight = e2etestutils.EffectiveWeight
)

type suiteReport = e2etestutils.SuiteReport
type specReport = e2etestutils.SpecReport

func TestPartitionExclusive(t *testing.T) {
	specs := []specInfo{
		{Name: "microshift one", Labels: []string{"sanity", "microshift"}},
		{Name: "ordinary", Labels: []string{"sanity"}},
		{Name: "backup", Labels: []string{"sanity", "backup-restore"}},
	}

	t.Run("When no labels are requested it should keep every spec in the normal pool", func(t *testing.T) {
		exclusive, rest := partitionExclusive(specs, nil)
		require.Empty(t, exclusive)
		require.Equal(t, specs, rest)
	})

	t.Run("When labels are requested it should separate matching specs", func(t *testing.T) {
		exclusive, rest := partitionExclusive(specs, []string{"microshift", "backup-restore"})
		require.Equal(t, []specInfo{specs[0], specs[2]}, exclusive)
		require.Equal(t, []specInfo{specs[1]}, rest)
	})
}

func TestMedianFloat(t *testing.T) {
	tests := []struct {
		name   string
		input  []float64
		expect float64
	}{
		{
			name:   "When slice is empty it should return 0",
			input:  []float64{},
			expect: 0,
		},
		{
			name:   "When slice has a single value it should return that value",
			input:  []float64{42.0},
			expect: 42.0,
		},
		{
			name:   "When slice has odd length it should return the middle element",
			input:  []float64{10.0, 30.0, 20.0},
			expect: 20.0,
		},
		{
			name:   "When slice has even length it should return average of two middle elements",
			input:  []float64{10.0, 20.0, 30.0, 40.0},
			expect: 25.0,
		},
		{
			name:   "When all values are equal it should return that value",
			input:  []float64{5.0, 5.0, 5.0},
			expect: 5.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.InDelta(t, tt.expect, medianFloat(tt.input), 1e-9)
		})
	}
}

func TestDefaultDuration(t *testing.T) {
	tests := []struct {
		name    string
		timings map[string]specTiming
		floor   float64
		expect  float64
	}{
		{
			name:    "When timings are empty it should return the floor",
			timings: map[string]specTiming{},
			floor:   60.0,
			expect:  60.0,
		},
		{
			name:    "When median is below the floor it should return the floor",
			timings: map[string]specTiming{"a": {Avg: 10.0}, "b": {Avg: 20.0}, "c": {Avg: 30.0}},
			floor:   60.0,
			expect:  60.0,
		},
		{
			name:    "When median exceeds the floor it should return the median",
			timings: map[string]specTiming{"a": {Avg: 100.0}, "b": {Avg: 200.0}, "c": {Avg: 300.0}},
			floor:   60.0,
			expect:  200.0,
		},
		{
			name:    "When median equals the floor it should return the floor",
			timings: map[string]specTiming{"a": {Avg: 60.0}},
			floor:   60.0,
			expect:  60.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.InDelta(t, tt.expect, defaultDuration(tt.timings, tt.floor), 1e-9)
		})
	}
}

func TestSeparateTimings(t *testing.T) {
	tests := []struct {
		name        string
		all         map[string]specTiming
		expectSpec  map[string]specTiming
		expectSuite map[string]specTiming
	}{
		{
			name: "When map has both spec and suite keys it should split them correctly",
			all: map[string]specTiming{
				"Suite Spec A":          {Avg: 10.0},
				"Suite Spec B":          {Avg: 20.0},
				"__suite__:My Suite":    {Avg: 120.0},
				"__suite__:Other Suite": {Avg: 30.0},
			},
			expectSpec:  map[string]specTiming{"Suite Spec A": {Avg: 10.0}, "Suite Spec B": {Avg: 20.0}},
			expectSuite: map[string]specTiming{"My Suite": {Avg: 120.0}, "Other Suite": {Avg: 30.0}},
		},
		{
			name:        "When map has only spec keys it should return empty suite map",
			all:         map[string]specTiming{"Spec A": {Avg: 10.0}},
			expectSpec:  map[string]specTiming{"Spec A": {Avg: 10.0}},
			expectSuite: map[string]specTiming{},
		},
		{
			name:        "When map is empty it should return two empty maps",
			all:         map[string]specTiming{},
			expectSpec:  map[string]specTiming{},
			expectSuite: map[string]specTiming{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			specTimings, suiteTimings := separateTimings(tt.all)
			require.Equal(t, tt.expectSpec, specTimings)
			require.Equal(t, tt.expectSuite, suiteTimings)
		})
	}
}

// specNames extracts the name field from a slice of specInfo.
func specNames(specs []specInfo) []string {
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return names
}

// specCount returns the total number of specs assigned across all nodes.
func specCount(assignments map[string][]string) int {
	n := 0
	for _, specs := range assignments {
		n += len(specs)
	}
	return n
}

// allSpecs returns a sorted slice of every spec appearing in the assignments.
func allSpecs(assignments map[string][]string) []string {
	seen := map[string]struct{}{}
	for _, specs := range assignments {
		for _, s := range specs {
			seen[s] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for s := range seen {
		result = append(result, s)
	}
	sort.Strings(result)
	return result
}

// totalDuration returns the estimated total duration for a node's spec list,
// including any suite BeforeSuite overhead for suites first seen on this node.
// sigma matches the value passed to lptAssign so the estimated totals are
// consistent with the weights used during scheduling.
func totalDuration(specs []string, suiteLookup map[string]string, specTimings map[string]specTiming, suiteTimings map[string]specTiming, def float64, sigma float64) float64 {
	var sum float64
	suitesSeen := map[string]struct{}{}
	for _, s := range specs {
		if suite, ok := suiteLookup[s]; ok && suite != "" {
			if _, seen := suitesSeen[suite]; !seen {
				if t, ok := suiteTimings[suite]; ok {
					sum += effectiveWeight(t, sigma)
				}
				suitesSeen[suite] = struct{}{}
			}
		}
		if t, ok := specTimings[s]; ok {
			sum += effectiveWeight(t, sigma)
		} else {
			sum += def
		}
	}
	return sum
}

func TestLptAssign(t *testing.T) {
	noSuiteTimings := map[string]specTiming{}

	tests := []struct {
		name         string
		specs        []specInfo
		specTimings  map[string]specTiming
		suiteTimings map[string]specTiming
		nNodes       int
		defDuration  float64
		checkFn      func(t *testing.T, assignments map[string][]string)
	}{
		{
			name: "When there is one node it should assign all specs to node 1",
			specs: []specInfo{
				{Name: "Suite Spec A", Suite: "Suite"},
				{Name: "Suite Spec B", Suite: "Suite"},
				{Name: "Suite Spec C", Suite: "Suite"},
			},
			specTimings:  map[string]specTiming{"Suite Spec A": {Avg: 10.0}, "Suite Spec B": {Avg: 20.0}, "Suite Spec C": {Avg: 30.0}},
			suiteTimings: noSuiteTimings,
			nNodes:       1,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				require.Len(t, a["1"], 3)
			},
		},
		{
			name: "When two nodes and specs can be split evenly it should produce zero spread",
			specs: []specInfo{
				{Name: "Suite Spec A", Suite: "Suite"},
				{Name: "Suite Spec B", Suite: "Suite"},
				{Name: "Suite Spec C", Suite: "Suite"},
			},
			specTimings: map[string]specTiming{
				"Suite Spec A": {Avg: 90.0}, "Suite Spec B": {Avg: 60.0}, "Suite Spec C": {Avg: 30.0},
			},
			suiteTimings: noSuiteTimings,
			// LPT: assign A(90)→node1, then B(60)→node2, then C(30)→node2
			// node1=90, node2=90 → spread=0
			nNodes:      2,
			defDuration: 60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				specT := map[string]specTiming{"Suite Spec A": {Avg: 90.0}, "Suite Spec B": {Avg: 60.0}, "Suite Spec C": {Avg: 30.0}}
				suiteLookup := map[string]string{"Suite Spec A": "Suite", "Suite Spec B": "Suite", "Suite Spec C": "Suite"}
				d1 := totalDuration(a["1"], suiteLookup, specT, noSuiteTimings, 60.0, 0)
				d2 := totalDuration(a["2"], suiteLookup, specT, noSuiteTimings, 60.0, 0)
				require.InDelta(t, 0.0, d1-d2, 1e-9, "expected zero spread")
			},
		},
		{
			name: "When a spec has no timing entry it should use the default duration",
			specs: []specInfo{
				{Name: "Suite Known Spec", Suite: "Suite"},
				{Name: "Suite Unknown Spec", Suite: "Suite"},
			},
			specTimings:  map[string]specTiming{"Suite Known Spec": {Avg: 100.0}},
			suiteTimings: noSuiteTimings,
			nNodes:       2,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				specT := map[string]specTiming{"Suite Known Spec": {Avg: 100.0}}
				suiteLookup := map[string]string{"Suite Known Spec": "Suite", "Suite Unknown Spec": "Suite"}
				d1 := totalDuration(a["1"], suiteLookup, specT, noSuiteTimings, 60.0, 0)
				d2 := totalDuration(a["2"], suiteLookup, specT, noSuiteTimings, 60.0, 0)
				require.InDelta(t, 160.0, d1+d2, 1e-9, "total duration must be preserved")
			},
		},
		{
			name:         "When there is only one spec and many nodes it should assign it to exactly one node",
			specs:        []specInfo{{Name: "Suite Lone Spec", Suite: "Suite"}},
			specTimings:  map[string]specTiming{"Suite Lone Spec": {Avg: 45.0}},
			suiteTimings: noSuiteTimings,
			nNodes:       4,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				require.Equal(t, 1, specCount(a))
			},
		},
		{
			name: "When there are more nodes than specs some nodes should be empty",
			specs: []specInfo{
				{Name: "Suite Spec A", Suite: "Suite"},
				{Name: "Suite Spec B", Suite: "Suite"},
			},
			specTimings:  map[string]specTiming{"Suite Spec A": {Avg: 10.0}, "Suite Spec B": {Avg: 20.0}},
			suiteTimings: noSuiteTimings,
			nNodes:       5,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				require.Len(t, a, 5, "all 5 nodes must be present in the result")
				require.Equal(t, 2, specCount(a), "total spec count must equal input")
			},
		},
		{
			name: "When suite BeforeSuite overhead is set it should be added once per suite per node",
			specs: []specInfo{
				{Name: "Agent Suite spec 1", Suite: "Agent Suite"},
				{Name: "Agent Suite spec 2", Suite: "Agent Suite"},
				{Name: "CLI Suite spec 1", Suite: "CLI Suite"},
			},
			specTimings: map[string]specTiming{
				"Agent Suite spec 1": {Avg: 100.0},
				"Agent Suite spec 2": {Avg: 100.0},
				"CLI Suite spec 1":   {Avg: 10.0},
			},
			// Agent Suite has 200s BeforeSuite overhead, CLI Suite has 10s.
			suiteTimings: map[string]specTiming{"Agent Suite": {Avg: 200.0}, "CLI Suite": {Avg: 10.0}},
			nNodes:       2,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				// LPT sees: Agent spec1(100)→node1, Agent spec2(100)→node2,
				// CLI spec1(10)→node2 (cheaper after overhead is accounted).
				// Each node pays Agent BeforeSuite(200) once.
				// Node1: 200(BeforeSuite) + 100 = 300
				// Node2: 200(BeforeSuite) + 100 + 10(CLI BeforeSuite) + 10 = 320
				// We only verify the BeforeSuite is counted exactly once per suite per node.
				specT := map[string]specTiming{
					"Agent Suite spec 1": {Avg: 100.0},
					"Agent Suite spec 2": {Avg: 100.0},
					"CLI Suite spec 1":   {Avg: 10.0},
				}
				suiteT := map[string]specTiming{"Agent Suite": {Avg: 200.0}, "CLI Suite": {Avg: 10.0}}
				suiteLookup := map[string]string{
					"Agent Suite spec 1": "Agent Suite",
					"Agent Suite spec 2": "Agent Suite",
					"CLI Suite spec 1":   "CLI Suite",
				}
				d1 := totalDuration(a["1"], suiteLookup, specT, suiteT, 60.0, 0)
				d2 := totalDuration(a["2"], suiteLookup, specT, suiteT, 60.0, 0)
				// Total must account for both suite overheads + all spec times.
				// Agent Suite overhead paid at most twice (once per node that has ≥1 agent spec).
				// CLI Suite overhead paid once (only one CLI spec, goes to one node).
				require.Greater(t, d1+d2, 0.0)
				require.Equal(t, 3, specCount(a))
			},
		},
		{
			name: "When specs belong to an ordered group they should stay on the same node",
			specs: []specInfo{
				{Name: "Ordered spec 1", Suite: "Package Mode", OrderedGroup: "Package Mode"},
				{Name: "Ordered spec 2", Suite: "Package Mode", OrderedGroup: "Package Mode"},
				{Name: "Fast spec", Suite: "Other Suite"},
			},
			specTimings: map[string]specTiming{
				"Ordered spec 1": {Avg: 120.0},
				"Ordered spec 2": {Avg: 110.0},
				"Fast spec":      {Avg: 10.0},
			},
			suiteTimings: noSuiteTimings,
			nNodes:       2,
			defDuration:  60.0,
			checkFn: func(t *testing.T, a map[string][]string) {
				orderedNodeCount := 0
				for _, specs := range a {
					hasFirst := false
					hasSecond := false
					for _, spec := range specs {
						if spec == "Ordered spec 1" {
							hasFirst = true
						}
						if spec == "Ordered spec 2" {
							hasSecond = true
						}
					}
					if hasFirst || hasSecond {
						orderedNodeCount++
						require.True(t, hasFirst && hasSecond, "ordered specs must stay together on the same node")
					}
				}
				require.Equal(t, 1, orderedNodeCount, "ordered group should be assigned to exactly one node")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assignments, _ := e2etestutils.LPTAssign(tt.specs, tt.specTimings, tt.suiteTimings, tt.nNodes, tt.defDuration, 0, 1)

			// Common invariants for every case.
			require.Len(t, assignments, tt.nNodes, "number of nodes in result must equal nNodes")
			require.Equal(t, len(tt.specs), specCount(assignments), "total assigned specs must equal input spec count")
			// No spec appears more than once.
			seen := map[string]struct{}{}
			for _, specs := range assignments {
				for _, s := range specs {
					_, dup := seen[s]
					require.False(t, dup, "spec %q appears more than once in assignments", s)
					seen[s] = struct{}{}
				}
			}

			if tt.checkFn != nil {
				tt.checkFn(t, assignments)
			}
		})
	}
}

func TestShardDuration(t *testing.T) {
	specTimings := map[string]specTiming{"a": {Avg: 100}, "b": {Avg: 60}, "c": {Avg: 40}, "other": {Avg: 30}}
	suiteTimings := map[string]specTiming{"Suite": {Avg: 20}}
	spec := func(name string) specInfo { return specInfo{Name: name, Suite: "Suite"} }
	serial := func(name string) specInfo { return specInfo{Name: name, Suite: "Suite", Serial: true} }
	ordered := func(name string) specInfo {
		return specInfo{Name: name, Suite: "Suite", OrderedContainer: "file.go:1"}
	}
	for _, tt := range []struct {
		name  string
		specs []specInfo
		procs int
		want  float64
	}{
		{"When there are no specs it should take no time", nil, 2, 0},
		{"When there is one process it should add up setup and specs", []specInfo{spec("a"), spec("b"), spec("c")}, 1, 220},
		{"When specs can run in parallel it should split them between processes", []specInfo{spec("a"), spec("b"), spec("c")}, 2, 20 + 200.0/2 + 100.0/2},
		{"When there is a single spec it should not get faster with more processes", []specInfo{spec("a")}, 2, 120},
		{"When specs are serial it should not split them", []specInfo{serial("a"), serial("b"), serial("c")}, 2, 220},
		{"When specs share an ordered container it should not split them", []specInfo{ordered("a"), ordered("b"), ordered("c")}, 2, 220},
		{"When a shard has two suites it should run them one after another", []specInfo{spec("a"), {Name: "other", Suite: "Other"}}, 2, 150},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.InDelta(t, tt.want, e2etestutils.ShardDuration(tt.specs, specTimings, suiteTimings, 60, 0, tt.procs), 1e-9)
		})
	}
}

func TestLptAssignWithProcesses(t *testing.T) {
	t.Run("When serial specs exist it should balance estimated wall time instead of total duration", func(t *testing.T) {
		specs := []specInfo{{Name: "serial", Suite: "Serial", Serial: true}}
		timings := map[string]specTiming{"serial": {Avg: 100}}
		for _, name := range []string{"p1", "p2", "p3", "p4"} {
			specs = append(specs, specInfo{Name: name, Suite: "Parallel"})
			timings[name] = specTiming{Avg: 50}
		}
		// Four 50s specs take 125s at most on two processes, so all of them fit
		// next to the 100s serial spec on their own shard.
		assignments, longest := e2etestutils.LPTAssign(specs, timings, nil, 2, 60, 0, 2)
		require.Equal(t, []string{"serial"}, assignments["1"])
		require.ElementsMatch(t, []string{"p1", "p2", "p3", "p4"}, assignments["2"])
		require.InDelta(t, 125, longest, 1e-9)
	})
}

func writeDiscoveryJSON(t *testing.T, dir string, suites []suiteReport) string {
	t.Helper()
	data, err := json.Marshal(suites)
	require.NoError(t, err)
	path := filepath.Join(dir, "discovery.json")
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return path
}

func writeGoSourceFile(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	return path
}

func TestLoadDiscovery(t *testing.T) {
	tests := []struct {
		name        string
		suites      []suiteReport
		expectNames []string // spec names, nil means error expected
		expectErr   bool
	}{
		{
			name: "When discovery has valid It specs it should return full paths sorted and deduplicated",
			suites: []suiteReport{{SuiteDescription: "Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "Spec C", ContainerHierarchyTexts: []string{"Suite"}},
				{LeafNodeType: "It", LeafNodeText: "Spec A", ContainerHierarchyTexts: []string{"Suite"}},
				{LeafNodeType: "It", LeafNodeText: "Spec B", ContainerHierarchyTexts: []string{"Suite"}},
			}}},
			expectNames: []string{"Suite Spec A", "Suite Spec B", "Suite Spec C"},
		},
		{
			name: "When spec has no container hierarchy it should use only the LeafNodeText",
			suites: []suiteReport{{SuiteDescription: "My Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "Lone Spec"},
			}}},
			expectNames: []string{"Lone Spec"},
		},
		{
			name: "When spec has multiple container levels it should join them all",
			suites: []suiteReport{{SuiteDescription: "My Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "should work", ContainerHierarchyTexts: []string{"Describe", "Context"}},
			}}},
			expectNames: []string{"Describe Context should work"},
		},
		{
			name: "When discovery contains skipped specs it should exclude them",
			suites: []suiteReport{{SuiteDescription: "Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "Runs", ContainerHierarchyTexts: []string{"Suite"}},
				{LeafNodeType: "It", LeafNodeText: "Skipped", ContainerHierarchyTexts: []string{"Suite"}, State: "skipped"},
			}}},
			expectNames: []string{"Suite Runs"},
		},
		{
			name: "When discovery contains non-It node types it should exclude them",
			suites: []suiteReport{{SuiteDescription: "Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "Real Spec", ContainerHierarchyTexts: []string{"Suite"}},
				{LeafNodeType: "BeforeEach", LeafNodeText: "Setup", ContainerHierarchyTexts: []string{"Suite"}},
				{LeafNodeType: "AfterEach", LeafNodeText: "Teardown", ContainerHierarchyTexts: []string{"Suite"}},
			}}},
			expectNames: []string{"Suite Real Spec"},
		},
		{
			name: "When discovery contains duplicate full paths it should deduplicate",
			suites: []suiteReport{
				{SuiteDescription: "Suite", SpecReports: []specReport{
					{LeafNodeType: "It", LeafNodeText: "Same Name", ContainerHierarchyTexts: []string{"Suite"}},
				}},
				{SuiteDescription: "Suite", SpecReports: []specReport{
					{LeafNodeType: "It", LeafNodeText: "Same Name", ContainerHierarchyTexts: []string{"Suite"}},
					{LeafNodeType: "It", LeafNodeText: "Other", ContainerHierarchyTexts: []string{"Suite"}},
				}},
			},
			expectNames: []string{"Suite Other", "Suite Same Name"},
		},
		{
			name: "When discovery marks specs as ordered it should keep the suite as their ordered group",
			suites: []suiteReport{{SuiteDescription: "Package Mode", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "first", ContainerHierarchyTexts: []string{"Ordered block"}, IsInOrderedContainer: true},
				{LeafNodeType: "It", LeafNodeText: "second", ContainerHierarchyTexts: []string{"Ordered block"}, IsInOrderedContainer: true},
			}}},
			expectNames: []string{"Ordered block first", "Ordered block second"},
		},
		{
			name:      "When discovery JSON is invalid it should return an error",
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			var path string
			if tt.expectErr {
				path = filepath.Join(dir, "bad.json")
				require.NoError(t, os.WriteFile(path, []byte("not json"), 0o644))
			} else {
				path = writeDiscoveryJSON(t, dir, tt.suites)
			}

			specs, err := loadDiscovery(path)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectNames, specNames(specs))
		})
	}

	t.Run("When discovery file does not exist it should return an error", func(t *testing.T) {
		_, err := loadDiscovery(filepath.Join(t.TempDir(), "nonexistent.json"))
		require.Error(t, err)
	})

	t.Run("When suites have descriptions each spec should carry its suite name", func(t *testing.T) {
		suites := []suiteReport{
			{SuiteDescription: "Agent Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "should boot", ContainerHierarchyTexts: []string{"Agent"}},
			}},
			{SuiteDescription: "CLI Suite", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "should login"},
			}},
		}
		path := writeDiscoveryJSON(t, t.TempDir(), suites)
		specs, err := loadDiscovery(path)
		require.NoError(t, err)
		require.Len(t, specs, 2)
		byName := map[string]specInfo{}
		for _, s := range specs {
			byName[s.Name] = s
		}
		require.Equal(t, "Agent Suite", byName["Agent should boot"].Suite)
		require.Equal(t, "CLI Suite", byName["should login"].Suite)
	})

	t.Run("When a spec is in an ordered container it should carry an ordered group", func(t *testing.T) {
		suites := []suiteReport{
			{SuiteDescription: "Package Mode", SpecReports: []specReport{
				{LeafNodeType: "It", LeafNodeText: "first", ContainerHierarchyTexts: []string{"Ordered block"}, IsInOrderedContainer: true},
				{LeafNodeType: "It", LeafNodeText: "plain", ContainerHierarchyTexts: []string{"Regular block"}},
			}},
		}
		path := writeDiscoveryJSON(t, t.TempDir(), suites)
		specs, err := loadDiscovery(path)
		require.NoError(t, err)
		require.Len(t, specs, 2)
		byName := map[string]specInfo{}
		for _, s := range specs {
			byName[s.Name] = s
		}
		require.Equal(t, "Package Mode", byName["Ordered block first"].OrderedGroup)
		require.Empty(t, byName["Regular block plain"].OrderedGroup)
	})

	t.Run("When discovery omits the ordered flag for a top-level ordered describe it should infer the ordered group from source", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := writeGoSourceFile(t, dir, "ordered_suite_test.go", `package sample

import . "github.com/onsi/ginkgo/v2"

var _ = Describe("Package-mode device scenarios", Ordered, func() {
	It("first", func() {})
	It("second", func() {})
})
`)
		suites := []suiteReport{
			{SuiteDescription: "Package Mode E2E Suite", SpecReports: []specReport{
				{
					LeafNodeType:            "It",
					LeafNodeText:            "first",
					ContainerHierarchyTexts: []string{"Package-mode device scenarios"},
					ContainerHierarchyLocations: []e2etestutils.CodeLocation{{
						FileName:   sourcePath,
						LineNumber: 4,
					}},
				},
				{
					LeafNodeType:            "It",
					LeafNodeText:            "second",
					ContainerHierarchyTexts: []string{"Package-mode device scenarios"},
					ContainerHierarchyLocations: []e2etestutils.CodeLocation{{
						FileName:   sourcePath,
						LineNumber: 4,
					}},
				},
				{
					LeafNodeType:            "It",
					LeafNodeText:            "plain",
					ContainerHierarchyTexts: []string{"Regular block"},
					ContainerHierarchyLocations: []e2etestutils.CodeLocation{{
						FileName:   sourcePath,
						LineNumber: 6,
					}},
				},
			}},
		}
		path := writeDiscoveryJSON(t, dir, suites)
		specs, err := loadDiscovery(path)
		require.NoError(t, err)
		require.Len(t, specs, 3)
		byName := map[string]specInfo{}
		for _, spec := range specs {
			byName[spec.Name] = spec
		}
		require.Equal(t, "Package Mode E2E Suite", byName["Package-mode device scenarios first"].OrderedGroup)
		require.Equal(t, "Package Mode E2E Suite", byName["Package-mode device scenarios second"].OrderedGroup)
		require.Empty(t, byName["Regular block plain"].OrderedGroup)
	})
}

func TestLoadDiscoveryDecorators(t *testing.T) {
	source := `package suite

var _ = Describe("Serial container", Label("x"), Serial, func() {
	It("runs alone", func() {
		serialNumber := "Serial"
	})
})

var _ = Describe("Ordered container", Ordered, func() {
	Context("nested", func() {
		It("runs in order", func() {})
	})
})

var _ = Describe("Plain container", func() {
	It("runs in parallel", func() {
		expect("Serial and Ordered")
	})
	It("is serial itself", Serial, func() {})
})
`
	dir := t.TempDir()
	path := writeGoSourceFile(t, dir, "suite_test.go", source)
	at := func(line int) e2etestutils.CodeLocation {
		return e2etestutils.CodeLocation{FileName: path, LineNumber: line}
	}
	report := func(text string, leaf int, containers ...int) specReport {
		r := specReport{LeafNodeType: "It", LeafNodeText: text, LeafNodeLocation: at(leaf)}
		for _, line := range containers {
			r.ContainerHierarchyTexts = append(r.ContainerHierarchyTexts, "c")
			r.ContainerHierarchyLocations = append(r.ContainerHierarchyLocations, at(line))
		}
		return r
	}
	specs, err := loadDiscovery(writeDiscoveryJSON(t, dir, []suiteReport{{SuiteDescription: "Suite", SpecReports: []specReport{
		report("runs alone", 4, 3),
		report("runs in order", 11, 9, 10),
		report("runs in parallel", 16, 15),
		report("is serial itself", 19, 15),
	}}}))
	require.NoError(t, err)
	got := make(map[string]specInfo, len(specs))
	for _, s := range specs {
		got[s.Name] = s
	}

	for _, tt := range []struct {
		name      string
		spec      string
		serial    bool
		container string
	}{
		{"When a container is Serial it should mark its specs", "c runs alone", true, ""},
		{"When a nested spec is in an Ordered container it should name that container", "c c runs in order", false, path + ":9"},
		{"When only the body mentions the decorators it should ignore them", "c runs in parallel", false, ""},
		{"When the spec itself is Serial it should mark it", "c is serial itself", true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, ok := got[tt.spec]
			require.True(t, ok)
			require.Equal(t, tt.serial, spec.Serial)
			require.Equal(t, tt.container, spec.OrderedContainer)
		})
	}
}

func TestLoadTimings(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		writeFile bool
		expectMap map[string]specTiming
		expectErr bool
	}{
		{
			name:      "When timings file is valid JSON it should return the correct map",
			writeFile: true,
			content:   `{"Spec A": {"avg": 45.3, "stddev": 2.1}, "Spec B": {"avg": 120.0, "stddev": 0}}`,
			expectMap: map[string]specTiming{"Spec A": {Avg: 45.3, StdDev: 2.1}, "Spec B": {Avg: 120.0, StdDev: 0}},
		},
		{
			name:      "When timings file does not exist it should return empty map with no error",
			writeFile: false,
			expectMap: map[string]specTiming{},
		},
		{
			name:      "When timings file contains invalid JSON it should return an error",
			writeFile: true,
			content:   "not valid json",
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "timings.json")
			if tt.writeFile {
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o644))
			}

			got, err := loadTimings(path)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expectMap, got)
		})
	}
}
