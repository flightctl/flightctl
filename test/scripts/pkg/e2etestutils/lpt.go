package e2etestutils

import (
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
)

// SpecInfo pairs a spec's full name with the Ginkgo suite it belongs to.
// The suite name is used to add per-suite BeforeSuite overhead the first
// time a spec from that suite is assigned to a shard.
type SpecInfo struct {
	Name  string
	Suite string
	// Labels are the Ginkgo labels on the spec, including inherited ones.
	Labels []string
	// OrderedGroup keeps specs together on one shard.
	OrderedGroup string
	// OrderedContainer identifies the Ordered container the spec belongs to.
	// Its specs always run one after another on the same Ginkgo process.
	OrderedContainer string
	// Serial specs run alone, after the parallel specs of their suite.
	Serial bool
}

// suiteLoad accumulates the specs of one suite on one shard.
type suiteLoad struct {
	serial float64
	// units holds the duration of each piece of work that cannot be split
	// between processes: a single spec, or an Ordered container.
	units map[string]float64
}

func (l *suiteLoad) add(spec SpecInfo, duration float64) {
	if spec.Serial {
		l.serial += duration
		return
	}
	unit := spec.OrderedContainer
	if unit == "" {
		unit = spec.Name
	}
	if l.units == nil {
		l.units = make(map[string]float64)
	}
	l.units[unit] += duration
}

// estimate returns how long the suite's specs take on procs Ginkgo processes.
// Processes pull the next unit when they become idle, so the parallel part is
// bounded by total/procs plus the share of the longest unit that may run while
// the other processes are already idle. With one process it is the plain sum.
func (l *suiteLoad) estimate(procs int) float64 {
	var total, longest float64
	for _, duration := range l.units {
		total += duration
		longest = math.Max(longest, duration)
	}
	p := float64(max(procs, 1))
	return l.serial + total/p + longest*(p-1)/p
}

func (l *suiteLoad) clone() *suiteLoad {
	return &suiteLoad{serial: l.serial, units: maps.Clone(l.units)}
}

// shard tracks the specs assigned to one CI node. Suites run one after another.
type shard struct {
	specs  []string
	suites map[string]*suiteLoad
	total  float64
}

// costModel estimates shard durations.
type costModel struct {
	specTimings, suiteTimings map[string]SpecTiming
	defDuration, sigma        float64
	procs                     int
}

func (m costModel) specDuration(name string) float64 {
	if t, ok := m.specTimings[name]; ok {
		return EffectiveWeight(t, m.sigma)
	}
	return m.defDuration
}

func (m costModel) suiteOverhead(suite string) float64 {
	if t, ok := m.suiteTimings[suite]; ok {
		return EffectiveWeight(t, m.sigma)
	}
	return 0
}

// with returns the suites the group touches and the shard total as they would
// be with the group added, leaving the shard unchanged.
func (m costModel) with(s *shard, group weightedGroup) (map[string]*suiteLoad, float64) {
	changed := make(map[string]*suiteLoad)
	total := s.total
	for _, spec := range group.specs {
		if _, ok := changed[spec.Suite]; ok {
			continue
		}
		if load, ok := s.suites[spec.Suite]; ok {
			changed[spec.Suite] = load.clone()
			total -= load.estimate(m.procs)
		} else {
			changed[spec.Suite] = &suiteLoad{}
			total += m.suiteOverhead(spec.Suite)
		}
	}
	for _, spec := range group.specs {
		changed[spec.Suite].add(spec, m.specDuration(spec.Name))
	}
	for _, load := range changed {
		total += load.estimate(m.procs)
	}
	return changed, total
}

func (m costModel) add(s *shard, group weightedGroup) {
	changed, total := m.with(s, group)
	maps.Copy(s.suites, changed)
	s.total = total
	for _, spec := range group.specs {
		s.specs = append(s.specs, spec.Name)
	}
}

// ShardDuration estimates how long one shard needs for the given specs: every
// suite pays its setup and teardown once, and its specs run on procs processes.
func ShardDuration(specs []SpecInfo, specTimings, suiteTimings map[string]SpecTiming, defDuration, sigma float64, procs int) float64 {
	m := costModel{specTimings: specTimings, suiteTimings: suiteTimings, defDuration: defDuration, sigma: sigma, procs: procs}
	s := &shard{suites: make(map[string]*suiteLoad)}
	for _, spec := range specs {
		m.add(s, weightedGroup{specs: []SpecInfo{spec}})
	}
	return s.total
}

type weighted struct {
	spec     SpecInfo
	duration float64
}

type weightedGroup struct {
	specs    []SpecInfo
	duration float64
}

