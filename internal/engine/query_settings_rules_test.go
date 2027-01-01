package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/solver"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// defaultRules returns SettingsRules with both flags ON and the default OTel
// schema wired, so the eligibility + shape tests exercise the live rules.
func defaultRules() SettingsRules {
	return SettingsRules{
		OptimizeAggregationInOrder: true,
		LogCommentShape:            true,
		Metrics:                    schema.DefaultOTelMetrics(),
		Traces:                     schema.DefaultOTelTraces(),
		Logs:                       schema.DefaultOTelLogs(),
	}
}

// aggOverScan builds Aggregate(GROUP BY cols) over Scan(table).
func aggOverScan(table string, cols ...string) *chplan.Aggregate {
	groupBy := make([]chplan.Expr, len(cols))
	for i, c := range cols {
		groupBy[i] = &chplan.ColumnRef{Name: c}
	}
	return &chplan.Aggregate{
		Input:    &chplan.Scan{Table: table},
		GroupBy:  groupBy,
		AggFuncs: []chplan.AggFunc{{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Value"}}, Alias: "v"}},
	}
}

func TestEligibleForAggregationInOrder_Positive(t *testing.T) {
	r := defaultRules()
	cases := []struct {
		name  string
		table string
		cols  []string
	}{
		{"metrics single key", "otel_metrics_sum", []string{"MetricName"}},
		{"metrics two-key prefix", "otel_metrics_gauge", []string{"MetricName", "Attributes"}},
		{"metrics full bare prefix", "otel_metrics_histogram", []string{"MetricName", "Attributes", "ServiceName"}},
		{"traces single key", "otel_traces", []string{"ServiceName"}},
		{"traces two-key prefix", "otel_traces", []string{"ServiceName", "SpanName"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := aggOverScan(tc.table, tc.cols...)
			if !r.eligibleForAggregationInOrder(shapeOf(plan), chsql.SchemaStrategies{}) {
				t.Errorf("GROUP BY %v on %s: want eligible", tc.cols, tc.table)
			}
		})
	}
}

// groupByOver builds Aggregate(GROUP BY cols) over input.
func groupByOver(input chplan.Node, cols ...string) *chplan.Aggregate {
	agg := aggOverScan("", cols...)
	agg.Input = input
	return agg
}

// TestEligibleForAggregationInOrder_FollowsColumnsToTheScan pins that a
// GROUP BY key is matched against the sorting key by the stored column it
// reads, followed down through the Filters and Projects under the
// Aggregate: a pass-through or a rename keeps the key eligible, and a
// column a Project computes under a stored column's name does not.
func TestEligibleForAggregationInOrder_FollowsColumnsToTheScan(t *testing.T) {
	t.Parallel()
	r := defaultRules()
	scan := &chplan.Scan{Table: "otel_metrics_histogram"}
	ref := func(name string) chplan.Expr { return &chplan.ColumnRef{Name: name} }
	rebuilt := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{ref("Attributes"), ref("ResourceAttributes")}}
	cases := []struct {
		name string
		plan chplan.Node
		want bool
	}{
		{
			"filter and pass-through project",
			groupByOver(&chplan.Project{Input: &chplan.Filter{Input: scan, Predicate: &chplan.LitBool{V: true}}}, "MetricName", "Attributes"),
			true,
		},
		{
			"aliased and unaliased bare columns",
			groupByOver(&chplan.Project{Input: scan, Projections: []chplan.Projection{
				{Expr: ref("MetricName")},
				{Expr: ref("Attributes"), Alias: "Attributes"},
			}}, "MetricName", "Attributes"),
			true,
		},
		{
			"renamed bare column",
			groupByOver(&chplan.Project{Input: scan, Projections: []chplan.Projection{
				{Expr: ref("MetricName"), Alias: "metric"},
			}}, "metric"),
			true,
		},
		{
			"computed column under a stored column's name",
			groupByOver(&chplan.Project{Input: scan, Projections: []chplan.Projection{
				{Expr: ref("MetricName"), Alias: "MetricName"},
				{Expr: rebuilt, Alias: "Attributes"},
			}}, "MetricName", "Attributes"),
			false,
		},
		{
			"computed column below a pass-through project",
			groupByOver(&chplan.Project{Input: &chplan.Project{Input: scan, Projections: []chplan.Projection{
				{Expr: ref("MetricName")},
				{Expr: rebuilt, Alias: "Attributes"},
			}}}, "MetricName", "Attributes"),
			false,
		},
		{
			"replaced column",
			groupByOver(&chplan.Project{Input: scan, Replacements: []chplan.Projection{{Expr: rebuilt, Alias: "Attributes"}}}, "MetricName", "Attributes"),
			false,
		},
		{
			"column the project does not carry",
			groupByOver(&chplan.Project{Input: scan, Projections: []chplan.Projection{{Expr: ref("Attributes")}}}, "MetricName"),
			false,
		},
		{
			"aggregate between the group by and the scan",
			groupByOver(aggOverScan("otel_metrics_histogram", "MetricName"), "MetricName"),
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := r.eligibleForAggregationInOrder(shapeOf(tc.plan), chsql.SchemaStrategies{}); got != tc.want {
				t.Errorf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEligibleForAggregationInOrder_Negative(t *testing.T) {
	r := defaultRules()
	cases := []struct {
		name string
		plan chplan.Node
	}{
		{"non-prefix key", aggOverScan("otel_metrics_sum", "Attributes")},
		{"reordered keys", aggOverScan("otel_metrics_sum", "Attributes", "MetricName")},
		{"superset past prefix", aggOverScan("otel_metrics_sum", "MetricName", "Attributes", "ServiceName", "TimeUnix")},
		{"gap in prefix", aggOverScan("otel_metrics_sum", "MetricName", "ServiceName")},
		{"empty group by", aggOverScan("otel_metrics_sum")},
		{"logs never eligible (fn-wrapped lead key)", aggOverScan("otel_logs", "ServiceName")},
		{"unknown table", aggOverScan("some_other_table", "MetricName")},
		{"no aggregate", &chplan.Scan{Table: "otel_metrics_sum"}},
		{
			"union scan has no single sort key",
			&chplan.Aggregate{
				Input:   &chplan.Scan{UnionTables: []string{"otel_metrics_sum", "otel_metrics_gauge"}},
				GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}},
			},
		},
		{
			"qualified group key is not bare",
			&chplan.Aggregate{
				Input:   &chplan.Scan{Table: "otel_metrics_sum"},
				GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "MetricName", Qualifier: "L"}},
			},
		},
		{
			"non-column group key",
			&chplan.Aggregate{
				Input:   &chplan.Scan{Table: "otel_metrics_sum"},
				GroupBy: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{&chplan.ColumnRef{Name: "MetricName"}}}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r.eligibleForAggregationInOrder(shapeOf(tc.plan), chsql.SchemaStrategies{}) {
				t.Errorf("%s: want NOT eligible", tc.name)
			}
		})
	}
}

