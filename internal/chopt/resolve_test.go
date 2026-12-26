package chopt

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// v constructs a Version tersely.
func v(major, minor int) Version { return Version{Major: major, Minor: minor} }

// conditionCacheFixed is the first released 26.6 build, outside every
// conditionCacheUnsafeBuilds range: a server on which condition_cache
// resolves in.
var conditionCacheFixed = Version{Major: 26, Minor: 6, Patch: 1, Build: 1193}

// warnedFeatures extracts the feature ids named by `ch_opt "<id>" disabled`
// warnings, in order.
func warnedFeatures(warns []string) []string {
	re := regexp.MustCompile(`^ch_opt "([a-z_]+)" disabled`)
	var out []string
	for _, w := range warns {
		if m := re.FindStringSubmatch(w); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func TestParseMode(t *testing.T) {
	cases := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"permissive", Permissive, false},
		{"enforcing", Enforcing, false},
		{"PERMISSIVE", Permissive, false},
		{"  enforcing  ", Enforcing, false},
		{"", Enforcing, false}, // empty resolves to the default (enforcing)
		{"strict", Enforcing, true},
	}
	for _, tc := range cases {
		got, err := ParseMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseMode(%q) err = %v; wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("ParseMode(%q) = %v; want %v", tc.in, got, tc.want)
		}
	}
}

func TestResolve_Off(t *testing.T) {
	set, warns, err := Resolve(Config{Optimizations: "off"}, v(25, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(set.IDs()) != 0 {
		t.Errorf("off set = %v; want empty", set.IDs())
	}
	if len(warns) != 0 {
		t.Errorf("off warnings = %v; want none", warns)
	}
}

func TestResolve_Off_LegacyTrue_StaysEmpty(t *testing.T) {
	// "off" is the absolute kill-switch: a stale legacy
	// CERBERUS_EXPERIMENTAL_TS_GRID_RANGE=true must NOT resurrect the
	// experimental native-rate path. The new knob wins; legacy is ignored with
	// the deprecation + 'ignored' warnings (permissive), the set stays empty.
	set, warns, err := Resolve(Config{
		Optimizations: "off",
		Mode:          Permissive,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 6))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(set.IDs()) != 0 {
		t.Errorf("off + legacy-true set = %v; want empty (off is absolute)", set.IDs())
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("legacy true resurrected ts_grid_range under off; off must be absolute")
	}
	if !hasDeprecation(warns) {
		t.Errorf("legacy set must emit deprecation warning; warns = %v", warns)
	}
	if !anyContains(warns, "ignored") {
		t.Errorf("off + legacy must warn legacy ignored; warns = %v", warns)
	}
}

func TestResolve_Off_LegacyTrue_EnforcingFatal(t *testing.T) {
	// Under enforcing, an ignored legacy flag (because off was chosen
	// explicitly) is fatal, same as legacy + an explicit list.
	_, _, err := Resolve(Config{
		Optimizations: "off",
		Mode:          Enforcing,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 6))
	if err == nil {
		t.Fatal("off + legacy-true under enforcing: want fatal, got nil")
	}
}

func TestResolve_Off_LegacyFalse_StaysEmpty(t *testing.T) {
	// off + legacy-false: off wins, legacy ignored (deprecation only emitted),
	// set stays empty.
	set, warns, err := Resolve(Config{
		Optimizations: "off",
		Mode:          Permissive,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: false},
	}, v(25, 6))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(set.IDs()) != 0 {
		t.Errorf("off + legacy-false set = %v; want empty", set.IDs())
	}
	if !hasDeprecation(warns) {
		t.Errorf("legacy set must emit deprecation warning; warns = %v", warns)
	}
}

func TestResolve_Auto_EnablesAutoSelectByVersion(t *testing.T) {
	// On 25.9 the stable feature aggregation_in_order (24.8) plus ELEVEN of the twelve 25.9-floored ts_grid_* features
	// (ts_grid_range, ts_grid_increase, ts_grid_resample, ts_grid_resets,
	// ts_grid_deriv, ts_grid_predict_linear, ts_grid_recollapse,
	// ts_grid_histogram, ts_grid_delta, ts_grid_irate, ts_grid_idelta) are
	// AutoSelect=true and supported. 25.9 is the first release whose
	// timeSeries*ToGrid window is left-open (PR #86588), so it is the native
	// floor for the whole family (deriv/predict_linear shipped at 25.8 but are
	// registry-pinned to the shared 25.9 floor).
	// columnar_result_decode and ts_grid_changes are both AutoSelect=false so
	// auto never picks either: columnar_result_decode is a perf tradeoff,
	// ts_grid_changes diverges from reference Prometheus on NaN-adjacent windows
	// (#1721) and is opt-in only via CERBERUS_CH_OPTIMIZATIONS=ts_grid_changes.
	// Capability=Available is the happy-path boot verdict (the server permits
	// the experimental setting); ResultCacheCapability=Available is the same
	// happy-path verdict for the SEPARATE result-cache probe, so result_cache
	// (MinVersion 24.8, met here) also joins the auto set. condition_cache
	// meets its 25.3 floor but 25.9 is a known-unsafe build for it
	// (conditionCacheUnsafeBuilds), so auto withholds it.
	set, _, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !KnownUnsafe(FeatureConditionCache, v(25, 9)) {
		t.Errorf("25.9 not reported known-unsafe for %q", FeatureConditionCache)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureAggregationInOrder, FeatureLagInFrameAdjacency,
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridResets, FeatureTSGridDelta,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridIrate, FeatureTSGridIdelta, FeatureResultCache, FeatureMoveToPrewhere, FeatureVectorJoinAnalyzerRewritesOff)
	if set.Has(FeatureColumnarResultDecode) {
		t.Errorf("auto on 25.9 enabled %q; want it off (opt-in only)", FeatureColumnarResultDecode)
	}
	if set.Has(FeatureTSGridChanges) {
		t.Errorf("auto on 25.9 enabled %q; want it off (opt-in only, #1721)", FeatureTSGridChanges)
	}
}

func TestResolve_Auto_NativeAggregatesOffBelow259(t *testing.T) {
	// On 25.8 (the compose / prod-floor substrate) NONE of the native
	// timeSeries*ToGrid aggregates auto-enable: the family floor is 25.9 (the
	// left-open window fix, PR #86588). Only the stable features remain.
	set, _, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, v(25, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff)
	for _, off := range []string{
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridChanges, FeatureTSGridResets,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridDelta, FeatureTSGridIrate, FeatureTSGridIdelta,
	} {
		if set.Has(off) {
			t.Errorf("auto on 25.8 enabled %q; want it off (native floor is 25.9)", off)
		}
	}
}

func TestResolve_Auto_EmptySelectionDefaultsToAuto(t *testing.T) {
	set, _, err := Resolve(Config{Optimizations: "", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency,
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridResets, FeatureTSGridDelta,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridIrate, FeatureTSGridIdelta, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff)
	if set.Has(FeatureTSGridChanges) {
		t.Errorf("empty-selection-defaults-to-auto enabled %q; want it off (opt-in only, #1721)", FeatureTSGridChanges)
	}
}

func TestResolve_Auto_VersionBoundaries(t *testing.T) {
	// The auto-selection matrix as the probed server version crosses each floor,
	// with the boot capability verdict = Available on BOTH probed axes (the
	// server permits the experimental ts-grid setting AND the result-cache
	// settings) so the version floor is the only gate in play.
	// columnar_result_decode and ts_grid_changes (both AutoSelect=false) are
	// absent from every row: columnar_result_decode carries no version floor at
	// all, and ts_grid_changes never auto-selects regardless of version because
	// the native builtin diverges from reference Prometheus on NaN-adjacent
	// windows (#1721) — auto must never select either. result_cache's own
	// 24.8 floor is met by every row here, so it is present in all of them.
	// Every row from 25.3 on meets condition_cache's floor on a build inside
	// conditionCacheUnsafeBuilds, so auto withholds it with exactly one WARN
	// (wantWarned) — a version skip stays silent.
	cases := []struct {
		name       string
		server     Version
		want       []string
		wantWarned []string
	}{
		{
			name:   "24.8 only aggregation_in_order",
			server: v(24, 8),
			want:   []string{FeatureExpHistogramTwoLevel, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureCanonicalMapTypeCast, FeatureMergePlanFilters},
		},
		{
			name:       "25.3 meets condition_cache's floor on a known-unsafe build, no native aggregates",
			server:     v(25, 3),
			want:       []string{FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff},
			wantWarned: []string{FeatureConditionCache},
		},
		{
			name:       "25.6 below the 25.9 native floor (closed-window aggregates)",
			server:     v(25, 6),
			want:       []string{FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff},
			wantWarned: []string{FeatureConditionCache},
		},
		{
			name:       "25.8 still below the 25.9 native floor",
			server:     v(25, 8),
			want:       []string{FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff},
			wantWarned: []string{FeatureConditionCache},
		},
		{
			name:   "25.9 adds eleven ts_grid_* features (left-open window; ts_grid_changes stays opt-in)",
			server: v(25, 9),
			want: []string{
				FeatureAggregationInOrder, FeatureExpHistogramTwoLevel, FeatureLagInFrameAdjacency, FeatureMoveToPrewhere,
				FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridResets, FeatureTSGridDelta,
				FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
				FeatureTSGridHistogram, FeatureTSGridIrate, FeatureTSGridIdelta, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff,
			},
			wantWarned: []string{FeatureConditionCache},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, warns, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			assertSet(t, set, tc.want...)
			if set.Has(FeatureColumnarResultDecode) {
				t.Error("auto selected columnar_result_decode; it is opt-in only (AutoSelect=false)")
			}
			if set.Has(FeatureTSGridChanges) {
				t.Error("auto selected ts_grid_changes; it is opt-in only (AutoSelect=false, #1721)")
			}
			if got := warnedFeatures(warns); !slices.Equal(got, tc.wantWarned) || len(warns) != len(tc.wantWarned) {
				t.Errorf("auto warned %v (%v); want exactly %v (auto is silent on version skips)", got, warns, tc.wantWarned)
			}
		})
	}
}

// TestResolve_DistinctSpill_VersionBoundaries pins distinct_spill's 26.9
// floor for an explicit listing: 26.8 (whose latest build rejects
// max_bytes_before_external_distinct with code 115) leaves it out — and
// refuses it under enforcing — while 26.9 (the first release carrying
// ClickHouse#116569) and later enable it. `auto` alone never picks it (see
// the registry entry's AutoSelect doc).
func TestResolve_DistinctSpill_VersionBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		server Version
		want   bool
	}{
		{"26.8 below the 26.9 floor", Version{Major: 26, Minor: 8, Patch: 36, Build: 3}, false},
		{"26.9 at the floor (first release with the setting)", Version{Major: 26, Minor: 9, Patch: 1, Build: 1629}, true},
		{"26.10 above the floor", Version{Major: 26, Minor: 10, Patch: 2, Build: 103}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listed, _, err := Resolve(Config{Optimizations: "auto," + FeatureDistinctSpill, Mode: Permissive}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := listed.Has(FeatureDistinctSpill); got != tc.want {
				t.Errorf("server %v: listed distinct_spill enabled = %v; want %v", tc.server, got, tc.want)
			}
			auto, _, err := Resolve(Config{Optimizations: "auto"}, tc.server)
			if err != nil {
				t.Fatalf("Resolve auto: %v", err)
			}
			if auto.Has(FeatureDistinctSpill) {
				t.Errorf("server %v: auto enabled distinct_spill; it is reached only by explicit listing", tc.server)
			}
			_, _, err = Resolve(Config{Optimizations: FeatureDistinctSpill, Mode: Enforcing}, tc.server)
			if refused := err != nil; refused == tc.want {
				t.Errorf("server %v: explicit distinct_spill under enforcing refused = %v (%v); want %v", tc.server, refused, err, !tc.want)
			}
		})
	}
}

