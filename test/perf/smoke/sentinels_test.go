package smoke

import (
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chopt"
)

// TestSentinels_Roster asserts every sentinel in the single source of truth
// is fully populated — a sentinel with a blank field would silently issue a
// broken request in the real-ClickHouse integration lane, where a driver
// error is much more expensive to root-cause than this unit check.
func TestSentinels_Roster(t *testing.T) {
	const wantCount = 12
	if len(Sentinels) != wantCount {
		t.Fatalf("len(Sentinels) = %d, want %d", len(Sentinels), wantCount)
	}
	seen := make(map[string]bool, len(Sentinels))
	for _, s := range Sentinels {
		if s.Name == "" {
			t.Fatal("sentinel with empty Name")
		}
		if seen[s.Name] {
			t.Fatalf("duplicate sentinel Name %q", s.Name)
		}
		seen[s.Name] = true
		if s.Mechanism == "" {
			t.Fatalf("sentinel %s has empty Mechanism", s.Name)
		}
		if s.Path == "" {
			t.Fatalf("sentinel %s has empty Path", s.Name)
		}
		if s.Params == nil {
			t.Fatalf("sentinel %s has nil Params", s.Name)
		}
		if s.Window <= 0 {
			t.Fatalf("sentinel %s has non-positive Window %v", s.Name, s.Window)
		}
		if strings.HasPrefix(s.Path, "/loki/") && s.Optimizations != "" {
			t.Fatalf("sentinel %s reads the Loki head on an opt-in lane, which mounts only the prom and tempo handlers", s.Name)
		}
	}
}

// TestSentinels_FloorsArePartitioned asserts SentinelsForFloor covers the
// whole corpus exactly once across the declared floors — a sentinel assigned
// to a floor the harness never boots would silently never run, which is the
// coverage-loss failure mode this corpus exists to prevent.
func TestSentinels_FloorsArePartitioned(t *testing.T) {
	total := 0
	for _, floor := range Floors {
		got := SentinelsForFloor(floor)
		if len(got) == 0 {
			t.Errorf("floor %s has no sentinels — the harness boots a real ClickHouse for it regardless", floor)
		}
		for _, s := range got {
			if s.Floor != floor {
				t.Errorf("SentinelsForFloor(%s) returned %s, whose Floor is %s", floor, s.Name, s.Floor)
			}
		}
		total += len(got)
	}
	if total != len(Sentinels) {
		t.Errorf("the declared floors cover %d of %d sentinels — one is assigned to a floor the harness "+
			"never boots, so it would silently never run", total, len(Sentinels))
	}
}

// TestServerFloor_StringNamesEveryFloor asserts every floor the harness boots
// renders a name of its own. The harness labels each tier's boot, settings
// wiring and failures with it, and a floor whose case String lacks falls
// through to "base", so a failing tier would be reported as the base one.
func TestServerFloor_StringNamesEveryFloor(t *testing.T) {
	seen := make(map[string]ServerFloor, len(Floors))
	for _, floor := range Floors {
		name := floor.String()
		if other, ok := seen[name]; ok {
			t.Errorf("floors %d and %d both render as %q", other, floor, name)
		}
		seen[name] = floor
	}
	if got := FloorBase.String(); got != "base" {
		t.Errorf("FloorBase.String() = %q, want %q", got, "base")
	}
}

// TestSentinels_JoinSpillStampIsAsserted pins the one thing that makes the
// join_spill sentinel falsifiable: it must require the
// max_bytes_before_external_join stamp, sized at half the live memory cap
// (internal/engine/spill.go's spillThreshold). Without that requirement the
// sentinel would measure only peak memory and HTTP status — both identical
// whether the stamp fired or the mechanism was deleted outright.
func TestSentinels_JoinSpillStampIsAsserted(t *testing.T) {
	joinSpill := SentinelsForFloor(FloorJoinSpill)
	if len(joinSpill) != 1 {
		t.Fatalf("SentinelsForFloor(FloorJoinSpill) returned %d sentinels, want 1", len(joinSpill))
	}
	s := joinSpill[0]

	query := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("query")
	if !strings.Contains(query, " / on (session_id) ") {
		t.Errorf("join_spill sentinel query %q is not a vector-vector match — it would not lower to "+
			"chplan.VectorJoin, so chplan.HasJoin would never match it and the stamp could not fire", query)
	}

	const cap1GiB int64 = 1 << 30
	got := s.RequiredSettings(cap1GiB)
	want := map[string]string{settingMaxBytesBeforeExternalJoin: "536870912"} // 1 GiB / 2
	if len(got) != len(want) {
		t.Fatalf("join_spill sentinel RequiredSettings = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("join_spill sentinel RequiredSettings[%q] = %q, want %q", k, got[k], v)
		}
	}
}