// TestEligibleForAggregationInOrder_DeployedSortingKey pins that the
// eligibility check matches a GROUP BY against the sorting key the deployed
// table carries, as the request's SchemaStrategies report it per table:
// stamped exactly for the GROUP BY shapes that prefix that key, whatever the
// key cerberus provisions would say. It goes through applyFacts, so the
// strategies are read off the request ctx the way the dispatch seams pass
// them.
func TestEligibleForAggregationInOrder_DeployedSortingKey(t *testing.T) {
	t.Parallel()
	const (
		gauge     = "otel_metrics_gauge"
		sum       = "otel_metrics_sum"
		histogram = "otel_metrics_histogram"
		expHist   = "otel_metrics_exp_histogram"
	)
	strategies := chsql.SchemaStrategies{SortingKeyPrefixes: map[string][]string{
		gauge:     {"ServiceName", "MetricName"},               // stock v0.157
		sum:       {"ServiceName", "MetricName", "Attributes"}, // stock before v0.157
		histogram: {"MetricName", "Attributes", "ServiceName"}, // cerberus
		expHist:   {},                                          // unreadable
	}}
	cases := []struct {
		table string
		cols  []string
		want  bool
	}{
		{gauge, []string{"ServiceName"}, true},
		{gauge, []string{"ServiceName", "MetricName"}, true},
		{gauge, []string{"ServiceName", "MetricName", "Attributes"}, false},
		{gauge, []string{"MetricName"}, false},
		{gauge, []string{"MetricName", "Attributes"}, false},
		{sum, []string{"ServiceName", "MetricName", "Attributes"}, true},
		{sum, []string{"MetricName"}, false},
		{histogram, []string{"MetricName", "Attributes"}, true},
		{histogram, []string{"ServiceName"}, false},
		{expHist, []string{"MetricName"}, false},
		{expHist, []string{"ServiceName"}, false},
		// A table the strategies carry no key for keeps the provisioned one.
		{"otel_traces", []string{"ServiceName", "SpanName"}, true},
	}
	ctx := chsql.WithSchemaStrategies(context.Background(), strategies)
	for _, tc := range cases {
		got := settingValue(defaultRules().apply(ctx, aggOverScan(tc.table, tc.cols...)), settingOptimizeAggregationInOrder) == 1
		if got != tc.want {
			t.Errorf("GROUP BY %v on %s: stamped = %v, want %v", tc.cols, tc.table, got, tc.want)
		}
	}
}

// TestApply_StampsOptimizeAggregationInOrder — when eligible AND the flag is
// on, apply stamps the setting; when the flag is off it never does (DARK).
func TestApply_StampsOptimizeAggregationInOrder(t *testing.T) {
	plan := aggOverScan("otel_metrics_sum", "MetricName")

	on := defaultRules().apply(context.Background(), plan)
	if got := settingValue(on, settingOptimizeAggregationInOrder); got != 1 {
		t.Errorf("flag on + eligible: setting = %v; want 1", got)
	}

	off := SettingsRules{Metrics: schema.DefaultOTelMetrics()}.apply(context.Background(), plan)
	if got := settingValue(off, settingOptimizeAggregationInOrder); got != nil {
		t.Errorf("flag off: setting = %v; want absent (DARK default)", got)
	}
}

// TestApply_StampsQueryWorkload confirms QueryWorkload rides EVERY query (no
// plan-shape eligibility gate, unlike every other rule apply evaluates) when
// non-empty, and stamps nothing when empty — the default, so an
// unconfigured deployment's queries are byte-identical to before this field
// existed. A trivial Scan plan (no Aggregate/GroupBy) is deliberately used
// here, in contrast to aggOverScan above, to prove the stamp does not depend
// on plan shape at all.
func TestApply_StampsQueryWorkload(t *testing.T) {
	plan := &chplan.Scan{Table: "otel_metrics_sum"}

	on := SettingsRules{QueryWorkload: "cerberus_queries"}.apply(context.Background(), plan)
	if got := settingValue(on, chclient.SettingWorkload); got != "cerberus_queries" {
		t.Errorf("QueryWorkload set: setting = %v; want cerberus_queries", got)
	}

	off := SettingsRules{}.apply(context.Background(), plan)
	if got := settingValue(off, chclient.SettingWorkload); got != nil {
		t.Errorf("QueryWorkload empty: setting = %v; want absent (default off)", got)
	}
}

func TestPlanShapeID_CompactAndLiteralFree(t *testing.T) {
	// A realistic metrics shape: Project over Aggregate(3 keys) over RangeWindow
	// over Scan, with literal-bearing nodes (metric name, label value) that must
	// NOT appear in the id.
	plan := &chplan.Project{
		Input: &chplan.Aggregate{
			GroupBy: []chplan.Expr{
				&chplan.ColumnRef{Name: "MetricName"},
				&chplan.ColumnRef{Name: "Attributes"},
				&chplan.ColumnRef{Name: "ServiceName"},
			},
			Input: &chplan.RangeWindow{
				Input: &chplan.Filter{
					Input:     &chplan.Scan{Table: "otel_metrics_sum"},
					Predicate: &chplan.LitString{V: "http_requests_total"},
				},
			},
		},
	}

	id := planShapeID(plan)
	if !strings.HasPrefix(id, shapeIDPrefix) {
		t.Fatalf("shape id %q missing prefix %q", id, shapeIDPrefix)
	}
	if id != "cerb:project;agg=3;rw" {
		t.Errorf("shape id = %q; want %q", id, "cerb:project;agg=3;rw")
	}

	// Literal-freeness: no metric name, label value, or group-by column name
	// may leak into the id.
	for _, literal := range []string{"http_requests_total", "MetricName", "Attributes", "ServiceName", "otel_metrics_sum"} {
		if strings.Contains(id, literal) {
			t.Errorf("shape id %q leaked literal %q", id, literal)
		}
	}

	if planShapeID(nil) != "" {
		t.Errorf("planShapeID(nil) = %q; want empty", planShapeID(nil))
	}
}

// settingValue reads name off a per-request settings ctx via chclient's
// public carrier reader, returning nil when absent.
func settingValue(ctx context.Context, name string) any {
	return chclient.QuerySettingsFromContext(ctx)[name]
}

// TestAggregationInOrder_ResultShapingSQLUnchanged proves optimize_aggregation_
// in_order is RESULT-EQUIVALENT at the cerberus layer: stamping it changes only
// the per-request ClickHouse SETTINGS, never the result-shaping SQL (SELECT /
// GROUP BY / args). chsql.Emit is byte-identical for the plan whether or not
// the setting rides the ctx, and the ONLY delta in the dispatch context is the
// optimize_aggregation_in_order entry on the settings map.
//
// This is the unit-level parity proof. A FULL row-for-row parity check (run
// the SAME query with the setting on vs off against a real ClickHouse and diff
// the rows) needs a live server: optimize_aggregation_in_order is a server-side
// execution-strategy knob, so chDB / the unit layer cannot observe its effect,
// only its result-equivalence by construction. The differential roundtrip lanes
// (test/property, compatibility/*) own that server-backed check; here we pin the
// invariant that cerberus emits identical SQL + args and differs only in
// settings.
func TestAggregationInOrder_ResultShapingSQLUnchanged(t *testing.T) {
	plan := aggOverScan("otel_metrics_sum", "MetricName")

	sqlOff, argsOff, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit (rule off): %v", err)
	}

	// Stamp the setting on the ctx the same way execContext would, then emit.
	onCtx := defaultRules().apply(context.Background(), plan)
	sqlOn, argsOn, err := chsql.Emit(onCtx, plan)
	if err != nil {
		t.Fatalf("emit (rule on): %v", err)
	}

	if sqlOn != sqlOff {
		t.Errorf("result-shaping SQL changed with the setting:\n off: %s\n on:  %s", sqlOff, sqlOn)
	}
	if fmt.Sprint(argsOn) != fmt.Sprint(argsOff) {
		t.Errorf("bound args changed with the setting:\n off: %v\n on: %v", argsOff, argsOn)
	}

	// The only observable delta is the per-request setting on the ctx.
	if settingValue(onCtx, settingOptimizeAggregationInOrder) != 1 {
		t.Errorf("expected optimize_aggregation_in_order=1 on the rule-on ctx")
	}
	if settingValue(context.Background(), settingOptimizeAggregationInOrder) != nil {
		t.Errorf("baseline ctx unexpectedly carries the setting")
	}
}