// TestResolve_Auto_JoinSpill_VersionBoundaries pins join_spill's own 26.4
// floor across below/at/above, independent of TestResolve_Auto_VersionBoundaries
// above (which stops at 25.9 and would otherwise need every AutoSelect=true
// feature re-enumerated up to 26.4 just to add this one row). AutoSelect=true
// like the ts_grid_* family, so `auto` alone — no explicit listing needed —
// is enough to pick it up once the server clears the floor.
func TestResolve_Auto_JoinSpill_VersionBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		server Version
		want   bool
	}{
		{"26.3 below the 26.4 floor", v(26, 3), false},
		{"26.4 at the floor (setting first exists to stamp)", v(26, 4), true},
		{"26.5 above the floor (ratio-default sibling ships here too)", v(26, 5), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, warns, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := set.Has(FeatureJoinSpill); got != tc.want {
				t.Errorf("server %v: join_spill enabled = %v; want %v", tc.server, got, tc.want)
			}
			// Each bare x.y.0.0 row is also a known-unsafe condition_cache
			// build, whose one WARN is the only one auto may emit here.
			if got := warnedFeatures(warns); !slices.Equal(got, []string{FeatureConditionCache}) || len(warns) != 1 {
				t.Errorf("auto emitted warnings %v; want only the condition_cache unsafe-build one (auto is silent on version skips)", warns)
			}
		})
	}
}

func TestResolve_MergePlanFilters_AutoRange(t *testing.T) {
	// auto picks merge_plan_filters on [24.7, 24.11) only, the releases that
	// have query_plan_merge_filters off by default, and is silent on either
	// side. An explicit listing enables it on any server that knows the
	// setting; below 24.7 enforcing refuses it.
	cases := []struct {
		name   string
		server Version
		want   bool
	}{
		{"24.6 below the setting's first release", v(24, 6), false},
		{"24.7 the setting's first release", v(24, 7), true},
		{"24.8 the supported floor", v(24, 8), true},
		{"24.10.3.21 a build on the last line inside it", Version{Major: 24, Minor: 10, Patch: 3, Build: 21}, true},
		{"24.11 the release that turns the setting on", v(24, 11), false},
		{"26.8 above the auto range", v(26, 8), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, warns, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := set.Has(FeatureMergePlanFilters); got != tc.want {
				t.Errorf("server %v: auto merge_plan_filters = %v; want %v", tc.server, got, tc.want)
			}
			if slices.Contains(warnedFeatures(warns), FeatureMergePlanFilters) {
				t.Errorf("auto warned about merge_plan_filters on %v: %v; want a silent skip", tc.server, warns)
			}
			explicit, _, err := Resolve(Config{Optimizations: FeatureMergePlanFilters, Mode: Enforcing}, tc.server)
			if tc.server.Less(v(24, 7)) {
				if err == nil {
					t.Errorf("server %v: explicit merge_plan_filters under enforcing = %v; want an error, the server predates the setting", tc.server, explicit)
				}
				return
			}
			if err != nil || !explicit.Has(FeatureMergePlanFilters) {
				t.Errorf("server %v: explicit merge_plan_filters under enforcing = %v, err %v; want it enabled", tc.server, explicit, err)
			}
		})
	}
}

func TestResolve_MoveToPrewhere_AutoRange(t *testing.T) {
	// auto picks move_to_prewhere on [24.11, 26.2) only and is silent on
	// either side; every server runs its WHERE-only statement, so an
	// explicit listing enables it outside that range too, even under
	// enforcing.
	cases := []struct {
		name   string
		server Version
		want   bool
	}{
		{"24.8 the supported floor", v(24, 8), false},
		{"24.10 below the auto range", v(24, 10), false},
		{"24.11 at the start of the auto range", v(24, 11), true},
		{"26.1.4.2 a build on the last line inside it", Version{Major: 26, Minor: 1, Patch: 4, Build: 2}, true},
		{"26.2 at the end of the auto range", v(26, 2), false},
		{"26.6 above the auto range", v(26, 6), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, warns, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := set.Has(FeatureMoveToPrewhere); got != tc.want {
				t.Errorf("server %v: auto move_to_prewhere = %v; want %v", tc.server, got, tc.want)
			}
			if slices.Contains(warnedFeatures(warns), FeatureMoveToPrewhere) {
				t.Errorf("auto warned about move_to_prewhere on %v: %v; want a silent skip", tc.server, warns)
			}
			explicit, _, err := Resolve(Config{Optimizations: FeatureMoveToPrewhere, Mode: Enforcing}, tc.server)
			if err != nil || !explicit.Has(FeatureMoveToPrewhere) {
				t.Errorf("server %v: explicit move_to_prewhere under enforcing = %v, err %v; want it enabled", tc.server, explicit, err)
			}
		})
	}
}

func TestVersionRange(t *testing.T) {
	r := VersionRange{From: v(24, 11), Until: v(26, 2)}
	for _, tc := range []struct {
		server Version
		want   bool
	}{
		{v(24, 10), false},
		{v(24, 11), true},
		{Version{Major: 26, Minor: 1, Patch: 9, Build: 9}, true},
		{v(26, 2), false},
		{Version{Major: 26, Minor: 2, Patch: 1, Build: 1, Vendor: true}, false},
	} {
		if got := r.Contains(tc.server); got != tc.want {
			t.Errorf("%v.Contains(%v) = %v; want %v", r, tc.server, got, tc.want)
		}
	}
	if !(VersionRange{}).Contains(v(24, 8)) || !(VersionRange{}).Contains(v(99, 0)) {
		t.Error("the zero VersionRange must contain every server")
	}
	for _, tc := range []struct {
		r    VersionRange
		want string
	}{
		{r, ">=24.11, <26.2"},
		{VersionRange{From: v(25, 3)}, ">=25.3"},
		{VersionRange{Until: v(26, 2)}, "<26.2"},
		{VersionRange{}, ""},
	} {
		if got := tc.r.String(); got != tc.want {
			t.Errorf("%#v.String() = %q; want %q", tc.r, got, tc.want)
		}
	}
}

func TestResolve_Auto_OldServerExcludesUnsupportedStable(t *testing.T) {
	// On 24.8 only aggregation_in_order (24.8) is supported; condition_cache
	// (25.3) is silently excluded under auto (no warning, "best available").
	// ResultCacheCapability=Available keeps result_cache's own capability axis
	// clean (its 24.8 floor is met here), so this stays a pure version-floor
	// test for condition_cache.
	set, warns, err := Resolve(Config{Optimizations: "auto", ResultCacheCapability: CapabilityAvailable}, v(24, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureCanonicalMapTypeCast,
		FeatureMergePlanFilters)
	if set.Has(FeatureConditionCache) {
		t.Error("auto enabled condition_cache on 24.8; needs 25.3")
	}
	if len(warns) != 0 {
		t.Errorf("auto skip emitted warnings %v; want none (auto is silent)", warns)
	}
}

func TestResolve_ExplicitList_SupportedEnabled(t *testing.T) {
	set, _, err := Resolve(Config{Optimizations: "aggregation_in_order,condition_cache"}, conditionCacheFixed)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureAggregationInOrder, FeatureConditionCache)
}

func TestResolve_ExplicitList_UnsupportedPermissiveWarns(t *testing.T) {
	// condition_cache on 25.0 (< 25.3): permissive -> WARN + skip, no error.
	set, warns, err := Resolve(Config{
		Optimizations: "condition_cache",
		Mode:          Permissive,
	}, v(25, 0))
	if err != nil {
		t.Fatalf("Resolve: unexpected err %v", err)
	}
	if set.Has(FeatureConditionCache) {
		t.Error("permissive enabled unsupported condition_cache")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "condition_cache") || !strings.Contains(warns[0], "25.3") {
		t.Errorf("permissive warnings = %v; want one naming condition_cache + 25.3", warns)
	}
}

func TestResolve_ExplicitList_UnsupportedEnforcingFatal(t *testing.T) {
	_, _, err := Resolve(Config{
		Optimizations: "condition_cache",
		Mode:          Enforcing,
	}, v(25, 0))
	if err == nil {
		t.Fatal("enforcing unsupported: want fatal error, got nil")
	}
	if !strings.Contains(err.Error(), "condition_cache") || !strings.Contains(err.Error(), "25.3") {
		t.Errorf("err = %v; want it to name condition_cache + 25.3", err)
	}
}

func TestResolve_UnknownID_FatalBothModes(t *testing.T) {
	for _, mode := range []Mode{Permissive, Enforcing} {
		_, _, err := Resolve(Config{
			Optimizations: "aggregation_in_order,bogus_feature",
			Mode:          mode,
		}, v(25, 8))
		if err == nil {
			t.Fatalf("mode %v: unknown id must be fatal, got nil", mode)
		}
		if !strings.Contains(err.Error(), "bogus_feature") {
			t.Errorf("mode %v: err = %v; want it to name bogus_feature", mode, err)
		}
	}
}