// TestSentinels_ClassicBucketLayoutStampIsAsserted pins what makes the
// classic-bucket layout sentinels falsifiable: each query selects its classic
// metric's `_bucket` series, which is what lowers to the stale-marker layout,
// and each requires the two-level stamp at the layout's threshold. Peak
// memory alone would stay inside the committed bound's headroom on a smaller
// seed whether the stamp fired or not; the small metric's bound is what fails
// a threshold that converts its aggregate at once.
func TestSentinels_ClassicBucketLayoutStampIsAsserted(t *testing.T) {
	layout := SentinelsForFloor(FloorClassicBucketLayout)
	wantMetrics := []string{ClassicBucketLayoutMetric, ClassicBucketLayoutSmallMetric}
	if len(layout) != len(wantMetrics) {
		t.Fatalf("SentinelsForFloor(FloorClassicBucketLayout) returned %d sentinels, want %d", len(layout), len(wantMetrics))
	}
	for i, s := range layout {
		query := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("query")
		if !strings.Contains(query, wantMetrics[i]+"_bucket") {
			t.Errorf("classic-bucket layout sentinel %s query %q selects no `_bucket` series of %s, so it "+
				"lowers to no stale-marker layout and the stamp could not fire", s.Name, query, wantMetrics[i])
		}

		const cap1GiB int64 = 1 << 30
		got := s.RequiredSettings(cap1GiB)
		want := map[string]string{settingGroupByTwoLevelThresholdBytes: wantClassicLayoutTwoLevelThresholdBytes}
		if len(got) != len(want) {
			t.Fatalf("classic-bucket layout sentinel %s RequiredSettings = %v, want %v", s.Name, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("classic-bucket layout sentinel %s RequiredSettings[%q] = %q, want %q", s.Name, k, got[k], v)
			}
		}
	}
}

// TestSentinels_MergePlanFiltersStampsAreAsserted pins what makes the
// merge_plan_filters pair falsifiable: on the 24.8 tier, the detected_level
// range aggregation whose level filter reads a value the scan's scope
// computes must find query_plan_merge_filters absent, and the unwrap twin
// whose status filter reads labels computed above the scope must find it at
// 1. Peak memory alone cannot tell a withheld stamp from a stamped one.
func TestSentinels_MergePlanFiltersStampsAreAsserted(t *testing.T) {
	pair := SentinelsForFloor(FloorMergePlanFilters)
	if len(pair) != 2 {
		t.Fatalf("SentinelsForFloor(FloorMergePlanFilters) returned %d sentinels, want 2", len(pair))
	}
	window := time.Unix(0, 0).Add(sentinelWindow)
	withheld := floorSentinel(t, FloorMergePlanFilters, "merge_plan_filters_withheld_level_filter")
	stamped := floorSentinel(t, FloorMergePlanFilters, "merge_plan_filters_stamped_unwrap_filter")
	if q := withheld.Params(time.Unix(0, 0), window).Get("query"); !strings.Contains(q, "| detected_level=~") || strings.Contains(q, "unwrap") {
		t.Errorf("withheld sentinel query %q is not a detected_level matcher range aggregation", q)
	}
	if len(withheld.AbsentQuerySettings) != 1 || withheld.AbsentQuerySettings[0] != chopt.SettingQueryPlanMergeFilters || withheld.RequiredQuerySettings != nil {
		t.Errorf("withheld sentinel asserts %v absent and %v required; want only %s absent",
			withheld.AbsentQuerySettings, withheld.RequiredSettings(1), chopt.SettingQueryPlanMergeFilters)
	}
	if q := stamped.Params(time.Unix(0, 0), window).Get("query"); !strings.Contains(q, "| unwrap spans | status >= ") {
		t.Errorf("stamped sentinel query %q does not filter on labels its unwrap computes", q)
	}
	if got := stamped.RequiredSettings(1); len(got) != 1 || got[chopt.SettingQueryPlanMergeFilters] != "1" || len(stamped.AbsentQuerySettings) != 0 {
		t.Errorf("stamped sentinel requires %v and asserts %v absent; want only %s=1",
			got, stamped.AbsentQuerySettings, chopt.SettingQueryPlanMergeFilters)
	}
	for _, s := range pair {
		if !strings.HasPrefix(s.Path, "/loki/") {
			t.Errorf("sentinel %s path %q is not the Loki head's", s.Name, s.Path)
		}
	}
}