// testQueryMemoryCap is a representative 2 GiB per-query cap, matching the
// deployment cap the compare() memory bound was validated against on prod.
const testQueryMemoryCap int64 = 2 << 30

// compareOverScan builds a minimal MetricsCompare plan (the lowered shape of
// TraceQL's compare()) over a Scan, enough for the plan-shape trigger.
func compareOverScan() *chplan.MetricsCompare {
	return &chplan.MetricsCompare{
		TopN:  10,
		Inner: &chplan.Scan{Table: "otel_traces"},
	}
}

// TestApplyCompareMemoryBound_CompareStampsBoth — a compare() plan gets BOTH the
// external-group-by spill threshold (sized at half the cap) and the read-thread
// cap, so a compare() that would otherwise OOM stays under the per-query budget.
//
// The spill expectation is the LITERAL 1 GiB the prod validation ran at under
// this 2 GiB cap, not a call to spillThreshold: computing the want from the
// function under test would pass under any derivation, including one that stamps
// a value the compare() bound was never validated with.
func TestApplyCompareMemoryBound_CompareStampsBoth(t *testing.T) {
	// validatedCompareSpillBytes is half of testQueryMemoryCap — the spill
	// threshold the coupled compare() bound was validated against on prod.
	const validatedCompareSpillBytes int64 = 1 << 30

	ctx := applyCompareMemoryBound(context.Background(), shapeOf(compareOverScan()), testQueryMemoryCap)

	if got, want := settingValue(ctx, settingMaxBytesBeforeExternalGroupBy), validatedCompareSpillBytes; got != want {
		t.Errorf("max_bytes_before_external_group_by = %v; want %v (half the %d-byte cap)", got, want, testQueryMemoryCap)
	}
	if got, want := settingValue(ctx, settingMaxThreads), compareMaxThreads; got != want {
		t.Errorf("max_threads = %v; want %v", got, want)
	}
}

// TestApplyCompareMemoryBound_NonCompareStampsNeither — a plain (non-compare)
// plan keeps full read parallelism: the compare-only bound never fires, so
// neither setting is stamped by this rule. (The unconditional spill in
// applySpillSettings still covers ordinary GROUP BY/sort separately.)
func TestApplyCompareMemoryBound_NonCompareStampsNeither(t *testing.T) {
	// A {} | rate()-shaped plan: RangeWindow + Aggregate over a Scan — no
	// MetricsCompare node anywhere in the tree.
	plan := &chplan.RangeWindow{Input: aggOverScan("otel_metrics_sum", "MetricName")}

	ctx := applyCompareMemoryBound(context.Background(), shapeOf(plan), testQueryMemoryCap)

	if got := settingValue(ctx, settingMaxThreads); got != nil {
		t.Errorf("non-compare plan: max_threads = %v; want absent", got)
	}
	if got := settingValue(ctx, settingMaxBytesBeforeExternalGroupBy); got != nil {
		t.Errorf("non-compare plan: max_bytes_before_external_group_by = %v; want absent (compare rule must not fire)", got)
	}
}

// TestApplySortedSlabOverTimeMemoryBound_SortedSlabStampsMaxBlockSize — a
// plan carrying a chplan.RangeWindow with SortedSlabOverTime set gets
// max_block_size=1 stamped (cerberus issue #3046: real ClickHouse profiling
// found the sorted-slab shape's per-anchor intermediates are retained
// across an entire vectorized block of series rows, not freed row-by-row,
// unless the block width is forced to 1).
func TestApplySortedSlabOverTimeMemoryBound_SortedSlabStampsMaxBlockSize(t *testing.T) {
	// wantSortedSlabMaxBlockSize is the LITERAL single-row block width the
	// #3046 measurement validated (see sortedSlabOverTimeMaxBlockSize's own
	// doc), not a reference to the const under test: computing the
	// expectation from sortedSlabOverTimeMaxBlockSize itself would pass
	// under any value that const happened to hold, including one the
	// measurement never validated.
	const wantSortedSlabMaxBlockSize = 1

	plan := &chplan.RangeWindow{
		Input:              &chplan.Scan{Table: "otel_metrics_sum"},
		SortedSlabOverTime: true,
	}

	ctx := applySortedSlabOverTimeMemoryBound(context.Background(), shapeOf(plan))

	if got, want := settingValue(ctx, settingMaxBlockSize), wantSortedSlabMaxBlockSize; got != want {
		t.Errorf("max_block_size = %v; want %v", got, want)
	}
}

// TestApplySortedSlabOverTimeMemoryBound_NonSortedSlabStampsNothing — a
// RangeWindow that does NOT carry SortedSlabOverTime (the default
// array-fold fan-out shape) never gets max_block_size narrowed: that shape
// does not carry #3046's per-anchor memory retention, and narrowing its
// block width would only cost throughput for no benefit.
func TestApplySortedSlabOverTimeMemoryBound_NonSortedSlabStampsNothing(t *testing.T) {
	plan := &chplan.RangeWindow{Input: &chplan.Scan{Table: "otel_metrics_sum"}}

	ctx := applySortedSlabOverTimeMemoryBound(context.Background(), shapeOf(plan))

	if got := settingValue(ctx, settingMaxBlockSize); got != nil {
		t.Errorf("non-sorted-slab plan: max_block_size = %v; want absent", got)
	}
}

// TestApplySortedSlabOverTimeMemoryBound_NestedStampsMaxBlockSize — a
// sorted-slab RangeWindow nested inside a scalar-binding subtree (an Expr
// slot chplan.Walk does not follow) is still found, mirroring
// TestApplyNativeHistogramAnalyzerFix_NestedStampsDisabled — the sweep is
// chplan.WalkDeep.
func TestApplySortedSlabOverTimeMemoryBound_NestedStampsMaxBlockSize(t *testing.T) {
	// Literal, not sortedSlabOverTimeMaxBlockSize — see the sibling
	// wantSortedSlabMaxBlockSize's own doc for why.
	const wantSortedSlabMaxBlockSize = 1

	inner := &chplan.RangeWindow{
		Input:              &chplan.Scan{Table: "otel_metrics_sum"},
		SortedSlabOverTime: true,
	}
	plan := &chplan.Project{
		Input: &chplan.Scan{Table: "otel_metrics_gauge"},
		Projections: []chplan.Projection{{
			Expr:  &chplan.ScalarSubquery{Input: inner},
			Alias: "Value",
		}},
	}

	ctx := applySortedSlabOverTimeMemoryBound(context.Background(), shapeOf(plan))

	if got, want := settingValue(ctx, settingMaxBlockSize), wantSortedSlabMaxBlockSize; got != want {
		t.Errorf("max_block_size = %v; want %v", got, want)
	}
}