// EffectiveWeight returns avg + sigma*stddev.
// sigma=0 uses plain averages; sigma=1 adds one standard deviation as a
// pessimistic buffer for high-jitter specs (the default used by CI).
func EffectiveWeight(t SpecTiming, sigma float64) float64 {
	return t.Avg + sigma*t.StdDev
}

// MedianFloat returns the median of a float64 slice (sorts a copy).
func MedianFloat(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// DefaultDuration returns max(floor, median(avg)) across all known spec timings.
// Used as the fallback weight for specs with no historical data.
func DefaultDuration(specTimings map[string]SpecTiming, floor float64) float64 {
	if len(specTimings) == 0 {
		return floor
	}
	vals := make([]float64, 0, len(specTimings))
	for _, v := range specTimings {
		vals = append(vals, v.Avg)
	}
	return math.Max(floor, MedianFloat(vals))
}

// SeparateTimings splits a combined timings map (as loaded from test-timings.json)
// into per-spec timings and per-suite BeforeSuite overhead timings.
// Keys prefixed with SuiteOverheadPrefix are treated as suite overhead.
func SeparateTimings(all map[string]SpecTiming) (specTimings, suiteTimings map[string]SpecTiming) {
	specTimings = make(map[string]SpecTiming, len(all))
	suiteTimings = make(map[string]SpecTiming)
	for k, v := range all {
		if strings.HasPrefix(k, SuiteOverheadPrefix) {
			suiteTimings[strings.TrimPrefix(k, SuiteOverheadPrefix)] = v
		} else {
			specTimings[k] = v
		}
	}
	return
}

// LPTAssign assigns specs to nNodes shards using the Longest Processing Time
// greedy bin-packing algorithm.
//
//   - specTimings: per-spec average durations (non-suite entries).
//   - suiteTimings: per-suite setup/teardown overhead (suite entries, keys without prefix).
//   - defDuration: fallback weight for specs absent from specTimings.
//   - sigma: std-deviation multiplier for pessimistic inflation (0 = avg only).
//   - procs: Ginkgo processes per shard. Serial specs and Ordered containers do
//     not speed up with more processes, so shards are compared by estimated
//     wall time rather than by the sum of their spec durations.
//
// Returns the shard assignments map (nodeID → spec names) and the maximum
// shard total (critical-path estimate).
func LPTAssign(specs []SpecInfo, specTimings, suiteTimings map[string]SpecTiming, nNodes int, defDuration, sigma float64, procs int) (assignments map[string][]string, maxTotal float64) {
	if nNodes <= 0 {
		return map[string][]string{}, 0
	}
	model := costModel{specTimings: specTimings, suiteTimings: suiteTimings, defDuration: defDuration, sigma: sigma, procs: procs}
	ws := make([]weighted, len(specs))
	for i, s := range specs {
		ws[i] = weighted{spec: s, duration: model.specDuration(s.Name)}
	}
	groups := buildWeightedGroups(ws)
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].duration > groups[j].duration })

	shards := make([]*shard, nNodes)
	for i := range shards {
		shards[i] = &shard{specs: []string{}, suites: make(map[string]*suiteLoad)}
	}

	for _, group := range groups {
		// Pick the shard whose projected total, including the overhead of any suite
		// it does not run yet, is lowest. This avoids choosing the currently lightest
		// shard when that would trigger an expensive BeforeSuite which a slightly
		// heavier shard has already paid for.
		best, bestProjected := shards[0], math.Inf(1)
		for _, s := range shards {
			if _, projected := model.with(s, group); projected < bestProjected {
				best, bestProjected = s, projected
			}
		}
		model.add(best, group)
	}

	assignments = make(map[string][]string, nNodes)
	for i, s := range shards {
		assignments[strconv.Itoa(i+1)] = s.specs
		maxTotal = math.Max(maxTotal, s.total)
	}
	return
}

func buildWeightedGroups(specs []weighted) []weightedGroup {
	groups := make([]weightedGroup, 0, len(specs))
	orderedGroups := make(map[string]int)
	for _, spec := range specs {
		if spec.spec.OrderedGroup == "" {
			groups = append(groups, weightedGroup{
				specs:    []SpecInfo{spec.spec},
				duration: spec.duration,
			})
			continue
		}

		groupIdx, exists := orderedGroups[spec.spec.OrderedGroup]
		if !exists {
			groupIdx = len(groups)
			orderedGroups[spec.spec.OrderedGroup] = groupIdx
			groups = append(groups, weightedGroup{})
		}
		groups[groupIdx].specs = append(groups[groupIdx].specs, spec.spec)
		groups[groupIdx].duration += spec.duration
	}
	return groups
}