// TestSentinels_DistinctSpillStampIsAsserted pins what makes the
// distinct_spill sentinel falsifiable and reachable: it must require the
// max_bytes_before_external_distinct stamp at half the live memory cap, run on
// the 26.9 tier, and resolve against the explicit opt-in listing with an
// activation guard — chopt.FeatureDistinctSpill is AutoSelect: false, so the
// tier's "auto" lane would never stamp it.
func TestSentinels_DistinctSpillStampIsAsserted(t *testing.T) {
	s := distinctSpillFloorSentinel(t, "distinct_spill_structural_traceql")
	if s.Optimizations != OptInDistinctSpill || s.RequiredFeature != chopt.FeatureDistinctSpill {
		t.Errorf("distinct_spill sentinel resolves %q with RequiredFeature %q; want %q and %q",
			s.Optimizations, s.RequiredFeature, OptInDistinctSpill, chopt.FeatureDistinctSpill)
	}
	if q := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("q"); !strings.Contains(q, "} > {") {
		t.Errorf("distinct_spill sentinel query %q is not a structural child-of; it would not lower to the DISTINCT closure", q)
	}

	const cap1GiB int64 = 1 << 30
	got := s.RequiredSettings(cap1GiB)
	want := map[string]string{settingMaxBytesBeforeExternalDistinct: "536870912"} // 1 GiB / 2
	if len(got) != len(want) || got[settingMaxBytesBeforeExternalDistinct] != want[settingMaxBytesBeforeExternalDistinct] {
		t.Errorf("distinct_spill sentinel RequiredSettings = %v, want %v", got, want)
	}
}

// TestSentinels_MetadataSpillStampsAreAsserted pins what makes the
// metadata-spill sentinel falsifiable and reachable: on a tag-name statement
// the Tempo handler dispatches without the engine, a shape whose DISTINCT a
// spill harms, it must require the GROUP BY, sort and JOIN spill
// thresholds, each at half the live memory cap, require the DISTINCT one
// absent, and run on the 26.9 tier's opt-in lane, where both version-gated
// thresholds are in force.
func TestSentinels_MetadataSpillStampsAreAsserted(t *testing.T) {
	s := distinctSpillFloorSentinel(t, "metadata_spill_search_tags")
	if s.Optimizations != OptInDistinctSpill || s.RequiredFeature != chopt.FeatureDistinctSpill {
		t.Errorf("metadata_spill sentinel resolves %q with RequiredFeature %q; want %q and %q",
			s.Optimizations, s.RequiredFeature, OptInDistinctSpill, chopt.FeatureDistinctSpill)
	}
	if s.Path != "/api/search/tags" {
		t.Errorf("metadata_spill sentinel Path = %q; want the tag-discovery endpoint, which dispatches without the engine", s.Path)
	}
	if scope := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("scope"); scope != "span" {
		t.Errorf("metadata_spill sentinel scope = %q; want span, the one-statement request the harness measures", scope)
	}

	const cap1GiB int64 = 1 << 30
	const half = "536870912" // 1 GiB / 2
	got := s.RequiredSettings(cap1GiB)
	want := map[string]string{
		settingMaxBytesBeforeExternalGroupBy: half,
		settingMaxBytesBeforeExternalSort:    half,
		settingMaxBytesBeforeExternalJoin:    half,
	}
	if len(got) != len(want) {
		t.Fatalf("metadata_spill sentinel RequiredSettings = %v, want %v", got, want)
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("metadata_spill sentinel requires %s = %q, want %q", name, got[name], value)
		}
	}
	if len(s.AbsentQuerySettings) != 1 || s.AbsentQuerySettings[0] != settingMaxBytesBeforeExternalDistinct {
		t.Errorf("metadata_spill sentinel AbsentQuerySettings = %v; want [%s]",
			s.AbsentQuerySettings, settingMaxBytesBeforeExternalDistinct)
	}
}