// TestApplyVectorJoinAnalyzerRewritesOff_VectorJoinStampsOff — with the
// feature on, a plan carrying a vector-vector join gets
// optimize_and_compare_chain=0 and optimize_extract_common_expressions=0,
// wherever the join sits: at the root, or inside a scalar-binding subtree
// chplan.Walk does not follow.
func TestApplyVectorJoinAnalyzerRewritesOff_VectorJoinStampsOff(t *testing.T) {
	join := &chplan.VectorJoin{Left: &chplan.Scan{Table: "otel_metrics_sum"}, Right: &chplan.Scan{Table: "otel_metrics_gauge"}}
	nested := &chplan.Project{
		Input:       &chplan.Scan{Table: "otel_metrics_gauge"},
		Projections: []chplan.Projection{{Expr: &chplan.ScalarSubquery{Input: join}, Alias: "Value"}},
	}
	for name, plan := range map[string]chplan.Node{"root": join, "nested": nested} {
		ctx := applyVectorJoinAnalyzerRewritesOff(context.Background(), shapeOf(plan), true)
		for _, setting := range []string{settingOptimizeAndCompareChain, settingOptimizeExtractCommonExpressions} {
			if got := settingValue(ctx, setting); got != 0 {
				t.Errorf("%s: %s = %v; want 0", name, setting, got)
			}
		}
	}
}

// TestApplyVectorJoinAnalyzerRewritesOff_NoVectorJoinStampsNothing — a plan with no
// vector-vector join keeps ClickHouse's default rewrites, a trace join's
// plan included.
func TestApplyVectorJoinAnalyzerRewritesOff_NoVectorJoinStampsNothing(t *testing.T) {
	for name, plan := range map[string]chplan.Node{
		"scan":            &chplan.RangeWindow{Input: &chplan.Scan{Table: "otel_metrics_sum"}},
		"structural join": &chplan.StructuralJoin{},
	} {
		ctx := applyVectorJoinAnalyzerRewritesOff(context.Background(), shapeOf(plan), true)
		for _, setting := range []string{settingOptimizeAndCompareChain, settingOptimizeExtractCommonExpressions} {
			if got := settingValue(ctx, setting); got != nil {
				t.Errorf("%s: %s = %v; want absent", name, setting, got)
			}
		}
	}
}

// TestApplyVectorJoinAnalyzerRewritesOff_DisabledStampsNothing — with the
// feature off (a server below 25.2, or an operator listing without it), a
// vector-vector join keeps ClickHouse's default rewrites: an older server
// does not know either setting's name.
func TestApplyVectorJoinAnalyzerRewritesOff_DisabledStampsNothing(t *testing.T) {
	join := &chplan.VectorJoin{Left: &chplan.Scan{Table: "otel_metrics_sum"}, Right: &chplan.Scan{Table: "otel_metrics_gauge"}}
	ctx := applyVectorJoinAnalyzerRewritesOff(context.Background(), shapeOf(join), false)
	for _, setting := range []string{settingOptimizeAndCompareChain, settingOptimizeExtractCommonExpressions} {
		if got := settingValue(ctx, setting); got != nil {
			t.Errorf("%s = %v; want absent", setting, got)
		}
	}
}

// TestSettingsRulesEnabledOpts_ReportsVectorJoinAnalyzerRewritesOff pins the
// rule's id in the enabled-opts the corpus reconciler records.
func TestSettingsRulesEnabledOpts_ReportsVectorJoinAnalyzerRewritesOff(t *testing.T) {
	const id = "vector_join_analyzer_rewrites_off"
	if got := (SettingsRules{VectorJoinAnalyzerRewritesOff: true}).enabledOpts(); !slices.Contains(got, id) {
		t.Errorf("enabledOpts() = %v; want it to contain %q", got, id)
	}
	if got := (SettingsRules{}).enabledOpts(); slices.Contains(got, id) {
		t.Errorf("zero SettingsRules enabledOpts() = %v; want no %q", got, id)
	}
}

// legacyAnalyzerRules is the rule set a fleet with a node on a build where the
// legacy analyzer is faster, and none on 26.9 or newer, resolves, so the fix
// stamps. It is the zero
// value, which is also what an engine whose settings were never wired runs
// under.
var legacyAnalyzerRules = SettingsRules{}

// mandatoryAnalyzerRules is the rule set a fleet with a node on ClickHouse
// 26.9 or newer resolves: the fix stamps nothing.
var mandatoryAnalyzerRules = SettingsRules{AnalyzerMandatory: true}

// fasterAnalyzerRules is the rule set a fleet whose every node runs a build
// on which the analyzer is faster resolves: the server would accept
// enable_analyzer=0, but the fix stamps nothing.
var fasterAnalyzerRules = SettingsRules{NativeHistogramAnalyzerFaster: true}

// TestApplyNativeHistogramAnalyzerFix_AnalyzerFasterStampsNothing — on a
// fleet whose every node runs a build on which the analyzer is faster, the
// fix stamps nothing on any hazard shape, and the analyzer-gated co-stamps
// are no longer suppressed, exactly as under AnalyzerMandatory.
func TestApplyNativeHistogramAnalyzerFix_AnalyzerFasterStampsNothing(t *testing.T) {
	plans := map[string]chplan.Node{
		"quantile":        &chplan.HistogramQuantileNative{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")},
		"value fn fanout": expHistogramValueFnFanoutPlan(),
	}
	for name, plan := range plans {
		t.Run(name, func(t *testing.T) {
			f := shapeOf(plan)
			if !f.nativeHistogramAnalyzerHazard {
				t.Fatalf("plan carries no analyzer hazard; the test no longer exercises the gate")
			}
			ctx := applyNativeHistogramAnalyzerFix(context.Background(), f, fasterAnalyzerRules)
			if got, ok := chclient.QuerySettingsFromContext(ctx)[settingEnableAnalyzer]; ok {
				t.Errorf("enable_analyzer = %v stamped; want no stamp when every node runs the faster analyzer", got)
			}
			if slices.Contains(fasterAnalyzerRules.enabledOpts(), "native_histogram_legacy_analyzer") {
				t.Error("enabledOpts reports native_histogram_legacy_analyzer on a fleet that withholds it")
			}
		})
	}
}

// TestApplyNativeHistogramAnalyzerFix_AnalyzerMandatoryStampsNothing — on a
// server where the analyzer is mandatory (ClickHouse >= 26.9, which rejects
// enable_analyzer=0 with code 452), the resolved set withholds the legacy analyzer and
// the fix stamps nothing on any hazard shape, so the query is not refused.
func TestApplyNativeHistogramAnalyzerFix_AnalyzerMandatoryStampsNothing(t *testing.T) {
	plans := map[string]chplan.Node{
		"quantile":        &chplan.HistogramQuantileNative{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")},
		"value fn fanout": expHistogramValueFnFanoutPlan(),
	}
	for name, plan := range plans {
		t.Run(name, func(t *testing.T) {
			f := shapeOf(plan)
			if !f.nativeHistogramAnalyzerHazard {
				t.Fatalf("plan carries no analyzer hazard; the test no longer exercises the gate")
			}
			ctx := applyNativeHistogramAnalyzerFix(context.Background(), f, mandatoryAnalyzerRules)
			if got, ok := chclient.QuerySettingsFromContext(ctx)[settingEnableAnalyzer]; ok {
				t.Errorf("enable_analyzer = %v stamped; want no stamp when the analyzer is mandatory", got)
			}
		})
	}
}

// TestApplyFacts_AnalyzerMandatoryCoStampsOnHazardPlan — with the legacy
// analyzer unavailable, nothing holds enable_analyzer at 0 on a hazard plan,
// so the condition-cache co-stamp is no longer suppressed there: it stamps
// use_query_condition_cache=1 with enable_analyzer=1, as on any other plan.
// Under the legacy analyzer the same plan gets neither.
func TestApplyFacts_AnalyzerMandatoryCoStampsOnHazardPlan(t *testing.T) {
	plan := &chplan.HistogramQuantileNative{Input: &chplan.Filter{
		Input:     &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
		Predicate: &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "MetricName"}, Right: &chplan.LitString{V: "x"}},
	}}
	f := shapeOf(plan)
	if !f.nativeHistogramAnalyzerHazard || !predicateStableForConditionCache(f) {
		t.Fatalf("plan must carry the hazard and a cacheable predicate (hazard=%v, cacheable=%v)",
			f.nativeHistogramAnalyzerHazard, predicateStableForConditionCache(f))
	}

	mandatory := SettingsRules{ConditionCache: true, AnalyzerMandatory: true}.applyFacts(context.Background(), f)
	if got, want := settingValue(mandatory, settingUseQueryConditionCache), 1; got != want {
		t.Errorf("analyzer mandatory: use_query_condition_cache = %v; want %v", got, want)
	}
	if got, want := settingValue(mandatory, settingEnableAnalyzer), 1; got != want {
		t.Errorf("analyzer mandatory: enable_analyzer = %v; want %v", got, want)
	}

	legacy := SettingsRules{ConditionCache: true}.applyFacts(context.Background(), f)
	if got := settingValue(legacy, settingUseQueryConditionCache); got != nil {
		t.Errorf("legacy analyzer: use_query_condition_cache = %v; want no stamp", got)
	}
	if got := settingValue(legacy, settingEnableAnalyzer); got != nil {
		t.Errorf("legacy analyzer: enable_analyzer = %v from applyFacts; want no co-stamp", got)
	}
}