func TestResolve_ExplicitTSGrid_Supported(t *testing.T) {
	// Experimental ts_grid_range IS reachable by explicit listing (25.9+) when
	// the server also permits the experimental setting (Capability=Available).
	set, _, err := Resolve(Config{Optimizations: "ts_grid_range", Capability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureTSGridRange)
}

func TestResolve_TSGridLastOverTime_ExplicitSupported(t *testing.T) {
	// ts_grid_last_over_time IS reachable by explicit listing (26.6+) when the
	// server also permits the experimental setting.
	set, _, err := Resolve(Config{Optimizations: "ts_grid_last_over_time", Capability: CapabilityAvailable}, v(26, 6))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureTSGridLastOverTime)
}

func TestResolve_TSGridLastOverTime_BelowFloorEnforcingFatal(t *testing.T) {
	// 26.5 (this repo's own chdb_substrate, versions.yaml) sits one minor below
	// the 26.6 floor — the two upstream correctness fixes
	// (ClickHouse/ClickHouse#106504, #106577) this feature's own registry doc
	// names are absent there, so explicit + enforcing must refuse to run.
	_, _, err := Resolve(Config{
		Optimizations: "ts_grid_last_over_time",
		Mode:          Enforcing,
		Capability:    CapabilityAvailable,
	}, v(26, 5))
	if err == nil {
		t.Fatal("explicit ts_grid_last_over_time on 26.5 under enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "ts_grid_last_over_time") || !strings.Contains(err.Error(), "26.6") {
		t.Errorf("err = %v; want it to name ts_grid_last_over_time + 26.6", err)
	}
}

func TestResolve_TSGridLastOverTime_OptInOnly(t *testing.T) {
	// AutoSelect is false (a brand-new floor with no fielded validation yet,
	// mirroring quantile_prom_histogram / map_bucketed_serialization): auto
	// must not enable it even on a server well past its 26.6 floor.
	set, _, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityAvailable}, v(26, 6))
	if err != nil {
		t.Fatalf("Resolve(auto): %v", err)
	}
	if set.Has(FeatureTSGridLastOverTime) {
		t.Error("auto enabled ts_grid_last_over_time; it is opt-in only (AutoSelect=false, new 26.6 floor)")
	}
}

func TestResolve_ColumnarResultDecode_OptInOnly(t *testing.T) {
	// columnar_result_decode is opt-in only: auto must NOT enable it, even on a
	// brand-new server, since it is a perf tradeoff (a second ch-go dial).
	autoSet, _, err := Resolve(Config{Optimizations: "auto"}, v(25, 8))
	if err != nil {
		t.Fatalf("Resolve(auto): %v", err)
	}
	if autoSet.Has(FeatureColumnarResultDecode) {
		t.Error("auto must not enable columnar_result_decode (opt-in only)")
	}
}

func TestResolve_ColumnarResultDecode_NoVersionFloor(t *testing.T) {
	// columnar_result_decode is a client-side decode with no version gate
	// (MinVersion AlwaysAvailable): listing it explicitly enables it on ANY
	// server version, in enforcing mode, with no "needs ClickHouse >=X" error.
	for _, ver := range []Version{{Major: 24, Minor: 0}, {Major: 24, Minor: 8}, {Major: 99, Minor: 9}} {
		set, _, err := Resolve(Config{Optimizations: "columnar_result_decode", Mode: Enforcing}, ver)
		if err != nil {
			t.Fatalf("Resolve(columnar_result_decode) on %s: %v", ver, err)
		}
		if !set.Has(FeatureColumnarResultDecode) {
			t.Errorf("columnar_result_decode not enabled on %s", ver)
		}
	}
}