// TestSentinels_LogQLWindowStampsAreAsserted pins what makes the LogQL window
// sentinel falsifiable: on the 26.9 tier's "auto" lane it requires the
// adaptive aggregator's byte limit off and the aggregator's own switch
// absent, over a query whose every line is a series of its own.
func TestSentinels_LogQLWindowStampsAreAsserted(t *testing.T) {
	s := distinctSpillFloorSentinel(t, "logql_window_adaptive_aggregator")
	if s.Optimizations != "" || !strings.HasPrefix(s.Path, "/loki/") {
		t.Errorf("sentinel resolves %q on %s; want the auto lane of the Loki head", s.Optimizations, s.Path)
	}
	const cap1GiB int64 = 1 << 30
	if got := s.RequiredSettings(cap1GiB); len(got) != 1 || got["adaptive_aggregator_freeze_threshold_bytes"] != "0" {
		t.Errorf("RequiredSettings = %v; want adaptive_aggregator_freeze_threshold_bytes = 0 alone", got)
	}
	if got := s.AbsentQuerySettings; len(got) != 1 || got[0] != "enable_adaptive_aggregator" {
		t.Errorf("AbsentQuerySettings = %v; want [enable_adaptive_aggregator]", got)
	}
}

// distinctSpillFloorSentinel returns the FloorDistinctSpill sentinel called
// name, failing the test when the tier has none.
func distinctSpillFloorSentinel(t *testing.T, name string) Sentinel {
	t.Helper()
	return floorSentinel(t, FloorDistinctSpill, name)
}