// TestApplyNativeHistogramAnalyzerFix_QuantileStampsDisabled — a plan whose
// root is chplan.HistogramQuantileNative (histogram_quantile() over a native
// histogram, e.g. cerberus issue #2355's
// `histogram_quantile(0.9, sum(rate(demo_shifting_latency_exp_hist[1m])))`)
// gets enable_analyzer=0 stamped, since it always reaches
// histogram_quantile.go's Kahan-fold merge/window-fold machinery.
func TestApplyNativeHistogramAnalyzerFix_QuantileStampsDisabled(t *testing.T) {
	plan := &chplan.HistogramQuantileNative{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got, want := settingValue(ctx, settingEnableAnalyzer), 0; got != want {
		t.Errorf("enable_analyzer = %v; want %v", got, want)
	}
}

// TestApplyNativeHistogramAnalyzerFix_PluralQuantileStampsDisabled — the
// plural chplan.HistogramQuantilesNative (histogram_quantiles() over a native
// histogram) reaches the same merge/window-fold machinery as the single-phi
// quantile, so it gets the same stamp. Its Children() is the folded input, not
// the HistogramQuantileNative it carries, so the walk never sees that one: the
// plural node itself is the trigger.
func TestApplyNativeHistogramAnalyzerFix_PluralQuantileStampsDisabled(t *testing.T) {
	plan := &chplan.HistogramQuantilesNative{
		Histogram: &chplan.HistogramQuantileNative{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")},
		Levels:    []chplan.HistogramQuantileLevel{{Phi: 0.5, Label: "0.5"}},
	}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got, want := settingValue(ctx, settingEnableAnalyzer), 0; got != want {
		t.Errorf("enable_analyzer = %v; want %v", got, want)
	}
}

// TestApplyNativeHistogramAnalyzerFix_ProjectionStampsDisabled — a plan whose
// root is chplan.HistogramProjection (a histogram-VALUED sum()/avg()/rate()/
// bare-selector result over a native histogram) gets the same stamp, since it
// shares the same merge/window-fold machinery as HistogramQuantileNative.
func TestApplyNativeHistogramAnalyzerFix_ProjectionStampsDisabled(t *testing.T) {
	plan := &chplan.HistogramProjection{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got, want := settingValue(ctx, settingEnableAnalyzer), 0; got != want {
		t.Errorf("enable_analyzer = %v; want %v", got, want)
	}
}

// TestApplyNativeHistogramAnalyzerFix_NestedStampsDisabled — a native
// histogram quantile nested inside a scalar-binding subtree (an Expr slot
// chplan.Walk does not follow) is still found, because the sweep is
// chplan.WalkDeep — mirrors planHasTSGridNative's own nested-scalar case.
func TestApplyNativeHistogramAnalyzerFix_NestedStampsDisabled(t *testing.T) {
	inner := &chplan.HistogramQuantileNative{Input: aggOverScan("otel_metrics_exponential_histogram", "Attributes")}
	plan := &chplan.Project{
		Input: &chplan.Scan{Table: "otel_metrics_gauge"},
		Projections: []chplan.Projection{{
			Expr:  &chplan.ScalarSubquery{Input: inner},
			Alias: "Value",
		}},
	}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got, want := settingValue(ctx, settingEnableAnalyzer), 0; got != want {
		t.Errorf("enable_analyzer = %v; want %v", got, want)
	}
}

// TestApplyNativeHistogramAnalyzerFix_NonHistogramStampsNothing — an ordinary
// {} | rate() plan over a counter never reaches the native-histogram
// machinery, so the fix never rides it.
func TestApplyNativeHistogramAnalyzerFix_NonHistogramStampsNothing(t *testing.T) {
	plan := &chplan.RangeWindow{Input: aggOverScan("otel_metrics_sum", "MetricName")}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got := settingValue(ctx, settingEnableAnalyzer); got != nil {
		t.Errorf("non-histogram plan: enable_analyzer = %v; want absent", got)
	}
}

// TestApplyNativeHistogramAnalyzerFix_ValueFnFanoutStampsDisabled — cerberus
// issue #3552's gap: histogram_count/_sum/_avg/_stddev/_stdvar/_fraction's
// range-mode lowering reaches the same argMax-over-exp-histogram fan-out cost
// as histogram_quantile's native path, but through a bare RangeBucketFanout
// no HistogramQuantileNative/HistogramProjection wrapper ever covers — see
// planHasNativeHistogramAnalyzerHazard, this fix's other trigger.
func TestApplyNativeHistogramAnalyzerFix_ValueFnFanoutStampsDisabled(t *testing.T) {
	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(expHistogramValueFnFanoutPlan()), legacyAnalyzerRules)

	if got, want := settingValue(ctx, settingEnableAnalyzer), 0; got != want {
		t.Errorf("enable_analyzer = %v; want %v", got, want)
	}
}

// TestApplyNativeHistogramAnalyzerFix_ClassicFanoutStampsNothing — the
// negative arm for the same predicate: a RangeBucketFanout collapsing a
// CLASSIC histogram's BucketCounts/ExplicitBounds carries no
// HistogramFieldScale column, so it must not be mistaken for the exponential
// value-fn shape.
func TestApplyNativeHistogramAnalyzerFix_ClassicFanoutStampsNothing(t *testing.T) {
	scan := &chplan.Scan{
		Table: "otel_metrics_histogram",
		Roles: []chplan.Column{
			{Name: "BucketCounts", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldBucketCounts},
		},
	}
	plan := &chplan.RangeBucketFanout{
		Input: scan,
		AggFuncs: []chplan.AggFunc{{
			Fn:    chplan.FnSumForEach,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: "BucketCounts"}},
			Alias: "BucketCounts",
		}},
	}

	ctx := applyNativeHistogramAnalyzerFix(context.Background(), shapeOf(plan), legacyAnalyzerRules)

	if got := settingValue(ctx, settingEnableAnalyzer); got != nil {
		t.Errorf("classic fan-out: enable_analyzer = %v; want absent", got)
	}
}