func TestResolve_AutoPlusOptIn_UnionsBoth(t *testing.T) {
	// The headline case: "auto,columnar_result_decode" = the version-gated auto
	// set PLUS the opt-in feature, without bailing out of auto. On 25.9 the auto
	// half includes eleven of the twelve 25.9-floored ts_grid_* features
	// (ts_grid_changes stays opt-in-only, #1721, and is absent even from the
	// explicit union here since it was not itself listed).
	set, _, err := Resolve(Config{Optimizations: "auto,columnar_result_decode", Capability: CapabilityAvailable, ResultCacheCapability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve(auto,columnar_result_decode): %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere,
		FeatureAggregationInOrder, FeatureLagInFrameAdjacency,
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridResets, FeatureTSGridDelta,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridIrate, FeatureTSGridIdelta, FeatureResultCache,
		FeatureColumnarResultDecode, FeatureVectorJoinAnalyzerRewritesOff)
}

func TestResolve_AutoPlusOptIn_AutoSetStillVersionGated(t *testing.T) {
	// On 24.8 the auto half drops condition_cache (needs 25.3) but keeps
	// aggregation_in_order; the opt-in (no floor) still enables. Auto stays
	// silent about its own version skips even when composed.
	// ResultCacheCapability=Available keeps result_cache's own capability axis
	// clean, so it resolves in on its 24.8 floor rather than adding a spurious
	// capability-block warning to this version-skip test.
	set, warns, err := Resolve(Config{Optimizations: "auto,columnar_result_decode", ResultCacheCapability: CapabilityAvailable}, v(24, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureColumnarResultDecode, FeatureResultCache,
		FeatureCanonicalMapTypeCast, FeatureMergePlanFilters)
	if len(warns) != 0 {
		t.Errorf("auto-skip in a composed selection emitted warnings %v; want none", warns)
	}
}

func TestResolve_AutoPlusExplicitVersionGated_EnforcingFatal(t *testing.T) {
	// An explicit version-gated id keeps its "I require this" contract even next
	// to auto: condition_cache on 25.0 under Enforcing is fatal (unlike the
	// silent skip auto alone would do).
	_, _, err := Resolve(Config{Optimizations: "auto,condition_cache", Mode: Enforcing}, v(25, 0))
	if err == nil {
		t.Fatal("auto,condition_cache on 25.0 enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "condition_cache") || !strings.Contains(err.Error(), "25.3") {
		t.Errorf("err = %v; want it to name condition_cache + 25.3", err)
	}
}

func TestResolve_OffCannotBeCombined(t *testing.T) {
	for _, sel := range []string{"auto,off", "off,columnar_result_decode", "off,auto"} {
		_, _, err := Resolve(Config{Optimizations: sel}, v(25, 8))
		if err == nil {
			t.Errorf("%q: want fatal (off is absolute), got nil", sel)
			continue
		}
		if !strings.Contains(err.Error(), "off") {
			t.Errorf("%q: err = %v; want it to mention off", sel, err)
		}
	}
}

func TestResolve_LegacyTrue_ForceEnables(t *testing.T) {
	set, warns, err := Resolve(Config{
		Optimizations: "auto",
		Capability:    CapabilityAvailable,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !set.Has(FeatureTSGridRange) {
		t.Error("legacy true did not force-enable ts_grid_range")
	}
	if !hasDeprecation(warns) {
		t.Errorf("legacy set must emit deprecation warning; warns = %v", warns)
	}
}

func TestResolve_LegacyFalse_ForceDisables(t *testing.T) {
	// Legacy false (with no new explicit list) force-disables ts_grid_range.
	// Under the default auto on a 25.9 server ts_grid_range is auto-selected
	// (AutoSelect=true, floor met), so this is an ACTIVE removal — the operator's
	// escape hatch back to the fan-out rate path — while still emitting the
	// deprecation notice.
	set, warns, err := Resolve(Config{
		Optimizations: "auto",
		Capability:    CapabilityAvailable,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: false},
	}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("legacy false did not force-disable ts_grid_range")
	}
	if !hasDeprecation(warns) {
		t.Errorf("legacy set must emit deprecation warning; warns = %v", warns)
	}
}

func TestResolve_LegacyTrue_UnsupportedPermissiveWarns(t *testing.T) {
	// Legacy true on a server below the ts_grid_range floor -> permissive WARN.
	set, warns, err := Resolve(Config{
		Optimizations: "auto",
		Mode:          Permissive,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 0))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("ts_grid_range enabled below 25.9")
	}
	if !hasDeprecation(warns) {
		t.Errorf("want deprecation warning; warns = %v", warns)
	}
}

func TestResolve_LegacyTrue_UnsupportedEnforcingFatal(t *testing.T) {
	_, _, err := Resolve(Config{
		Optimizations: "auto",
		Mode:          Enforcing,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 0))
	if err == nil {
		t.Fatal("legacy true unsupported under enforcing: want fatal, got nil")
	}
}

func TestResolve_BothLegacyAndExplicitList_NewWins(t *testing.T) {
	// New CERBERUS_CH_OPTIMIZATIONS list set AND legacy set -> new wins, legacy
	// ignored with a warning (permissive).
	set, warns, err := Resolve(Config{
		Optimizations: "aggregation_in_order",
		Mode:          Permissive,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureAggregationInOrder)
	if set.Has(FeatureTSGridRange) {
		t.Error("legacy true leaked ts_grid_range when a new explicit list was set")
	}
	if !anyContains(warns, "ignored") {
		t.Errorf("want a 'legacy ignored' warning; warns = %v", warns)
	}
}

func TestResolve_BothLegacyAndExplicitList_EnforcingFatal(t *testing.T) {
	_, _, err := Resolve(Config{
		Optimizations: "aggregation_in_order",
		Mode:          Enforcing,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 8))
	if err == nil {
		t.Fatal("legacy + explicit list under enforcing: want fatal, got nil")
	}
}

func TestResolve_LegacyUnset_NoEffect(t *testing.T) {
	// Unset legacy is a no-op: the resolved set is exactly what plain auto gives
	// (so on 25.9 ts_grid_range/resample ARE present — auto-selected by version,
	// not by the legacy flag; ts_grid_changes stays absent — it is opt-in only,
	// #1721) and no deprecation notice is emitted.
	set, warns, err := Resolve(Config{
		Optimizations: "auto",
		Capability:    CapabilityAvailable,
		LegacyTSGrid:  LegacyFlag{Set: false},
	}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency,
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridResets, FeatureTSGridDelta,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridIrate, FeatureTSGridIdelta, FeatureVectorJoinAnalyzerRewritesOff)
	if hasDeprecation(warns) {
		t.Errorf("unset legacy must not emit deprecation; warns = %v", warns)
	}
}

func TestRegistry_SeededEntries(t *testing.T) {
	reg := Registry()
	// AutoSelect is decoupled from Stability: the native timeSeries*ToGrid
	// aggregates are Experimental maturity yet mostly AutoSelect=true (auto
	// picks them by version). Two features are AutoSelect=false, opt-in only:
	// columnar_result_decode (a perf tradeoff) and ts_grid_changes (the native
	// builtin diverges from reference Prometheus on NaN-adjacent windows,
	// #1721).
	// RequiresExperimentalTSGrid marks the twelve native timeSeries*ToGrid
	// features (the ten aggregates — rate, increase, resample, changes,
	// resets, deriv, predict_linear, delta, irate, idelta — plus the
	// ts_grid_recollapse shape knob that rides on the rate one and
	// ts_grid_histogram); the stable/client-side features leave it false.
	// RequiresResultCacheCapability marks only result_cache, gated on its OWN
	// boot probe (see capability.go / resolve.go).
	want := map[string]Feature{
		FeatureAggregationInOrder:             {ID: FeatureAggregationInOrder, MinVersion: v(24, 8), Stability: Stable, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureConditionCache:                 {ID: FeatureConditionCache, MinVersion: v(25, 3), Stability: Stable, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureTSGridRange:                    {ID: FeatureTSGridRange, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridIncrease:                 {ID: FeatureTSGridIncrease, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridResample:                 {ID: FeatureTSGridResample, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureColumnarResultDecode:           {ID: FeatureColumnarResultDecode, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSGridChanges:                  {ID: FeatureTSGridChanges, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureTSGridResets:                   {ID: FeatureTSGridResets, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridDeriv:                    {ID: FeatureTSGridDeriv, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridPredictLinear:            {ID: FeatureTSGridPredictLinear, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridInstant:                  {ID: FeatureTSGridInstant, MinVersion: v(26, 5), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureTSGridRecollapse:               {ID: FeatureTSGridRecollapse, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridVectorAgg:                {ID: FeatureTSGridVectorAgg, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureTSGridHistogram:                {ID: FeatureTSGridHistogram, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureQuantilePromHistogram:          {ID: FeatureQuantilePromHistogram, MinVersion: v(25, 10), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSGridDelta:                    {ID: FeatureTSGridDelta, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridIrate:                    {ID: FeatureTSGridIrate, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureTSGridIdelta:                   {ID: FeatureTSGridIdelta, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: true},
		FeatureLagInFrameAdjacency:            {ID: FeatureLagInFrameAdjacency, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureFixedAccumulatorExtrapolated:   {ID: FeatureFixedAccumulatorExtrapolated, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureSortedSlabOverTime:             {ID: FeatureSortedSlabOverTime, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSGridGroupArray:               {ID: FeatureTSGridGroupArray, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureMapBucketedSerialization:       {ID: FeatureMapBucketedSerialization, MinVersion: v(26, 4), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSGridLastOverTime:             {ID: FeatureTSGridLastOverTime, MinVersion: v(26, 6), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureColumnStatistics:               {ID: FeatureColumnStatistics, MinVersion: v(26, 3), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureClassicBucketMergeSumMap:       {ID: FeatureClassicBucketMergeSumMap, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureExpHistogramMergeSumMap:        {ID: FeatureExpHistogramMergeSumMap, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureJoinSpill:                      {ID: FeatureJoinSpill, MinVersion: v(26, 4), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureDistinctSpill:                  {ID: FeatureDistinctSpill, MinVersion: v(26, 9), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTraceIDProjection:              {ID: FeatureTraceIDProjection, MinVersion: v(25, 5), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureLokiCatalogMV:                  {ID: FeatureLokiCatalogMV, MinVersion: v(24, 10), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTempoTagCatalogMV:              {ID: FeatureTempoTagCatalogMV, MinVersion: v(24, 10), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTraceIDBitmapFilter:            {ID: FeatureTraceIDBitmapFilter, MinVersion: v(25, 11), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureArgAndMaxFusion:                {ID: FeatureArgAndMaxFusion, MinVersion: v(25, 11), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureResultCache:                    {ID: FeatureResultCache, MinVersion: v(24, 8), Stability: Stable, AutoSelect: true, RequiresResultCacheCapability: true},
		FeatureLazyMaterialization:            {ID: FeatureLazyMaterialization, MinVersion: v(25, 11), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureExplainEstimate:                {ID: FeatureExplainEstimate, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureCardinalityProbe:               {ID: FeatureCardinalityProbe, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureFullTextIndex:                  {ID: FeatureFullTextIndex, MinVersion: v(26, 2), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTextIndexLineFilter:            {ID: FeatureTextIndexLineFilter, MinVersion: v(26, 4), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureDownsampleTier:                 {ID: FeatureDownsampleTier, MinVersion: v(25, 9), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: true},
		FeatureTraceIDExternalTable:           {ID: FeatureTraceIDExternalTable, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSGridTagGroups:                {ID: FeatureTSGridTagGroups, MinVersion: v(26, 2), Stability: Experimental, AutoSelect: false, RequiresExperimentalTSGrid: false},
		FeatureTSThrowDuplicateSeriesIf:       {ID: FeatureTSThrowDuplicateSeriesIf, MinVersion: v(26, 2), Stability: Experimental, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureExpHistogramTwoLevel:           {ID: FeatureExpHistogramTwoLevel, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, RequiresExperimentalTSGrid: false},
		FeatureHistogramAdaptiveAggregatorOff: {ID: FeatureHistogramAdaptiveAggregatorOff, MinVersion: v(26, 8), Stability: Stable, AutoSelect: true},
		FeatureClassicBucketLayoutTwoLevel:    {ID: FeatureClassicBucketLayoutTwoLevel, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, AutoRange: VersionRange{From: v(26, 3), Until: v(26, 8)}},
		FeatureQueryLogUnion:                  {ID: FeatureQueryLogUnion, MinVersion: AlwaysAvailable, Stability: Experimental, AutoSelect: false, RequiresQueryLogUnionCapability: true},
		FeatureXCerbHistogramQuantile:         {ID: FeatureXCerbHistogramQuantile, MinVersion: v(26, 6), Stability: Experimental, AutoSelect: false, RequiresNativeKernel: true},
		FeatureMoveToPrewhere:                 {ID: FeatureMoveToPrewhere, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, AutoRange: VersionRange{From: v(24, 11), Until: v(26, 2)}},
		FeatureCanonicalMapTypeCast:           {ID: FeatureCanonicalMapTypeCast, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, AutoRange: VersionRange{Until: v(25, 1)}},
		FeatureSearchDrainScalarTraces:        {ID: FeatureSearchDrainScalarTraces, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, AutoRange: VersionRange{From: v(26, 2), Until: v(26, 4)}},
		FeatureSearchDrainTraceBounds:         {ID: FeatureSearchDrainTraceBounds, MinVersion: AlwaysAvailable, Stability: Stable, AutoSelect: true, AutoRange: VersionRange{From: v(26, 2), Until: v(26, 4)}},
		FeatureMergePlanFilters:               {ID: FeatureMergePlanFilters, MinVersion: v(24, 7), Stability: Stable, AutoSelect: true, AutoRange: VersionRange{Until: v(24, 11)}, SettingOnly: true},
		FeatureVectorJoinAnalyzerRewritesOff:  {ID: FeatureVectorJoinAnalyzerRewritesOff, MinVersion: v(25, 2), Stability: Stable, AutoSelect: true, SettingOnly: true},
	}
	if len(reg) != len(want) {
		t.Fatalf("registry has %d entries; want %d", len(reg), len(want))
	}
	for _, f := range reg {
		w, ok := want[f.ID]
		if !ok {
			t.Errorf("unexpected feature %q", f.ID)
			continue
		}
		if f.MinVersion != w.MinVersion || f.AutoRange != w.AutoRange || f.Stability != w.Stability || f.AutoSelect != w.AutoSelect ||
			f.RequiresExperimentalTSGrid != w.RequiresExperimentalTSGrid || f.RequiresResultCacheCapability != w.RequiresResultCacheCapability ||
			f.RequiresQueryLogUnionCapability != w.RequiresQueryLogUnionCapability || f.RequiresNativeKernel != w.RequiresNativeKernel {
			t.Errorf("feature %q = %+v; want minVersion/stability/autoSelect/capability axes %+v", f.ID, f, w)
		}
	}
}

func TestResolve_Auto_CapabilityForbidden_DropsNativeKeepsStable(t *testing.T) {
	// A 25.9 server (every native floor met) whose boot verdict is FORBIDDEN:
	// auto drops all twelve native ts_grid_* features and keeps the
	// non-experimental stable ones (aggregation_in_order, condition_cache).
	// Eleven of the twelve are AutoSelect=true and each emits a boot WARN
	// naming the experimental setting + the fan-out fallback (auto is silent
	// on version skips, but NOT on a capability block — the operator should
	// see a working deployment lost the native path). ts_grid_changes is the
	// twelfth: it is AutoSelect=false (opt-in only, #1721), so auto never
	// even considers it — it is absent from the resolved set for that reason
	// alone, independent of the capability verdict, and produces no WARN of
	// its own. ResultCacheCapability=Available keeps the SEPARATE result-cache
	// probe clean — this test is about the ts-grid axis alone, and the two
	// axes are independent (a server can forbid one setting while permitting
	// the other) — so result_cache resolves in normally alongside the other
	// non-experimental stable features.
	set, warns, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityForbidden, ResultCacheCapability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff)
	// 25.9 is also a known-unsafe condition_cache build; its WARN is a
	// different axis and is set aside before counting the capability ones.
	var capabilityWarns []string
	for _, w := range warns {
		if !strings.HasPrefix(w, `ch_opt "`+FeatureConditionCache+`"`) {
			capabilityWarns = append(capabilityWarns, w)
		}
	}
	if len(warns)-len(capabilityWarns) != 1 {
		t.Errorf("want exactly one condition_cache unsafe-build WARN; got %v", warns)
	}
	warns = capabilityWarns
	for _, native := range []string{
		FeatureTSGridRange, FeatureTSGridIncrease, FeatureTSGridResample, FeatureTSGridChanges, FeatureTSGridResets,
		FeatureTSGridDeriv, FeatureTSGridPredictLinear, FeatureTSGridRecollapse,
		FeatureTSGridHistogram, FeatureTSGridDelta, FeatureTSGridIrate, FeatureTSGridIdelta,
	} {
		if set.Has(native) {
			t.Errorf("auto enabled %q on a capability-forbidden server; want it dropped to fan-out", native)
		}
	}
	if len(warns) != 11 {
		t.Fatalf("want one WARN per capability-dropped AutoSelect=true native feature (11, excludes ts_grid_changes which is opt-in only); got %d: %v", len(warns), warns)
	}
	for _, w := range warns {
		if !strings.Contains(w, "allow_experimental_time_series_aggregate_functions") || !strings.Contains(w, "fan-out") {
			t.Errorf("capability WARN %q must name the experimental setting + the fan-out fallback", w)
		}
	}
}

func TestResolve_Auto_CapabilityUnreachable_DropsNative(t *testing.T) {
	// An inconclusive (UNREACHABLE) verdict is conservative — identical to
	// FORBIDDEN for selection: auto drops the native family and keeps stable.
	// ResultCacheCapability=Available isolates this to the ts-grid axis alone.
	set, _, err := Resolve(Config{Optimizations: "auto", Capability: CapabilityUnreachable, ResultCacheCapability: CapabilityAvailable}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureResultCache, FeatureVectorJoinAnalyzerRewritesOff)
	for _, native := range []string{FeatureTSGridRange, FeatureTSGridResample, FeatureTSGridChanges, FeatureTSGridResets} {
		if set.Has(native) {
			t.Errorf("auto enabled %q on an unreachable-capability server; want it dropped", native)
		}
	}
}

func TestResolve_Auto_CapabilityUnknown_DropsNative(t *testing.T) {
	// The zero-value verdict (canary never ran / not threaded in) is conservative:
	// the native family stays off so a caller that forgets to probe can never
	// silently re-enable the experimental path.
	set, _, err := Resolve(Config{Optimizations: "auto"}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureExpHistogramTwoLevel, FeatureMoveToPrewhere, FeatureAggregationInOrder, FeatureLagInFrameAdjacency, FeatureVectorJoinAnalyzerRewritesOff)
}

func TestResolve_ExplicitTSGrid_CapabilityForbidden_EnforcingFatal(t *testing.T) {
	// An explicit ts_grid_range on a version-capable (25.9) server that FORBIDS
	// the setting behaves exactly like an explicit feature on a too-old server:
	// enforcing -> FATAL. The error names the feature + the experimental setting.
	_, _, err := Resolve(Config{
		Optimizations: "ts_grid_range",
		Mode:          Enforcing,
		Capability:    CapabilityForbidden,
	}, v(25, 9))
	if err == nil {
		t.Fatal("explicit ts_grid_range on a capability-forbidden server under enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "ts_grid_range") || !strings.Contains(err.Error(), "allow_experimental_time_series_aggregate_functions") {
		t.Errorf("err = %v; want it to name ts_grid_range + the experimental setting", err)
	}
}

func TestResolve_ExplicitTSGrid_CapabilityUnreachable_EnforcingDegradesNotFatal(t *testing.T) {
	// An explicit ts_grid_range on a version-capable (25.9) server whose boot
	// canary was INCONCLUSIVE (Unreachable) must NOT be fatal under enforcing --
	// unlike a FORBIDDEN verdict. The probe could not reach a verdict, so cerberus
	// mirrors the version probe's connectivity fallback: degrade to fan-out with a
	// WARN, never crash. (Before this fix the canary itself spuriously returned
	// Unreachable on every healthy server, and this enforcing+explicit path turned
	// that into a fatal that crashed boot.)
	set, warns, err := Resolve(Config{
		Optimizations: "ts_grid_range",
		Mode:          Enforcing,
		Capability:    CapabilityUnreachable,
	}, v(25, 9))
	if err != nil {
		t.Fatalf("explicit ts_grid_range + Unreachable under enforcing must degrade, not fatal; got err %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("inconclusive verdict must drop ts_grid_range to fan-out, not enable it")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "ts_grid_range") || !strings.Contains(warns[0], "inconclusive") {
		t.Errorf("warns = %v; want one naming ts_grid_range + the inconclusive probe", warns)
	}
}

func TestResolve_ExplicitTSGrid_CapabilityUnknown_EnforcingDegradesNotFatal(t *testing.T) {
	// The zero-value verdict (canary never ran / not threaded in) is inconclusive
	// too: an explicit request under enforcing degrades with a WARN rather than a
	// fatal, exactly like Unreachable.
	set, warns, err := Resolve(Config{
		Optimizations: "ts_grid_range",
		Mode:          Enforcing,
		Capability:    CapabilityUnknown,
	}, v(25, 9))
	if err != nil {
		t.Fatalf("explicit ts_grid_range + Unknown under enforcing must degrade, not fatal; got err %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("unknown verdict must drop ts_grid_range to fan-out, not enable it")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "inconclusive") {
		t.Errorf("warns = %v; want one naming the inconclusive probe", warns)
	}
}

func TestResolve_LegacyTrue_CapabilityUnreachable_EnforcingDegradesNotFatal(t *testing.T) {
	// The legacy force-enable follows the same inconclusive-is-not-fatal rule as
	// an explicit list: a 25.9-capable server with an Unreachable canary degrades
	// to fan-out with a WARN under enforcing, not a fatal.
	set, warns, err := Resolve(Config{
		Optimizations: "auto",
		Mode:          Enforcing,
		Capability:    CapabilityUnreachable,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 9))
	if err != nil {
		t.Fatalf("legacy true + Unreachable under enforcing must degrade, not fatal; got err %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("inconclusive verdict must drop the legacy force-enable to fan-out")
	}
	if !anyContains(warns, "inconclusive") {
		t.Errorf("warns = %v; want one naming the inconclusive probe", warns)
	}
}

func TestResolve_ExplicitTSGrid_CapabilityForbidden_PermissiveWarns(t *testing.T) {
	// Same shape under permissive: WARN + skip, no error, feature absent.
	set, warns, err := Resolve(Config{
		Optimizations: "ts_grid_range",
		Mode:          Permissive,
		Capability:    CapabilityForbidden,
	}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: unexpected err %v", err)
	}
	if set.Has(FeatureTSGridRange) {
		t.Error("permissive enabled ts_grid_range on a capability-forbidden server")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "ts_grid_range") || !strings.Contains(warns[0], "allow_experimental_time_series_aggregate_functions") {
		t.Errorf("permissive warns = %v; want one naming ts_grid_range + the experimental setting", warns)
	}
}

func TestResolve_ExplicitTSGrid_VersionTooOld_NotMaskedByCapability(t *testing.T) {
	// When the server is BOTH too old AND would forbid the setting, the
	// version floor is reported first (the most specific cause), not the
	// capability block. Enforcing on 25.0 -> fatal naming the 25.9 floor.
	_, _, err := Resolve(Config{
		Optimizations: "ts_grid_range",
		Mode:          Enforcing,
		Capability:    CapabilityForbidden,
	}, v(25, 0))
	if err == nil {
		t.Fatal("explicit ts_grid_range on 25.0 under enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "25.9") {
		t.Errorf("err = %v; want it to report the version floor (25.9), not the capability block", err)
	}
}

func TestResolve_ExplicitNonExperimental_CapabilityForbidden_StillEnabled(t *testing.T) {
	// A capability-forbidden verdict only gates the experimental ts_grid family.
	// Non-experimental features (condition_cache) are untouched and resolve
	// normally even under enforcing on a forbidden server.
	set, _, err := Resolve(Config{
		Optimizations: "condition_cache",
		Mode:          Enforcing,
		Capability:    CapabilityForbidden,
	}, conditionCacheFixed)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureConditionCache)
}

// TestResolve_ResultCache_AutoDropsOnForbiddenCapability_KeepsTSGridAxisIndependent
// pins result_cache's own capability axis: a server whose result-cache probe
// comes back FORBIDDEN drops result_cache from the auto set while the
// UNRELATED ts-grid axis (here left Available) resolves in its own features
// normally — the two axes never leak into each other.
func TestResolve_ResultCache_AutoDropsOnForbiddenCapability_KeepsTSGridAxisIndependent(t *testing.T) {
	set, warns, err := Resolve(Config{
		Optimizations:         "auto",
		Capability:            CapabilityAvailable,
		ResultCacheCapability: CapabilityForbidden,
	}, v(25, 9))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if set.Has(FeatureResultCache) {
		t.Error("auto enabled result_cache on a capability-forbidden server; want it dropped")
	}
	if !set.Has(FeatureTSGridRange) || !set.Has(FeatureAggregationInOrder) {
		t.Errorf("result_cache's own forbidden capability leaked into the ts-grid/stable axes; set = %v", set.IDs())
	}
	if !anyContains(warns, "use_query_cache") {
		t.Errorf("warns = %v; want one naming use_query_cache", warns)
	}
}

// TestResolve_ResultCache_AutoDropsOnUnreachableOrUnknownCapability pins the
// conservative treatment of an inconclusive result-cache probe verdict,
// mirroring the ts-grid axis's own Unreachable/Unknown handling.
func TestResolve_ResultCache_AutoDropsOnUnreachableOrUnknownCapability(t *testing.T) {
	for _, capability := range []Capability{CapabilityUnreachable, CapabilityUnknown} {
		t.Run(capability.String(), func(t *testing.T) {
			set, _, err := Resolve(Config{Optimizations: "auto", ResultCacheCapability: capability}, v(25, 9))
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if set.Has(FeatureResultCache) {
				t.Errorf("auto enabled result_cache on capability=%v; want it dropped (conservative)", capability)
			}
		})
	}
}

// TestResolve_ExplicitResultCache_Supported pins the explicit-list path: a
// server that meets the 24.8 floor and permits the setting enables
// result_cache when it is listed explicitly (not just under auto).
func TestResolve_ExplicitResultCache_Supported(t *testing.T) {
	set, _, err := Resolve(Config{Optimizations: "result_cache", ResultCacheCapability: CapabilityAvailable}, v(24, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	assertSet(t, set, FeatureResultCache)
}

// TestResolve_ExplicitResultCache_CapabilityForbidden_EnforcingFatal mirrors
// TestResolve_ExplicitTSGrid_CapabilityForbidden_EnforcingFatal for the
// result-cache axis: a definitive Forbidden verdict on an explicitly
// requested feature is fatal under enforcing.
func TestResolve_ExplicitResultCache_CapabilityForbidden_EnforcingFatal(t *testing.T) {
	_, _, err := Resolve(Config{
		Optimizations:         "result_cache",
		Mode:                  Enforcing,
		ResultCacheCapability: CapabilityForbidden,
	}, v(25, 9))
	if err == nil {
		t.Fatal("explicit result_cache on a capability-forbidden server under enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "result_cache") || !strings.Contains(err.Error(), "use_query_cache") {
		t.Errorf("err = %v; want it to name result_cache + use_query_cache", err)
	}
}

// TestResolve_ExplicitResultCache_CapabilityUnreachable_EnforcingDegradesNotFatal
// mirrors the ts-grid axis's own inconclusive-is-not-fatal rule: an explicit
// request whose probe could not reach a verdict degrades with a WARN under
// enforcing instead of crashing boot.
func TestResolve_ExplicitResultCache_CapabilityUnreachable_EnforcingDegradesNotFatal(t *testing.T) {
	set, warns, err := Resolve(Config{
		Optimizations:         "result_cache",
		Mode:                  Enforcing,
		ResultCacheCapability: CapabilityUnreachable,
	}, v(25, 9))
	if err != nil {
		t.Fatalf("explicit result_cache + Unreachable under enforcing must degrade, not fatal; got err %v", err)
	}
	if set.Has(FeatureResultCache) {
		t.Error("inconclusive verdict must drop result_cache, not enable it")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "result_cache") || !strings.Contains(warns[0], "inconclusive") {
		t.Errorf("warns = %v; want one naming result_cache + the inconclusive probe", warns)
	}
}

func TestResolve_LegacyTrue_CapabilityForbidden_EnforcingFatal(t *testing.T) {
	// The legacy CERBERUS_EXPERIMENTAL_TS_GRID_RANGE force-enable is itself a
	// RequiresExperimentalTSGrid request, so a forbidden server makes it fatal
	// under enforcing exactly as a too-old server does.
	_, _, err := Resolve(Config{
		Optimizations: "auto",
		Mode:          Enforcing,
		Capability:    CapabilityForbidden,
		LegacyTSGrid:  LegacyFlag{Set: true, Value: true},
	}, v(25, 9))
	if err == nil {
		t.Fatal("legacy true on a capability-forbidden server under enforcing: want fatal, got nil")
	}
	if !strings.Contains(err.Error(), "allow_experimental_time_series_aggregate_functions") {
		t.Errorf("err = %v; want it to name the experimental setting", err)
	}
}

// TestResolve_Auto_RecollapseTracksTSGridRange pins the dependency the registry
// cannot express as a field: ts_grid_recollapse is a NARROWING of ts_grid_range
// (it defers the label-shaping tower past that feature's aggregate), so under
// auto the two must resolve as a unit. They share a 25.9 floor and the same
// experimental-setting gate precisely so this holds, and it is asserted in BOTH
// directions across every gate that can drop one of them — a floor drift or a
// changed RequiresExperimentalTSGrid on either entry would otherwise silently
// leave the deferred-shaping shape enabled with no native grid to defer past
// (or a native grid that never gets the hoist).
func TestResolve_Auto_RecollapseTracksTSGridRange(t *testing.T) {
	cases := []struct {
		name       string
		server     Version
		capability Capability
		want       bool
	}{
		{name: "25.9 available enables both", server: v(25, 9), capability: CapabilityAvailable, want: true},
		{name: "26.5 available enables both", server: v(26, 5), capability: CapabilityAvailable, want: true},
		{name: "25.8 below the shared floor drops both", server: v(25, 8), capability: CapabilityAvailable, want: false},
		{name: "25.6 below the shared floor drops both", server: v(25, 6), capability: CapabilityAvailable, want: false},
		{name: "capability forbidden drops both", server: v(25, 9), capability: CapabilityForbidden, want: false},
		{name: "capability unreachable drops both", server: v(25, 9), capability: CapabilityUnreachable, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, _, err := Resolve(Config{Optimizations: "auto", Capability: tc.capability}, tc.server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := set.Has(FeatureTSGridRange); got != tc.want {
				t.Errorf("Has(%q) = %v; want %v", FeatureTSGridRange, got, tc.want)
			}
			if got := set.Has(FeatureTSGridRecollapse); got != tc.want {
				t.Errorf("Has(%q) = %v; want %v", FeatureTSGridRecollapse, got, tc.want)
			}
		})
	}
}

func assertSet(t *testing.T, set EnabledSet, want ...string) {
	t.Helper()
	got := set.IDs()
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("set = %v; want %v", got, want)
	}
}

func hasDeprecation(warns []string) bool {
	return anyContains(warns, "deprecated")
}

func anyContains(warns []string, sub string) bool {
	for _, w := range warns {
		if strings.Contains(strings.ToLower(w), strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// The periodic re-resolution swaps the live set only when Equal reports a
// genuine transition, so both of Equal's arms decide whether a running server
// churns its optimizer state and its logs. Each arm is pinned on its own: a
// size difference, and a same-size set whose ids differ.
func TestEnabledSetEqual(t *testing.T) {
	resolve := func(selection string, server Version) EnabledSet {
		t.Helper()
		set, _, err := Resolve(Config{Optimizations: selection, Capability: CapabilityAvailable}, server)
		if err != nil {
			t.Fatalf("Resolve(%q, %v): %v", selection, server, err)
		}
		return set
	}

	cases := []struct {
		name string
		a, b EnabledSet
		want bool
	}{
		{
			name: "same selection on the same server re-probes to the same set",
			a:    resolve("aggregation_in_order,condition_cache", conditionCacheFixed),
			b:    resolve("aggregation_in_order,condition_cache", conditionCacheFixed),
			want: true,
		},
		{
			name: "both empty",
			a:    resolve("off", v(25, 9)),
			b:    resolve("off", v(25, 8)),
			want: true,
		},
		{
			name: "different sizes",
			a:    resolve("aggregation_in_order,condition_cache", conditionCacheFixed),
			b:    resolve("aggregation_in_order", conditionCacheFixed),
			want: false,
		},
		{
			// Same cardinality, disjoint ids: the length check passes and only
			// the membership loop can tell these apart.
			name: "same size, different ids",
			a:    resolve("aggregation_in_order", conditionCacheFixed),
			b:    resolve("condition_cache", conditionCacheFixed),
			want: false,
		},
		{
			name: "empty versus non-empty",
			a:    resolve("off", v(25, 8)),
			b:    resolve("aggregation_in_order", v(25, 8)),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Equal(tc.b); got != tc.want {
				t.Errorf("a.Equal(b) = %v; want %v (a=%v b=%v)", got, tc.want, tc.a.IDs(), tc.b.IDs())
			}
			// Equality is symmetric, and the loop only ever walks the receiver:
			// checking one direction alone would miss a subset-shaped bug.
			if got := tc.b.Equal(tc.a); got != tc.want {
				t.Errorf("b.Equal(a) = %v; want %v (a=%v b=%v)", got, tc.want, tc.a.IDs(), tc.b.IDs())
			}
		})
	}
}

func TestModeString(t *testing.T) {
	if got := Enforcing.String(); got != "enforcing" {
		t.Errorf("Enforcing.String() = %q; want %q", got, "enforcing")
	}
	if got := Permissive.String(); got != "permissive" {
		t.Errorf("Permissive.String() = %q; want %q", got, "permissive")
	}
}

// TestExplicitlyRequested pins the offline selection read `migrate schema`
// depends on (cerberus issue #2991). cmd/cerberus's preview has no live
// ClickHouse to Resolve against, so it decides seven DDL-shaping opt-ins
// straight off the raw CERBERUS_CH_OPTIMIZATIONS string. A false positive
// emits DDL for a feature nobody asked for; a false negative silently drops
// one the operator did ask for. Neither is recoverable by re-running the
// preview, so the discrimination is asserted rather than assumed:
//
//   - one listed id among several must not make its unlisted siblings read
//     as requested;
//   - "auto" must NOT stand in for "everything", because every feature this
//     function is consulted for carries AutoSelect=false and so is reachable
//     only by being named;
//   - matching is per whole comma token, never a substring. No two
//     registered ids contain one another today, so the case that makes this
//     bite is an UNREGISTERED token that extends or embeds a real id — a
//     typo, or a future versioned spelling. ExplicitlyRequested deliberately
//     does not validate tokens against the registry (Resolve does that), so
//     such a token does reach it, and a substring test would read it as a
//     request for the id it happens to contain.
func TestExplicitlyRequested(t *testing.T) {
	cases := []struct {
		name      string
		selection string
		id        string
		want      bool
	}{
		{"listed id", "map_bucketed_serialization", FeatureMapBucketedSerialization, true},
		{"listed among siblings", "column_statistics,map_bucketed_serialization,trace_id_projection", FeatureMapBucketedSerialization, true},
		{"sibling not listed", "column_statistics,trace_id_projection", FeatureMapBucketedSerialization, false},
		{"auto is not everything", "auto", FeatureMapBucketedSerialization, false},
		{"off is not everything", "off", FeatureMapBucketedSerialization, false},
		{"empty selection", "", FeatureMapBucketedSerialization, false},
		{"whitespace only", "   ", FeatureMapBucketedSerialization, false},
		{"upper-case selection", "MAP_BUCKETED_SERIALIZATION", FeatureMapBucketedSerialization, true},
		{"upper-case id", "map_bucketed_serialization", "MAP_BUCKETED_SERIALIZATION", true},
		{"padded tokens", " column_statistics , map_bucketed_serialization ", FeatureMapBucketedSerialization, true},
		{"padded id", "map_bucketed_serialization", "  map_bucketed_serialization  ", true},
		{"empty tokens tolerated", "column_statistics,,,map_bucketed_serialization", FeatureMapBucketedSerialization, true},
		{"token that extends a real id does not match", "map_bucketed_serialization_v2", FeatureMapBucketedSerialization, false},
		{"token that prefixes a real id does not match", "map_bucketed", FeatureMapBucketedSerialization, false},
		{"id embedded mid-token does not match", "no_map_bucketed_serialization", FeatureMapBucketedSerialization, false},
		{"auto listed alongside an id still finds the id", "auto,downsample_tier", FeatureDownsampleTier, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExplicitlyRequested(tc.selection, tc.id); got != tc.want {
				t.Errorf("ExplicitlyRequested(%q, %q) = %v; want %v", tc.selection, tc.id, got, tc.want)
			}
		})
	}
}

// TestExplicitlyRequested_IgnoresServerVersionAndAutoSelect pins the
// documented difference from Resolve: ExplicitlyRequested consults neither
// the server version floor nor Feature.AutoSelect, so its answer is a pure
// reading of what the operator typed. That is the whole reason the offline
// preview can use it, and it is why its doc comment warns callers with a
// live connection off it. The two halves are checked against each other:
// an id whose feature auto-selects still reads false when unlisted (so the
// function is not quietly consulting the registry), and a listed id reads
// true even against a server far below its floor (so the function is not
// quietly consulting a version).
func TestExplicitlyRequested_IgnoresServerVersionAndAutoSelect(t *testing.T) {
	var autoSelected string
	for _, f := range registry {
		if f.AutoSelect {
			autoSelected = f.ID
			break
		}
	}
	if autoSelected == "" {
		t.Fatal("registry has no AutoSelect feature; this test's premise no longer holds")
	}
	if ExplicitlyRequested("auto", autoSelected) {
		t.Errorf("ExplicitlyRequested(%q, %q) = true; want false — an auto-selected feature is still not an explicitly requested one",
			"auto", autoSelected)
	}

	// Resolve on a server below every floor enables nothing; the same
	// selection still reads as requested here.
	enabled, _, err := Resolve(Config{Optimizations: FeatureMapBucketedSerialization, Mode: Permissive}, v(1, 1))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if enabled.Has(FeatureMapBucketedSerialization) {
		t.Fatalf("Resolve enabled %q on server 1.1; this test's premise no longer holds", FeatureMapBucketedSerialization)
	}
	if !ExplicitlyRequested(FeatureMapBucketedSerialization, FeatureMapBucketedSerialization) {
		t.Errorf("ExplicitlyRequested(%q, %q) = false; want true — the version floor must not reach this function",
			FeatureMapBucketedSerialization, FeatureMapBucketedSerialization)
	}
}

// TestRegistry_AtMostOneCapabilityAxis pins the invariant capabilityGateFor
// relies on: a feature declares at most one probed capability axis, so the
// resolver never has to choose between two verdicts for one feature.
func TestRegistry_AtMostOneCapabilityAxis(t *testing.T) {
	for _, f := range Registry() {
		axes := 0
		for _, declared := range []bool{f.RequiresExperimentalTSGrid, f.RequiresResultCacheCapability, f.RequiresQueryLogUnionCapability, f.RequiresNativeKernel} {
			if declared {
				axes++
			}
		}
		if axes > 1 {
			t.Errorf("feature %q declares %d capability axes; want at most one", f.ID, axes)
		}
	}
}

// TestResolve_QueryLogUnion_ExplicitAvailable_Enabled: a server whose probe
// answered the record-selection query enables the explicitly requested
// feature, on any version (the gate is the probe, never the version).
func TestResolve_QueryLogUnion_ExplicitAvailable_Enabled(t *testing.T) {
	set, warns, err := Resolve(Config{Optimizations: FeatureQueryLogUnion, QueryLogUnionCapability: CapabilityAvailable}, v(24, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(warns) != 0 {
		t.Errorf("warns = %v; want none", warns)
	}
	assertSet(t, set, FeatureQueryLogUnion)
}

// TestResolve_QueryLogUnion_NeverAutoSelected: auto never picks the feature,
// even on a server whose probe answered, because the operator provisions the
// server side and chooses the population the reconciler reads.
func TestResolve_QueryLogUnion_NeverAutoSelected(t *testing.T) {
	set, _, err := Resolve(Config{Optimizations: selectionAuto, QueryLogUnionCapability: CapabilityAvailable}, v(26, 8))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if set.Has(FeatureQueryLogUnion) {
		t.Error("auto enabled query_log_union; it is opt-in only")
	}
}

// TestResolve_QueryLogUnion_BlockedDegradesUnderEnforcing: an explicit request
// whose probe was refused (no union table, no grant) or inconclusive degrades
// to the local log with a WARN in BOTH modes — the one axis whose definitive
// block is not fatal under enforcing.
func TestResolve_QueryLogUnion_BlockedDegradesUnderEnforcing(t *testing.T) {
	for _, tc := range []struct {
		verdict  Capability
		wantText string
	}{
		{CapabilityForbidden, "system.all_query_log"},
		{CapabilityUnreachable, "inconclusive"},
		{CapabilityUnknown, "inconclusive"},
	} {
		for _, mode := range []Mode{Enforcing, Permissive} {
			t.Run(tc.verdict.String()+"/"+mode.String(), func(t *testing.T) {
				set, warns, err := Resolve(Config{
					Optimizations:           FeatureQueryLogUnion,
					Mode:                    mode,
					QueryLogUnionCapability: tc.verdict,
				}, v(26, 8))
				if err != nil {
					t.Fatalf("blocked query_log_union must degrade, not fail boot; got %v", err)
				}
				if set.Has(FeatureQueryLogUnion) {
					t.Error("blocked query_log_union was enabled")
				}
				if len(warns) != 1 || !strings.Contains(warns[0], FeatureQueryLogUnion) ||
					!strings.Contains(warns[0], tc.wantText) || !strings.Contains(warns[0], "local system.query_log") {
					t.Errorf("warns = %v; want one naming %s, %q and the local fallback", warns, FeatureQueryLogUnion, tc.wantText)
				}
			})
		}
	}
}

// TestConditionCacheUnsafeBuilds_VerifiedBoundaries pins condition_cache's
// resolution on every released build the real-server reproduction was run
// against: the supported floor, the last affected and first fixed release of
// each backported line, the lines that never received a backport, and the
// first releases carrying both upstream fixes. Each row's expectation is the
// observed outcome of the cerberus-shaped reproductions, not a restatement of
// conditionCacheUnsafeBuilds.
func TestConditionCacheUnsafeBuilds_VerifiedBoundaries(t *testing.T) {
	cases := []struct {
		build  string
		unsafe bool
	}{
		{"24.8.14.39", false}, // below the 25.3 floor: nothing to gate
		{"25.3.14.14", true},  // row-policy poisoning
		{"25.8.33.6", true},   // row-policy poisoning, latest 25.8 LTS
		{"25.12.11.4", true},  // row-policy poisoning
		{"26.1.12.23", true},  // both defects, never backported
		{"26.2.19.43", true},  // both defects, never backported
		{"26.3.12.3", true},   // both defects
		{"26.3.13.31", true},  // skip-index fix only
		{"26.3.17.4", true},   // skip-index fix only
		{"26.3.17.56", false}, // both fixes
		{"26.3.33.24", false},
		{"26.4.3.37", true},   // both defects
		{"26.4.4.38", true},   // skip-index fix only
		{"26.4.5.143", false}, // both fixes
		{"26.5.1.882", true},  // both defects
		{"26.5.5.8", true},    // skip-index fix only
		{"26.5.6.64", false},  // both fixes
		{"26.6.1.1193", false},
		{"26.8.10.6", false},
	}
	for _, tc := range cases {
		t.Run(tc.build, func(t *testing.T) {
			server, ok := ParseVersion(tc.build)
			if !ok {
				t.Fatalf("ParseVersion(%q) failed", tc.build)
			}
			set, warns, err := Resolve(Config{Optimizations: SelectionAuto}, server)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := KnownUnsafe(FeatureConditionCache, server); got != tc.unsafe {
				t.Errorf("KnownUnsafe(condition_cache) = %v; want %v", got, tc.unsafe)
			}
			floorMet := server.AtLeast(Version{Major: 25, Minor: 3})
			if got, want := set.Has(FeatureConditionCache), floorMet && !tc.unsafe; got != want {
				t.Errorf("auto Has(condition_cache) = %v; want %v", got, want)
			}
			warned := slices.Contains(warnedFeatures(warns), FeatureConditionCache)
			if warned != tc.unsafe {
				t.Errorf("auto warned about condition_cache = %v; want %v (warns %v)", warned, tc.unsafe, warns)
			}
		})
	}
}

// TestConditionCacheUnsafeBuilds_NeverResolvedUnderAnySelection pins that no
// selection resolves condition_cache in on a known-unsafe build.
func TestConditionCacheUnsafeBuilds_NeverResolvedUnderAnySelection(t *testing.T) {
	unsafe := Version{Major: 26, Minor: 2, Patch: 19, Build: 43}
	for _, selection := range []string{"off", "aggregation_in_order", SelectionAuto} {
		set, _, err := Resolve(Config{Optimizations: selection}, unsafe)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", selection, err)
		}
		if set.Has(FeatureConditionCache) {
			t.Errorf("Resolve(%q) on %s enabled condition_cache", selection, unsafe)
		}
	}
}

// TestResolve_QueryLogUnion_ForbiddenStaysFatalOnOtherAxes guards the
// degrade-on-block exception against leaking: the same Forbidden verdict on
// the result-cache axis is still fatal for an explicit request under
// enforcing when both features are listed.
func TestResolve_QueryLogUnion_ForbiddenStaysFatalOnOtherAxes(t *testing.T) {
	_, _, err := Resolve(Config{
		Optimizations:           FeatureQueryLogUnion + ",result_cache",
		Mode:                    Enforcing,
		ResultCacheCapability:   CapabilityForbidden,
		QueryLogUnionCapability: CapabilityForbidden,
	}, v(26, 8))
	if err == nil || !strings.Contains(err.Error(), "result_cache") {
		t.Fatalf("err = %v; want the result_cache block to stay fatal", err)
	}
}

// TestConditionCacheUnsafeBuilds_ReportsEveryDefect pins that a build inside
// both defects' ranges names both in the reason, not only the first match.
func TestConditionCacheUnsafeBuilds_ReportsEveryDefect(t *testing.T) {
	_, warns, err := Resolve(Config{Optimizations: FeatureConditionCache, Mode: Permissive}, Version{Major: 26, Minor: 3, Patch: 12, Build: 3})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "ClickHouse#105686") || !strings.Contains(warns[0], "ClickHouse#107145") {
		t.Errorf("warnings = %v; want one naming both ClickHouse#105686 and ClickHouse#107145", warns)
	}
}

// TestConditionCacheUnsafeBuilds_VendorBuildsJudgedByLine pins the
// conservative treatment of non-upstream build numbering: a vendor build is
// unsafe whenever its release line overlaps a range, whatever its build
// number, and safe only on a line past every range.
func TestConditionCacheUnsafeBuilds_VendorBuildsJudgedByLine(t *testing.T) {
	cases := []struct {
		raw    string
		unsafe bool
	}{
		{"26.3.17.10034.altinitystable", true}, // build number above the fixed 26.3.17.56
		{"26.5.9.20001.altinityantalya", true},
		{"24.8.14.10459.altinitystable", false}, // below the 25.3 floor of every range
		{"26.6.2.10001.altinitystable", true},   // the 26.6 line holds pre-release ranges
		{"26.7.1.10001.altinitystable", false},
	}
	for _, tc := range cases {
		server, ok := ParseVersion(tc.raw)
		if !ok || !server.Vendor {
			t.Fatalf("ParseVersion(%q) = %+v, %v; want a Vendor version", tc.raw, server, ok)
		}
		if got := KnownUnsafe(FeatureConditionCache, server); got != tc.unsafe {
			t.Errorf("KnownUnsafe(condition_cache, %s) = %v; want %v", tc.raw, got, tc.unsafe)
		}
	}
}

// TestConditionCacheUnsafeBuilds_ExplicitRequest pins the explicit-request
// contract on a known-unsafe build: enforcing refuses it with a reason naming
// the upstream defect and the fixed build, permissive withholds it with that
// reason as a WARN.
func TestConditionCacheUnsafeBuilds_ExplicitRequest(t *testing.T) {
	unsafe := Version{Major: 26, Minor: 4, Patch: 4, Build: 38}

	_, _, err := Resolve(Config{Optimizations: FeatureConditionCache, Mode: Enforcing}, unsafe)
	if err == nil {
		t.Fatal("enforcing explicit condition_cache on a known-unsafe build: want fatal error, got nil")
	}
	for _, want := range []string{FeatureConditionCache, "ClickHouse#107145", "26.4.5.143"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v; want it to name %q", err, want)
		}
	}

	set, warns, err := Resolve(Config{Optimizations: FeatureConditionCache, Mode: Permissive}, unsafe)
	if err != nil {
		t.Fatalf("permissive: unexpected err %v", err)
	}
	if set.Has(FeatureConditionCache) {
		t.Error("permissive enabled condition_cache on a known-unsafe build")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "ClickHouse#107145") {
		t.Errorf("permissive warnings = %v; want one naming ClickHouse#107145", warns)
	}
}

// TestAnalyzerMandatory pins the builds on which a query may no longer ask for
// enable_analyzer=0: every 26.9 build and every later line, and nothing older.
func TestAnalyzerMandatory(t *testing.T) {
	for _, tc := range []struct {
		server Version
		want   bool
	}{
		{Version{Major: 24, Minor: 8}, false},
		{Version{Major: 26, Minor: 8, Patch: 10, Build: 6}, false},
		{Version{Major: 26, Minor: 9}, true},
		{Version{Major: 26, Minor: 9, Patch: 25, Build: 15}, true},
		{Version{Major: 26, Minor: 10}, true},
		{Version{Major: 27, Minor: 1}, true},
	} {
		if got := AnalyzerMandatory(tc.server); got != tc.want {
			t.Errorf("AnalyzerMandatory(%s) = %v; want %v", tc.server, got, tc.want)
		}
	}
}

// TestResolve_AnalyzerMandatoryIgnoresSelection pins that whether a query may
// no longer disable the analyzer is read off the build alone: auto, off, an
// explicit list without auto, and a permissive list all resolve it the same
// way, and it never appears among the ids.
func TestResolve_AnalyzerMandatoryIgnoresSelection(t *testing.T) {
	for _, server := range []struct {
		version Version
		want    bool
	}{
		{Version{Major: 24, Minor: 8}, false},
		{Version{Major: 26, Minor: 8, Patch: 10, Build: 6}, false},
		{Version{Major: 26, Minor: 9, Patch: 25, Build: 15}, true},
		{Version{Major: 26, Minor: 10}, true},
	} {
		for _, cfg := range []Config{
			{Optimizations: SelectionAuto},
			{Optimizations: "off"},
			{Optimizations: FeatureAggregationInOrder, Mode: Enforcing},
			{Optimizations: FeatureAggregationInOrder, Mode: Permissive},
		} {
			set, _, err := Resolve(cfg, server.version)
			if err != nil {
				t.Fatalf("Resolve(%q) on %s: %v", cfg.Optimizations, server.version, err)
			}
			if got := set.AnalyzerMandatory(); got != server.want {
				t.Errorf("Resolve(%q) on %s: AnalyzerMandatory() = %v; want %v", cfg.Optimizations, server.version, got, server.want)
			}
			if slices.Contains(set.IDs(), "native_histogram_legacy_analyzer") {
				t.Errorf("Resolve(%q) on %s: IDs() = %v; the analyzer fact is not a feature id", cfg.Optimizations, server.version, set.IDs())
			}
		}
	}
}

// TestEnabledSet_WithAnalyzerMandatory pins that the override replaces only
// the analyzer fact, that Equal sees it — so a re-probe that learns a node now
// runs a mandatory-analyzer build swaps the rules even though no id moved —
// and that a set nobody resolved keeps the stamp.
func TestEnabledSet_WithAnalyzerMandatory(t *testing.T) {
	if (EnabledSet{}).AnalyzerMandatory() {
		t.Fatal("the zero EnabledSet reports the analyzer mandatory; an unresolved set must keep the stamp")
	}
	set, _, err := Resolve(Config{Optimizations: SelectionAuto}, Version{Major: 26, Minor: 8})
	if err != nil {
		t.Fatal(err)
	}
	mandatory := set.WithAnalyzerMandatory(true)
	if !mandatory.AnalyzerMandatory() || set.AnalyzerMandatory() {
		t.Fatalf("WithAnalyzerMandatory(true): got %v, original %v; want true, false", mandatory.AnalyzerMandatory(), set.AnalyzerMandatory())
	}
	if !slices.Equal(mandatory.IDs(), set.IDs()) {
		t.Errorf("WithAnalyzerMandatory changed the ids: %v -> %v", set.IDs(), mandatory.IDs())
	}
	if set.Equal(mandatory) {
		t.Error("Equal reports sets that disagree on AnalyzerMandatory as equal")
	}
	if !set.Equal(mandatory.WithAnalyzerMandatory(false)) {
		t.Error("Equal reports sets with the same ids and analyzer fact as different")
	}
}

// TestNativeHistogramAnalyzerFaster pins the builds on which the analyzer
// runs native-histogram plans faster: every 26.8 build and every later line,
// and below 26.8 the builds of a line from the first one measured faster —
// never an earlier build of that line, nor a line with none measured, nor a
// vendor build. The line sits below AnalyzerMandatorySince, so 26.8 is a
// build that still accepts enable_analyzer=0 but no longer gains from it.
func TestNativeHistogramAnalyzerFaster(t *testing.T) {
	for _, tc := range []struct {
		server Version
		want   bool
	}{
		{Version{Major: 24, Minor: 8}, false},
		{Version{Major: 25, Minor: 12, Patch: 11, Build: 4}, false},
		{Version{Major: 26, Minor: 2, Patch: 19, Build: 43}, false},
		{Version{Major: 26, Minor: 3, Patch: 12, Build: 3}, false},
		{Version{Major: 26, Minor: 3, Patch: 17, Build: 56}, true},
		{Version{Major: 26, Minor: 3, Patch: 72, Build: 6}, true},
		{Version{Major: 26, Minor: 4, Patch: 3, Build: 37}, false},
		{Version{Major: 26, Minor: 4, Patch: 5, Build: 143}, true},
		{Version{Major: 26, Minor: 5, Patch: 1, Build: 882}, false},
		{Version{Major: 26, Minor: 5, Patch: 7, Build: 64}, true},
		{Version{Major: 26, Minor: 6, Patch: 8, Build: 7}, true},
		{Version{Major: 26, Minor: 7, Patch: 38, Build: 18}, true},
		{Version{Major: 26, Minor: 5, Patch: 7, Build: 64, Vendor: true}, false},
		{Version{Major: 26, Minor: 8}, true},
		{Version{Major: 26, Minor: 8, Patch: 36, Build: 3}, true},
		{Version{Major: 26, Minor: 9}, true},
		{Version{Major: 27, Minor: 1}, true},
	} {
		if got := NativeHistogramAnalyzerFaster(tc.server); got != tc.want {
			t.Errorf("NativeHistogramAnalyzerFaster(%s) = %v; want %v", tc.server, got, tc.want)
		}
	}
	if AnalyzerMandatory(Version{Major: 26, Minor: 8, Patch: 36, Build: 3}) {
		t.Error("26.8 reports the analyzer mandatory; the two facts must stay distinct")
	}
}

// TestResolve_NativeHistogramAnalyzerFasterIgnoresSelection pins that the
// fact is read off the build alone, under every selection, that it is not a
// feature id, and that Equal sees it.
func TestResolve_NativeHistogramAnalyzerFasterIgnoresSelection(t *testing.T) {
	if (EnabledSet{}).NativeHistogramAnalyzerFaster() {
		t.Fatal("the zero EnabledSet reports the analyzer faster; an unresolved set must keep the stamp")
	}
	for _, server := range []struct {
		version Version
		want    bool
	}{
		{Version{Major: 26, Minor: 5, Patch: 1, Build: 882}, false},
		{Version{Major: 26, Minor: 5, Patch: 7, Build: 64}, true},
	} {
		for _, cfg := range []Config{
			{Optimizations: SelectionAuto},
			{Optimizations: "off"},
			{Optimizations: FeatureAggregationInOrder, Mode: Enforcing},
		} {
			set, _, err := Resolve(cfg, server.version)
			if err != nil {
				t.Fatalf("Resolve(%q) on %s: %v", cfg.Optimizations, server.version, err)
			}
			if got := set.NativeHistogramAnalyzerFaster(); got != server.want {
				t.Errorf("Resolve(%q) on %s: NativeHistogramAnalyzerFaster() = %v; want %v", cfg.Optimizations, server.version, got, server.want)
			}
		}
	}
	older, _, err := Resolve(Config{Optimizations: "off"}, Version{Major: 26, Minor: 7})
	if err != nil {
		t.Fatal(err)
	}
	newer, _, err := Resolve(Config{Optimizations: "off"}, Version{Major: 26, Minor: 8})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(older.IDs(), newer.IDs()) {
		t.Fatalf("premise: \"off\" resolves different ids on 26.7 and 26.8: %v, %v", older.IDs(), newer.IDs())
	}
	if older.Equal(newer) {
		t.Error("Equal reports sets that disagree on NativeHistogramAnalyzerFaster as equal")
	}
}