// floorSentinel returns floor's sentinel named name, failing t when the
// floor has none.
func floorSentinel(t *testing.T, floor ServerFloor, name string) Sentinel {
	t.Helper()
	for _, s := range SentinelsForFloor(floor) {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("SentinelsForFloor(%s) has no %s sentinel", floor, name)
	return Sentinel{}
}

// TestSentinels_SortedSlabOverTimeStampIsAsserted pins the one thing that
// makes the sorted-slab sentinel falsifiable — it must require the
// max_block_size=1 stamp applySortedSlabOverTimeMemoryBound (cerberus#3046)
// stamps — plus the opt-in wiring that makes the sentinel actually REACH
// that plan shape at all: chopt.FeatureSortedSlabOverTime is AutoSelect:
// false, so without an explicit Optimizations listing and a RequiredFeature
// activation guard, this sentinel would run against the harness's ordinary
// "auto" lane and never build a chplan.RangeWindow.SortedSlabOverTime node
// in the first place — a vacuous pass indistinguishable from the mechanism
// never existing.
func TestSentinels_SortedSlabOverTimeStampIsAsserted(t *testing.T) {
	base := SentinelsForFloor(FloorBase)
	var s *Sentinel
	for i := range base {
		if base[i].Name == "sorted_slab_over_time_memory_bound" {
			s = &base[i]
			break
		}
	}
	if s == nil {
		t.Fatalf("SentinelsForFloor(FloorBase) has no sorted_slab_over_time_memory_bound sentinel")
	}

	if s.Optimizations != OptInSortedSlabOverTime {
		t.Errorf("sorted-slab sentinel Optimizations = %q, want %q — without the explicit opt-in "+
			"listing the sentinel resolves against the harness's default \"auto\" lane, where "+
			"AutoSelect:false keeps chopt.FeatureSortedSlabOverTime permanently off", s.Optimizations, OptInSortedSlabOverTime)
	}
	if s.RequiredFeature != chopt.FeatureSortedSlabOverTime {
		t.Errorf("sorted-slab sentinel RequiredFeature = %q, want %q", s.RequiredFeature, chopt.FeatureSortedSlabOverTime)
	}

	query := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("query")
	if !strings.Contains(query, "sum_over_time(") {
		t.Errorf("sorted-slab sentinel query %q does not call sum_over_time(...)", query)
	}
	if !strings.Contains(query, SortedSlabOverTimeGaugeMetric) {
		t.Errorf("sorted-slab sentinel query %q does not reference %s", query, SortedSlabOverTimeGaugeMetric)
	}

	if anchors := int(s.Window / s.Step); anchors != sortedSlabOverTimeAnchorCount {
		t.Errorf("sorted-slab sentinel Window/Step = %v/%v -> %d anchors, want %d (cerberus#3046's own "+
			"OOM reproduction scale)", s.Window, s.Step, anchors, sortedSlabOverTimeAnchorCount)
	}

	const cap1GiB int64 = 1 << 30
	got := s.RequiredSettings(cap1GiB)
	want := map[string]string{settingMaxBlockSize: wantSortedSlabOverTimeMaxBlockSize}
	if len(got) != len(want) {
		t.Fatalf("sorted-slab sentinel RequiredSettings = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("sorted-slab sentinel RequiredSettings[%q] = %q, want %q", k, got[k], v)
		}
	}
}

// TestSentinels_RequiredSettingsIsNilSafe pins that a sentinel declaring no
// required settings yields an empty map rather than panicking — the harness
// ranges over the result for every sentinel, not just the ones that declare
// the field.
func TestSentinels_RequiredSettingsIsNilSafe(t *testing.T) {
	for _, s := range Sentinels {
		if s.RequiredQuerySettings != nil {
			continue
		}
		if got := s.RequiredSettings(1 << 30); len(got) != 0 {
			t.Errorf("sentinel %s declares no RequiredQuerySettings but RequiredSettings returned %v", s.Name, got)
		}
	}
}

func TestSentinels_NativeHistogramParams(t *testing.T) {
	start := time.Unix(0, 0)
	end := start.Add(sentinelWindow)

	native := Sentinels[0]
	if native.Window != sentinelWindow || native.Step != sentinelStep {
		t.Fatalf("native sentinel window/step = %v/%v, want %v/%v", native.Window, native.Step, sentinelWindow, sentinelStep)
	}
	query := native.Params(start, end).Get("query")
	if !strings.Contains(query, NativeHistogramMetric) {
		t.Fatalf("native sentinel query %q does not reference %s", query, NativeHistogramMetric)
	}
	if !strings.Contains(query, "histogram_quantile") {
		t.Fatalf("native sentinel query %q does not call histogram_quantile", query)
	}
}

func TestSentinels_SpillParams(t *testing.T) {
	start := time.Unix(0, 0)
	end := start.Add(sentinelWindow)

	spill := Sentinels[1]
	query := spill.Params(start, end).Get("query")
	if !strings.Contains(query, WideCounterMetric) {
		t.Fatalf("spill sentinel query %q does not reference %s", query, WideCounterMetric)
	}
	if !strings.Contains(query, "session_id") {
		t.Fatalf("spill sentinel query %q does not group by session_id", query)
	}
}

func TestSentinels_CompareParams(t *testing.T) {
	start := time.Unix(0, 0)
	end := start.Add(sentinelWindow)

	compare := Sentinels[2]
	if compare.Step != 0 {
		t.Fatalf("compare sentinel Step = %v, want 0 (Tempo default query-range step)", compare.Step)
	}
	q := compare.Params(start, end).Get("q")
	if !strings.Contains(q, "compare(") {
		t.Fatalf("compare sentinel q %q does not call compare(...)", q)
	}
	if !strings.Contains(q, "status = error") {
		t.Fatalf("compare sentinel q %q does not select the error subpopulation", q)
	}
}

// TestSentinels_StepIsPromWireParseable pins the wire spelling of every
// sentinel's Step against the Prom head's OWN parser.
//
// This is the unit-lane twin of TestSentinels_Roster above, for the same
// reason its doc gives: a sentinel that issues a request the head rejects is
// far cheaper to catch here than in the Docker-gated real-ClickHouse lane,
// where it costs a container boot, a seed and ~275s before surfacing as an
// opaque `HTTP 400 (want 200)`.
//
// The concrete regression it exists to stop: runSentinelOnce used to send
// `Step.String()`, and sortedSlabOverTimeSentinelStep is sentinelWindow/480 =
// 7.5s, whose Go spelling "7.5s" `model.ParseDuration` rejects outright —
// there is no fractional form for a unit. Upstream Prometheus rejects it too,
// so the head was right and the harness was wrong; formatPromStep emits the
// unit-less seconds both accept.
//
// The assertion runs the harness's formatter through the PRODUCTION parser
// rather than a copy of it, so it tracks the head's real contract: if
// format.ParseDuration's grammar ever narrows again, this fails here instead
// of in strict-scan.
func TestSentinels_StepIsPromWireParseable(t *testing.T) {
	checked := 0
	for _, floor := range Floors {
		for _, s := range SentinelsForFloor(floor) {
			if s.Step <= 0 {
				continue
			}
			wire := formatPromStep(s.Step)
			got, err := format.ParseDuration(wire)
			if err != nil {
				t.Errorf("sentinel %q: step %s formats to %q, which the Prom head refuses: %v\n"+
					"The head follows upstream Prometheus (ParseFloat, then model.ParseDuration); "+
					"emit a spelling both accept rather than relaxing the head.",
					s.Name, s.Step, wire, err)
				continue
			}
			if got != s.Step {
				t.Errorf("sentinel %q: step %s round-trips through %q as %s — the request would "+
					"measure a different grid than the sentinel declares", s.Name, s.Step, wire, got)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no sentinel declared a positive Step — the gate is inert")
	}
}

// TestSentinels_NativeHistogramStampsAreAsserted pins what makes BOTH halves
// of the native_histogram_quantile sentinel falsifiable: it must require the
// enable_analyzer=0 stamp applyNativeHistogramAnalyzerFix applies (the
// mechanism #2364 broke) AND the group_by_two_level_threshold_bytes stamp
// applyExpHistogramTwoLevelBound (cerberus issue #3247) applies. Without
// those requirements the sentinel measures only peak memory and HTTP status,
// and the committed bound is a CEILING — so deleting either mechanism would
// raise the measured peak and still pass as long as it stayed under a bound
// calibrated before the mechanism existed. The analyzer requirement is the
// one that catches a co-stamp overwriting the fix: the sentinel's own plan
// carries a Filter, so the condition-cache rule's enable_analyzer=1 used to
// land on top of the fix's 0 on every server >= 25.3, and nothing in this
// lane asserted the key.
func TestSentinels_NativeHistogramStampsAreAsserted(t *testing.T) {
	base := SentinelsForFloor(FloorBase)
	var s *Sentinel
	for i := range base {
		if base[i].Name == "native_histogram_quantile" {
			s = &base[i]
			break
		}
	}
	if s == nil {
		t.Fatalf("SentinelsForFloor(FloorBase) has no native_histogram_quantile sentinel")
	}

	query := s.Params(time.Unix(0, 0), time.Unix(0, 0).Add(sentinelWindow)).Get("query")
	if !strings.Contains(query, "rate(") {
		t.Errorf("exp-histogram sentinel query %q calls no range function — without a window fan-out "+
			"planHasExpHistogramWindowGrouping never matches and the stamp could not fire", query)
	}
	if !strings.Contains(query, NativeHistogramMetric) {
		t.Errorf("exp-histogram sentinel query %q does not reference %s, so it lowers to no "+
			"exponential-histogram node", query, NativeHistogramMetric)
	}
	if s.Step <= 0 {
		t.Errorf("exp-histogram sentinel Step = %v; a single-anchor (instant) grid builds a plain "+
			"chplan.Aggregate rather than the RangeBucketFanout the predicate requires", s.Step)
	}

	const cap1GiB int64 = 1 << 30
	got := s.RequiredSettings(cap1GiB)
	want := map[string]string{
		settingEnableAnalyzer:                wantNativeHistogramEnableAnalyzer,
		settingGroupByTwoLevelThresholdBytes: wantTwoLevelThresholdBytes,
	}
	if len(got) != len(want) {
		t.Fatalf("exp-histogram sentinel RequiredSettings = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("exp-histogram sentinel RequiredSettings[%q] = %q, want %q", k, got[k], v)
		}
	}
}