// expHistogramWindowPlan builds the minimal plan shape
// applyExpHistogramTwoLevelBound targets: an exponential-histogram node
// (HistogramQuantileNative) over the per-anchor window fan-out
// (RangeBucketFanout) — the two conjuncts
// planHasExpHistogramWindowGrouping requires. It mirrors what
// internal/promql's histogram_quantile-over-rate lowering builds for a
// query_range request (see test/spec/promql/exp_histogram_rate_range.txtar's
// own -- chplan -- snapshot, whose node roster is
// HistogramProjection/RangeBucketFanout/Scan/Filter/Project).
func expHistogramWindowPlan() chplan.Node {
	return &chplan.HistogramQuantileNative{
		Input: &chplan.RangeBucketFanout{
			Input: &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
		},
	}
}

// expHistogramValueFnFanoutPlan builds the plan shape
// histogram_count/_sum/_avg/_stddev/_stdvar/_fraction's range-mode lowering
// produces (internal/promql/histogram_value_fns.go's
// lowerHistogramValueFnRange): a *chplan.RangeBucketFanout whose argMax
// AggFuncs collapse the raw exp-histogram scan's Scale-identified column
// under the SAME name, so the fan-out's own RowType republishes the
// HistogramFieldScale tag (mirroring internal/promql/schema.go's
// metricScanRoles + roleColumn's own name-preserving lookup) — the shape
// planHasNativeHistogramAnalyzerHazard matches without ever seeing a
// HistogramQuantileNative/HistogramProjection wrapper, because this lowering
// never builds one.
func expHistogramValueFnFanoutPlan() chplan.Node {
	scan := &chplan.Scan{
		Table: "otel_metrics_exponential_histogram",
		Roles: []chplan.Column{
			{Name: "Scale", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldScale},
		},
	}
	return &chplan.RangeBucketFanout{
		Input: scan,
		AggFuncs: []chplan.AggFunc{{
			Fn:    chplan.FnArgMax,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: "Scale"}, &chplan.ColumnRef{Name: "TimeUnix"}},
			Alias: "Scale",
		}},
	}
}

// TestApplyExpHistogramTwoLevelBound_WindowedExpHistogramStampsThreshold — the
// positive arm. A windowed exponential-histogram plan gets
// group_by_two_level_threshold_bytes stamped so ClickHouse's aggregator
// converts to its two-level table at once (cerberus issue #3247).
func TestApplyExpHistogramTwoLevelBound_WindowedExpHistogramStampsThreshold(t *testing.T) {
	// wantThresholdBytes is the LITERAL byte threshold the #3247 measurement
	// validated (see expHistogramTwoLevelThresholdBytes's own doc), not a
	// reference to the const under test: computing the expectation from that
	// const would pass under any value it happened to hold — including 0,
	// which DISABLES the threshold rather than arming it, and would make this
	// whole rule a no-op while the test stayed green.
	const wantThresholdBytes = 1

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(expHistogramWindowPlan()), true)

	if got, want := settingValue(ctx, settingGroupByTwoLevelThresholdBytes), wantThresholdBytes; got != want {
		t.Errorf("group_by_two_level_threshold_bytes = %v; want %v", got, want)
	}
}

// TestApplyExpHistogramTwoLevelBound_PluralQuantileStampsThreshold — a
// windowed plural native quantile is an exponential-histogram window plan like
// the single-phi one, so it gets the same threshold.
func TestApplyExpHistogramTwoLevelBound_PluralQuantileStampsThreshold(t *testing.T) {
	// Literal, not expHistogramTwoLevelThresholdBytes — see
	// TestApplyExpHistogramTwoLevelBound_WindowedExpHistogramStampsThreshold's
	// wantThresholdBytes for why.
	const wantThresholdBytes = 1

	plan := &chplan.HistogramQuantilesNative{
		Histogram: expHistogramWindowPlan().(*chplan.HistogramQuantileNative),
		Levels:    []chplan.HistogramQuantileLevel{{Phi: 0.5, Label: "0.5"}},
	}

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(plan), true)

	if got, want := settingValue(ctx, settingGroupByTwoLevelThresholdBytes), wantThresholdBytes; got != want {
		t.Errorf("group_by_two_level_threshold_bytes = %v; want %v", got, want)
	}
}

// TestApplyExpHistogramTwoLevelBound_DisabledStampsNothing — the feature-flag
// arm. With the exp_histogram_two_level feature absent from the resolved set
// (an operator who listed CERBERUS_CH_OPTIMIZATIONS without it), the same plan
// carries no stamp.
func TestApplyExpHistogramTwoLevelBound_DisabledStampsNothing(t *testing.T) {
	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(expHistogramWindowPlan()), false)

	if got := settingValue(ctx, settingGroupByTwoLevelThresholdBytes); got != nil {
		t.Errorf("feature disabled: group_by_two_level_threshold_bytes = %v; want absent", got)
	}
}

// TestApplyExpHistogramTwoLevelBound_ClassicBucketLadderStampsNothing — the
// conjunct that separates this predicate from a bare "is there a window
// fan-out" check. The CLASSIC histogram bucket ladder builds the SAME
// chplan.RangeBucketFanout node (internal/promql/
// histogram_quantile_classic_native.go) but carries no exponential-histogram
// node, and measured 75.00 -> 76.67 MiB under the stamp — a cost, not a win.
// It must not be stamped.
func TestApplyExpHistogramTwoLevelBound_ClassicBucketLadderStampsNothing(t *testing.T) {
	plan := &chplan.RangeBucketFanout{
		Input:                 &chplan.Scan{Table: "otel_metrics_histogram"},
		PeakIndependentOfGrid: true,
	}

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(plan), true)

	if got := settingValue(ctx, settingGroupByTwoLevelThresholdBytes); got != nil {
		t.Errorf("classic bucket ladder: group_by_two_level_threshold_bytes = %v; want absent", got)
	}
}

// TestApplyExpHistogramTwoLevelBound_BareExpHistogramSelectorStampsNothing —
// the OTHER conjunct. A bare exponential-histogram selector reaches
// HistogramProjection with no window fan-out beneath it, builds no per-series
// groupArray state to split, and measured 18.15 -> 18.63 MiB under the stamp.
// It must not be stamped either — which is what makes this predicate narrower
// than planHasNativeHistogramAnalyzerHazard, whose own doc accepts exactly
// this over-match.
func TestApplyExpHistogramTwoLevelBound_BareExpHistogramSelectorStampsNothing(t *testing.T) {
	plan := &chplan.HistogramProjection{
		Input: &chplan.Scan{Table: "otel_metrics_exponential_histogram"},
	}

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(plan), true)

	if got := settingValue(ctx, settingGroupByTwoLevelThresholdBytes); got != nil {
		t.Errorf("bare exp-histogram selector: group_by_two_level_threshold_bytes = %v; want absent", got)
	}
}

// TestApplyExpHistogramTwoLevelBound_NestedStampsThreshold — the WalkDeep arm.
// A windowed exponential-histogram subtree nested inside a scalar-binding Expr
// slot (which chplan.Walk does not follow) is still found, mirroring
// TestApplySortedSlabOverTimeMemoryBound_NestedStampsMaxBlockSize. The answer
// gates a memory bound, so missing the nested case would leave exactly the
// unbounded peak this rule exists to close.
func TestApplyExpHistogramTwoLevelBound_NestedStampsThreshold(t *testing.T) {
	// Literal, not expHistogramTwoLevelThresholdBytes — see the sibling
	// wantThresholdBytes's own doc for why.
	const wantThresholdBytes = 1

	plan := &chplan.Project{
		Input: &chplan.Scan{Table: "otel_metrics_gauge"},
		Projections: []chplan.Projection{{
			Expr:  &chplan.ScalarSubquery{Input: expHistogramWindowPlan()},
			Alias: "Value",
		}},
	}

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(plan), true)

	if got, want := settingValue(ctx, settingGroupByTwoLevelThresholdBytes), wantThresholdBytes; got != want {
		t.Errorf("nested: group_by_two_level_threshold_bytes = %v; want %v", got, want)
	}
}

// TestApplyExpHistogramTwoLevelBound_ValueFnFanoutStampsThreshold — the third
// way to satisfy planHasExpHistogramWindowGrouping's two conjuncts: a single
// *chplan.RangeBucketFanout whose own RowType carries HistogramFieldScale
// (histogram_count/_sum/_avg/_stddev/_stdvar/_fraction's range-mode
// lowering, cerberus issue #3552) proves both WINDOWED and EXPONENTIAL at
// once, without a HistogramQuantileNative/HistogramProjection wrapper.
func TestApplyExpHistogramTwoLevelBound_ValueFnFanoutStampsThreshold(t *testing.T) {
	// Literal, not expHistogramTwoLevelThresholdBytes — see
	// TestApplyExpHistogramTwoLevelBound_WindowedExpHistogramStampsThreshold's
	// own wantThresholdBytes for why.
	const wantThresholdBytes = 1

	ctx := applyExpHistogramTwoLevelBound(context.Background(), shapeOf(expHistogramValueFnFanoutPlan()), true)

	if got, want := settingValue(ctx, settingGroupByTwoLevelThresholdBytes), wantThresholdBytes; got != want {
		t.Errorf("value-fn fan-out: group_by_two_level_threshold_bytes = %v; want %v", got, want)
	}
}

// TestSettingsRulesEnabledOpts_ReportsExpHistogramTwoLevel pins the corpus id
// the reconciler records for this rule. internal/engine may not import
// internal/chopt (.go-arch-lint.yml), so the id is a raw literal on both
// sides; this test is what keeps the two spellings from drifting apart
// silently.
func TestSettingsRulesEnabledOpts_ReportsExpHistogramTwoLevel(t *testing.T) {
	if got := (SettingsRules{ExpHistogramTwoLevel: true}).enabledOpts(); !slices.Contains(got, "exp_histogram_two_level") {
		t.Errorf("enabledOpts() = %v; want it to contain %q", got, "exp_histogram_two_level")
	}
	if got := (SettingsRules{}).enabledOpts(); slices.Contains(got, "exp_histogram_two_level") {
		t.Errorf("enabledOpts() with the rule off = %v; want no exp_histogram_two_level", got)
	}
}

// TestSettingsRulesEnabledOpts_ReportsHistogramAdaptiveAggregatorOff pins the
// enabled-optimization id the rule reports while it is on, and only then.
func TestSettingsRulesEnabledOpts_ReportsHistogramAdaptiveAggregatorOff(t *testing.T) {
	const id = "histogram_adaptive_aggregator_off"
	if got := (SettingsRules{HistogramAdaptiveAggregatorOff: true}).enabledOpts(); !slices.Contains(got, id) {
		t.Errorf("enabledOpts() = %v; want it to contain %q", got, id)
	}
	if got := (SettingsRules{}).enabledOpts(); slices.Contains(got, id) {
		t.Errorf("enabledOpts() with the rule off = %v; want no %s", got, id)
	}
}

// expHistogramSampleScan is an exponential-histogram Scan declaring the
// three roles a sample window reads: the timestamp, the positive bucket
// arrays and the aggregation temporality.
func expHistogramSampleScan() *chplan.Scan {
	return &chplan.Scan{
		Table: "otel_metrics_exponential_histogram",
		Roles: []chplan.Column{
			{Name: "TimeUnix", Role: chplan.RoleTimestamp},
			{Name: "PositiveBucketCounts", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldPositiveBucketCounts},
			{Name: "AggregationTemporality", Role: chplan.RoleTemporality},
		},
	}
}

// expHistogramWindowAggregate builds the per-series reduction internal/promql's
// expHistogramValuedWindowStageBy builds for an instant rate(): groupArray of
// the timestamps and the bucket arrays, plus any() of the temporality when
// withTemporality. Without it, it is the bare-selector lookback.
func expHistogramWindowAggregate(withTemporality bool) *chplan.Aggregate {
	aggs := []chplan.AggFunc{
		{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "PositiveBucketCounts"}}, Alias: "_hq_pos_buckets"},
		{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "TimeUnix"}}, Alias: "_hq_ts_list"},
	}
	if withTemporality {
		aggs = append(aggs, chplan.AggFunc{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: "AggregationTemporality"}}, Alias: "_hq_temporality"})
	}
	return &chplan.Aggregate{
		Input:    expHistogramSampleScan(),
		GroupBy:  []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		AggFuncs: aggs,
	}
}

// TestApplyHistogramAdaptiveAggregatorOff_SampleWindowStamps — the positive
// arm, one case per sample-window shape: each gets
// enable_adaptive_aggregator=0 (#3986, #4934), including when the
// window sits beneath the quantile node.
func TestApplyHistogramAdaptiveAggregatorOff_SampleWindowStamps(t *testing.T) {
	// The literal 0 the #3986 measurement validated, not
	// histogramAdaptiveAggregatorDisabled: 1 would leave the adaptive
	// aggregator on and make the rule a no-op while an expectation computed
	// from the const stayed green.
	const wantDisabled = 0

	window := expHistogramWindowAggregate(true)
	cases := map[string]chplan.Node{
		"exp rate window": expHistogramWindowAggregate(true),
		"exp rate window under a plural quantile": &chplan.HistogramQuantilesNative{
			Histogram: &chplan.HistogramQuantileNative{Input: expHistogramWindowAggregate(true)},
		},
		"exp rate window as a range fan-out": &chplan.RangeBucketFanout{
			Input:    window.Input,
			GroupBy:  window.GroupBy,
			AggFuncs: window.AggFuncs,
		},
		"cross-series merge above the window": &chplan.Aggregate{
			Input:    expHistogramWindowAggregate(true),
			AggFuncs: []chplan.AggFunc{{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "_hq_pos_buckets"}}, Alias: "_hq_merged"}},
		},
		"range window":        &chplan.RangeWindow{Input: &chplan.Scan{Table: "otel_metrics_sum"}},
		"classic bucket grid": &chplan.RangeBucketGridNative{Input: &chplan.Scan{Table: "otel_metrics_histogram"}},
		"rate grid":           &chplan.RangeWindowGridNative{Input: &chplan.Scan{Table: "otel_metrics_sum"}},
		"instant rate grid":   &chplan.RangeWindowGridNativeInstant{Input: &chplan.Scan{Table: "otel_metrics_sum"}},
		"summed rate grid": &chplan.RangeWindowGridNativeVectorAgg{Input: &chplan.RangeWindowGridNative{
			Input: &chplan.Scan{Table: "otel_metrics_sum"},
		}},
		"two windows joined": &chplan.HistogramVectorJoin{
			Left:  &chplan.HistogramQuantileNative{Input: expHistogramWindowAggregate(true)},
			Right: &chplan.HistogramQuantileNative{Input: expHistogramWindowAggregate(true)},
		},
	}
	for name, plan := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := applyHistogramAdaptiveAggregatorOff(context.Background(), shapeOf(plan), true)
			if got := settingValue(ctx, settingEnableAdaptiveAggregator); got != wantDisabled {
				t.Errorf("enable_adaptive_aggregator = %v; want %v", got, wantDisabled)
			}
		})
	}
}

// TestApplyHistogramAdaptiveAggregatorOff_OtherShapesStampNothing — the
// shapes the #3986 measurement left on the adaptive aggregator: the
// bare-selector lookback (no temporality), a cross-series merge (no
// timestamps), instant classic windows and merges, a fan-out that reduces
// nothing, a scalar-state aggregation, and a window sharing the statement
// with any reduction of its own (the setting covers every subquery).
func TestApplyHistogramAdaptiveAggregatorOff_OtherShapesStampNothing(t *testing.T) {
	temporality := chplan.AggFunc{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: "AggregationTemporality"}}, Alias: "_hq_temporality"}
	// Each negative Aggregate drops exactly one of the three conjuncts, so
	// the case fails if the predicate stops requiring that one.
	merge := &chplan.Aggregate{
		Input: expHistogramSampleScan(),
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "PositiveBucketCounts"}}, Alias: "_hq_pos_buckets"},
			temporality,
		},
	}
	classicWindow := &chplan.Aggregate{
		Input: &chplan.Scan{
			Table: "otel_metrics_histogram",
			Roles: []chplan.Column{
				{Name: "TimeUnix", Role: chplan.RoleTimestamp},
				{Name: "BucketCounts", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldBucketCounts},
				{Name: "AggregationTemporality", Role: chplan.RoleTemporality},
			},
		},
		GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "BucketCounts"}}, Alias: "_hq_buckets"},
			{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: "TimeUnix"}}, Alias: "_hq_ts_list"},
			temporality,
		},
	}
	beside := func(other chplan.Node) chplan.Node {
		return &chplan.HistogramVectorJoin{
			Left:  &chplan.HistogramQuantileNative{Input: expHistogramWindowAggregate(true)},
			Right: other,
		}
	}
	cases := map[string]chplan.Node{
		// Its rows are keyed on a LowCardinality column, so none are staged.
		"selector lookback grid":                &chplan.RangeWindowStaleResample{Input: &chplan.Scan{Table: "otel_metrics_gauge"}},
		"exp bare-selector lookback":            &chplan.HistogramQuantileNative{Input: expHistogramWindowAggregate(false)},
		"exp cross-series merge":                merge,
		"classic bucket-array window":           classicWindow,
		"exp fan-out without window aggregates": expHistogramWindowPlan(),
		"window beside a bare-selector lookback": beside(&chplan.HistogramQuantileNative{Input: &chplan.Aggregate{
			Input:   expHistogramWindowAggregate(false),
			GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "route"}},
		}}),
		"window beside a classic merge": beside(&chplan.HistogramQuantile{Input: &chplan.Aggregate{
			Input:   &chplan.Scan{Table: "otel_metrics_histogram"},
			GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "route"}},
		}}),
		"classic quantile": &chplan.HistogramQuantile{Input: &chplan.Scan{Table: "otel_metrics_histogram"}},
		"scalar aggregate": &chplan.Aggregate{
			Input:   &chplan.Scan{Table: "otel_metrics_sum"},
			GroupBy: []chplan.Expr{&chplan.ColumnRef{Name: "Attributes"}},
		},
	}
	for name, plan := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := applyHistogramAdaptiveAggregatorOff(context.Background(), shapeOf(plan), true)
			if got := settingValue(ctx, settingEnableAdaptiveAggregator); got != nil {
				t.Errorf("enable_adaptive_aggregator = %v; want absent", got)
			}
		})
	}
}

// TestApplyHistogramAdaptiveAggregatorOff_DisabledStampsNothing — the
// feature-flag arm: below 26.8, or with the feature listed out, a sample
// window carries no stamp (an older server rejects the setting's name).
func TestApplyHistogramAdaptiveAggregatorOff_DisabledStampsNothing(t *testing.T) {
	ctx := applyHistogramAdaptiveAggregatorOff(context.Background(), shapeOf(expHistogramWindowAggregate(true)), false)

	if got := settingValue(ctx, settingEnableAdaptiveAggregator); got != nil {
		t.Errorf("feature disabled: enable_adaptive_aggregator = %v; want absent", got)
	}
}

// TestClassicBucketLayoutTwoLevelBound_YieldsToTheExpHistogramWindow pins
// which threshold a statement carries when its plan holds both a classic-bucket
// stale-marker layout and a windowed exponential-histogram grouping: the
// setting is one per statement, so the layout's rule stamps nothing there and
// the window's 1-byte stamp stands, while a layout on its own keeps its own
// threshold whichever exp-histogram flag is set.
func TestClassicBucketLayoutTwoLevelBound_YieldsToTheExpHistogramWindow(t *testing.T) {
	t.Parallel()
	both := &chplan.VectorJoin{Left: classicBucketLayoutPlan(), Right: expHistogramWindowPlan()}
	cases := []struct {
		name         string
		plan         chplan.Node
		expHistogram bool
		want         any
	}{
		{"both shapes, both rules", both, true, expHistogramTwoLevelThresholdBytes},
		{"both shapes, layout rule only", both, false, classicBucketLayoutTwoLevelThresholdBytes},
		{"layout alone, both rules", classicBucketLayoutPlan(), true, classicBucketLayoutTwoLevelThresholdBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := shapeOf(tc.plan)
			ctx := applyExpHistogramTwoLevelBound(context.Background(), f, tc.expHistogram)
			ctx = applyClassicBucketLayoutTwoLevelBound(ctx, f, true, tc.expHistogram)
			got, ok := chclient.QuerySettingsFromContext(ctx)[settingGroupByTwoLevelThresholdBytes]
			if !ok || fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("%s = %v (stamped %v); want %v", settingGroupByTwoLevelThresholdBytes, got, ok, tc.want)
			}
		})
	}
}

// TestHistogramAdaptiveAggregatorOff_LanguageReachesBothRoutes pins that each
// dispatch route hands the rule its query language: a LogQL window keeps the
// adaptive aggregator without its byte limit, and the same plan served for
// PromQL or TraceQL switches the aggregator off.
func TestHistogramAdaptiveAggregatorOff_LanguageReachesBothRoutes(t *testing.T) {
	t.Parallel()
	rules := SettingsRules{HistogramAdaptiveAggregatorOff: true}
	plan := &chplan.RangeWindow{Input: &chplan.Scan{Table: "otel_logs"}}
	// Literals: the values the measurements validated.
	const stamped = 0
	for language, want := range map[string]string{
		telemetry.QLLogQL:   "adaptive_aggregator_freeze_threshold_bytes",
		telemetry.QLPromQL:  "enable_adaptive_aggregator",
		telemetry.QLTraceQL: "enable_adaptive_aggregator",
	} {
		routeA, _ := (&Engine{Settings: rules}).execContext(context.Background(), plan, language, nil)
		routeB := routeBExecCtx(context.Background(), language, chclient.ResponseShapeMatrix, &solver.Decision{K: 1},
			plan, 0, rules, 0, false, ResourceBoundOverrides{}, 1, 0, 0, nil)
		for route, ctx := range map[string]context.Context{"A": routeA, "B": routeB} {
			for _, setting := range []string{"adaptive_aggregator_freeze_threshold_bytes", "enable_adaptive_aggregator"} {
				var wantValue any
				if setting == want {
					wantValue = stamped
				}
				if got := settingValue(ctx, setting); got != wantValue {
					t.Errorf("%s on route %s: %s = %v; want %v", language, route, setting, got, wantValue)
				}
			}
		}
	}
}
