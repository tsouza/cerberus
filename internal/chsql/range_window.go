package chsql

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// emitMetricsAggregate renders a chplan.MetricsAggregate as a single-row
// aggregate when it sits at the root of the plan tree (no wrapping
// RangeWindow). The SQL shape mirrors chplan.Aggregate so the TraceQL
// instant-metric fixtures stay byte-identical across the IR change
// from bare Aggregate → MetricsAggregate.
//
// When a RangeWindow wraps a MetricsAggregate the matrix path is taken
// instead (see emitRangeWindowMetrics).
//
// Multi-phi quantile_over_time (len(m.Quantiles) > 1) is the only shape
// that needs a wrapping outer SELECT: the inner aggregator returns a
// single Array(Float64) column, and the outer SELECT arrayJoins it
// against a parallel phi-string array to fan out one row per phi value
// tagged with the synthetic `__phi__` label.
func (e *emitter) emitMetricsAggregate(m *chplan.MetricsAggregate) error {
	name, params, args, err := metricsAggregateCH(m)
	if err != nil {
		return err
	}
	if m.Inner == nil {
		return fmt.Errorf("%w: MetricsAggregate.Inner is nil", ErrUnsupported)
	}

	sub, err := e.subqueryFrag(m.Inner)
	if err != nil {
		return err
	}

	multi := m.Op == chplan.MetricsOpQuantileOverTime && len(m.Quantiles) > 1

	sb := NewQuery().From(sub)
	// For the multi-phi path the outer SELECTs need to reference each
	// group column by a stable alias. Use chplan.OuterGroupNames (which
	// falls back to "g0", "g1", ... for un-aliased groups) so the
	// outer SELECT-list can pluck the values regardless of whether
	// the source GroupByAliases was set.
	multiGroupAliases := chplan.OuterGroupNames(m.GroupBy, m.GroupByAliases)
	// The aliases the SELECT list actually projects — and therefore the
	// names GROUP BY refers to below.
	selectedAliases := m.GroupByAliases
	if multi {
		selectedAliases = multiGroupAliases
	}
	for i, g := range m.GroupBy {
		expr := g
		var alias string
		if i < len(selectedAliases) {
			alias = selectedAliases[i]
		}
		sb.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
	}
	if multi {
		// Inner SELECT: project the `quantiles(p1, p2, ...)(Attr)`
		// Array(Float64) under an internal alias; the outer SELECT
		// fans it out via arrayJoin + tupleElement.
		af := chplan.AggFunc{Fn: name, Params: params, Args: args, Alias: ""}
		sb.Select(RawAs(aggFuncFrag(af), "qs_array"))
	} else {
		af := chplan.AggFunc{Fn: name, Params: params, Args: args, Alias: m.ValueAlias}
		sb.Select(aggFuncFrag(af))
	}
	// An empty GroupBy appends no keys (GroupBy is a no-op on an empty
	// slice), so no length guard is needed. See [groupKeyFrags].
	sb.GroupBy(groupKeyFrags(m.GroupBy, selectedAliases)...)

	if !multi {
		return e.emitSelect(sb)
	}

	// Multi-phi wrap layer 1: arrayJoin the per-(group) quantiles
	// array into one row per phi, tagged with a (phi, value) tuple
	// under the `phi_val` alias.
	outer := NewQuery().From(sb.Frag())
	for _, alias := range multiGroupAliases {
		a := alias
		outer.Select(func(b *Builder) { b.Ident(a) })
	}
	outer.Select(RawAs(metricsMultiQuantileFanoutFrag(m.Quantiles, "qs_array"), "phi_val"))

	// Multi-phi wrap layer 2: split phi_val into the synthetic
	// `__phi__` label + the Float64 `Value` column.
	final := NewQuery().From(outer.Frag())
	for _, alias := range multiGroupAliases {
		a := alias
		final.Select(func(b *Builder) { b.Ident(a) })
	}
	final.Select(As(Call("tupleElement", BareIdent("phi_val"), InlineLit(int64(1))), metricsMultiQuantilePhiLabel))
	final.Select(As(Call("tupleElement", BareIdent("phi_val"), InlineLit(int64(2))), m.ValueAlias))
	return e.emitSelect(final)
}

// metricsAggregateCH maps a MetricsAggregate.Op to the CH aggregate
// function name + parameter list + argument list. Centralises the
// per-Op switch so both the bare-emission path and the matrix path
// agree on the per-bucket reducer.
//
// rate / count_over_time → `count(1)` (the rate-specific per-bucket
// division by seconds lives on the matrix-path emitter, not here).
// *_over_time(attr) → the matching CH aggregate over Attr.
// quantile_over_time(attr, q) → `quantileExactInclusive(q)(Attr)` for the
// single-phi case; `quantilesExactInclusive(q1, q2, ...)(Attr)` (returns
// Array(Float64)) for the multi-phi case — the per-phi fanout into
// individual output series happens in the wrapping emitter
// (emitMetricsAggregate / emitRangeWindowMetrics), not here.
func metricsAggregateCH(m *chplan.MetricsAggregate) (
	fn chplan.Fn,
	params []chplan.Expr,
	args []chplan.Expr,
	err error,
) {
	switch m.Op {
	case chplan.MetricsOpRate, chplan.MetricsOpCountOverTime:
		return chplan.FnCount, nil, []chplan.Expr{&chplan.LitInt{V: 1}}, nil
	case chplan.MetricsOpSumOverTime:
		if m.Attr == nil {
			return "", nil, nil, fmt.Errorf("%w: %s requires Attr", ErrUnsupported, m.Op)
		}
		return chplan.FnSum, nil, []chplan.Expr{m.Attr}, nil
	case chplan.MetricsOpAvgOverTime:
		if m.Attr == nil {
			return "", nil, nil, fmt.Errorf("%w: %s requires Attr", ErrUnsupported, m.Op)
		}
		return chplan.FnAvg, nil, []chplan.Expr{m.Attr}, nil
	case chplan.MetricsOpMinOverTime:
		if m.Attr == nil {
			return "", nil, nil, fmt.Errorf("%w: %s requires Attr", ErrUnsupported, m.Op)
		}
		return chplan.FnMin, nil, []chplan.Expr{m.Attr}, nil
	case chplan.MetricsOpMaxOverTime:
		if m.Attr == nil {
			return "", nil, nil, fmt.Errorf("%w: %s requires Attr", ErrUnsupported, m.Op)
		}
		return chplan.FnMax, nil, []chplan.Expr{m.Attr}, nil
	case chplan.MetricsOpQuantileOverTime:
		if m.Attr == nil {
			return "", nil, nil, fmt.Errorf("%w: %s requires Attr", ErrUnsupported, m.Op)
		}
		if len(m.Quantiles) == 0 {
			return "", nil, nil, fmt.Errorf("%w: MetricsAggregate quantile requires at least 1 quantile", ErrUnsupported)
		}
		if len(m.Quantiles) == 1 {
			return chplan.FnQuantile, []chplan.Expr{&chplan.LitFloat{V: m.Quantiles[0]}}, []chplan.Expr{m.Attr}, nil
		}
		// Multi-phi: emit `quantiles(p1, p2, ...)(Attr)` which returns
		// an Array(Float64) of size N. The wrapping emitter (bare or
		// matrix) is responsible for the per-phi fanout into N output
		// rows tagged with the synthetic `__phi__` label.
		ps := make([]chplan.Expr, len(m.Quantiles))
		for i, q := range m.Quantiles {
			ps[i] = &chplan.LitFloat{V: q}
		}
		return chplan.FnQuantiles, ps, []chplan.Expr{m.Attr}, nil
	}
	return "", nil, nil, fmt.Errorf("%w: MetricsAggregate op %s", ErrUnsupported, m.Op)
}

// metricsMultiQuantilePhiLabel is the SELECT-list alias for the
// synthetic per-phi label projected by the multi-quantile fanout.
// Each output series of `quantile_over_time(attr, p1, p2, ...)` carries
// one row per phi value tagged with this label, with the value formatted
// as a decimal string (no trailing zeros) — "0.5" reads "0.5" (not
// "0.500000"); aligned with Tempo upstream's per-quantile label
// production in pkg/traceql/engine_metrics.go.
const metricsMultiQuantilePhiLabel = chplan.MetricsMultiQuantilePhiColumn

// RangeWindowAnchorAlias is the SELECT-list alias the matrix-shape
// RangeWindow emitters give the per-step anchor timestamp column
// ("anchor_ts" in every emitted matrix subquery above). Exported so the
// Tempo API layer can stamp chplan.MetricsSecondStage.PartitionBy with
// the exact column the inner SQL exposes — `LIMIT K BY anchor_ts` is
// what turns a global topk into Tempo's per-anchor topk semantics.
const RangeWindowAnchorAlias = chplan.RangeWindowAnchorColumn

// windowTemporalityAlias is the SELECT-list alias every windowed-array
// emitter gives the per-series-window `any(<TemporalityColumn>)` read —
// the single AggregationTemporality value a series carries for its
// lifetime (identified by chplan.RoleTemporality), which the
// DELTA-vs-CUMULATIVE runtime branch (CounterOrDeltaSum,
// CounterOrDeltaPairDelta) then reads back by name.
const windowTemporalityAlias = "temporality"

// deltaPrefixBeforeWindowAlias is the scalar sum of DELTA observations at or
// before an instant range's left edge. It is aggregated independently of the
// exactly window-bounded pair array so reconstructing Prometheus's cumulative
// first counter level never requires a retention-wide groupArray.
const deltaPrefixBeforeWindowAlias = "delta_prefix_before_window"

// deltaPrefixAggregateBeforeWindowAlias / deltaPrefixRawRemainderAlias are
// deltaPrefixAggregateSource's OWN inner-subquery aliases for its two
// disjoint terms (cerberus issue #2389) — the full-days-before-today
// aggregate-table sum and the still-open-bucket raw-table sum,
// respectively. Neither escapes deltaPrefixAggregateSource: the function's
// outer join re-aliases their sum to deltaPrefixBeforeWindowAlias above, the
// SAME name instantDeltaPrefixSource's single-term join already produces,
// so every downstream reader (deltaFirstValFrag, emitWindowedArrayExtrapolated)
// stays oblivious to which of the two mechanisms produced the value.
const (
	deltaPrefixAggregateBeforeWindowAlias = "delta_prefix_aggregate_before_window"
	deltaPrefixRawRemainderAlias          = "delta_prefix_raw_remainder"
)

// deltaPrefixAggregateBucketColumn / deltaPrefixAggregateSumColumn name
// DeltaPrefixAggregateInput's own two non-identity columns — schema.Metrics.
// DeltaPrefixBucketColumn / DeltaPrefixSumColumn's stock values
// (internal/schema/otel.go's defaultDeltaPrefixBucketColumn /
// defaultDeltaPrefixSumColumn, both populated only when
// CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED opts in). chsql cannot import
// internal/schema (.go-arch-lint.yml keeps the plan→SQL emitter from
// depending back on the schema layer that feeds lowering), so — exactly
// like defaultDeltaPrefixLookback mirrors config.defaultDeltaPrefixLookback
// for the identical layering reason — these are chsql's own copy of the
// same two cerberus-invented column names, not a schema-configurable knob:
// today's wiring (internal/schema/env.go) never lets an operator rename
// them independently of the stock defaults.
const (
	deltaPrefixAggregateBucketColumn = "BucketStart"
	deltaPrefixAggregateSumColumn    = "PartialSum"
)

const (
	// deltaAnchorLevelsAlias is the ordered running sum of deltaPrefixStepAlias
	// through the current anchor — the reconstructed DELTA counter level
	// immediately before each anchor window. See deltaMatrixLevelSource.
	deltaAnchorLevelsAlias = "delta_anchor_levels"
	// deltaPrefixPairsAlias holds the (timestamp, value) pairs at or before an
	// anchor window's left edge, deduplicated and summed by deltaPrefixSumFrag
	// into deltaPrefixStepAlias.
	deltaPrefixPairsAlias = "delta_prefix_pairs"
	// deltaPrefixStepAlias is the per-anchor DELTA prefix contribution
	// deltaAnchorLevelsAlias accumulates via an ordered window sum.
	deltaPrefixStepAlias = "delta_prefix_step"
)

// deltaMatrixLevelSourceAggregate's own aliases (cerberus issue #2389's
// matrix-path exact mechanism — the sibling of deltaPrefixAggregateSource's
// instant-path aliases above). None of these escape
// deltaMatrixLevelSourceAggregate: its outer join re-aliases the combined
// result to deltaAnchorLevelsAlias, the SAME name deltaMatrixLevelSource's
// approximation already produces, so every downstream reader
// (deltaFirstValFrag, emitWindowedArrayExtrapolatedMatrix) stays oblivious
// to which of the two mechanisms produced the value.
const (
	// deltaPrefixAnchorDayAlias is toStartOfDay(rangeStart(anchor_ts)) —
	// the day each anchor's own window starts in. Partitioning the raw
	// stream's cumulative window by (groupFrags, deltaPrefixAnchorDayAlias)
	// resets that running total at every day boundary: a day's raw
	// contribution never survives past that day's own anchors, since the
	// aggregate stream below is what carries a CLOSED day's total forward
	// instead.
	deltaPrefixAnchorDayAlias = "delta_prefix_anchor_day"
	// deltaPrefixRawDayLevelAlias is the raw stream's own day-reset
	// cumulative total — deltaMatrixLevelSourceAggregate's raw-side
	// counterpart to deltaAnchorLevelsAlias, added to
	// deltaPrefixAggregateMatrixLevelAlias to produce the final
	// reconstructed level.
	deltaPrefixRawDayLevelAlias = "delta_prefix_raw_day_level"
	// deltaPrefixAggregateMatrixStepAlias / deltaPrefixAggregateMatrixLevelAlias
	// are the aggregate stream's per-anchor day-bucket contribution and its
	// running total (PARTITIONED BY groupFrags alone — no day reset, since
	// an aggregate-table bucket's contribution, once eligible, carries
	// forward across every later day exactly like deltaAnchorLevelsAlias's
	// own unbounded running sum does today).
	deltaPrefixAggregateMatrixStepAlias  = "delta_prefix_aggregate_matrix_step"
	deltaPrefixAggregateMatrixLevelAlias = "delta_prefix_aggregate_matrix_level"
	// deltaPrefixAggregateMatrixKeyAliasPrefix names the JOIN/UNION key
	// columns the aggregate stream projects — distinct from the raw side's
	// own plain group-column names, mirroring deltaPrefixAggregateSource's
	// delta_prefix_agg_key_%d convention (internal/chsql/range_window.go).
	deltaPrefixAggregateMatrixKeyAliasPrefix = "delta_prefix_aggregate_matrix_key_"
)

// windowTemporalityRef returns the Frag the per-window value expression
// should branch on for r, or nil when r's Input carries no
// AggregationTemporality column at all (a Gauge-table scan, a
// Scan.UnionTables cross-table read, or any range function outside the
// counter family — see internal/promql's counterTemporalityRangeFn). A
// nil result makes every CounterOrDelta* constructor render its
// CUMULATIVE branch alone, byte-identical to the pre-#1628 emitter.
//
// Pairing this with windowTemporalityProjected is what keeps the two
// halves honest: the alias is only referenced where it was projected.
func windowTemporalityRef(r *chplan.RangeWindow) Frag {
	if !windowTemporalityProjected(r) {
		return nil
	}
	return BareIdent(windowTemporalityAlias)
}

// windowTemporalityProjected reports whether the windowed-array emitters
// should carry r's AggregationTemporality column down the layer stack as
// windowTemporalityAlias.
func windowTemporalityProjected(r *chplan.RangeWindow) bool {
	return rangeWindowTemporalityColumn(r) != ""
}

// rangeWindowTemporalityColumn resolves the optional storage-only input from
// the immediate child schema. Validation at the RangeWindow dispatch boundary
// guarantees that a non-empty result is unique, named, and closed.
func rangeWindowTemporalityColumn(r *chplan.RangeWindow) string {
	if r == nil || r.Input == nil || r.IgnoreInputTemporality {
		return ""
	}
	column, err := r.Input.RowType().UniqueNamedRole(chplan.RoleTemporality)
	if err != nil {
		return ""
	}
	return column.Name
}

func validateRangeWindowTemporality(r *chplan.RangeWindow) error {
	return validateRangeWindowTemporalitySchema(r.Input.RowType())
}

// validateRangeWindowTemporalitySchema accepts a child with no temporality
// column at all (a gauge input has none) and otherwise requires it to be the
// one named column carrying the role in a closed schema.
func validateRangeWindowTemporalitySchema(row chplan.Schema) error {
	if !row.Has(chplan.RoleTemporality) {
		return nil
	}
	if row.Open {
		return fmt.Errorf("%w: RangeWindow requires a closed child schema to carry temporality", ErrUnsupported)
	}
	_, err := roleColumnName("RangeWindow", row, chplan.RoleTemporality)
	return err
}

// metricsMultiQuantileFanoutFrag returns a Frag rendering the per-(group,
// anchor) fanout from a `quantiles(p1, p2, ...)(...) AS qs_array` column
// into N (phi, value) tuples via arrayJoin + arrayMap over a parallel
// `[p1, p2, ...]` string-literal array. The result is intended to be
// aliased (typically as `phi_val`) and then split via tupleElement(...)
// in an outer SELECT:
//
//	arrayJoin(arrayMap((phi, q) -> (phi, toFloat64(q)),
//	                   ['p1', 'p2', ...],
//	                   <qs_col>))
//
// The phi values are emitted as inline string literals (formatted via
// formatFloat → strconv.FormatFloat('f', -1, 64)) so the resulting
// `__phi__` label reads "0.5" / "0.95" / "0.99" — query-shape constants,
// not user data; emitting inline keeps both the SQL stream and the
// per-phi label string stable regardless of driver float formatting.
func metricsMultiQuantileFanoutFrag(qs []float64, qsCol string) Frag {
	phiElems := make([]Frag, len(qs))
	for i, q := range qs {
		phiStr := formatFloat(q)
		phiElems[i] = InlineLit(phiStr)
	}
	body := Tuple(BareIdent("phi"), Call("toFloat64", BareIdent("q")))
	return Call(
		"arrayJoin",
		Call(
			"arrayMap",
			Lambda2("phi", "q", body),
			Array(phiElems...),
			BareIdent(qsCol),
		),
	)
}

// emitRangeWindow lowers a chplan.RangeWindow to ClickHouse SQL using the
// windowed-array idiom inspired by promshim-clickhouse:
//
//  1. GROUP BY the series-identity columns; build (ts, value) tuples per
//     series via groupArray + arraySort.
//  2. arrayFilter to the window [end-range, end].
//  3. Apply the function-specific aggregation on the windowed values:
//     - rate / increase: arrayPopBack + arrayPopFront pair-up with
//     `if(c < p, c, c - p)` to repair counter resets, arraySum to total.
//     - *_over_time: straight array aggregation (arrayAvg, arraySum, ...).
//
// The emitter substitutes literal timestamps for r.End inline. Zero
// values fall back to ClickHouse's `now64(9)` so fixtures stay
// deterministic and runtime queries still resolve to the current eval
// time.
//
// When r.OuterRange > 0 emission switches to the matrix shape: each
// input row arrayJoins across only the anchors (on the
// [End-OuterRange, End] grid spaced by Step, end-inclusive) whose
// window contains its timestamp, a GROUP BY (series, anchor) rebuilds
// the per-window array, and the outer SELECT projects the anchor
// timestamp alongside the per-anchor value (see
// sampleAnchorFanoutFrag). Used by PromQL query_range + subqueries.
//
// When r.Identity is true, Func is ignored and the per-window value is
// the last sample in the window — used by bare-vector subqueries like
// `up[5m:1m]`.
func (e *emitter) emitRangeWindow(r *chplan.RangeWindow) error {
	if err := validateRangeWindowBeyond(r); err != nil {
		return err
	}
	// DownsampleTier (cerberus issue #2751) is checked FIRST, ahead of even
	// the Input-shape dispatches below: when set, r.Input is deliberately
	// unused and r.DownsampleTierInput answers the query completely on its
	// own — see emitRangeWindowDownsampleTier's own doc.
	if r.DownsampleTier {
		return e.emitRangeWindowDownsampleTier(r)
	}
	if err := validateRangeWindowTemporality(r); err != nil {
		return err
	}
	if m, ok := r.Input.(*chplan.MetricsAggregate); ok {
		return e.emitRangeWindowMetrics(r, m)
	}
	if h, ok := r.Input.(*chplan.MetricsHistogramOverTime); ok {
		return e.emitRangeWindowHistogram(r, h)
	}
	if c, ok := r.Input.(*chplan.MetricsCompare); ok {
		return e.emitRangeWindowCompare(r, c)
	}
	if err := validateRangeWindowInputTimestamp(r); err != nil {
		return err
	}
	// The fused multi-arm shape reduces ONE grouped pass once per arm, so it
	// owns the whole emission rather than dispatching on a single r.Func —
	// which describes no arm in that mode. See range_window_variants.go.
	if len(r.Variants) > 0 {
		return e.emitRangeWindowVariants(r)
	}
	if r.Identity {
		return e.emitRangeWindowIdentity(r)
	}
	switch r.Func {
	case "rate":
		return e.emitRangeWindowRate(r)
	case "irate":
		return e.emitRangeWindowIRate(r)
	case "increase":
		return e.emitRangeWindowIncrease(r)
	case "delta":
		return e.emitRangeWindowDelta(r)
	case "idelta":
		return e.emitRangeWindowIDelta(r)
	case "sum_over_time", "avg_over_time", "min_over_time", "max_over_time", "count_over_time", "first_over_time", "last_over_time", "stddev_over_time", "stdvar_over_time", "present_over_time", "mad_over_time":
		return e.emitRangeWindowOverTime(r)
	case "ts_of_first_over_time", "ts_of_last_over_time", "ts_of_max_over_time", "ts_of_min_over_time":
		return e.emitRangeWindowTsOfOverTime(r)
	case "quantile_over_time":
		return e.emitRangeWindowQuantileOverTime(r)
	case "log_rate":
		return e.emitRangeWindowLogRate(r)
	case "predict_linear":
		return e.emitRangeWindowPredictLinear(r)
	case "holt_winters":
		return e.emitRangeWindowHoltWinters(r)
	case "deriv":
		return e.emitRangeWindowDeriv(r)
	case "integral":
		return e.emitRangeWindowIntegral(r)
	case "resets":
		return e.emitRangeWindowResets(r)
	case "changes":
		return e.emitRangeWindowChanges(r)
	default:
		return fmt.Errorf("%w: range function %q", ErrUnsupported, r.Func)
	}
}

// validateRangeWindowBeyond admits a window whose edges lie beyond the
// window it reads ([chplan.RangeWindow.StartBeyond],
// [chplan.RangeWindow.EndBeyond]) only on the path that extrapolates to
// them: rate, increase or delta over a single instant's window, read from
// raw samples alone.
func validateRangeWindowBeyond(r *chplan.RangeWindow) error {
	if r.StartBeyond == 0 && r.EndBeyond == 0 {
		return nil
	}
	switch {
	case r.Func != "rate" && r.Func != "increase" && r.Func != "delta":
	case r.DownsampleTier, len(r.Variants) > 0, r.Identity, r.OuterRange > 0, r.Step > 0:
	case r.FixedAccumulatorExtrapolated, r.DeltaPrefixAggregateInput != nil:
	default:
		return nil
	}
	return fmt.Errorf("%w: %s over a window whose edges lie beyond the window it reads", ErrUnsupported, r.Func)
}

// emitRangeWindowPredictLinear emits SQL for `predict_linear(v[range], t)`.
//
// The samples in the window become two parallel arrays: `xs` (the
// per-sample offset from the anchor, in seconds; numbers grow more
// negative as you go further back in time) and `ys` (the values).
// ClickHouse's `simpleLinearRegression(x, y)` returns the
// `(slope, intercept)` tuple of the least-squares fit. The predicted
// value at horizon `t` seconds past the anchor is therefore
// `intercept + slope * t`.
//
// PromQL semantics: < 2 samples in the window → drop the series (Prom
// emits NaN; we mirror that with `nan`).
//
// The `t` scalar binds as a placeholder argument; range_seconds is
// only used for the x-axis scale.
func (e *emitter) emitRangeWindowPredictLinear(r *chplan.RangeWindow) error {
	// The horizon t arrives either as a literal (Scalars) or as a
	// computed expression (ScalarExprs — `predict_linear(v[r],
	// scalar(x))`; a scalar subquery CH folds to a constant). NaN t
	// propagates NaN through `intercept + slope * t`, matching Prom.
	var writeT Frag
	switch {
	case len(r.ScalarExprs) == 1:
		tExpr := r.ScalarExprs[0]
		writeT = func(b *Builder) { _ = b.Expr(tExpr) }
	case len(r.Scalars) == 1:
		t := r.Scalars[0]
		writeT = func(b *Builder) { b.Arg(t) }
	default:
		return fmt.Errorf("%w: predict_linear requires 1 scalar (t), got %d literals + %d exprs",
			ErrUnsupported, len(r.Scalars), len(r.ScalarExprs))
	}
	// In matrix mode each row carries its own anchor_ts; the anchor
	// Frag the factory receives below renders the per-row anchor so the
	// per-sample x-offset (the seconds from anchor to sample_ts) is
	// computed against the anchor of THIS row, not r.End.
	writer := func(anchor Frag) Frag {
		// arrayMap to derive xs (seconds from anchor) and ys (values).
		// window_pairs is Array(Tuple(DateTime64(9), Float64)).
		//
		// CH's `simpleLinearRegression(x, y)` is an aggregate — it
		// rejects raw arrays at the call site (ILLEGAL_TYPE_OF_ARGUMENT).
		// `arrayReduce('simpleLinearRegression', xs, ys)` is the idiom
		// for applying an aggregate to parallel array columns
		// row-by-row, matching the per-series shape the window-array
		// path produces. Mirrors the stddev_over_time / quantile_over_time
		// emit paths in this file.
		slr := windowPairsSLRFrag(anchor)
		intercept := Call("tupleElement", slr, InlineLit(int64(2)))
		slope := Call("tupleElement", slr, InlineLit(int64(1)))
		// intercept + slope * t
		predict := Add(intercept, Mul(slope, writeT))
		return Call(
			"if",
			Gt(Call("length", BareIdent("window_pairs")), InlineLit(int64(1))),
			predict,
			BareIdent("nan"),
		)
	}
	if r.PredictLinearSlopeColumn == "" {
		return e.emitWindowedArrayPairsAnchored(r, writer, 2)
	}
	slopeWriter := func(anchor Frag) Frag {
		return Call("tupleElement", windowPairsSLRFrag(anchor), InlineLit(int64(1)))
	}
	return e.emitWindowedArrayPairsAnchoredWithExtra(
		r, writer, 2, r.PredictLinearSlopeColumn, slopeWriter,
	)
}

// emitRangeWindowHoltWinters emits SQL for `holt_winters(v[range], sf, tf)`.
//
// Holt-Winters double-exponential smoothing applies reference
// Prometheus's recurrence (funcDoubleExponentialSmoothing), over the
// window's samples y[0..n-1]:
//
//	s[0] = y[0]
//	b[1] = y[1] - y[0]
//	s[i] = sf*y[i] + (1-sf)*(s[i-1] + b[i])                  for i >= 1
//	b[i] = tf*(s[i-1] - s[i-2]) + (1-tf)*b[i-1]              for i >= 2
//	result = s[n-1]
//
// We encode this as an arrayFold over the window; see
// [holtWintersValueFrag] for the seeding.
//
// PromQL behaviour: < 2 samples → no sample.
//
// The two factors arrive either as literals (Scalars — the common
// `double_exponential_smoothing(v[5m], 0.5, 0.3)` shape) or as computed
// expressions (ScalarExprs — `double_exponential_smoothing(v[5m],
// scalar(x), 0.3)`, whose value is only known at execution time). A
// literal outside (0, 1) never answers: the query's guard rejects it
// before this statement runs whenever a series is evaluated, and a window
// with no series evaluated holds too few samples to answer. The computed
// shape answers NaN for a row whose factor is out of domain rather than a
// plausible-looking number from a recurrence whose contraction assumption
// no longer holds. A NaN factor is not out of domain in reference, whose
// comparisons are false for NaN: it smooths with it. A NaN smoothing
// factor makes every window NaN, so its predicate,
// [holtWintersFactorNotInDomain], answers NaN for it with the
// out-of-domain values; a NaN trend factor leaves a two-sample window's
// answer finite, so its predicate is reference's own rejection,
// [holtWintersFactorRejected], and the fold seed carries the NaN.
// Each predicate reads its factor twice, and only the trend factor is
// read once more, by its seed: every read of a computed factor repeats
// its scalar subquery in the statement.
func (e *emitter) emitRangeWindowHoltWinters(r *chplan.RangeWindow) error {
	switch {
	case len(r.ScalarExprs) == 2:
		sf, tf := computedHoltWintersFactor(r.ScalarExprs[0], false), computedHoltWintersFactor(r.ScalarExprs[1], true)
		return e.emitWindowedArray(r, Call(
			"if",
			Or(holtWintersFactorNotInDomain(sf.value), holtWintersFactorRejected(tf.value)),
			BareIdent("nan"),
			holtWintersValueFrag(sf, tf),
		), 2)
	case len(r.Scalars) == 2:
		return e.emitWindowedArray(r, holtWintersValueFrag(
			literalHoltWintersFactor(r.Scalars[0]), literalHoltWintersFactor(r.Scalars[1]),
		), 2)
	default:
		return fmt.Errorf("%w: holt_winters requires 2 scalars (sf, tf), got %d literals + %d exprs",
			ErrUnsupported, len(r.Scalars), len(r.ScalarExprs))
	}
}

// holtWintersFactorRejected renders `(f <= 0) OR (f >= 1)` — reference
// Prometheus's own rejection predicate for a factor, verbatim, so a NaN
// factor (for which both comparisons are false) is not rejected. It is
// only needed on the computed-factor path; a literal factor is judged by
// the query's guard (see promql.holtWintersFactors) and never answers out
// of domain.
func holtWintersFactorRejected(f Frag) Frag {
	return Paren(Or(Lte(f, InlineLit(0.0)), Gte(f, InlineLit(1.0))))
}

// holtWintersFactorNotInDomain renders `NOT ((f > 0) AND (f < 1))`: true
// for every factor [holtWintersFactorRejected] rejects, and for NaN.
func holtWintersFactorNotInDomain(f Frag) Frag {
	return Not(Paren(And(Gt(f, InlineLit(0.0)), Lt(f, InlineLit(1.0)))))
}

// holtWintersFactor is one smoothing or trend factor as
// [holtWintersValueFrag] renders it.
type holtWintersFactor struct {
	// value renders the factor.
	value Frag
	// complement renders 1 - factor.
	complement Frag
	// seed renders the fold seed the factor's first use determines:
	// finite, the seed slot itself; NaN, NaN, which the factor's first
	// use in reference's recurrence yields.
	seed func(slot Frag) Frag
}

// literalHoltWintersFactor is a literal factor, with its complement
// PRE-FOLDED (`InlineLit(1-f)`, one inline query-shape literal, no `?`
// binding) and its NaN-ness known here: a finite literal's seed is the
// seed slot itself, so a finite pair renders exactly the SQL it always
// has.
func literalHoltWintersFactor(f float64) holtWintersFactor {
	seed := func(slot Frag) Frag { return slot }
	if math.IsNaN(f) {
		seed = func(Frag) Frag { return BareIdent("nan") }
	}
	return holtWintersFactor{value: InlineLit(f), complement: InlineLit(1 - f), seed: seed}
}

// computedHoltWintersFactor is a computed factor: its complement is the
// `(1 - <scalar expr>)` shape only ClickHouse can evaluate. With
// seedsNaN its seed decides its NaN-ness per row; without, the seed is
// the slot itself, for a factor whose NaN the caller answers elsewhere.
func computedHoltWintersFactor(e chplan.Expr, seedsNaN bool) holtWintersFactor {
	f := Frag(func(b *Builder) { _ = b.Expr(e) })
	seed := func(slot Frag) Frag { return slot }
	if seedsNaN {
		seed = func(slot Frag) Frag { return Call("if", Call("isNaN", f), BareIdent("nan"), slot) }
	}
	return holtWintersFactor{value: f, complement: Paren(Sub(InlineLit(1.0), f)), seed: seed}
}

// holtWintersValueFrag renders the per-window Holt-Winters value
// expression. Operates on `window_vals` (Array(Float64)) and uses
// `arrayFold` to accumulate the (s, b) tuple.
//
// The fold starts at the window's third sample, seeded with reference's
// state after its first step: s[1], and b[2], the trend the third sample
// is smoothed with. For a finite factor the seed is written out in exact
// arithmetic: s[1] = sf*y[1] + (1-sf)*(y[0] + b[1]) is y[1], and b[2] =
// tf*(s[1] - s[0]) + (1-tf)*b[1] is y[1] - y[0]. A NaN smoothing factor
// makes s[1] NaN, and with it every later s, so its seed s is NaN and
// every window answers NaN. A NaN trend factor leaves s[1] = y[1] but
// makes b[2] NaN, so its seed b is NaN: a two-sample window, which never
// reads b[2], answers y[1], and a longer one answers NaN from its third
// sample on, exactly as reference's recurrence carries the NaN through.
//
// The expression returns NaN when the window has < 2 samples (Prom
// emits no sample there).
func holtWintersValueFrag(sf, tf holtWintersFactor) Frag {
	// CH's arrayFold takes (lambda, array, initialAcc) and the lambda is
	// (acc, elem).
	accS := Call("tupleElement", BareIdent("acc"), InlineLit(int64(1)))
	accB := Call("tupleElement", BareIdent("acc"), InlineLit(int64(2)))
	// new_s = sf*x + (1-sf)*(acc.s + acc.b). A factory because it appears
	// both as a tuple element and inside new_b.
	newS := func() Frag {
		return Add(
			Mul(sf.value, BareIdent("x")),
			Mul(sf.complement, Paren(Add(accS, accB))),
		)
	}
	// new_b = tf*(new_s - acc.s) + (1-tf)*acc.b
	newB := Add(
		Mul(tf.value, Paren(Sub(newS(), accS))),
		Mul(tf.complement, accB),
	)
	fold := Call(
		"arrayFold",
		Lambda2("acc", "x", Tuple(newS(), newB)),
		Call("arraySlice", BareIdent("window_vals"), InlineLit(int64(3))),
		Tuple(
			sf.seed(Subscript(BareIdent("window_vals"), InlineLit(int64(2)))),
			tf.seed(Sub(Subscript(BareIdent("window_vals"), InlineLit(int64(2))),
				Subscript(BareIdent("window_vals"), InlineLit(int64(1))))),
		),
	)
	return Call(
		"if",
		Gt(Call("length", BareIdent("window_vals")), InlineLit(int64(1))),
		Call("tupleElement", fold, InlineLit(int64(1))),
		BareIdent("nan"),
	)
}

// emitWindowedArrayPairs is a variant of emitWindowedArray for callers
// that need `window_pairs` (Array(Tuple(ts, value))) rather than just
// `window_vals` — e.g. `predict_linear` needs the per-sample timestamps
// to compute x-axis offsets, not just the values.
//
// Generates the same Inner/Inner-middle layers as emitWindowedArray
// but skips the middle layer that derives `window_vals` /
// `counter_delta`; the outer SELECT can directly reference
// `window_pairs`.
//
// minWindowSize controls the PromQL "drop empty windows" semantics:
// when > 0, the outer SELECT adds `WHERE length(window_pairs) >= N`
// so series whose window holds fewer than N samples are dropped from
// the result (matches Prom's funcRate / funcIrate / funcPredictLinear,
// which return no sample for those windows). 0 disables the filter
// (used by LogQL log_rate, which emits 0 for empty windows).
//
// When r.OuterRange > 0, emission switches to the matrix path: each
// series emits one row per anchor (across [End-OuterRange, End] spaced
// by Step, end-inclusive) whose window holds enough samples, built via
// the sample-side fanout + regroup (see emitWindowedArrayPairsMatrix).
// The outer SELECT additionally projects the anchor timestamp as
// `anchor_ts`. The value-writer is invoked with the matrix anchor
// (`anchor_ts`) so anchor-relative expressions (deriv /
// predict_linear) compute per-anchor results rather than re-anchoring
// every row at r.End.
func (e *emitter) emitWindowedArrayPairs(r *chplan.RangeWindow, valueWriter Frag, minWindowSize int) error {
	// Anchor-free callers pass a verbatim Frag — the factory ignores
	// its anchor argument and returns it unchanged. The factory form
	// below threads the anchor into anchor-aware writers (deriv /
	// predict_linear) without duplicating the dispatch.
	return e.emitWindowedArrayPairsAnchored(r, func(_ Frag) Frag { return valueWriter }, minWindowSize)
}

// emitWindowedArrayPairsAnchored is the anchor-aware variant of
// emitWindowedArrayPairs. The valueWriter is built lazily from the
// current anchor Frag — `r.End` in instant mode, `anchor_ts` (from the
// arrayJoin fanout) in matrix mode — so emitters whose per-window value
// depends on the eval anchor (deriv, predict_linear) emit one row per
// anchor with the correct per-anchor anchor, not a single row pinned
// to r.End.
//
// Callers whose value expression doesn't reference the anchor (irate)
// route through emitWindowedArrayPairs and the factory returns the
// pre-built writer unchanged.
func (e *emitter) emitWindowedArrayPairsAnchored(r *chplan.RangeWindow, valueWriterFor func(anchor Frag) Frag, minWindowSize int) error {
	return e.emitWindowedArrayPairsAnchoredWithExtra(r, valueWriterFor, minWindowSize, "", nil)
}

func (e *emitter) emitWindowedArrayPairsAnchoredWithExtra(
	r *chplan.RangeWindow,
	valueWriterFor func(anchor Frag) Frag,
	minWindowSize int,
	extraColumn string,
	extraWriterFor func(anchor Frag) Frag,
) error {
	if r.TimestampColumn == "" {
		return fmt.Errorf("%w: RangeWindow.TimestampColumn unset", ErrUnsupported)
	}
	if r.ValueColumn == "" {
		return fmt.Errorf("%w: RangeWindow.ValueColumn unset", ErrUnsupported)
	}
	if r.OuterRange > 0 {
		if extraColumn != "" {
			return fmt.Errorf("%w: extra range-window projection %q requires an instant window", ErrUnsupported, extraColumn)
		}
		if r.Step <= 0 {
			return fmt.Errorf("%w: RangeWindow.OuterRange > 0 requires Step > 0", ErrUnsupported)
		}
		return e.emitWindowedArrayPairsMatrix(r, valueWriterFor, minWindowSize)
	}

	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	// Innermost SELECT — groupArray of (ts, value), sorted. When the Input
	// carries a TemporalityColumn, also read the series' single
	// AggregationTemporality via any() — a series has ONE temporality for
	// its lifetime (identified by chplan.RoleTemporality), so any()
	// over the window's rows is exact, not a lossy pick. Only irate's value
	// expression consults it on this path; every other pairs-shape caller
	// (deriv / predict_linear / timestamp / LogQL log_rate) leaves
	// TemporalityColumn empty and emits the unchanged column list.
	hasTemporality := windowTemporalityProjected(r)
	innermost := NewQuery()
	innermost.Select(groupFrags...)
	innermost.Select(RawAs(windowSamplePairsFrag(r, rangeWindowInputTimestampColumn(r), r.ValueColumn), "series_array"))
	if hasTemporality {
		innermost.Select(As(Call("any", Col(rangeWindowTemporalityColumn(r))), windowTemporalityAlias))
	}
	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innermost.From(innerSub)
	// GroupBy is a no-op on an empty slice, so no length guard is needed.
	innermost.GroupBy(groupFrags...)
	// Bound the innermost groupArray to the single eval window so CH prunes
	// granules instead of groupArray-ing the full per-series retention (the
	// arrayFilter below stays as the precise post-groupArray gate). The
	// bound is rendered byte-identically by instantWindowScanBoundsFrags;
	// pushInstantScanBound fail-closes if the IR scan-time bound
	// (RangeWindow.InstantScanBounded, established by
	// chplan.AttachInstantScanTimeBounds) was never set, so a future
	// windowed-array shape cannot silently regress to an unbounded scan.
	if err := pushInstantScanBound(innermost, r, end, rangeNS); err != nil {
		return err
	}

	// Inner SELECT — arrayFilter to the [end-range, end] window.
	innerSb := NewQuery().From(innermost.Frag())
	innerSb.Select(groupFrags...)
	if hasTemporality {
		innerSb.Select(Col(windowTemporalityAlias))
	}
	innerSb.Select(RawAs(windowFilterPairsFrag(end, rangeNS), "window_pairs"))

	// Outer SELECT — final value per series.
	outerSb := NewQuery().From(innerSb.Frag())
	outerSb.Select(groupFrags...)
	outerSb.Select(RawAs(valueWriterFor(end), r.ValueColumn))
	if extraColumn != "" {
		if extraWriterFor == nil {
			return fmt.Errorf("%w: extra range-window projection %q has no value writer", ErrUnsupported, extraColumn)
		}
		outerSb.Select(RawAs(extraWriterFor(end), extraColumn))
	}
	if minWindowSize > 0 {
		outerSb.Where(windowLenAtLeastFrag("window_pairs", minWindowSize))
	}

	return e.emitSelect(outerSb)
}

// emitWindowedArrayPairsMatrix is the OuterRange > 0 variant of
// emitWindowedArrayPairs: each series emits one row per anchor (across
// [End-OuterRange, End] spaced by Step, end-inclusive) whose window
// holds at least minWindowSize samples. Mirrors emitWindowedArrayMatrix
// — sample-side fanout + per-(series, anchor) regroup — but exposes
// `window_pairs` directly without the `window_vals` / `counter_delta`
// middle layer the values-only shape needs.
//
// SQL skeleton (with N = OuterRange/Step + 1):
//
//	SELECT series_key, anchor_ts, <valueFrag> AS value FROM (
//	  SELECT series_key, anchor_ts, arraySort(groupArray((TimeUnix, Value))) AS window_pairs
//	  FROM (
//	    SELECT series_key, TimeUnix, Value,
//	      arrayJoin(arrayMap(i -> <end> - toIntervalNanosecond(i * <step_ns>),
//	                range(<covered-anchor index bounds>))) AS anchor_ts
//	    FROM (<input>)
//	  ) GROUP BY series_key, anchor_ts
//	)
//
// See emitWindowedArrayMatrix for the memory-shape rationale (the
// previous full-grid fanout re-filtered the whole series array per
// anchor — O(anchors × window_samples) peak) and the empty-window
// contract (no group materialises for sample-less anchors; all matrix
// callers pass minWindowSize >= 2 here, so the emitted rows match the
// old shape exactly).
//
// The value-writer is built from the per-row anchor `anchor_ts` (not
// r.End) so anchor-relative shapes (deriv, predict_linear) render the
// correct per-anchor expression at every row.
func (e *emitter) emitWindowedArrayPairsMatrix(r *chplan.RangeWindow, valueWriterFor func(anchor Frag) Frag, minWindowSize int) error {
	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	stepNS := r.Step.Nanoseconds()
	// End-inclusive anchor count. Truncating division matches Prom.
	numAnchors := outerAnchorCount(r)
	end, numAnchors = stepAlignGrid(r, end, stepNS, numAnchors)
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innerSub, srcTs := fanoutTsSource(innerSub, rangeWindowInputTimestampColumn(r))

	hasTemporality := windowTemporalityProjected(r)

	// Sample-fanout SELECT — one row per (sample, covered anchor).
	fanout := NewQuery().From(innerSub)
	fanout.Select(groupFrags...)
	fanout.Select(Col(srcTs))
	fanout.Select(Col(r.ValueColumn))
	if hasTemporality {
		fanout.Select(Col(rangeWindowTemporalityColumn(r)))
	}
	fanout.Select(RawAs(
		sampleAnchorFanoutFrag(end, Col(srcTs), stepNS, rangeNS, numAnchors),
		RangeWindowAnchorAlias,
	))
	// Restrict the input scan to the offset-shifted
	// (Start - Offset - range, End - Offset] window the anchor grid
	// covers — same pushdown as emitWindowedArrayMatrix, against srcTs
	// (the timestamp column present in the fanout's FROM). See
	// maybePushInnerScanTimeBounds.
	maybePushInnerScanTimeBounds(fanout, r, srcTs, rangeNS)

	// Regroup SELECT — rebuild the per-(series, anchor) window array. The
	// per-series temporality read rides along exactly as it does on the
	// extrapolated matrix path (see emitWindowedArrayExtrapolatedMatrix).
	regroup := NewQuery().From(fanout.Frag())
	regroup.Select(groupFrags...)
	regroup.Select(Col(RangeWindowAnchorAlias))
	if hasTemporality {
		regroup.Select(As(Call("any", Col(rangeWindowTemporalityColumn(r))), windowTemporalityAlias))
	}
	regroup.Select(RawAs(windowSamplePairsFrag(r, srcTs, r.ValueColumn), "window_pairs"))
	regroupKeys := make([]Frag, 0, len(groupFrags)+1)
	regroupKeys = append(regroupKeys, groupFrags...)
	regroupKeys = append(regroupKeys, Col(RangeWindowAnchorAlias))
	regroup.GroupBy(regroupKeys...)

	// Outer SELECT — per-(series, anchor) row.
	outer := NewQuery().From(regroup.Frag())
	outer.Select(groupFrags...)
	outer.Select(Col(RangeWindowAnchorAlias))
	// See projectAnchorAsTimestampColumn for the rationale: surface
	// anchor_ts under the schema timestamp column so a wrapping
	// Aggregate's per-step GROUP BY (ColumnRef{TimestampColumn}) resolves.
	projectAnchorAsTimestampColumn(outer, r)
	outer.Select(RawAs(valueWriterFor(verbatim(RangeWindowAnchorAlias)), r.ValueColumn))
	if minWindowSize > 0 {
		outer.Where(windowLenAtLeastFrag("window_pairs", minWindowSize))
	}

	return e.emitSelect(outer)
}

// endExprFrag returns a Frag rendering `<grid end> [- toIntervalNanosecond(<offset>)]`
// — the newest anchor every windowed-array emitter walks its grid
// backward from ([rangeWindowGridEnd]), offset-shifted. Shared by every
// windowed-array emitter; centralises the Offset branch AND the
// Start-anchoring of the grid base, so no emitter can walk from the raw
// End on its own. `r.Offset != 0` so a negative offset (Prom's
// forward-shift form, `rate(metric[range] offset -5m)`) still emits the
// subtract — CH interval arithmetic renders `End - toIntervalNanosecond(-N)`
// as `End + N` so the window shifts forward into the future correctly.
func endExprFrag(r *chplan.RangeWindow) Frag {
	return offsetShiftedBaseFrag(timeOrNowFrag(rangeWindowGridEnd(r)), r.Offset)
}

// rangeWindowGridEnd returns the newest anchor of r's evaluation grid —
// the base every RangeWindow fan-out walks backward from (`<base> -
// i*Step`, see anchorBaseAtIdxFrag).
//
// On a query_range grid (Start and End set, StepAlign false) that base is
// the Start-anchored `Start + (numAnchors-1)*Step` of [startAnchoredGridEnd],
// NOT the raw End: the backward walk then lands on exactly the `Start,
// Start+Step, …` anchors Prometheus's and Loki's query_range grids name,
// even when `(End-Start)` is not a multiple of Step. Walking from the raw
// End instead shifts every reported anchor by `(End-Start) mod Step` and
// drops the request's own anchors — the same defect
// [emitter.emitRangeBucketFanout] and [emitRangeLWR] already guard
// against, applied here once for every RangeWindow shape.
//
// The raw End is kept in every case where it is the grid's true base:
//   - StepAlign (a PromQL subquery's inner epoch-aligned grid): the base is
//     snapped to a phase-0 multiple of Step by [stepAlignGrid], which
//     starts from End by contract.
//   - No Start (an instant evaluation, an `@`-pinned window rendered as an
//     instant shape, or the now64() fixture shape): a single anchor at End.
//   - Step <= 0: no grid to anchor.
//
// numAnchors is derived by [rangeWindowGridAnchorCount], the same count
// the emitters fan out with, so the base and the walk agree by
// construction.
func rangeWindowGridEnd(r *chplan.RangeWindow) time.Time {
	if r.StepAlign || r.Step <= 0 || r.Start.IsZero() || r.End.IsZero() {
		return r.End
	}
	numAnchors, err := rangeWindowGridAnchorCount(r)
	if err != nil {
		// Start > End: every emitter rejects the node with the same error
		// before rendering anything; the base is irrelevant.
		return r.End
	}
	return startAnchoredGridEnd(r.Start, r.End, r.Step.Nanoseconds(), numAnchors)
}

// gridAnchorFrag renders the OUTPUT timestamp for a matrix anchor. The internal
// `anchor_ts` column is offset-SHIFTED (anchor_ts = End - Offset - i*step)
// because window membership and the rate/deriv/extrapolation math key off the
// shifted window's right edge (endExprFrag). But PromQL's `offset` shifts only
// WHICH samples are read, never the timestamp the result is reported at: a
// range-mode `rate(m[r] offset o)` value belongs to the UNSHIFTED grid anchor
// t = anchor_ts + Offset. This mirrors RangeLWR's grid_base-vs-shift_base split
// (range_lwr.go) and cerberus's own PromQL oracle, which stamps output at the
// eval time and shifts only the lookup. Add Offset back (signed — a negative /
// forward offset subtracts) so the reported timestamp lands on the [Start, End]
// request grid; without it every shard of a sliced offset query re-shifts
// against its own sub-grid End and the anchors misalign at each seam (and an
// offset arm of a vector join never matches the unshifted arm). Offset == 0
// renders the bare column unchanged.
func gridAnchorFrag(r *chplan.RangeWindow) Frag {
	// Identity windows (a raw range vector `m[range]`, including a subquery's
	// inner selector) report each sample at its ACTUAL timestamp, so an offset
	// genuinely shifts those reported timestamps (Prometheus does the same) —
	// they must NOT be un-shifted. Only a reducing window (rate / increase /
	// *_over_time: one computed value per eval anchor) reports on the request
	// grid and needs the offset added back.
	if r.Offset == 0 || r.Identity {
		return verbatim(RangeWindowAnchorAlias)
	}
	return offsetUnshiftAnchorFrag(verbatim(RangeWindowAnchorAlias), r.Offset.Nanoseconds())
}

// offsetUnshiftAnchorFrag renders `(<anchor> + toIntervalNanosecond(offsetNS))`
// — adds a PromQL offset back onto a reducing matrix window's offset-shifted
// anchor so its result reports on the unshifted request grid (see
// gridAnchorFrag). Shared by the fan-out (gridAnchorFrag) and absent_over_time
// (absentGridAnchorFrag) emitters; the offset==0 / Identity short-circuit stays
// at each call site since it is site-specific.
func offsetUnshiftAnchorFrag(anchor Frag, offsetNS int64) Frag {
	return Paren(Add(anchor, Call("toIntervalNanosecond", InlineLit(offsetNS))))
}

// rangeWindowSchemaTimestampColumn is the canonical wire-projected name for
// a Sample's timestamp — the name every *_over_time / rate / deriv matrix
// emitter falls back to when its own RangeWindow carries no more specific
// TimestampColumn override (see projectAnchorAsTimestampColumn).
const rangeWindowSchemaTimestampColumn = chplan.DefaultSampleTimestampColumn

// projectAnchorAsTimestampColumn surfaces the matrix anchor under a named
// timestamp column, in addition to the bare `anchor_ts` every matrix-shape
// emitter already projects.
//
// Most matrix RangeWindow reducers set TimestampColumn to the real schema
// column ("TimeUnix" by default), so the emitted alias is what a wrapping
// Aggregate's per-step `GROUP BY (ColumnRef{TimestampColumn})` resolves
// against (see emitWindowedArrayExtrapolatedMatrix for the `bucket_ts`
// failure this prevents).
//
// But an outer *_over_time / rate / deriv reducer stacked over ANOTHER
// matrix RangeWindow — the PromQL subquery shape
// `avg_over_time(rate(m[1m])[5m:1m])` — has its own TimestampColumn set to
// RangeWindowAnchorAlias ("anchor_ts") itself: chplan's convention for "this
// level added no rename, consume the anchor as-is". Read literally, that
// makes the alias below a no-op (`anchor_ts AS anchor_ts`), which is why the
// naive `TimestampColumn != RangeWindowAnchorAlias` guard used to skip
// projecting ANY named timestamp column at all for this reducer family —
// the raw pre-`wrapWithSampleProjection` SQL carried `anchor_ts` but no
// `TimeUnix`, even though the anchor genuinely IS the row's output
// timestamp (production is unaffected: the HTTP handler's
// wrapWithSampleProjection renames anchor_ts to TimeUnix unconditionally on
// the way out). Falling back to rangeWindowSchemaTimestampColumn in that
// case keeps every matrix-shape emitter's raw SQL self-describing
// regardless of which reducer produced it — mirrors
// emitFusedMatrixSubquery's equivalent branch. See #2172.
func projectAnchorAsTimestampColumn(q *QueryBuilder, r *chplan.RangeWindow) {
	if alias := anchorTimestampAlias(r); alias != "" {
		q.Select(As(gridAnchorFrag(r), alias))
	}
}

// anchorTimestampAlias is the name [projectAnchorAsTimestampColumn]
// projects the anchor under, or "" when it projects none.
func anchorTimestampAlias(r *chplan.RangeWindow) string {
	switch r.TimestampColumn {
	case "":
		return ""
	case RangeWindowAnchorAlias:
		return rangeWindowSchemaTimestampColumn
	default:
		return r.TimestampColumn
	}
}

// windowPairsSLRFrag renders the per-row CH simple-linear-regression
// over a window of (timestamp, value) pairs:
//
//	arrayReduce('simpleLinearRegression',
//	            arrayMap(p -> toFloat64(dateDiff('nanosecond', <anchor>, tupleElement(p, 1))) / 1e9, window_pairs),
//	            arrayMap(p -> tupleElement(p, 2), window_pairs))
//
// The xs are the signed seconds from `anchor` to each pair's timestamp
// (tuple element 1), fractional part included — Prometheus's
// linearRegression x, `float64(sample.T-interceptTime) / 1e3`; the ys are
// the pair values (tuple element 2). `simpleLinearRegression` is a CH
// aggregate, so it's applied to the two parallel arrays via arrayReduce.
// The result is a Tuple(slope, intercept) — element 1 is the slope (k),
// element 2 the intercept (b) at `anchor`. Shared by predict_linear
// (intercept + slope*t) and deriv (slope).
func windowPairsSLRFrag(anchor Frag) Frag {
	xs := Call(
		"arrayMap",
		Lambda1("p", secondsBetweenFrag(anchor,
			Call("tupleElement", BareIdent("p"), InlineLit(int64(1))))),
		BareIdent("window_pairs"),
	)
	ys := Call(
		"arrayMap",
		Lambda1("p", Call("tupleElement", BareIdent("p"), InlineLit(int64(2)))),
		BareIdent("window_pairs"),
	)
	return Call("arrayReduce", InlineLit("simpleLinearRegression"), xs, ys)
}

// fanoutTsSource resolves the per-sample timestamp column the matrix
// fanout layers (the arrayJoin'd anchor expression + the regroup's
// groupArray pairs) must reference, returning the possibly-wrapped
// input Frag and the column name to use.
//
// The subtle case is a NESTED matrix shape — `irate(up[5m:1m])`,
// `max_over_time(irate(m[5m:1m])[10m:1m])` — where the input relation
// already exposes its per-sample timestamps under the fanout's own
// `anchor_ts` output alias (the inner matrix emits anchor_ts and the
// wrapping lowering sets TimestampColumn to it). Selecting the source
// column bare alongside `arrayJoin(...) AS anchor_ts` makes the name
// ambiguous one subquery up: CH resolves the regroup layer's
// `groupArray((anchor_ts, Value))` against the FANNED alias, so every
// pair in a window carries its group's anchor instead of the sample's
// own timestamp. Order-insensitive reducers (max/avg/…) survive that
// shadowing — pairwise ones don't (irate's `dateDiff(prev, last)`
// becomes 0 → NaN).
//
// The rename happens on an interposed `SELECT *, anchor_ts AS _src_ts`
// projection layer (NOT a lateral alias in the fanout SELECT itself —
// CH's analyzer rejects referencing a same-SELECT alias from inside
// the arrayJoin argument). The non-nested path returns the input
// untouched (byte-stable fixtures).
func fanoutTsSource(innerSub Frag, tsCol string) (Frag, string) {
	if tsCol != RangeWindowAnchorAlias {
		return innerSub, tsCol
	}
	return bindSampleTsAlias(innerSub, tsCol)
}

// sampleTsAlias is the name a per-sample timestamp is rebound to when the
// layer that must read it also projects something else under the column's
// own name. It is deliberately not a schema column and not the anchor alias,
// so nothing downstream can alias over it.
const sampleTsAlias = "_src_ts"

// bindSampleTsAlias interposes a `SELECT *, <tsCol> AS _src_ts` projection so
// the per-sample timestamp is reachable under a name no outer SELECT shadows,
// returning the wrapped input and that name.
//
// It is a separate projection layer rather than a lateral alias in the
// consuming SELECT because CH's analyzer rejects referencing a same-SELECT
// alias from inside an arrayJoin argument.
func bindSampleTsAlias(innerSub Frag, tsCol string) (Frag, string) {
	wrap := NewQuery().From(innerSub).Select(
		Star(),
		RawAs(Col(tsCol), sampleTsAlias),
	)
	return wrap.Frag(), sampleTsAlias
}

// regroupSampleTsSource rebinds the per-sample timestamp for the DIRECT
// MATRIX regroup layer when that layer's own aggregate reads it.
//
// The hazard is a ClickHouse name-resolution rule, not a cerberus one: the
// regroup SELECT projects the ANCHOR under r.TimestampColumn
// (projectAnchorAsTimestampColumn, so a wrapping Aggregate's per-step
// GROUP BY resolves), and a same-SELECT alias SHADOWS the FROM-side column
// of that name. An aggregate in that same SELECT naming r.TimestampColumn
// therefore reads the group's ANCHOR — one constant value per group —
// instead of each sample's own timestamp, silently and with no CH error.
//
// For count_over_time under chplan.RangeWindow.DistinctSampleRows that turned
// `uniqExact(TimeUnix, Value)` into `uniqExact(<anchor>, Value)`: distinct
// VALUES per window rather than distinct (timestamp, value) SAMPLES. A window
// holding a repeated value at two different timestamps — a flat or plateauing
// series, the ordinary case — counted short (cerberus issue #2935).
//
// The alias is the one [projectAnchorAsTimestampColumn] actually projects,
// not r.TimestampColumn: a window stacked over a subquery names its
// timestamp column `anchor_ts` and projects the anchor as the schema
// timestamp column, which is also the column its input carries each
// sample's timestamp in. Comparing against r.TimestampColumn there let
// `uniqExact(TimeUnix, Value)` read the anchor, so count_over_time over a
// subquery's steps counted distinct values instead of distinct steps.
//
// fanoutTsSource covers the adjacent NESTED-matrix case, where the INPUT
// already exposes its timestamps under the fanout's own `anchor_ts` output
// name. That predicate cannot cover this one: here the collision is created
// by the regroup's own projection, so it fires for the ordinary schema
// column name too and fanoutTsSource returns the input untouched.
//
// Only a timestamp-READING aggregate needs the rebind (min / max / present
// ignore the column entirely), so the extra projection layer — and the SQL
// churn it would cause — is confined to the shape that would otherwise be
// wrong.
func regroupSampleTsSource(
	innerSub Frag, tsCol string, r *chplan.RangeWindow, agg overTimeDirectAgg,
) (Frag, string) {
	if alias := anchorTimestampAlias(r); !agg.ReadsTimestamp || alias == "" || tsCol != alias {
		return innerSub, tsCol
	}
	return bindSampleTsAlias(innerSub, tsCol)
}

// timeOrNowFrag returns a Frag rendering an explicit DateTime64(9)
// literal for a non-zero time or `now64(9)` for the zero value.
func timeOrNowFrag(t time.Time) Frag {
	return func(b *Builder) {
		if t.IsZero() {
			b.Now64()
			return
		}
		b.DateTime64Lit(t)
	}
}

// formatFloat renders a float64 in a CH-friendly form (no `e`-notation
// unless the value needs it; trailing zeros stripped). Mirrors what
// strconv.FormatFloat(v, 'f', -1, 64) does.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// emitRangeWindowMetrics renders a RangeWindow wrapping a
// MetricsAggregate — the TraceQL `/api/metrics/query_range` shape.
// Each per-span row out of m.Inner is fanned across only the anchors
// whose window contains its timestamp (sample-side fanout, ≤
// range/step + 1 anchors per row — see sampleAnchorFanoutFrag; the
// previous shape fanned every row across the full N-anchor grid and
// re-filtered per (row, anchor)); the outer SELECT applies the
// Op-specific CH aggregate per (group-by, anchor) bucket.
//
// SQL skeleton, observed-only ops (N = (End-Start)/Step + 1 or
// OuterRange/Step + 1):
//
//	SELECT [<group cols>,] anchor_ts, <reducer> AS value
//	FROM (
//	  SELECT [<group cols>,] [<Attr> AS metric_arg,]
//	         arrayJoin(arrayMap(i -> <anchor_base> - toIntervalNanosecond(i * <step_ns>),
//	                   range(<covered-anchor index bounds>))) AS anchor_ts
//	  FROM (<Inner>)
//	)
//	GROUP BY [<group cols>,] anchor_ts
//
// Zero-fill ops (count_over_time / rate) add a lightweight generator
// arm via UNION ALL — one (group, anchor, in_window=0) row per
// (distinct group, grid anchor) — and reduce with
// `toFloat64(sum(in_window))` so anchors with no samples still emit 0
// (Tempo StepAggregator / CountOverTimeAggregator semantics). See
// metricsZeroFillGridArm / metricsSumWeightReducerFrag.
//
// The bucket is left-open / right-closed — `(anchor_ts - range, anchor_ts]`
// — matching Tempo upstream's `IntervalMapperQueryRange` semantics
// (`(start, start+step], (start+step, start+2*step], …`; see
// `pkg/traceql/engine_metrics.go`'s `IntervalMapperQueryRange.interval`).
// A sample at exactly `anchor_ts` belongs to *this* anchor (right edge
// included); a sample at exactly `anchor_ts - range` belongs to the
// *previous* anchor (left edge excluded) — the sample-side index bounds
// encode exactly this open/closed pairing (strict floor+1 lower bound,
// inclusive floor upper bound; see sampleAnchorFanoutFrag).
//
// `<reducer>` depends on m.Op:
//
//   - Rate: `toFloat64(sum(in_window)) / <range_seconds>`
//   - CountOverTime: `toFloat64(sum(in_window))`
//   - Sum/Min/Max/AvgOverTime: `sum/min/max/avg(metric_arg)`
//   - QuantileOverTime: routed to the bucket shape (see
//     emitRangeWindowMetricsQuantileBuckets).
//
// `<anchor_base>` is r.End (or now64(9) for the zero-time fixture).
// Range defaults to Step when r.Range is zero (matches Tempo's TraceQL
// metrics semantics: each bucket covers exactly its Step width).
func (e *emitter) emitRangeWindowMetrics(r *chplan.RangeWindow, m *chplan.MetricsAggregate) error {
	if r.TimestampColumn == "" {
		return fmt.Errorf("%w: RangeWindow.TimestampColumn unset (required output alias)", ErrUnsupported)
	}
	tsCol, ok := m.InputTimestampColumn()
	if !ok {
		return fmt.Errorf("%w: MetricsAggregate requires a unique named timestamp role on its nested input", ErrUnsupported)
	}
	if r.Step <= 0 {
		return fmt.Errorf("%w: RangeWindow wrapping MetricsAggregate requires Step > 0", ErrUnsupported)
	}
	// Fail closed if the inner is a spans scan with no request window: the
	// shared maybePushInnerScanTimeBounds below silently no-ops on a zero
	// window, which over otel_traces is a full-retention scan. Fires only for
	// the Tempo spans inner (PromQL's inner is a metrics table). This covers
	// both the regular and the quantile-bucket routes below.
	if err := requireInnerSpansScanBound(r, m.Inner, e.spansTable); err != nil {
		return err
	}
	// quantile_over_time takes the bucket-shape route: emit one row per
	// (group, anchor, bucket) with `count(1)` and let the Tempo handler
	// (internal/api/tempo/metrics_query_range.go) post-process via
	// pkg/traceql.Log2QuantileWithBucket so the wire matches Tempo's
	// HistogramAggregator. Native CH `quantile` / `quantiles` aggregates
	// would diverge from Tempo's power-of-two bucket-interpolation
	// algorithm; routing through the bucket shape keeps the upstream
	// algorithm authoritative.
	if m.Op == chplan.MetricsOpQuantileOverTime {
		return e.emitRangeWindowMetricsQuantileBuckets(r, m)
	}
	fn, params, args, err := metricsAggregateCH(m)
	if err != nil {
		return err
	}

	end := endExprFrag(r)
	stepNS := r.Step.Nanoseconds()
	// Range defaults to Step (per-bucket = per-step). When r.Range is
	// set explicitly (e.g. a future rate-over-Range(Step)), use it
	// verbatim.
	rangeDur := r.Range
	if rangeDur == 0 {
		rangeDur = r.Step
	}
	rangeNS := rangeDur.Nanoseconds()
	rangeSeconds := rangeDur.Seconds()

	// Anchor count: end-inclusive grid across [End-Span, End] spaced by
	// Step. When OuterRange > 0 use it (PromQL subquery semantics);
	// otherwise derive from [Start, End].
	numAnchors, err := rangeWindowGridAnchorCount(r)
	if err != nil {
		return err
	}

	inner, err := e.subqueryFrag(m.Inner)
	if err != nil {
		return err
	}

	// Sample-fanout SELECT: fan each Inner row across only the anchors
	// whose `(anchor_ts - range, anchor_ts]` window contains its
	// schema-owned timestamp (sample-side fanout — ≤ range/step + 1 anchors per row,
	// not the full N-anchor grid; see sampleAnchorFanoutFrag), projecting
	// group-by cols, [the metric operand as metric_arg,] and anchor_ts.
	// Group-by columns are aliased so the outer SELECT / GROUP BY can
	// reference them by a stable name regardless of whether the source
	// expression was a bare ColumnRef or a Map lookup. The fanout
	// predicate IS the window predicate, so no per-row `(anchor_ts -
	// range, anchor_ts]` re-check survives downstream.
	groupAliases := chplan.OuterGroupNames(m.GroupBy, m.GroupByAliases)
	tsIdent := func(b *Builder) { b.Ident(tsCol) }
	fanout := NewQuery().From(inner)
	for i, g := range m.GroupBy {
		expr := g
		alias := groupAliases[i]
		fanout.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
	}
	zeroFill := metricsOpZeroFillsEmptyBuckets(m.Op)
	if !zeroFill && m.Attr != nil {
		attr := m.Attr
		fanout.SelectAs(func(b *Builder) { _ = b.Expr(attr) }, "metric_arg")
	}
	fanout.SelectAs(
		sampleAnchorFanoutFrag(end, tsIdent, stepNS, rangeNS, numAnchors),
		RangeWindowAnchorAlias,
	)
	if zeroFill {
		// Sample rows carry weight 1; the zero-fill generator rows
		// (below) carry 0 so `sum(in_window)` counts only real samples.
		fanout.SelectAs(InlineLit(int64(1)), "in_window")
	}
	// Push (Start - range, End] onto the wrapping SELECT over m.Inner
	// for CH partition / granule pruning. Gated so subquery-internal
	// shapes (no Start/End grid) stay byte-stable. See
	// maybePushInnerScanTimeBounds.
	maybePushInnerScanTimeBounds(fanout, r, tsCol, rangeNS)

	// Zero-fill semantics live in the SQL for the two ops whose Tempo
	// aggregators emit 0 for empty buckets — count_over_time and rate.
	// With the sample-side fanout an anchor with no samples produces NO
	// row out of the GROUP BY, so the zero rows come from a lightweight
	// generator arm UNION ALL'd alongside the samples: one row per
	// (distinct group, grid anchor) with in_window = 0 — the full-grid
	// anchorFanoutFrag applied to a per-GROUP discovery subquery (O(groups
	// × N) tiny rows, no payload arrays). The reducer is
	// `toFloat64(sum(in_window))` [/ range_seconds for rate], so empty
	// anchors emit 0 and observed anchors emit the real sample count —
	// exactly the rows the previous full-grid countIf(<window pred>)
	// shape produced, at a fraction of the row blowup. The group set is
	// identical by construction: the discovery arm GROUPs the same
	// bounded Inner scan the sample arm reads, so a group appears in the
	// generator iff it had at least one Inner row — the same condition
	// that materialised its (group, anchor) grid in the old fanout.
	//
	// sum / avg / min / max over_time stay observed-only: Tempo
	// initialises their aggregators to NaN and skips empty buckets at
	// SeriesSet.ToProto, so the response shape includes only observed
	// (group, anchor) rows — which is exactly what the sample-side
	// GROUP BY emits with no generator arm.
	var source Frag
	if zeroFill {
		grid := e.metricsZeroFillGridArm(
			inner, r, m, tsCol, groupAliases, end, stepNS, rangeNS, numAnchors, nil,
		)
		source = Paren(UnionAll(fanout.Frag(), grid))
	} else {
		source = fanout.Frag()
	}

	// Outer SELECT: GROUP BY group cols + anchor_ts; apply the
	// per-bucket reducer.
	outerSb := NewQuery().From(source)

	// Group-by columns in the outer SELECT-list are referenced by the
	// stable inner-SELECT aliases (set above).
	for _, alias := range groupAliases {
		a := alias
		outerSb.Select(func(b *Builder) { b.Ident(a) })
	}
	outerSb.Select(Col(RangeWindowAnchorAlias))

	if zeroFill {
		outerSb.Select(As(metricsSumWeightReducerFrag(m.Op, rangeSeconds), m.ValueAlias))
	} else {
		reducer, err := metricsReducerFrag(m.Op, fn, params, args)
		if err != nil {
			return err
		}
		outerSb.Select(As(reducer, m.ValueAlias))
	}

	// GROUP BY group aliases + anchor_ts.
	groupFrags := make([]Frag, 0, len(groupAliases)+1)
	for _, alias := range groupAliases {
		a := alias
		groupFrags = append(groupFrags, func(b *Builder) { b.Ident(a) })
	}
	groupFrags = append(groupFrags, Col(RangeWindowAnchorAlias))
	outerSb.GroupBy(groupFrags...)

	return e.emitSelect(outerSb)
}

// zeroFillExtraCol is an extra (frag, alias) SELECT item the zero-fill
// generator arm projects ahead of anchor_ts so its SELECT-list aligns
// positionally with the sample arm's — CH UNION ALL unifies columns by
// position. Used by the quantile bucket path to pin a `0 AS metric_arg`
// placeholder against the sample arm's real operand column.
type zeroFillExtraCol struct {
	frag  Frag
	alias string
}

// metricsZeroFillGridArm builds the generator arm of the zero-fill
// UNION ALL: one row per (distinct group, grid anchor) carrying
// `0 AS in_window` (and, when extraCols is non-empty, the listed
// (frag, alias) pairs ahead of anchor_ts so the arm's SELECT-list
// aligns positionally with the sample arm's).
//
// Group discovery replays the same Inner subquery (and the same
// Start/End scan-bound pushdown) the sample arm reads, GROUPed by the
// group aliases so the arm emits exactly one row per group that has at
// least one Inner row in the bounded scan. With no group-by columns the
// discovery degenerates to `SELECT 1 FROM (<Inner>) LIMIT 1` — one row
// iff the scan is non-empty, zero rows otherwise — so a fully-empty
// input still produces an empty result (matching the old full-grid
// fanout, which had no rows to fan).
//
// The replay is a second read of the same rows, and naming Inner in a
// relational `WITH x AS (SELECT …)` CTE does not merge the two: ClickHouse
// inlines a relational CTE at each reference, so the CTE form dedupes the
// emitted TEXT and leaves the work untouched. Measured on chDB over a 2M-span
// OTel-shaped table, the two forms produce byte-identical plans — two
// ReadFromMergeTree steps, the same parts and granules — and time within noise
// of each other. Binding the discovered group SET as a scalar array instead
// does collapse the arm to one read, and measures no faster than either
// (#1525). The replay is a second pass over rows the sample arm has already
// warmed, and no CTE spelling of it removes that pass.
func (e *emitter) metricsZeroFillGridArm(
	inner Frag,
	r *chplan.RangeWindow,
	m *chplan.MetricsAggregate,
	tsCol string,
	groupAliases []string,
	end Frag,
	stepNS, rangeNS, numAnchors int64,
	extraCols []zeroFillExtraCol,
) Frag {
	var disc *QueryBuilder
	if len(groupAliases) > 0 {
		disc = NewQuery().From(inner)
		for i, g := range m.GroupBy {
			expr := g
			alias := groupAliases[i]
			disc.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
		}
		discKeys := make([]Frag, 0, len(groupAliases))
		for _, alias := range groupAliases {
			a := alias
			discKeys = append(discKeys, func(b *Builder) { b.Ident(a) })
		}
		disc.GroupBy(discKeys...)
		// Group discovery replays the sample arm's Start/End scan-bound
		// pushdown so it reads the same bounded window.
		maybePushInnerScanTimeBounds(disc, r, tsCol, rangeNS)
	} else {
		// No group-by: the zero grid needs exactly one driver row. Read it from
		// the synthetic 1-row `system.one` table so the probe carries NO spans
		// scan — the old `SELECT 1 FROM (<otel_traces>) LIMIT 1` planted a
		// windowless fact-table scan that prunes nothing (it has no Timestamp
		// predicate) purely to test non-emptiness. system.one is always exactly
		// one row, so the unlabelled zero grid is now emitted unconditionally.
		disc = NewQuery().Select(InlineLit(int64(1))).From(Qual("system", "one"))
	}

	grid := NewQuery().From(disc.Frag())
	for _, alias := range groupAliases {
		a := alias
		grid.Select(func(b *Builder) { b.Ident(a) })
	}
	for _, c := range extraCols {
		grid.SelectAs(c.frag, c.alias)
	}
	grid.SelectAs(anchorFanoutFrag(end, stepNS, numAnchors), RangeWindowAnchorAlias)
	grid.SelectAs(InlineLit(int64(0)), "in_window")
	return grid.Frag()
}

// metricsSumWeightReducerFrag returns the per-(group, anchor) reducer
// for the zero-fill matrix path: `toFloat64(sum(in_window))` for
// count_over_time, divided through the range duration in seconds for
// rate. Sample-arm rows carry in_window = 1 (and each already belongs
// to its anchor's window by fanout construction), generator-arm rows
// carry 0 — so the sum equals the old countIf(<window pred>) sample
// count per (group, anchor), with empty anchors pinned at 0 by the
// generator arm. The toFloat64 wrap keeps the Value column at the
// uniform Float64 wire type chclient.Sample.Value expects (see
// TestRangeWindowMetricsReducerIsFloat64).
func metricsSumWeightReducerFrag(op chplan.MetricsOp, rangeSeconds float64) Frag {
	sum := Call("toFloat64", Call("sum", BareIdent("in_window")))
	switch op {
	case chplan.MetricsOpRate:
		return Div(sum, InlineLit(rangeSeconds))
	default:
		return sum
	}
}

// metricsOpZeroFillsEmptyBuckets reports whether the given
// MetricsAggregate.Op surfaces 0-valued samples for empty buckets on
// Tempo's wire (rather than NaN-skipping them). The two upstream code
// paths that produce zeros are StepAggregator + CountOverTimeAggregator
// (for count_over_time and rate — the underlying counter aggregator
// starts at zero) and HistogramAggregator.Results (for
// quantile_over_time — explicitly sets ts.Values[i] = 0.0 when the
// bucket has no histogram entries). All other operators reach the wire
// via OverTimeAggregator's NaN-init path, so the cerberus emitter's
// observed-only emission (sample-side fanout, no generator arm)
// already matches Tempo's output and needs no fill.
//
// emitRangeWindowMetrics (count / rate) branches on this predicate to
// pick the UNION ALL zero-fill-generator + sum(in_window) shape vs the
// plain observed-only aggregate; emitRangeWindowMetricsQuantileBuckets
// uses the generator arm unconditionally because the
// quantile_over_time op is always on the zero-fill path.
func metricsOpZeroFillsEmptyBuckets(op chplan.MetricsOp) bool {
	switch op {
	case chplan.MetricsOpCountOverTime,
		chplan.MetricsOpRate,
		chplan.MetricsOpQuantileOverTime:
		return true
	}
	return false
}

// metricsOpCountsRowsRatherThanOperand reports whether the given
// MetricsAggregate.Op derives its value from the NUMBER of matching rows
// rather than from a per-row operand column. rate and count_over_time do
// (metricsAggregateCH maps both to `count(1)`); every other op reduces
// over MetricsAggregate.Attr and therefore needs that operand projected
// under the `metric_arg` alias first.
//
// This is deliberately NOT metricsOpZeroFillsEmptyBuckets: that predicate
// also carries quantile_over_time, which reads an operand and merely
// shares the zero-filling wire contract. The two sets answer different
// questions and only overlap.
//
// The exemplars emitter branches on this twice — once to decide whether
// to PROJECT `metric_arg` and once to decide whether to READ it — and
// those two decisions must agree or the emitted SQL references an
// unprojected column (see TestExemplarsRateAndCountIgnoreAttr). Naming
// the predicate once is what makes the agreement structural.
func metricsOpCountsRowsRatherThanOperand(op chplan.MetricsOp) bool {
	switch op {
	case chplan.MetricsOpRate, chplan.MetricsOpCountOverTime:
		return true
	}
	return false
}

// emitRangeWindowMetricsQuantileBuckets renders quantile_over_time in
// the matrix path as a `(group, anchor, bucket, count)` row stream. The
// Tempo handler (internal/api/tempo/metrics_query_range.go) groups those
// rows by (group, anchor) and calls upstream
// `pkg/traceql.Log2QuantileWithBucket(phi, buckets)` per phi to compute
// the per-anchor quantile value — mirroring Tempo's HistogramAggregator
// (engine_metrics.go) so the wire reading aligns with the reference
// engine's power-of-two bucket interpolation.
//
// SQL skeleton:
//
//	SELECT [<group cols>,] anchor_ts,
//	       pow(2, ceil(log2(toFloat64(metric_arg) [* 1e9]))) [/ 1e9] AS `__bucket`,
//	       toFloat64(count(1)) AS Value
//	FROM (
//	  SELECT [<group cols>,] <TimestampColumn> AS ts, <Attr> AS metric_arg,
//	         arrayJoin(arrayMap(i -> <anchor_base> - toIntervalNanosecond(i * <step_ns>), range(0, <N>))) AS anchor_ts
//	  FROM (<Inner>)
//	)
//	WHERE ts >  anchor_ts - toIntervalNanosecond(<range_ns>)
//	  AND ts <= anchor_ts
//	  AND <metric_arg-in-nanos>  >= 2     -- Tempo's bucketize* drops <2
//	GROUP BY [<group cols>,] anchor_ts, `__bucket`
//
// The `<metric_arg-in-nanos> >= 2` filter mirrors Tempo's
// bucketizeDuration / bucketizeAttribute "if d < 2 return nil" guard. For
// duration operands `metric_arg` is already `Duration / 1e9` (the
// cerberus-side seconds rebase), so the filter expands to
// `metric_arg * 1e9 >= 2` — i.e. raw `Duration >= 2` nanoseconds. For
// non-duration numeric operands the cerberus lowering passes the value
// unchanged, so the filter is `metric_arg >= 2`.
//
// The bucket alias is the wire-format-stable `__bucket` literal — same
// alias `MetricsHistogramOverTime` uses (`histogramBucketAlias` /
// `internalLabelBucket` in Tempo) so downstream readers can pick the
// bucket out of the row stream by a stable name.
func (e *emitter) emitRangeWindowMetricsQuantileBuckets(r *chplan.RangeWindow, m *chplan.MetricsAggregate) error {
	if m.Attr == nil {
		return fmt.Errorf("%w: quantile_over_time matrix path requires MetricsAggregate.Attr", ErrUnsupported)
	}
	if len(m.Quantiles) == 0 {
		return fmt.Errorf("%w: quantile_over_time matrix path requires at least one phi", ErrUnsupported)
	}
	if m.Inner == nil {
		return fmt.Errorf("%w: quantile_over_time matrix path requires MetricsAggregate.Inner", ErrUnsupported)
	}
	tsCol, ok := m.InputTimestampColumn()
	if !ok {
		return fmt.Errorf("%w: MetricsAggregate requires a unique named timestamp role on its nested input", ErrUnsupported)
	}
	// Fail closed on a zero-window spans inner (see emitRangeWindowMetrics).
	// Redundant when reached via emitRangeWindowMetrics, but keeps this entry
	// point safe if ever called directly.
	if err := requireInnerSpansScanBound(r, m.Inner, e.spansTable); err != nil {
		return err
	}

	end := endExprFrag(r)
	stepNS := r.Step.Nanoseconds()
	rangeDur := r.Range
	if rangeDur == 0 {
		rangeDur = r.Step
	}
	rangeNS := rangeDur.Nanoseconds()

	numAnchors, err := rangeWindowGridAnchorCount(r)
	if err != nil {
		return err
	}

	inner, err := e.subqueryFrag(m.Inner)
	if err != nil {
		return err
	}

	groupAliases := chplan.OuterGroupNames(m.GroupBy, m.GroupByAliases)
	tsIdent := func(b *Builder) { b.Ident(tsCol) }

	// Sample arm — sample-side fanout (≤ range/step + 1 anchors per
	// row; see sampleAnchorFanoutFrag), so every fanned row already
	// belongs to its anchor's `(anchor_ts - range, anchor_ts]` window.
	fanout := NewQuery().From(inner)
	for i, g := range m.GroupBy {
		expr := g
		alias := groupAliases[i]
		fanout.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
	}
	attr := m.Attr
	fanout.SelectAs(func(b *Builder) { _ = b.Expr(attr) }, "metric_arg")
	fanout.SelectAs(
		sampleAnchorFanoutFrag(end, tsIdent, stepNS, rangeNS, numAnchors),
		RangeWindowAnchorAlias,
	)
	fanout.SelectAs(InlineLit(int64(1)), "in_window")
	// Same Start/End pushdown as emitRangeWindowMetrics — see
	// maybePushInnerScanTimeBounds.
	maybePushInnerScanTimeBounds(fanout, r, tsCol, rangeNS)

	// Generator arm — quantile_over_time is always on Tempo's zero-fill
	// path (HistogramAggregator.Results sets ts.Values[i] = 0.0 for
	// anchors with no histogram entries), so every observed group needs
	// one (group, anchor, __bucket=0) row per grid anchor even when no
	// sample lands in the window. The lightweight per-GROUP grid arm
	// pins those rows with in_window = 0 and a 0 metric_arg placeholder
	// (which can never satisfy the `>= 2` bucketize guard); see
	// metricsZeroFillGridArm.
	grid := e.metricsZeroFillGridArm(
		inner, r, m, tsCol, groupAliases, end, stepNS, rangeNS, numAnchors,
		[]zeroFillExtraCol{{frag: InlineLit(int64(0)), alias: "metric_arg"}},
	)

	outerSb := NewQuery().From(Paren(UnionAll(fanout.Frag(), grid)))
	for _, alias := range groupAliases {
		a := alias
		outerSb.Select(func(b *Builder) { b.Ident(a) })
	}
	outerSb.Select(Col(RangeWindowAnchorAlias))
	// Bucket projection is conditional on the sample-arm marker + the
	// raw-value >= 2 guard: rows that don't satisfy both fall into a
	// phantom 0-bucket group (matching no real bucket because the
	// minimum power-of-two bucket is >= 2 after the `metric_arg >= 2`
	// guard). The conditional projection — rather than a WHERE-clause
	// filter — guarantees one (group, anchor, __bucket=0) row per
	// (group, grid anchor) tuple even when zero samples land in
	// the window, so the handler's post-processor sees the empty
	// (group, anchor) and Log2QuantileWithBucket returns 0 there
	// (matching Tempo HistogramAggregator.Results's
	// `ts.Values[i] = 0.0` for empty buckets).
	outerSb.SelectAs(quantileBucketIfFrag(m.IsDuration), metricsQuantileBucketAlias)
	// Value is countIf over the same conjunction so phantom rows count
	// 0 and real-bucket rows count their observed sample count.
	outerSb.Select(As(quantileCountIfFrag(m.IsDuration), m.ValueAlias))

	// GROUP BY group aliases + anchor_ts + bucket.
	groupFrags := make([]Frag, 0, len(groupAliases)+2)
	for _, alias := range groupAliases {
		a := alias
		groupFrags = append(groupFrags, func(b *Builder) { b.Ident(a) })
	}
	groupFrags = append(groupFrags, Col(RangeWindowAnchorAlias), Col(metricsQuantileBucketAlias))
	outerSb.GroupBy(groupFrags...)

	return e.emitSelect(outerSb)
}

// quantileBucketIfFrag renders the conditional `__bucket` projection
// for the zero-fill quantile path: real-bucket value when the row came
// from the sample arm (in_window = 1; every sample-arm row already
// sits in its anchor's window by sample-side fanout construction) AND
// the raw metric_arg meets Tempo's bucketize* `>= 2` guard, else 0
// (the phantom sentinel — distinct from every real bucket because the
// minimum power-of-two bucket-edge is 2 nanoseconds, which renders as
// 2 for the non-duration branch and 2e-9 for the seconds-rebased
// duration branch).
//
// Pairs with quantileCountIfFrag so the per-(group, anchor) GROUP BY
// emits at least one row (the phantom 0-bucket / 0-count row) per
// (group, grid anchor) tuple — SQL-side zero-fill matching Tempo's
// HistogramAggregator.Results emission of `ts.Values[i] = 0.0` for
// anchors with no histogram entries. The generator arm
// (metricsZeroFillGridArm) guarantees the phantom row exists for every
// grid anchor; in the pre-sample-side shape that came from fanning
// every row across the full anchor grid instead.
func quantileBucketIfFrag(isDuration bool) Frag {
	bucket := quantileBucketFrag(isDuration)
	return Call("if", quantileSamplePredicateFrag(isDuration), bucket, InlineLit(int64(0)))
}

// quantileCountIfFrag renders the conditional `Value` projection for
// the zero-fill quantile path: `toFloat64(countIf(in_window = 1 AND
// <metric_arg >= 2>))`. Phantom rows (which fall in the
// __bucket=0 group via quantileBucketIfFrag) count 0; real-bucket rows
// count their observed sample count. See quantileBucketIfFrag for the
// per-(group, anchor) zero-fill rationale.
func quantileCountIfFrag(isDuration bool) Frag {
	return Call("toFloat64", Call("countIf", quantileSamplePredicateFrag(isDuration)))
}

// quantileSamplePredicateFrag renders the conjunction shared by the
// quantile zero-fill `if(...)` / `countIf(...)` calls:
//
//	in_window = 1 AND <metric_arg-min-pred>
//
// `in_window = 1` marks sample-arm rows — each already inside its
// anchor's `(anchor_ts - range, anchor_ts]` window by sample-side
// fanout construction, so the explicit window re-check the legacy
// full-grid shape needed here collapses to the arm marker. The
// `metric_arg >= 2` clause is Tempo's bucketize* guard
// (pkg/traceql/ast_metrics.go, bucketizeDuration / bucketizeAttribute);
// for duration operands metric_arg carries seconds (the cerberus-side
// `Duration / 1e9` rebase), so the guard re-scales to raw nanoseconds.
func quantileSamplePredicateFrag(isDuration bool) Frag {
	inWindow := Eq(BareIdent("in_window"), InlineLit(int64(1)))
	if isDuration {
		return And(inWindow,
			Gte(Mul(BareIdent("metric_arg"), InlineLit(chplan.NanoToSecondDivisor)), InlineLit(int64(2))))
	}
	return And(inWindow, Gte(BareIdent("metric_arg"), InlineLit(int64(2))))
}

// metricsQuantileBucketAlias is the SELECT-list alias the matrix-path
// quantile_over_time emitter assigns to its per-row bucket column.
// Mirrors Tempo's internal `__bucket` label name (engine_metrics.go,
// `internalLabelBucket`) so the Tempo handler's
// `postProcessQuantileBuckets` can pick the bucket value out of the
// row stream by a stable name. The Tempo handler holds its own
// matching constant (`tempoQuantileBucketLabel` in
// internal/api/tempo/metrics_query_range.go); both must agree on the
// literal "__bucket".
const metricsQuantileBucketAlias = chplan.MetricsBucketColumn

// quantileBucketFrag renders the per-row bucket key. Mirrors Tempo's
// `Log2Bucketize(v) [/ time.Second]` (pkg/traceql/engine_metrics.go).
//
//   - duration operands: cerberus's lowering already projects
//     `metric_arg = Duration / 1e9`. To recover the raw nanosecond value
//     for the `Log2Bucketize(d) = 2^ceil(log2(d))` formula, multiply by
//     1e9 inside the log2; divide the resulting power-of-two back by 1e9
//     to keep the bucket label in fractional seconds, matching
//     bucketizeDuration's wire shape.
//   - non-duration operands: `metric_arg` carries the raw numeric value;
//     emit `pow(2, ceil(log2(toFloat64(metric_arg))))` verbatim.
//
// The 1e9 divisor renders as the literal `1000000000` so the emitted
// SQL has no bound argument for the unit-conversion constant (it's
// query-shape, not user data) — same idiom used by
// `histogramBucketFrag` in internal/chsql/histogram_over_time.go.
func quantileBucketFrag(isDuration bool) Frag {
	metricArg := Call("toFloat64", BareIdent("metric_arg"))
	if isDuration {
		// log2 over the raw nanosecond value (metric_arg rebased back up by
		// 1e9), bucket divided back to fractional seconds.
		bucket := Call("pow", InlineLit(int64(2)),
			Call("ceil", Call("log2", Mul(metricArg, InlineLit(chplan.NanoToSecondDivisor)))))
		return Div(bucket, InlineLit(chplan.NanoToSecondDivisor))
	}
	return Call("pow", InlineLit(int64(2)), Call("ceil", Call("log2", metricArg)))
}

// anchorFanoutFrag returns a Frag rendering
// `arrayJoin(arrayMap(i -> <end> - toIntervalNanosecond(i * <stepNS>), range(0, <N>)))`.
// The FULL-GRID fanout: every input row fans across all N anchors.
//
// Since the sample-side fanout landed (see sampleAnchorFanoutFrag) this
// shape survives only as the lightweight zero-fill generator: the
// zero-fill matrix emitters (count_over_time / rate /
// quantile_over_time on the Tempo metrics path) UNION a per-GROUP grid
// of (group, anchor, in_window=0) rows produced by this Frag so
// anchors with no contributing samples still emit a zero row. The
// generator's input is one row per distinct group (not one row per
// sample), so the fanout is O(groups × N) tiny rows — never the
// O(rows × N) blowup the sample-side fanout replaced.
//
// end is rendered via the Frag callback (the CH expression for the
// eval-grid anchor base — typically a DateTime64 literal or
// `now64(9)`); stepNS and N are inline integer literals.
func anchorFanoutFrag(end Frag, stepNS, numAnchors int64) Frag {
	return Call(
		"arrayJoin",
		Call(
			"arrayMap",
			Lambda1("i", anchorBaseAtIdxFrag(newAnchorGrid(stepNS, 0, numAnchors), end)),
			Call("range", InlineLit(int64(0)), InlineLit(numAnchors)),
		),
	)
}

// anchorAtIdxFrag renders the idx-th grid anchor walking back from the
// eval-grid base end, `<end> - toIntervalNanosecond(<idx> * <step>)` in
// g's arithmetic ([anchorGrid.back]), for an arbitrary idx Frag.
// anchorBaseAtIdxFrag is the common case (idx is the enclosing Lambda1
// param); deltaPrefixAggregateRawAnchorArrayFrag calls this directly with
// a computed index.
func anchorAtIdxFrag(g anchorGrid, end, idx Frag) Frag {
	return g.back(end, idx)
}

// anchorBaseAtIdxFrag renders the arrayMap body shared by every anchor
// fan-out: the i-th grid anchor walking back from the eval-grid base. `i`
// is the enclosing Lambda1 param (BareIdent("i")).
func anchorBaseAtIdxFrag(g anchorGrid, end Frag) Frag {
	return anchorAtIdxFrag(g, end, BareIdent("i"))
}

// sampleAnchorFanoutFrag returns a Frag rendering the SAMPLE-SIDE
// anchor fanout — the bounded replacement for pairing the full-grid
// anchorFanoutFrag with a per-(row, anchor) window re-check:
//
//	arrayJoin(arrayMap(i -> <end> - toIntervalNanosecond(i * <stepNS>),
//	          range(greatest(0, <floorDiv(dist - rangeNS, stepNS) + 1>),
//	                least(<N>, <floorDiv(dist, stepNS) + 1>))))
//
// where `dist = dateDiff('nanosecond', <ts>, <end>)` is the row's
// distance behind the newest anchor. A sample at timestamp ts belongs
// to exactly the anchors a_i = end - i*step whose left-open /
// right-closed window `(a_i - range, a_i]` contains ts:
//
//	ts <= a_i          ⇔  i*step <= dist          ⇔  i <= floor(dist / step)
//	ts >  a_i - range  ⇔  i*step >  dist - range  ⇔  i >= floor((dist - range) / step) + 1
//
// — at most range/step + 1 indices per row (e.g. rate[5m] at step=15s
// fans each sample to ≤ 21 anchors), versus the previous full-grid
// shape where every row was re-checked against ALL N anchors (5,760
// for a 24h window at 15s). The window predicate is exact by
// construction, so downstream layers need no `(anchor_ts - range,
// anchor_ts]` re-filter: every fanned row already belongs to its
// anchor's window.
//
// Rows that cover no anchor on the [0, N) grid produce an empty index
// array; `arrayJoin([])` drops the row (verified against CH 24.8:
// `range(lo, hi)` returns `[]` whenever `hi <= lo`, including negative
// Int64 bounds). The greatest/least clamps map both raw bounds through
// the same monotone clamp into [0, N], so `lo <= hi` is preserved and
// out-of-grid rows degenerate to the empty range.
//
// CH's intDiv truncates toward zero (intDiv(-1, 3) = 0), not toward
// negative infinity, so the floor division is spelled
// `intDiv(x, step) - (modulo(x, step) < 0)` — CH's modulo carries the
// dividend's sign, making the correction term exactly the "truncation
// rounded the wrong way" indicator. See writeAnchorGridFloorIdx.
func sampleAnchorFanoutFrag(end, ts Frag, stepNS, rangeNS, numAnchors int64) Frag {
	return Call("arrayJoin", sampleAnchorFanoutArrayFrag(end, ts, stepNS, rangeNS, numAnchors))
}

func sampleAnchorFanoutArrayFrag(end, ts Frag, stepNS, rangeNS, numAnchors int64) Frag {
	g := newAnchorGrid(stepNS, rangeNS, numAnchors)
	dist := g.dist(ts, end)
	return Call(
		"arrayMap",
		Lambda1("i", anchorBaseAtIdxFrag(g, end)),
		Call(
			"range",
			Call("greatest", InlineLit(int64(0)), g.floorIdx(dist, -g.units(rangeNS))),
			Call("least", InlineLit(numAnchors), g.floorIdx(dist, 0)),
		),
	)
}

// prefixAnchorIndexFrag renders the clamped index of the FIRST anchor
// (ascending anchor_ts order) whose window left edge (rangeStart) is at or
// after ts — the shared "assign this contribution to its first-eligible
// anchor" index shared by every DELTA-prefix fan-out array:
// deltaPrefixAnchorArrayFrag's raw-sample assignment,
// deltaPrefixAggregateRawAnchorArrayFrag's day-scoped sibling (cerberus
// issue #2389's matrix exact mechanism), and
// deltaPrefixAggregateBucketAnchorArrayFrag's aggregate day-bucket
// assignment. Observations before the earliest left edge clamp into its
// bucket (the `greatest(0, …)` term); observations past the newest anchor
// clamp into numAnchors-1 too, which is why every caller ALSO gates its own
// prefixArrayFrag condition on `ts <= rangeStart(end, rangeNS)` — the clamp
// alone would otherwise assign a too-recent ts to the newest anchor's
// bucket regardless of whether it actually precedes that anchor's window.
func prefixAnchorIndexFrag(g anchorGrid, end, ts Frag, rangeNS, numAnchors int64) Frag {
	dist := g.dist(ts, end)
	return Call(
		"least",
		InlineLit(numAnchors-1),
		Call(
			"greatest",
			InlineLit(int64(0)),
			Sub(g.floorIdx(dist, -g.units(rangeNS)), InlineLit(int64(1))),
		),
	)
}

// prefixArrayFrag renders the 0-or-1-element anchor array every
// DELTA-prefix fan-out arrayJoins: `[anchorAtIdx(prefixIndex)]` when
// condition holds, `[]` otherwise. Shared by deltaPrefixAnchorArrayFrag,
// deltaPrefixAggregateRawAnchorArrayFrag, and
// deltaPrefixAggregateBucketAnchorArrayFrag — each supplies its own
// prefixIndex (via prefixAnchorIndexFrag) and eligibility condition.
func prefixArrayFrag(g anchorGrid, end, prefixIndex, condition Frag) Frag {
	return Call(
		"arrayMap",
		Lambda1("i", anchorBaseAtIdxFrag(g, end)),
		Call(
			"range",
			prefixIndex,
			Add(prefixIndex, If(condition, InlineLit(int64(1)), InlineLit(int64(0)))),
		),
	)
}

// deltaPrefixAnchorArrayFrag emits at most one DELTA prefix-bucket anchor.
// Prefix buckets are keyed by the first anchor whose left edge is at or after
// the sample timestamp; summing buckets in ascending anchor order reconstructs
// the level immediately before every window. Observations before the earliest
// left edge clamp into its bucket.
func deltaPrefixAnchorArrayFrag(
	end, ts, temporality Frag,
	stepNS, rangeNS, numAnchors int64,
) Frag {
	g := newAnchorGrid(stepNS, rangeNS, numAnchors)
	prefixIndex := prefixAnchorIndexFrag(g, end, ts, rangeNS, numAnchors)
	prefixCondition := And(
		Eq(temporality, InlineLit(schema.AggregationTemporalityDelta)),
		Lte(ts, rangeStartFrag(end, rangeNS)),
	)
	return prefixArrayFrag(g, end, prefixIndex, prefixCondition)
}

// deltaPrefixAggregateRawAnchorArrayFrag is deltaPrefixAnchorArrayFrag's
// day-scoped sibling for the exact DELTA-prefix aggregate mechanism's
// matrix path (cerberus issue #2389). It assigns a raw sample to its
// prefix-owning anchor via the SAME first-anchor-at-or-after index
// (prefixAnchorIndexFrag), but ADDITIONALLY requires the assigned anchor's
// OWN day (toStartOfDay(rangeStart(anchor))) to equal the sample's own day
// (toStartOfDay(ts)), both reckoned in the sum table's timestamp timezone
// (SumDayStart) as the aggregate table's buckets are.
//
// A sample whose first eligible anchor falls on a LATER day is dropped
// entirely (empty array) rather than assigned there: that later day's
// aggregate-table bucket, once backfilled, already carries this sample's
// full contribution via deltaMatrixLevelSourceAggregate's aggregate
// stream, so counting it again here would double the reconstructed level.
// This is the correctness-load-bearing guard the matrix exact mechanism
// depends on — see deltaMatrixLevelSourceAggregate's doc for the full
// two-stream accounting it composes with.
//
// Unlike deltaPrefixAggregateBucketAnchorArrayFrag's aggregate-table
// sibling — which genuinely needs no temporality filter, because
// r.DeltaPrefixAggregateInput is DELTA-only by construction (see
// schema.Metrics.DeltaPrefixTable's doc) — this function reads ts off the
// RAW r.Input fanout, a table that mixes DELTA and CUMULATIVE rows. It
// therefore keeps the SAME `Eq(temporality, DELTA)` gate
// deltaPrefixAnchorArrayFrag applies: without it, every CUMULATIVE sample
// also produces a prefix-array entry that arrayJoin fans into an extra,
// wholly unused row (deltaFirstValFrag only ever consumes the
// reconstructed level for a genuinely DELTA series) — inflating the
// #2429 fanout row budget and regroup cardinality for no correctness
// benefit on any mixed-temporality table.
func deltaPrefixAggregateRawAnchorArrayFrag(end, ts, temporality Frag, stepNS, rangeNS, numAnchors int64) Frag {
	g := newAnchorGrid(stepNS, rangeNS, numAnchors)
	prefixIndex := prefixAnchorIndexFrag(g, end, ts, rangeNS, numAnchors)
	assignedAnchor := anchorAtIdxFrag(g, end, prefixIndex)
	sameDay := Eq(SumDayStart(ts), SumDayStart(rangeStartFrag(assignedAnchor, rangeNS)))
	condition := And(
		Eq(temporality, InlineLit(schema.AggregationTemporalityDelta)),
		sameDay,
		Lte(ts, rangeStartFrag(end, rangeNS)),
	)
	return prefixArrayFrag(g, end, prefixIndex, condition)
}

// deltaPrefixAggregateBucketAnchorArrayFrag emits at most one anchor per
// r.DeltaPrefixAggregateInput day-bucket row: the FIRST anchor (ascending
// anchor_ts) whose OWN day is strictly after the bucket's day — the anchor
// at which this whole day's PartialSum first becomes eligible for the
// `BucketStart < day(rangeStart)` aggregate term, matching
// deltaPrefixAggregateSource's instant-path bound exactly. Unlike the raw
// sample case, a bucket row's own timestamp (bucketStart) IS a whole day
// boundary already, so assigning it via "first anchor whose rangeStart is
// at or after bucketStart + 1 day" carries none of
// deltaPrefixAggregateRawAnchorArrayFrag's cross-day misattribution risk —
// no additional day-match gate is needed.
func deltaPrefixAggregateBucketAnchorArrayFrag(end, bucketStart Frag, stepNS, rangeNS, numAnchors int64) Frag {
	ts := Add(bucketStart, Call("toIntervalDay", InlineLit(int64(1))))
	g := newAnchorGrid(stepNS, rangeNS, numAnchors)
	prefixIndex := prefixAnchorIndexFrag(g, end, ts, rangeNS, numAnchors)
	condition := Lte(ts, rangeStartFrag(end, rangeNS))
	return prefixArrayFrag(g, end, prefixIndex, condition)
}

// stepAlignGrid centralises the StepAlign branch shared by the three
// matrix emitters (emitWindowedArrayPairsMatrix / emitWindowedArrayMatrix
// / emitWindowedArrayExtrapolatedMatrix) and the fused instant-subquery
// emitter. When r.StepAlign is set, it snaps the anchor-grid base to a
// phase-0 epoch multiple of stepNS (see epochAlignedEndFrag) and tightens
// the anchor count to the exact grid PromQL evaluates (see
// stepAlignedAnchorCount).
//
// When StepAlign is false the inputs pass through unchanged (byte-stable
// goldens for the outer query_range grid and the Tempo metrics path).
func stepAlignGrid(r *chplan.RangeWindow, end Frag, stepNS, numAnchors int64) (Frag, int64) {
	steps, rem := r.OuterSteps()
	return stepAlignGridFor(r.StepAlign, end, r.End, r.Offset, steps, rem, stepNS, numAnchors)
}

// stepAlignGridFor is [stepAlignGrid] generalized to raw values rather than
// a *chplan.RangeWindow, so [emitRangeBucketFanout]'s own OuterRange mode
// (cerberus issue #2726) can share the identical epoch-alignment arithmetic
// instead of re-deriving it — chplan.RangeBucketFanout carries the same
// (End, Offset, OuterRange, StepAlign) quartet RangeWindow does, just on a
// different Go type this package cannot switch stepAlignGrid's own
// parameter on without duplicating its body. steps and rem are the whole
// steps in the outer range and the remainder (OuterSteps on either type).
func stepAlignGridFor(stepAlign bool, end Frag, endTime time.Time, offset time.Duration, steps int64, rem time.Duration, stepNS, numAnchors int64) (Frag, int64) {
	if !stepAlign {
		return end, numAnchors
	}
	return epochAlignedEndFrag(end, stepNS), stepAlignedAnchorCountFor(endTime, offset, steps, rem, stepNS, numAnchors)
}

// stepAlignedAnchorCountFor returns how many phase-0 anchors an
// epoch-aligned subquery grid actually holds — generalized to raw (end,
// offset, outerRange) values, rather than a *chplan.RangeWindow, so
// [emitRangeBucketFanout]'s own OuterRange mode (cerberus issue #2726) can
// share the identical arithmetic; see [stepAlignGridFor]'s doc for why.
//
// The caller derives its count from the end-INCLUSIVE formula
// `OuterRange/step + 1`, which is right for a grid anchored ON `End`.
// A StepAlign grid is anchored on the snapped base `E' = E − δ` instead,
// where `E = End − Offset` and `δ = E mod step`, and PromQL's subquery
// window is left-OPEN: anchor `E' − i·step` belongs to the window iff
// `E' − i·step > E − OuterRange`, i.e. `i·step < OuterRange − δ`. So the
// grid holds exactly `ceil((OuterRange − δ)/step)` anchors. With
// `OuterRange = steps·step + rem` and both rem and δ in [0, step), that is
// `steps + [rem > δ]`, which needs no span wider than a step: OuterRange
// itself may exceed what a time.Duration holds. That count is one fewer
// than the inclusive formula whenever `δ` swallows the remainder, and
// notably one fewer on every exactly-aligned grid (δ = 0, OuterRange a
// multiple of step), which is the common `m[1m:10s]` shape. Emitting the
// extra anchor materialises the window's excluded left endpoint as a real
// data point (reference Prometheus's evalSubquery advances startTimestamp
// by one interval for exactly this reason).
//
// A zero End means the grid base is `now64(9)`, resolved at execution
// time, so δ is unknowable at emit time: fall back to the caller's
// inclusive count, which is a superset and preserves those goldens.
func stepAlignedAnchorCountFor(end time.Time, offset time.Duration, steps int64, rem time.Duration, stepNS, inclusive int64) int64 {
	if end.IsZero() || steps < 0 || (steps == 0 && rem == 0) || stepNS <= 0 {
		return inclusive
	}
	base := end.Add(-offset).UnixNano()
	delta := ((base % stepNS) + stepNS) % stepNS
	if steps == 0 && rem.Nanoseconds() <= delta {
		// Sub-step window: the grid holds NO anchor, and the result is
		// the empty matrix.
		//
		// Reference does not clamp — the claim this comment used to make
		// is false and is the same one internal/promql's subquery grid
		// carried (cerberus issue #3183). promql/engine.go's evalSubquery
		// leaves `newEv.endTimestamp` unsnapped and sets
		// `newEv.startTimestamp` to the snapped base bumped by one
		// interval, so a window narrower than one step leaves
		// start > end, and `if ev.endTimestamp < ev.startTimestamp
		// { return Matrix{}, nil }` returns an EMPTY matrix. `up[1s:1m]`
		// at an off-grid instant is one sample here and none there.
		//
		// Zero flows straight through: anchorFanoutFrag fans over
		// `range(0, numAnchors)`, and `range(0, 0)` is the empty array,
		// so the arrayJoin produces no rows.
		return 0
	}
	if rem.Nanoseconds() > delta {
		return steps + 1
	}
	return steps
}

// epochAlignedEndFrag snaps the anchor-grid base `end` down to the nearest
// absolute-epoch multiple of stepNS (phase 0), spelled
//
//	fromUnixTimestamp64Nano(intDiv(toUnixTimestamp64Nano(<end>), <stepNS>) * <stepNS>)
//
// PromQL evaluates a subquery's inner samples at timestamps that are exact
// epoch-multiples of the subquery step (`interval * ((endTs - offset) /
// interval)` in reference engine.go's evalSubquery), independent of any
// offset or the outer request grid. The anchor grid walks back from this
// snapped base by i*stepNS, so every fanned anchor lands on phase 0.
//
// `end` here is the post-offset base (endExprFrag already subtracted the
// offset). CH's intDiv truncates toward zero; epoch-nanos are positive so
// the truncation is a floor — the snapped base is the largest phase-0
// timestamp <= end. Snapping by a multiple of step preserves phase 0
// regardless of offset, so this one wrap handles literal End, now64(9),
// and the offset-shifted form uniformly.
func epochAlignedEndFrag(end Frag, stepNS int64) Frag {
	step := InlineLit(stepNS)
	// fromUnixTimestamp64Nano(intDiv(toUnixTimestamp64Nano(end), step) * step)
	return Call(
		"fromUnixTimestamp64Nano",
		Mul(
			Call("intDiv", ToUnixNanos(end), step),
			step,
		),
	)
}

// anchorGridFloorIdxFrag renders the floor-division grid index
// `floorDiv(<dist> + <add>, <step>) + 1`, every
// operand in the grid's units ([anchorGrid]: nanoseconds, or milliseconds
// for a wide grid), with CH's
// truncate-toward-zero intDiv corrected into a true floor for negative
// numerators:
//
//	intDiv(<dist>[ ± add], toInt64(<step>)) - (modulo(<dist>[ ± add], toInt64(<step>)) < 0) + 1
//
// CH's modulo carries the dividend's sign (modulo(-1, 3) = -1), so
// `modulo(x, step) < 0` is 1 exactly when x is negative AND not an
// exact multiple of step — the only case where truncation lands one
// above the floor. add = 0 omits the additive term; a negative add
// renders as `- |add|` (the windowed lower bound's `dist - range`).
//
// The toInt64 wrap on the divisor is load-bearing: a bare step literal
// above the Int32 range parses as UInt64, and CH's modulo(Int64,
// UInt64) reinterprets the negative dividend as unsigned
// (modulo(-59000000000, 60000000000) = 34709551616 on CH 24.8) —
// silently breaking the negative-floor correction and dropping the
// newest anchors. With the signed divisor the dividend's sign survives
// (modulo(-59000000000, toInt64(60000000000)) = -59000000000).
//
// Shared by sampleAnchorFanoutFrag (backward grid, anchors walk back
// from End) and absentOverTimeCoveredAnchorFrag (forward grid, anchors
// walk forward from Start) — the two differ only in how `dist` is
// oriented and which add shifts encode their open/closed window
// edges.
func anchorGridFloorIdxFrag(dist Frag, add, step int64) Frag {
	// Numerator: `dist`, `dist + add`, or `dist - |add|`. binOp adds
	// the surrounding single spaces, byte-identical to the old hand-rolled
	// " + " / " - " glue; add == 0 leaves the bare dist.
	num := dist
	switch {
	case add > 0:
		num = Add(dist, InlineLit(add))
	case add < 0:
		num = Sub(dist, InlineLit(-add))
	}
	divisor := Call("toInt64", InlineLit(step))
	// intDiv(num, toInt64(step)) - (modulo(num, toInt64(step)) < 0) + 1
	return Add(
		Sub(
			Call("intDiv", num, divisor),
			Paren(Lt(Call("modulo", num, divisor), InlineLit(int64(0)))),
		),
		InlineLit(int64(1)),
	)
}

// anchorGridCeilIdxFrag renders the CEILING grid index
// `ceil((<dist> + <add>) / <step>)`, the sibling anchorGridFloorIdxFrag's
// floor index answers.
//
// The two differ only by which side of the grid the open window edge sits on:
// a floor index answers "the last anchor at or before x", a ceiling index "the
// first anchor at or after x". For integers with step > 0,
// `ceil(x/s) == floor((x-1)/s) + 1`, and anchorGridFloorIdxFrag(dist, a, s)
// already renders exactly `floorDiv(dist + a, s) + 1` — so shifting its addend
// down by one grid unit turns its floor division into the ceiling, reusing the
// signed-divisor / negative-floor correction verbatim rather than cloning it.
func anchorGridCeilIdxFrag(dist Frag, add, step int64) Frag {
	return anchorGridFloorIdxFrag(dist, add-1, step)
}

// maybePushInnerScanTimeBounds pushes the (Start - range, End] time
// bound onto `innerSb` (the wrapping SELECT over the MetricsAggregate
// Inner subquery) so ClickHouse can prune partitions / granules by the
// otel_traces Timestamp key — without the bounds the fan-out
// `arrayJoin(range(0, N))` shape would force a full-table scan
// (~31× row blowup per anchor) which routinely outlasts Grafana's
// request timeout on the TraceQL /api/metrics/query_range path.
//
// The pushdown is gated on BOTH Start and End being set — the PromQL
// subquery-internal RangeWindow shapes (Range / Step / OuterRange only,
// no explicit grid) rely on the bounds being absent to stay byte-stable
// against pinned snapshots. The `&&` gate is load-bearing: with either
// bound zero the WHERE clause is suppressed entirely. Shared by
// emitRangeWindowMetrics, emitRangeWindowMetricsQuantileBuckets,
// emitMetricsExemplars, and the PromQL matrix emitters
// (emitWindowedArrayMatrix / emitWindowedArrayExtrapolatedMatrix /
// emitWindowedArrayPairsMatrix) so every matrix-shape emitter keeps a
// single pushdown contract.
//
// Offset (rw.Offset) enters with its sign: the matrix anchors are
// `a_i = (End - Offset) - i·step` (see endExprFrag), so windows live in
// the half-open interval `(Start - Offset - Range, End - Offset]`. The
// scan bound mirrors that interval. Offset == 0 (the common case, and
// every current Tempo caller) reduces to `tsCol > Start - range AND
// tsCol <= End`, keeping those fixtures byte-stable.
func maybePushInnerScanTimeBounds(innerSb *QueryBuilder, rw *chplan.RangeWindow, tsCol string, rangeNS int64) {
	if rw.Start.IsZero() || rw.End.IsZero() {
		return
	}
	lo, hi := innerScanTsBoundsFrags(tsCol, rw.Start, rw.End, rw.Offset.Nanoseconds(), rangeNS)
	innerSb.Where(lo, hi)
}

// innerScanTsBoundsFrags returns the two Frags that pin the input scan
// to the offset-shifted (Start - Offset - range, End - Offset] window:
//
//	<tsCol> >  (<Start> - toIntervalNanosecond(<offsetNS>)) - toIntervalNanosecond(<rangeNS>)
//	<tsCol> <= (<End>   - toIntervalNanosecond(<offsetNS>))
//
// Strict lower / inclusive upper matches the per-anchor `(anchor_ts -
// range, anchor_ts]` window the outer SELECT later applies over the
// offset-shifted anchor grid `a_i = (End - Offset) - i·step`: any row
// that could land in any anchor satisfies
// `tsCol > (Start - Offset) - range AND tsCol <= (End - Offset)`.
//
// offsetNS enters with its sign — a negative offset (Prom's forward-shift
// form, `rate(metric[range] offset -5m)`) renders
// `End - toIntervalNanosecond(-N)` which CH evaluates as `End + N`,
// widening the upper bound to the RIGHT past End exactly as the anchor
// base does; a positive offset shifts the whole interval left. offsetNS
// == 0 omits the shift entirely so the bound collapses to
// `tsCol > Start - range AND tsCol <= End` (byte-stable for the Tempo
// callers, which always pass Offset == 0). See
// maybePushInnerScanTimeBounds for the gating contract callers go
// through.
func innerScanTsBoundsFrags(tsCol string, start, end time.Time, offsetNS, rangeNS int64) (Frag, Frag) {
	startFrag := offsetShiftedTimeFrag(start, offsetNS)
	endFrag := offsetShiftedTimeFrag(end, offsetNS)
	lower := Gt(
		Col(tsCol),
		Sub(startFrag, Call("toIntervalNanosecond", InlineLit(rangeNS))),
	)
	upper := Lte(Col(tsCol), endFrag)
	return lower, upper
}

// instantWindowScanBoundsFrags returns the two scan-prune predicates that
// bound the innermost MergeTree read of an instant (OuterRange == 0)
// windowed-array emitter to the single eval window (end-range, end]:
//
//	<tsCol> >  <end> - toIntervalNanosecond(<rangeNS>)
//	<tsCol> <= <end>
//
// Unlike innerScanTsBoundsFrags (matrix path, anchored on the Start/End grid
// and gated on rw.Start being set), the instant shape is lowered with Start
// ZERO, so the bound is anchored entirely off the single `end` Frag
// (endExprFrag, which already carries r.Offset) and the window `rangeNS`. The
// lower bound is byte-identical to the arrayFilter window lower bound
// (RangeWindowFilter / windowFilterPairsFrag both use the same
// `end - toIntervalNanosecond(rangeNS)`), so the scan reads exactly the rows
// the subsequent arrayFilter would keep — the arrayFilter stays as the precise
// post-groupArray gate, this WHERE just shrinks what the groupArray sees so CH
// can prune granules.
//
// No extrapolation margin is added (margin == 0): Prom's extrapolatedRate
// consults only IN-window samples — durationToStart measures from rangeStart to
// the first in-window sample, and counter-reset detection runs over the
// in-window value array — so a sample at or before the window start never
// participates in the result. Widening the scan past rangeStart would read rows
// the arrayFilter immediately discards, changing nothing but the bytes read.
func instantWindowScanBoundsFrags(tsCol string, end Frag, rangeNS int64) (Frag, Frag) {
	return Gt(Col(tsCol), rangeStartFrag(end, rangeNS)), Lte(Col(tsCol), end)
}

// pushInstantScanBound bounds the innermost groupArray of an instant
// (OuterRange == 0) windowed-array emitter to the single eval window, and
// fail-closes when the RangeWindow has not had its scan-time bound established
// in the IR (RangeWindow.InstantScanBounded). The flag is established once, in
// the IR, by chplan.AttachInstantScanTimeBounds (run at the top of Emit and by
// the optimizer's NormalizeScanTimeBound analyzer rule). The predicate text is
// rendered here via instantWindowScanBoundsFrags — byte-identical to #1098 —
// the flag is only the contract gate.
//
// This guard is the emit-time complement to the optimizer's fail-closed
// RequireScanTimeBound analyzer: it guarantees that a future instant
// windowed-array shape that reaches this emitter without an established bound
// surfaces as a loud error rather than silently regressing to an unbounded
// full-retention groupArray (the #1027 / #1048 / #1056 / #1059 / #1080 /
// #1088 / #1089 / #1098 bug class).
func pushInstantScanBound(innermost *QueryBuilder, r *chplan.RangeWindow, end Frag, rangeNS int64) error {
	if err := requireInstantScanBound(r); err != nil {
		return err
	}
	scanLo, scanHi := instantWindowScanBoundsFrags(rangeWindowInputTimestampColumn(r), end, rangeNS)
	innermost.Where(scanLo, scanHi)
	return nil
}

// requireInstantScanBound fail-closes when an instant windowed-array leaf
// RangeWindow reaches an emitter without its IR scan-time bound established. It
// is the shared gate for every instant-leaf emit path — the windowed-array
// emitters (via pushInstantScanBound) and the OverTimeDirect instant path —
// so no instant-leaf emitter can render an unbounded innermost scan.
func requireInstantScanBound(r *chplan.RangeWindow) error {
	if !r.InstantScanBounded {
		return fmt.Errorf(
			"%w: instant windowed-array RangeWindow (Func=%q) reached emit without an established scan time bound; "+
				"chplan.AttachInstantScanTimeBounds (or the optimizer's NormalizeScanTimeBound rule) must establish it before emit",
			ErrUnsupported, r.Func,
		)
	}
	return nil
}

// offsetShiftedTimeFrag renders `<t>` shifted left by Offset:
// `(<t> - toIntervalNanosecond(<offsetNS>))` when offsetNS != 0, else
// the bare `<t>` literal. Mirrors endExprFrag's Offset branch so the
// scan bound's End-side anchor base lines up byte-for-byte with the
// anchor grid the fanout walks (both subtract the same
// `toIntervalNanosecond(Offset)` term). A negative offsetNS renders the
// subtraction of a negative interval — CH folds `t - toIntervalNanosecond(-N)`
// to `t + N`, the forward-shift the matrix anchors take.
func offsetShiftedTimeFrag(t time.Time, offsetNS int64) Frag {
	base := timeOrNowFrag(t)
	if offsetNS == 0 {
		return base
	}
	return Paren(Sub(base, Call("toIntervalNanosecond", InlineLit(offsetNS))))
}

// nativeGridTimeBoundFrag renders `<t>` (optionally shifted left by
// offsetNS) as a whole-second CH `DateTime` literal — `toDateTime(<unix
// seconds>, 'UTC')`, or `now()` for the zero time — rather than the
// nanosecond-precision `DateTime64(9)` offsetShiftedTimeFrag produces.
//
// This is the start_timestamp/end_timestamp argument shape for the
// timeSeries*ToGrid native aggregate family (timeSeriesRateToGrid,
// timeSeriesResampleToGridWithStaleness, timeSeriesChangesToGrid,
// timeSeriesResetsToGrid) and their companion timeSeriesRange, which
// ClickHouse's own docs type as "UInt32 or DateTime" — never DateTime64.
// Passing a DateTime64(9) literal there instead forces ClickHouse's
// argument-coercion machinery through an internal Decimal(18, 9)
// (scale-9 fixed-point) representation, which has room for only 9
// INTEGER digits. Any Unix-second count past 2001-09-09 already needs
// 10, so on ClickHouse versions where that coercion path is exercised
// this raises "Decimal value is too big: 10 digits were read: '<epoch
// seconds>'e0. Expected to read decimal with scale 9 and precision 18"
// for every real-world query — reproduced against a live deployment,
// though not against the chDB 25.8.2.1 substrate this repo's tests run
// on (see the regression tests alongside this family's chDB suites).
//
// The family's own grid_step / staleness_window / window parameters are
// already whole-second UInt32, so second granularity is the finest
// resolution any of these aggregates ever honor regardless of what
// sub-second precision Start/End carry — rendering the documented
// DateTime type here loses nothing beyond what the (previously silent,
// pre-fix) implicit coercion was already attempting.
func nativeGridTimeBoundFrag(t time.Time, offsetNS int64) Frag {
	if t.IsZero() {
		return Call("now")
	}
	unixSec := t.Add(-time.Duration(offsetNS)).Unix()
	return Call("toDateTime", InlineLit(unixSec), InlineLit("UTC"))
}

// nativeAnchorTimestampFrag casts the per-row anchor_ts column — ARRAY
// JOINed out of the whole-second Array(DateTime) nativeGridTimeBoundFrag's
// timeSeriesRange axis produces (see its doc comment for why that grid
// must stay DateTime, not DateTime64) — back to the DateTime64(9) type
// every other anchor_ts producer in the codebase emits and every
// anchor_ts consumer expects: date-function lowerings that read it via
// `toUnixTimestamp64Nano` (internal/promql/date_fns.go's `timestamp(v)`),
// and every head that re-aliases anchor_ts as the schema TimestampColumn
// ("TimeUnix") for downstream nanosecond-precision arithmetic. Emitting
// the family's start/end bounds as whole-second DateTime fixed a CH
// argument-coercion overflow (nativeGridTimeBoundFrag), but it also
// changed timeSeriesRange's OWN return element type to match — silently
// narrowing anchor_ts everywhere the native family populates it, and
// breaking any caller still assuming DateTime64(9) with a CH "Expected:
// DateTime64, got: DateTime" type error.
//
// Lossless: the family's grid_step is already whole-second UInt32, so
// there is no sub-second component to begin with — widening back to
// DateTime64(9) here only restores the type, not any precision, and
// does not reintroduce the overflow, which is specific to argument
// coercion INTO timeSeries*ToGrid's own params, not to a plain
// `toDateTime64(...)` cast on an already-materialised value.
func nativeAnchorTimestampFrag() Frag {
	return ToDateTime64Nanos(Col(RangeWindowAnchorAlias))
}

// groupArrayPairFrag returns a Frag rendering
// `arraySort(groupArray((<ts>, <val>)))`. The CH idiom that turns a
// per-row scan of a metrics table into a per-series (ts, value) array,
// sorted ascending by ts so subsequent counter-reset arithmetic
// operates in chronological order.
func groupArrayPairFrag(tsCol, valCol string) Frag {
	return Call("arraySort",
		Call("groupArray", Tuple(Col(tsCol), Col(valCol))))
}

// nativeGroupArrayPairFrag returns a Frag rendering
// `timeSeriesGroupArray(<tsCol>, <valCol>)` — the native ClickHouse
// aggregate replacement for groupArrayPairFrag (chopt.FeatureTSGridGroupArray,
// cerberus issue #2749). Measured against a real ClickHouse 26.6.3 server:
// it accepts the DateTime64(9) timestamp column directly and losslessly (see
// chopt.FeatureTSGridGroupArray's doc for the full empirical finding), sorts
// ascending by timestamp exactly like arraySort(groupArray(...)) (verified
// with out-of-order insertion), and additionally collapses duplicate
// timestamps to the max-valued sample as it aggregates — byte-identical
// membership and ordering to groupArrayPairFrag followed by
// dedupWindowPairsByTsFrag, except on a NaN-bearing duplicate timestamp (see
// that doc's NaN precondition finding, the reason this feature is opt-in
// only). Callers that swap to this Frag must skip the subsequent
// dedupWindowPairsByTsFrag / dedupWindowPairsLayer step — see
// seriesArrayPairFrag.
func nativeGroupArrayPairFrag(tsCol, valCol string) Frag {
	return Call("timeSeriesGroupArray", timestampDateTime64(Col(tsCol)), Col(valCol))
}

// seriesArrayPairFrag picks groupArrayPairFrag or nativeGroupArrayPairFrag
// for a per-series (timestamp, value) sample-array assembly site, based on
// r.NativeGroupArray (chopt.FeatureTSGridGroupArray, cerberus issue #2749).
// Every caller of this helper is a plain, non-split-window assembly — the
// two idioms produce the same element type, the same ascending-by-timestamp
// order, and (outside the NaN edge case) the same deduplicated membership.
func seriesArrayPairFrag(r *chplan.RangeWindow, tsCol, valCol string) Frag {
	if r.NativeGroupArray {
		return nativeGroupArrayPairFrag(tsCol, valCol)
	}
	return groupArrayPairFrag(tsCol, valCol)
}

// distinctSampleRowsFrag collapses an `arraySort`-ordered
// `Array(Tuple(ts, value))` down to one tuple per distinct (ts, value) PAIR
// — cerberus issue #2914's contract that two stored rows carrying the same
// timestamp AND the same value are one metric sample written twice.
//
// `arrayCompact(arr)` (the no-lambda form) drops every element equal to its
// predecessor. That is exactly a distinct-element collapse HERE and only
// here, because the input is `arraySort`-ordered: arraySort compares tuples
// lexicographically, so equal (ts, value) tuples are always adjacent. The
// same linear, single-pass reason dedupWindowPairsByTsFrag gives for its own
// arrayCompact applies — the lambda-free form never captures `arr`, so
// ClickHouse does not replicate the window array once per element.
//
// Deliberately keyed on the WHOLE tuple rather than on the timestamp:
//
//   - a same-timestamp pair carrying DIFFERENT values keeps both rows, the
//     cerberus issue #2905 contract this must not disturb;
//   - two rows carrying the same value at DIFFERENT timestamps keep both,
//     which a value-keyed collapse would wrongly merge.
//
// Both, and the NaN case below, verified against this repository's pinned
// chDB substrate: `arrayCompact` compares Float64 tuple elements with
// ClickHouse's total column ordering, under which NaN equals NaN — so an
// identical NaN-valued duplicate collapses too, matching the
// math.Float64bits comparison Prometheus's own appender makes.
func distinctSampleRowsFrag(arr Frag) Frag {
	return Call("arrayCompact", arr)
}

// windowSamplePairsFrag assembles a per-window (timestamp, value) sample
// array for r — groupArrayPairFrag, plus the distinct-rows collapse when r
// declares its rows to be metric samples (chplan.RangeWindow.DistinctSampleRows,
// cerberus issue #2914).
//
// This is the single gate for that rule across every array-shaped lowering
// of one query: the windowed-array instant and matrix paths, their
// pairs-carrying siblings, and the sorted-slab decomposition all assemble
// their sample array through here, so none of them can answer under a
// different rule than the others. The count-shaped lowering (the direct CH
// group aggregate, overTimeDirectAggFrag) materialises no array and states
// the same rule as `uniqExact` over the pair.
//
// The rate family's assemblies deliberately do NOT route through here: they
// apply dedupWindowPairsByTsFrag (or the self-deduping native
// timeSeriesGroupArray) downstream, a collapse to one sample per distinct
// TIMESTAMP that strictly subsumes this one — see
// chplan.RangeWindow.DistinctSampleRows for why the two rules agree
// wherever the question has a defined answer.
func windowSamplePairsFrag(r *chplan.RangeWindow, tsCol, valCol string) Frag {
	pairs := groupArrayPairFrag(tsCol, valCol)
	if r.DistinctSampleRows {
		return distinctSampleRowsFrag(pairs)
	}
	return pairs
}

// groupArrayPairIfFrag returns a Frag rendering
// `arraySort(groupArrayIf((<ts>, <val>), <cond>))` — groupArrayPairFrag's
// split-window sibling, used where a single fan-out row must land in one of
// two complementary (ts, value) arrays (needsDeltaFirstLevel's window_pairs /
// delta_prefix_pairs split in emitWindowedArrayExtrapolatedMatrix, and the
// fixed-accumulator's own delta_prefix_pairs term).
func groupArrayPairIfFrag(tsCol, valCol string, cond Frag) Frag {
	return Call("arraySort",
		Call("groupArrayIf", Tuple(Col(tsCol), Col(valCol)), cond))
}

// nativeGroupArrayPairIfFrag returns a Frag rendering
// `timeSeriesGroupArrayIf(<tsCol>, <valCol>, <cond>)` — the native
// ClickHouse aggregate replacement for groupArrayPairIfFrag
// (chopt.FeatureTSGridGroupArray, cerberus issue #2862). ClickHouse's
// generic `-If` aggregate-function combinator applies to timeSeriesGroupArray
// like any other aggregate. timeSeriesGroupArrayIf carries the SAME three
// preconditions nativeGroupArrayPairFrag's own doc pins for the plain form —
// DateTime64(9) accepted directly and losslessly, duplicate-timestamp
// collapse to the max-valued sample (insertion-order independent for finite
// values), and the family's per-build survival rule on a NaN-bearing
// duplicate (scan order before ClickHouse #115920, NaN loses from
// 26.8.1.2041 on) — plus the one only the combinator form can pose: cond gates whether a row
// reaches the fold at ALL, so the collapse runs over the rows PASSING cond
// and a cond-failing row can never take a timestamp from a passing one. All
// four are RE-RUN for this form rather than assumed to carry over from the
// plain one, against a real ClickHouse at chopt.FeatureTSGridGroupArray's own
// 25.9 floor — see range_window_group_array_realch_integration_test.go's
// TestTimeSeriesGroupArray_IfCombinator* pair (the strict-scan lane's
// `just ts-grid-group-array-integration` recipe) and, for the NaN rule on
// every pinned build, TestTSGridFamily_DuplicateSurvivor_RealCH. Callers that swap to this
// Frag must skip the subsequent dedup step for THIS array — see
// seriesArrayPairIfFrag and deltaPrefixSumFrag's alreadyDeduped parameter.
func nativeGroupArrayPairIfFrag(tsCol, valCol string, cond Frag) Frag {
	return Call("timeSeriesGroupArrayIf", timestampDateTime64(Col(tsCol)), Col(valCol), cond)
}

// seriesArrayPairIfFrag picks groupArrayPairIfFrag or
// nativeGroupArrayPairIfFrag for a split-window (timestamp, value)
// sample-array assembly site, based on r.NativeGroupArray
// (chopt.FeatureTSGridGroupArray, cerberus issue #2862). Only
// emitWindowedArrayExtrapolatedMatrix's needsDeltaFirstLevel branch calls
// this — the fixed-accumulator's own delta_prefix_pairs term
// (range_window_fixed_accumulator.go) stays on groupArrayPairIfFrag
// unconditionally, since it never reads r.NativeGroupArray (see that file's
// own call site).
func seriesArrayPairIfFrag(r *chplan.RangeWindow, tsCol, valCol string, cond Frag) Frag {
	if r.NativeGroupArray {
		return nativeGroupArrayPairIfFrag(tsCol, valCol, cond)
	}
	return groupArrayPairIfFrag(tsCol, valCol, cond)
}

// matrixWindowPairsAlreadyDeduped reports whether
// emitWindowedArrayExtrapolatedMatrix's regroup already assembled
// `window_pairs` via the native, self-deduping timeSeriesGroupArray(If)
// aggregate (r.NativeGroupArray), so its caller's dedupWindowPairsLayer step
// can skip the arrayReverse/arrayCompact/arrayReverse triple. True
// unconditionally whenever r.NativeGroupArray is set: the plain
// (non-split-window) assembly reads it via seriesArrayPairFrag, and (since
// cerberus issue #2862) the needsDeltaFirstLevel split-window assembly reads
// it via seriesArrayPairIfFrag — both native paths self-dedup identically.
func matrixWindowPairsAlreadyDeduped(r *chplan.RangeWindow) bool {
	return r.NativeGroupArray
}

// nanLosesRankFrag returns a Frag rendering `NOT isNaN(<v>)` — FALSE for a
// NaN value, TRUE for every finite one. Every one of this file's
// duplicate-timestamp tie-breaks shares this one building block as the
// middle term of its sort key, because a boolean is never itself NaN:
// ascending order over it places a NaN row before every finite row no
// matter which native NaN ranking the surrounding comparison uses —
// ClickHouse ranks NaN differently in a tuple/array total order (greatest)
// than in a plain column `ORDER BY` (last in BOTH directions, not a total
// order at all — see internal/promql's clickhouse_nan_ordering_chdb_test.go)
// — so the rule is stated once here and every site quotes the same term
// rather than re-deriving it against whichever comparison context it sorts
// in.
func nanLosesRankFrag(v Frag) Frag {
	return Not(Call("isNaN", v))
}

// dedupWindowPairsByTsFrag collapses an `Array(Tuple(ts, value))` down to
// one tuple per distinct timestamp, keeping the greatest-ranked tuple of
// each equal-ts run under this function's own NaN-loses order (not
// necessarily the caller's incoming order — see "Collapse strategy" below).
// It implements cerberus's single duplicate-timestamp rule, and this comment
// is where that rule is stated in full.
//
// # The rule
//
// One sample per distinct (series, timestamp), tie-broken to the greatest
// FINITE value; the survivor is NaN only when every duplicate at that
// timestamp is NaN. That is the rule PR #1092 gave the rate family, cerberus
// issue #2914 / PR #2920 pinned for the *_over_time family's identical-value
// duplicate (see internal/promql's duplicate_timestamp_seed_chdb_test.go,
// which is the authority on which shapes each family's lowerings collapse —
// this comment states the rule, not its reach), and cerberus issue #3648
// re-pinned to rank NaN LOWEST rather than greatest.
//
// IEEE754 leaves "the max value" undefined the moment a NaN is involved
// (every comparison against a NaN is false in both directions), so a rule
// naming only "the max value" says nothing about the one case where the
// answer is actually in doubt — which is exactly the case this Frag and the
// native family must agree on. "NaN loses" resolves it explicitly rather
// than inheriting whichever way a particular CH comparison happens to break
// the tie.
//
// The rule has two halves, and separating them is what makes it checkable:
//
//   - CARDINALITY — exactly one sample survives each distinct timestamp.
//   - REPRESENTATIVE — the survivor is the greatest FINITE sample if one
//     exists, else NaN, and is therefore a function of the sample multiset
//     alone, never of the order the rows arrived in.
//
// This Frag delivers both, measured rather than assumed: it re-sorts its own
// input by (ts, nanLosesRankFrag(value), value) before collapsing, so the
// last-of-run tuple is the greatest-ranked sample under THIS order
// regardless of the order the caller's `arr` arrived in. This is executed
// against a real ClickHouse over both encounter orders of a NaN-bearing
// duplicate, asserting an identical survivor, by
// TestFanoutDedup_DuplicateSurvivorIsOrderIndependent_RealCH.
//
// # Why this must match the native family
//
// The ClickHouse-native `timeSeries*` aggregates keep the cardinality half
// and decide the representative inside the builtin, by a rule that depends
// on the server build: a scan-order fold before ClickHouse #115920 (the
// survivor of a NaN-bearing duplicate is whichever row, or partial state,
// the fold visits first — last for the trailing-pair members), and
// "greatest value wins, NaN loses to any other value" — [ClickHouse
// #115920](https://github.com/ClickHouse/ClickHouse/pull/115920) —
// deterministically, under every insertion and state-merge order, from
// server 26.8.1.2041 on. Both contracts agree with this Frag on unequal
// finite duplicates and on all-NaN duplicates. Before #115920 cerberus's own
// rule could not agree with the native fold by construction — the fold's
// survivor depended on scan order, which this rule deliberately does not —
// so there was no single native answer to align with; from 26.8.1.2041 on
// there is, and cerberus's two fan-out lowerings of one query (the native
// `timeSeries*` family and this Frag, auto-selected per query and per
// server) must elect the SAME sample on a NaN-versus-finite duplicate, or
// the same `rate(x[1m])` answers NaN or a finite number depending only on
// which internal lowering the query happened to take — the bug cerberus
// issue #3648 closed by ranking NaN lowest here to match. Measured per
// member and per build by TestTSGridFamily_DuplicateSurvivor_RealCH, and end
// to end through cerberus's own lowering by
// TestRate_NativeGrid_NaNDuplicate_AgainstFanout_RealCH.
//
// The fold lives inside a ClickHouse builtin, so no emitted SQL can reorder
// it; nativeTSGridFn's own doc records the emitter-side gate that was
// measured and ruled out — aligning this Frag's own tie-break was the only
// side that could move.
//
// OTel/ClickHouse ingestion can write two rows with the same
// (Attributes, TimeUnix); without this collapse `length(window_vals)`
// over-counts samples, shrinking the count-derived average sampling
// interval that feeds Prom's extrapolation cap (extend to the window
// boundary only when the gap < 1.1 × average interval). The deflated
// interval trips the cap when it should not, corrupting the
// extrapolated rate / increase / delta. Deduplicating here makes every
// downstream quantity (length, counter_delta, first/last_ts, first_val)
// count distinct timestamps.
//
// Collapse strategy: a keyed `arraySort(p -> (ts(p), nanLosesRankFrag(val(p)),
// val(p)), arr)` re-sorts `arr` ascending by (ts, NaN-loses rank, value)
// first. Re-sorting rather than trusting the caller's own order is what
// makes the NaN-loses rank take effect: the caller's `groupArrayPairFrag`
// sorts by (ts, value) alone, under ClickHouse's own tuple total order in
// which NaN ranks GREATEST, so within one duplicate-timestamp run every NaN
// sample already sits AFTER every finite one — the opposite of where this
// rule needs it, and no mere `arrayReverse` recovers the right order because
// reversing the whole run would also reverse the finite values' own
// ascending order. Composing the extra boolean rank term is what moves only
// the NaN samples: ascending on (ts, NOT isNaN(value), value) places NaN
// samples FIRST in their run instead (a boolean sorts by its own FALSE <
// TRUE order, independent of the surrounding float comparison), while
// finite samples keep their relative ascending order — so the run's LAST
// element becomes the greatest finite sample, or remains NaN only when the
// whole run is NaN. `arraySort`'s function form evaluates the key once per
// element rather than invoking a comparator once per comparison, so the
// extra term is one more field materialized per sample, not a second
// per-comparison callback — measured negligible on the flagship `rate`
// fan-out (see docs/performance.md's "Native rate" section).
//
// The same `arrayCompact(p -> ts(p), …)` collapse this Frag has always used
// then drops every element equal (by ts) to its predecessor, keeping the
// FIRST of each run in a single linear pass that never captures `arr`
// itself — so, unlike an `arrayFilter` whose lambda reads `arr[i + 1]`,
// ClickHouse does not replicate the whole window array once per element
// (that O(n²) blow-up per window OOM'd `rate(…[5m])` query_range past the
// per-query memory cap). To keep the LAST (greatest-ranked) tuple of each
// run rather than the first while staying linear, the re-sorted array is
// reversed into ts-descending order before the compact and reversed back
// after: arrayCompact then keeps the greatest-ranked tuple of each run, and
// the outer reverse restores the ts-ascending order the downstream layers
// assume.
func dedupWindowPairsByTsFrag(arr Frag) Frag {
	tsOf := func(t Frag) Frag { return Call("tupleElement", t, InlineLit(int64(1))) }
	valOf := func(t Frag) Frag { return Call("tupleElement", t, InlineLit(int64(2))) }
	ranked := Call(
		"arraySort",
		Lambda1("p", Tuple(tsOf(BareIdent("p")), nanLosesRankFrag(valOf(BareIdent("p"))), valOf(BareIdent("p")))),
		arr,
	)
	return Call(
		"arrayReverse",
		Call(
			"arrayCompact",
			Lambda1("p", tsOf(BareIdent("p"))),
			Call("arrayReverse", ranked),
		),
	)
}

// dedupWindowPairsLayer interposes a projection that replaces the
// upstream `window_pairs` column with its timestamp-deduplicated form
// (see dedupWindowPairsByTsFrag), re-projecting the group columns (and
// the per-anchor `anchor_ts` column in the matrix shape, and the
// per-series `temporality` column when withTemporality is set) unchanged
// so the downstream mid / extrap / outer layers consume a window array
// that holds one sample per distinct timestamp.
//
// alreadyDeduped skips the dedupWindowPairsByTsFrag wrap and re-projects
// `window_pairs` as-is: set when the upstream column was assembled via the
// native timeSeriesGroupArray aggregate (chplan.RangeWindow.NativeGroupArray,
// chopt.FeatureTSGridGroupArray, cerberus issue #2749), which already
// collapses duplicate timestamps as it aggregates, so re-running the
// arrayReverse/arrayCompact/arrayReverse triple over an already-deduped
// array would be redundant work — it would still be correct (the triple is
// idempotent on input with no duplicate timestamps), it would just spend the
// three extra passes the native path exists to delete.
func dedupWindowPairsLayer(
	upstream Frag,
	groupFrags []Frag,
	withAnchor, withTemporality, alreadyDeduped bool,
	extraColumns ...string,
) Frag {
	q := NewQuery().From(upstream)
	q.Select(groupFrags...)
	if withAnchor {
		q.Select(Col(RangeWindowAnchorAlias))
	}
	if withTemporality {
		q.Select(Col(windowTemporalityAlias))
	}
	for _, col := range extraColumns {
		q.Select(Col(col))
	}
	windowPairs := Frag(BareIdent("window_pairs"))
	if !alreadyDeduped {
		windowPairs = dedupWindowPairsByTsFrag(windowPairs)
	}
	q.Select(As(windowPairs, "window_pairs"))
	return q.Frag()
}

// windowFilterPairsFrag returns a Frag rendering the per-series
// arrayFilter clamp to the (end-range, end] window over the
// `series_array` alias. The interval is left-open / right-closed to
// match PromQL range vector selector semantics. Thin wrapper over
// the chsql.RangeWindowFilter typed compound-idiom helper; kept as a
// local helper so the rangeNS-arithmetic stays a single inline literal
// rather than repeated `Sub(end, Call("toIntervalNanosecond", …))`
// boilerplate at every callsite.
//
// end may render arbitrary CH expressions (DateTime64 literal,
// `now64(9)`, or `anchor_ts` in the matrix path); the rangeNS bound
// is inline.
func windowFilterPairsFrag(end Frag, rangeNS int64) Frag {
	start := Sub(end, Call("toIntervalNanosecond", InlineLit(rangeNS)))
	return RangeWindowFilter(start, end, BareIdent("series_array"))
}

// windowLenAtLeastFrag returns a Frag rendering
// `length(<arrCol>) >= <n>` — the predicate the outer SELECT uses to
// drop empty-window rows so PromQL "no sample emitted" semantics
// survive the lowering. arrCol is the array alias projected up from
// the FROM (typically `window_vals` or `window_pairs`); n is the
// per-function minimum sample count (1 for *_over_time, 2 for
// rate / increase / delta / idelta / irate / predict_linear /
// holt_winters).
func windowLenAtLeastFrag(arrCol string, n int) Frag {
	return Gte(Call("length", Col(arrCol)), InlineLit(int64(n)))
}

// counterDeltaFrag returns a Frag rendering
//
//	arraySum(arrayMap((p, c) -> if(c < p, c, c - p),
//	                  arrayPopBack(arrayMap(x -> tupleElement(x, 2), window_pairs)),
//	                  arrayPopFront(arrayMap(x -> tupleElement(x, 2), window_pairs))))
//
// — the counter-reset-aware delta over the window's values. Used by
// the rate / increase value expressions.
//
// The inner 5-function sandwich (the two arrayPopBack/Front layers
// over the value-projection arrayMap, paired by the outer arrayMap)
// is delegated to chsql.CounterDelta — a typed compound-idiom helper.
// The outer arraySum stays here because rate / increase reduce the
// per-pair delta array to a scalar; emitters that wanted the raw delta
// array could call CounterDelta directly.
func counterDeltaFrag() Frag {
	return Call("arraySum", CounterDelta(BareIdent("window_pairs")))
}

// windowValsFrag returns a Frag rendering
// `arrayMap(p -> tupleElement(p, 2), window_pairs)` — the per-window
// values array (the values projected out of the (ts, value) tuples).
func windowValsFrag() Frag {
	return Call(
		"arrayMap",
		Lambda1("p", Call("tupleElement", BareIdent("p"), InlineLit(int64(2)))),
		BareIdent("window_pairs"),
	)
}

// metricsReducerFrag returns the per-bucket reducer Frag for the
// OBSERVED-ONLY branch of the matrix emission path: the CH aggregate
// metricsAggregateCH selected, applied to the operand column the sample
// SELECT projects under the `metric_arg` alias.
//
// Only the operand-reading ops reach here — sum / avg / min /
// max_over_time. The row-counting ops (rate, count_over_time) and
// quantile_over_time zero-fill their empty buckets, so
// emitRangeWindowMetrics answers them with metricsSumWeightReducerFrag
// or with the bucket-shape emitter before the reducer choice reaches
// this function (see metricsOpZeroFillsEmptyBuckets). Their sample arm
// projects no `metric_arg` at all — it projects the `in_window` weight
// instead — so reducing over `metric_arg` here would emit SQL naming a
// column the FROM does not expose. The guard below refuses rather than
// renders that.
//
// The reducer is wrapped in `toFloat64(...)` so the projected `Value`
// column has a uniform Float64 wire type — `chclient.Sample.Value` is
// `float64`, and the CH Go driver refuses to coerce Int64 (the natural
// type of `sum/min/max(Duration)`) into `*float64` at Scan time.
// TestRangeWindowMetricsReducerIsFloat64 pins the wrap across the whole
// op matrix.
func metricsReducerFrag(op chplan.MetricsOp, fn chplan.Fn, params, args []chplan.Expr) (Frag, error) {
	if metricsOpCountsRowsRatherThanOperand(op) {
		return nil, fmt.Errorf(
			"%w: MetricsAggregate op %s counts rows rather than reading an operand, so it is "+
				"answered by the zero-fill reducer and never by the observed-only operand reducer",
			ErrUnsupported, op,
		)
	}
	// Translate Attr operand to a metric_arg reference (the alias the
	// inner SELECT projects under) for *_over_time cases.
	aggArgs := make([]chplan.Expr, len(args))
	for i := range args {
		aggArgs[i] = &chplan.ColumnRef{Name: "metric_arg"}
	}
	return Call("toFloat64", aggFuncFrag(chplan.AggFunc{Fn: fn, Params: params, Args: aggArgs})), nil
}

// groupKeyFrags renders the GROUP BY key list for a SELECT that projects
// its group-by columns as `<expr> AS <alias>`.
//
// A key is named by its ALIAS whenever it has one; only an un-aliased key
// falls back to re-rendering the expression. ClickHouse resolves an
// identifier inside GROUP BY against the SELECT aliases before the FROM
// columns, so re-rendering an expression whose alias SHADOWS a column the
// expression reads silently resolves to something else:
//
//	SELECT mapSort(Attributes) AS Attributes, argMax(…)
//	FROM (…) GROUP BY mapSort(Attributes)
//
// groups by `mapSort(mapSort(Attributes))`, which no longer matches the
// SELECT expression and fails with NOT_AN_AGGREGATE. Naming the alias is
// unambiguous — it denotes exactly the projected expression — and renders
// byte-identically for the common `<col> AS <col>` key.
func groupKeyFrags(groupBy []chplan.Expr, aliases []string) []Frag {
	if len(groupBy) == 0 {
		return nil
	}
	out := make([]Frag, 0, len(groupBy))
	for i, g := range groupBy {
		if i < len(aliases) && aliases[i] != "" {
			out = append(out, Col(aliases[i]))
			continue
		}
		expr := g
		out = append(out, func(b *Builder) { _ = b.Expr(expr) })
	}
	return out
}

// emitRangeWindowIdentity emits the "last value in window" shape used
// by bare-vector subqueries (`up[5m:1m]`). Functionally equivalent to
// last_over_time but lowered from a SubqueryExpr rather than a Call.
// Drops anchors whose window is empty (1+ samples required to have a
// "last").
func (e *emitter) emitRangeWindowIdentity(r *chplan.RangeWindow) error {
	return e.emitWindowedArray(r, lastWindowValOrNaNFrag(BareIdent("window_vals")), 1)
}

// emitRangeWindowLogRate emits SQL for LogQL-style `rate({...}[range])`
// (and `bytes_rate`, after the lowering layer projects `length(Body)`
// as Value): `arraySum(window_vals) / range_seconds`. Distinct from
// PromQL's counter `rate`, which uses counter-reset-aware deltas.
//
// range_seconds binds as a parameter via the value-writer callback so
// the emitter stays free of new Sprintf-on-SQL instances. The
// empty-window guard is delegated to chsql.IfNonZero — defensive
// belt-and-suspenders with the minWindowSize filter below, so a row
// that did sneak through with an empty array would still render `0.0`
// rather than dividing by zero.
//
// Empty windows are dropped from the result (matrix and instant
// alike): Loki's batchRangeVectorIterator only keeps series whose
// window holds 1+ samples (range_vector.go::popBack deletes series
// once their window goes empty; At() then emits one Sample per
// remaining series). The outer step grid therefore exposes one row
// per (series, anchor) tuple where the inner window has at least one
// matching log line — anchors whose window was empty contribute no
// row to the matrix at all. Mirroring that requires
// minWindowSize = 1 so the WHERE clause drops the empty-window rows
// rather than zero-filling every step grid anchor. Without this an
// outer `sum(rate({...}[5m]))` over a sparse stream produces one row
// per step grid anchor (e.g. 1441 anchors for a 24h/1m grid) instead
// of one row per anchor with contributing samples — see the
// matrix-length drift the loki-compat suite flagged
// (`matrix[0] series length: expected=1382 actual=1441`).
func (e *emitter) emitRangeWindowLogRate(r *chplan.RangeWindow) error {
	rangeSeconds := r.Range.Seconds()
	return e.emitWindowedArray(r, IfNonZero(
		Call("arraySum", BareIdent("window_vals")),
		Lit(rangeSeconds),
	), 1)
}

// emitRangeWindowRate emits SQL for `rate(metric[range])`.
//
// Routes through emitWindowedArrayExtrapolated so the per-window value
// applies Prom's `extrapolatedRate` boundary correction (mirrors
// prometheus/promql/functions.go::extrapolatedRate) on top of the
// counter-reset-aware delta.
//
// PromQL rate drops series whose window holds fewer than 2 samples
// (matches Prom's funcRate / extrapolatedRate). The outer SELECT gets
// `WHERE length(window_vals) >= 2`.
func (e *emitter) emitRangeWindowRate(r *chplan.RangeWindow) error {
	if r.FixedAccumulatorExtrapolated {
		return e.emitFixedAccumulatorExtrapolatedMatrix(r, extrapolationKindRate)
	}
	return e.emitWindowedArrayExtrapolated(r, extrapolationKindRate)
}

// emitRangeWindowIncrease emits SQL for `increase(metric[range])`. Same
// counter-reset arithmetic + extrapolation as rate but without dividing
// by range_seconds (matches Prom's funcIncrease).
//
// PromQL increase drops series whose window holds fewer than 2 samples.
func (e *emitter) emitRangeWindowIncrease(r *chplan.RangeWindow) error {
	if r.FixedAccumulatorExtrapolated {
		return e.emitFixedAccumulatorExtrapolatedMatrix(r, extrapolationKindIncrease)
	}
	return e.emitWindowedArrayExtrapolated(r, extrapolationKindIncrease)
}

// emitRangeWindowOverTime emits SQL for the `*_over_time` family:
// sum_over_time, avg_over_time, min_over_time, max_over_time,
// count_over_time, first_over_time, last_over_time, stddev_over_time,
// stdvar_over_time, mad_over_time.
// These don't need counter-reset handling — they're straight array
// aggregations over the window's values.
//
// mad_over_time is the experimental median-absolute-deviation reducer
// (median(|x - median(x)|)); it reuses the linear-interpolation median
// helper (medianOverArrayFrag) over window_vals. The timestamp-returning
// siblings (ts_of_*_over_time) need the per-sample timestamps and so route
// through emitRangeWindowTsOfOverTime, not this values-only path.
//
// stddev_over_time / stdvar_over_time use a manual two-pass population
// variance expression — `arraySum((x - μ)²) / N` with `μ = arrayAvg(vals)`
// — instead of `arrayReduce('stddevPop' | 'varPop', ...)`. The CH
// aggregate uses the textbook one-pass `E[X²] − (E[X])²` formula which
// suffers catastrophic cancellation at value scale 2^31 (the
// `demo_memory_usage_bytes` regime), causing ULP-level drift vs
// Prometheus's `Engine.evalAggrOverTime → varianceOverTime` Welford
// estimator (see issue #400 bucket 1). The two-pass form recovers
// precision by first computing the mean exactly and then summing
// squared deviations against it — `arrayWithConstant(N, μ)` broadcasts
// μ across the window so `arrayMap` evaluates the centred sample once
// per element. Divisor N matches Prom (population variance).
func (e *emitter) emitRangeWindowOverTime(r *chplan.RangeWindow) error {
	// Fast path: the incrementally-reducible *_over_time funcs whose
	// result is reduction-order-independent (min/max/count/present) need
	// no per-window sample array at all — a direct CH group aggregate over
	// window membership produces byte-identical results. Dropping the
	// groupArray + arraySort + window_vals materialisation removes the
	// per-(series, anchor) array fan-out for these funcs (recorded as a
	// fan_factor drop in the cardinality baseline). sum/avg_over_time stay
	// on the array path to preserve the exact arraySum/arrayAvg reduction
	// order (float addition is non-associative — see overTimeDirectAggFrag);
	// quantile_over_time (arraySort interpolation) and stddev/stdvar_over_time
	// (two-pass moments over the array) genuinely need the materialised
	// values; first/last_over_time keep the array's deterministic
	// duplicate-ts tie-break (window_vals[1] / window_vals[N] over the
	// arraySort-by-(ts, value) order) that argMin/argMax don't replicate.
	if agg, ok := overTimeDirectAggFrag(r); ok {
		return e.emitRangeWindowOverTimeDirect(r, agg)
	}
	// SortedSlabOverTime (cerberus issue #2761, sum_over_time /
	// avg_over_time only — see chopt.FeatureSortedSlabOverTime) is set only
	// by the boot-wired promql.SortedSlabOverTimeLowerer for a
	// shape-eligible matrix window (sortedSlabOverTimeEligible already
	// checked OuterRange > 0 / Step > 0 / Start,End pinned at lowering
	// time), so no further shape guard is needed here.
	if r.SortedSlabOverTime {
		return e.emitRangeWindowSortedSlabOverTime(r)
	}
	inner, err := overTimeArrayValueFrag(r.Func, BareIdent("window_vals"))
	if err != nil {
		return err
	}
	// Every *_over_time variant drops empty-window rows per Prom
	// semantics (Prom's funcSumOverTime / funcCountOverTime / etc. all
	// short-circuit on zero samples). The outer SELECT gets
	// `WHERE length(window_vals) >= 1`.
	return e.emitWindowedArray(r, inner, 1)
}

// overTimeArrayValueFrag maps an *_over_time range function to the per-window
// value expression evaluated over `vals` — the Array(Float64) of the window's
// sample values, time-ordered ascending.
//
// `vals` is a parameter rather than the hardcoded `window_vals` identifier
// because the FUSED multi-arm window (chplan.RangeWindow.Variants) reduces
// several per-arm value arrays out of ONE grouped pass and needs this same
// vocabulary once per arm, over `window_vals_0`, `window_vals_1`, … The
// single-arm callers pass `window_vals` and get byte-identical SQL.
func overTimeArrayValueFrag(fn string, vals Frag) (Frag, error) {
	// Two-pass population variance: μ = arrayAvg(vals); Σ(x - μ)² / N.
	// arrayWithConstant materialises the broadcast mean exactly once
	// per row so the lambda doesn't re-evaluate arrayAvg per element.
	varPopTwoPass := varPopTwoPassFrag(vals)
	var inner Frag
	switch fn {
	case "sum_over_time":
		inner = Call("arraySum", vals)
	case "avg_over_time":
		inner = nonEmptyWindowOrNaNFrag(vals, Call("arrayAvg", vals))
	case "min_over_time":
		inner = nonEmptyWindowOrNaNFrag(vals, Call("arrayMin", vals))
	case "max_over_time":
		inner = nonEmptyWindowOrNaNFrag(vals, Call("arrayMax", vals))
	case "count_over_time":
		inner = Call("toFloat64", Call("length", vals))
	case "present_over_time":
		// PromQL present_over_time(v[range]) emits 1 for every series
		// with ≥1 sample in the window (prometheus/promql/functions.go::
		// funcPresentOverTime — it appends a single `1` per series with a
		// non-empty window). The shared `WHERE length(window_vals) >= 1`
		// outer filter below already drops empty-window series, so the
		// per-window value is the constant 1.
		inner = Call("toFloat64", InlineLit(int64(1)))
	case "first_over_time":
		// LogQL `first_over_time(... | unwrap v [r])` — the value of the
		// time-EARLIEST sample in the window (Loki's FirstOverTime
		// streaming aggregator / `first` batch fn, pkg/logql/
		// range_vector.go). window_vals is time-sorted (arraySort over
		// (ts, value) tuples upstream), so element 1 is the earliest.
		inner = nonEmptyWindowOrNaNFrag(vals, Subscript(vals, InlineLit(int64(1))))
	case "last_over_time":
		inner = lastWindowValOrNaNFrag(vals)
	case "mad_over_time":
		// PromQL mad_over_time(v[range]) = median(|x - median(x)|)
		// (prometheus/promql/functions.go::funcMadOverTime). Prometheus's
		// median is the exact linear-interpolation quantile(0.5), which
		// medianOverArrayFrag renders via CH's quantileExactInclusive(0.5),
		// applied twice: once over window_vals for the inner median, once
		// over the absolute deviations. Empty windows are dropped by the
		// shared outer WHERE length(window_vals) >= 1 below.
		med, err := medianOverArrayFrag(vals)
		if err != nil {
			return nil, err
		}
		devs := Call(
			"arrayMap",
			Lambda1("x", Call("abs", Sub(BareIdent("x"), med))),
			vals,
		)
		devMed, err := medianOverArrayFrag(devs)
		if err != nil {
			return nil, err
		}
		inner = nonEmptyWindowOrNaNFrag(vals, devMed)
	case "stddev_over_time":
		// Empty window → drop the series (Prom returns no sample).
		// We mirror with NaN; the engine layer treats NaN as "drop"
		// when projecting samples. Single-sample windows render the
		// population stddev which is 0 (Σ (x − μ)² with N=1 and
		// μ=x gives 0) — matches Prom's Welford estimator.
		//
		// Two-pass variance under a sqrt: see the package comment
		// above for the precision rationale (CH varPop one-pass loses
		// precision at value scale ≥ 2^31; #400 bucket 1).
		inner = nonEmptyWindowOrNaNFrag(vals, Call("sqrt", varPopTwoPass))
	case "stdvar_over_time":
		// Population variance (divides by N, not N-1) to match
		// Prometheus's funcStdvarOverTime / varianceOverTime. Same
		// empty-window contract as stddev_over_time: drop the series
		// (we emit NaN; the engine treats NaN as "drop"). Single-sample
		// window renders 0 (Σ (x − μ)² with μ=x is 0).
		//
		// Two-pass variance: see the package comment above for the
		// precision rationale (CH varPop one-pass loses precision at
		// value scale ≥ 2^31; #400 bucket 1).
		inner = nonEmptyWindowOrNaNFrag(vals, varPopTwoPass)
	default:
		return nil, fmt.Errorf("%w: over-time function %q", ErrUnsupported, fn)
	}
	return inner, nil
}

// nonEmptyWindowOrNaNFrag wraps a per-window value in the PromQL
// drop-empty-window guard `if(length(window_vals) > 0, <val>, nan)` —
// the shared shape the *_over_time family uses so an empty window
// surfaces NaN (which the engine layer treats as "drop the series").
func nonEmptyWindowOrNaNFrag(vals, val Frag) Frag {
	return Call(
		"if",
		Gt(Call("length", vals), InlineLit(int64(0))),
		val,
		BareIdent("nan"),
	)
}

// lastWindowValOrNaNFrag renders `if(length(window_vals) > 0,
// window_vals[length(window_vals)], nan)` — the time-LATEST sample in
// the window (last_over_time / bare-subquery identity), or NaN for an
// empty window. window_vals is arraySort-ordered so the final element
// is the newest sample.
func lastWindowValOrNaNFrag(vals Frag) Frag {
	return nonEmptyWindowOrNaNFrag(vals, Subscript(vals, Call("length", vals)))
}

// varPopTwoPassFrag renders the two-pass population variance
// `arraySum(arrayMap((x, m) -> (x - m) * (x - m), window_vals,
// arrayWithConstant(length(window_vals), arrayAvg(window_vals)))) /
// length(window_vals)`. The broadcast mean is materialised once via
// arrayWithConstant so the lambda doesn't re-evaluate arrayAvg per
// element. Shared by stddev_over_time (under sqrt) and stdvar_over_time.
func varPopTwoPassFrag(vals Frag) Frag {
	diff := Paren(Sub(BareIdent("x"), BareIdent("m")))
	body := Mul(diff, diff)
	means := Call("arrayWithConstant",
		Call("length", vals),
		Call("arrayAvg", vals))
	sumSq := Call("arraySum",
		Call("arrayMap", Lambda2("x", "m", body), vals, means))
	return Div(sumSq, Call("length", vals))
}

// medianOverArrayFrag renders Prometheus's `quantile(0.5, values)`
// (prometheus/promql/quantile.go) — the exact type-7/PERCENTILE.INC
// linear-interpolation median — via CH's `quantileExactInclusive(0.5)`
// parameterised aggregate applied to the array literal `arr` through
// `arrayReduce`, the same spelling emitRangeWindowQuantileOverTime's
// literal-phi arm uses. `arr` is any Array(Float64) expression; CH sorts
// internally, so callers pass the raw values (the absolute-deviation
// array for the outer median) unsorted.
//
// `arrayReduce(...)` is a function call, so the result is syntactically
// atomic and needs no wrapping parens as an operand of mad_over_time's
// `x - median` subtraction — unlike the hand-rolled lower/upper blend
// this replaced, whose unwrapped sum silently rebound into the
// subtraction (mad_over_time_even_window.txtar pins the correct
// result).
func medianOverArrayFrag(arr Frag) (Frag, error) {
	const medianPhi = 0.5
	return arrayReduceParametricFrag(chplan.FnQuantile, []Frag{InlineLit(medianPhi)}, arr)
}

// emitRangeWindowTsOfOverTime emits SQL for the experimental timestamp
// `ts_of_*_over_time` family:
//
//   - ts_of_first_over_time(v[r]) → epoch-seconds timestamp of the
//     time-EARLIEST sample in the window.
//   - ts_of_last_over_time(v[r])  → epoch-seconds timestamp of the
//     time-LATEST sample in the window, or 0 for a float-only window whose
//     latest sample lies before the Unix epoch (Prometheus reports the
//     later of the last float's and the last histogram's timestamps, 0
//     when the window holds no histogram).
//   - ts_of_max_over_time(v[r])   → epoch-seconds timestamp of the
//     MAXIMUM-valued sample (argmax; ties resolve to the LAST equal-max
//     sample in time order — Prom's `cur >= maxVal` forward scan).
//   - ts_of_min_over_time(v[r])   → epoch-seconds timestamp of the
//     MINIMUM-valued sample (argmin; ties → last equal-min, Prom's
//     `cur <= minVal`).
//
// Reference: prometheus/promql/functions.go::funcTsOf{First,Last}OverTime
// + compareOverTime(returnTimestamp=true). Prometheus returns the
// millisecond sample timestamp divided by 1000 (epoch seconds, ms
// precision); we mirror with `toFloat64(toUnixTimestamp64Milli(ts)) / 1000`
// so a whole-second seed renders an exact integer and sub-second scrapes
// keep ms precision. These reducers need the per-sample timestamps, so
// they route through the window_pairs path (Array(Tuple(ts, value)))
// rather than the values-only window_vals path. Empty windows are
// dropped (minWindowSize = 1) — Prom's matrix selector excludes
// sample-less series before the function runs.
func (e *emitter) emitRangeWindowTsOfOverTime(r *chplan.RangeWindow) error {
	var tsExpr Frag
	switch r.Func {
	case "ts_of_first_over_time":
		// window_pairs is arraySort-ordered by (ts, value), so element 1
		// is the earliest sample; tuple element 1 is its timestamp.
		tsExpr = tupleTsFrag(Subscript(BareIdent("window_pairs"), InlineLit(int64(1))), r.TimeShiftMillis)
	case "ts_of_last_over_time":
		// Prometheus reports max(tf, th), the later of the last float's
		// and the last histogram's timestamps, each math.MinInt64 for a
		// window holding none of that kind. A float-only window therefore
		// reports its last sample's timestamp, before the Unix epoch too.
		last := Subscript(BareIdent("window_pairs"), Call("length", BareIdent("window_pairs")))
		tsExpr = millisToEpochSecondsFrag(
			tsMillisFrag(Call("tupleElement", last, InlineLit(int64(1))), r.TimeShiftMillis),
		)
	case "ts_of_max_over_time":
		// Timestamp of the max-valued sample; on a value tie the LATEST
		// sample wins (Prom's forward `cur >= maxVal`). See tsOfExtremeFrag
		// for why a composite (value, tsNanos) key is needed (plain CH
		// argMax keeps the FIRST tie, diverging from Prom).
		tsExpr = tsOfExtremeFrag(true, r.TimeShiftMillis)
	case "ts_of_min_over_time":
		// Timestamp of the min-valued sample; latest wins on a value tie
		// (Prom's `cur <= minVal`).
		tsExpr = tsOfExtremeFrag(false, r.TimeShiftMillis)
	default:
		return fmt.Errorf("%w: ts-of-over-time function %q", ErrUnsupported, r.Func)
	}
	return e.emitWindowedArrayPairs(r, tsExpr, 1)
}

// tupleTsFrag renders the epoch-seconds (ms-precision) value of a
// window-pair tuple's timestamp element (tuple element 1, a
// DateTime64(9)): `toFloat64(toUnixTimestamp64Milli(tupleElement(p, 1))) / 1000`.
// Matches Prometheus's `float64(sample.T) / 1000` (T is the ms
// timestamp). Used by ts_of_first.
func tupleTsFrag(pair Frag, shiftMillis int64) Frag {
	ts := Call("tupleElement", pair, InlineLit(int64(1)))
	return tsEpochSecondsFrag(ts, shiftMillis)
}

// tsEpochSecondsFrag renders `toFloat64(toUnixTimestamp64Milli(<ts>)) / 1000`
// — the DateTime64(9) → epoch-seconds (ms-precision) conversion the
// ts_of_*_over_time family returns. toUnixTimestamp64Milli truncates to
// milliseconds first so the result equals Prometheus's millisecond
// `sample.T / 1000` exactly (no DateTime64 nanosecond tail leaking a
// sub-millisecond fraction Prom never sees).
//
// Over a shifted grid ([chplan.RangeWindow.TimeShiftMillis]) the shift is
// subtracted from the Int64 milliseconds before the conversion, so the
// value is Prometheus's own instant even where that instant has no
// DateTime64(9) form: `toFloat64(toUnixTimestamp64Milli(<ts>) - <shift>) / 1000`.
func tsEpochSecondsFrag(ts Frag, shiftMillis int64) Frag {
	return millisToEpochSecondsFrag(tsMillisFrag(ts, shiftMillis))
}

// tsMillisFrag renders the Unix milliseconds Prometheus reports for the
// DateTime64(9) timestamp ts: `toUnixTimestamp64Milli(<ts>)`, minus the
// grid's shift when it carries one.
func tsMillisFrag(ts Frag, shiftMillis int64) Frag {
	millis := ToUnixMillis(ts)
	if shiftMillis != 0 {
		millis = Sub(millis, InlineLit(shiftMillis))
	}
	return millis
}

// millisToEpochSecondsFrag renders Prometheus's `float64(t) / 1000` over
// the Int64 milliseconds millis.
func millisToEpochSecondsFrag(millis Frag) Frag {
	const millisPerSecond = 1000
	return Div(
		Call("toFloat64", millis),
		InlineLit(int64(millisPerSecond)),
	)
}

// tsOfExtremeFrag renders the epoch-seconds timestamp of the
// value-extreme sample in the window via CH's argMax over a COMPOSITE
// (value, timestamp) comparison key, matching Prometheus's tie-break:
//
//	toFloat64(toUnixTimestamp64Milli(
//	  arrayReduce('argMax',
//	              arrayMap(p -> tupleElement(p, 1), window_pairs),       -- the ts to return
//	              arrayMap(p -> (NOT isNaN(<value>), <keyVal>, toUnixTimestamp64Nano(tupleElement(p, 1))), window_pairs)
//	  ))) / 1000
//
// Prometheus's compareOverTime scans the window in time order and
// updates on `cur >= maxVal` (ts_of_max) / `cur <= minVal` (ts_of_min),
// so on a VALUE tie the LATEST sample wins. CH's plain
// `argMax(ts, value)` instead returns the FIRST tie (verified on chDB:
// argMax([10,20,30],[7,9,9]) = 20, not 30), which would diverge from
// Prom. To recover Prom's last-equal tie-break we maximise a composite
// key `(keyVal, tsNanos)`: the timestamp component breaks value ties in
// favour of the larger timestamp, i.e. the time-latest equal-extreme
// sample. ts_of_max uses keyVal = value (maximise value); ts_of_min
// uses keyVal = -value (maximise -value = minimise value), keeping the
// SAME `(…, +tsNanos)` tie component so the latest equal-min wins —
// exactly Prom's `cur <= minVal` forward scan.
//
// A NaN sample never becomes the extreme once a number is in the window
// (Prom replaces a NaN running extreme with the next sample, and a NaN
// candidate fails both comparisons), and a window of NaNs alone reports
// its LATEST sample. ClickHouse ranks a NaN tuple component above every
// number, so the key leads with `NOT isNaN(value)` and carries a NaN's
// value as 0: every number outranks every NaN, and among NaNs only the
// timestamp decides.
func tsOfExtremeFrag(wantMax bool, shiftMillis int64) Frag {
	val := func() Frag { return Call("tupleElement", BareIdent("p"), InlineLit(int64(2))) }
	isNaNVal := func() Frag { return Call("isNaN", val()) }
	signed := val()
	if !wantMax {
		signed = Neg(val())
	}
	keyVal := Call("if", isNaNVal(), InlineLit(float64(0)), signed)
	tsNanos := ToUnixNanos(Call("tupleElement", BareIdent("p"), InlineLit(int64(1))))
	tsArr := Call(
		"arrayMap",
		Lambda1("p", Call("tupleElement", BareIdent("p"), InlineLit(int64(1)))),
		BareIdent("window_pairs"),
	)
	keyArr := Call(
		"arrayMap",
		Lambda1("p", Tuple(Not(isNaNVal()), keyVal, tsNanos)),
		BareIdent("window_pairs"),
	)
	extremeTs := Call("arrayReduce", InlineLit("argMax"), tsArr, keyArr)
	return tsEpochSecondsFrag(extremeTs, shiftMillis)
}

// overTimeDirectAggFrag returns the direct CH group-aggregate Frag for an
// incrementally-reducible *_over_time func that the direct path can render
// BYTE-IDENTICALLY, and whether the func is on the direct-aggregate fast
// path at all.
//
// The aggregate runs over the per-(series[, anchor]) GROUP BY of the
// window-membership rows, so it produces exactly the value the array
// reduce produced over `window_vals` — but with no array materialised:
//
//   - min_over_time   → the NaN-skipping min of Value (arrayMin — a
//     SELECTION, no summation, so the result is the same element regardless
//     of reduction order; both skip a NaN unless every sample is NaN, see
//     nanSkippingExtremeFrag)
//   - max_over_time   → the NaN-skipping max of Value (arrayMax — likewise)
//   - count_over_time → toFloat64(count()) (toFloat64(length(...)) — an
//     exact integer cardinality)
//   - present_over_time → toFloat64(1)    (constant per non-empty group)
//
// count/present are wrapped in toFloat64 so the Value column keeps the
// uniform Float64 wire type chclient.Sample.Value expects (count() is
// UInt64; the CH Go driver refuses to coerce it into *float64 at Scan
// time — same rationale as metricsReducerFrag).
//
// sum_over_time / avg_over_time are deliberately NOT on the direct path
// even though they are incrementally reducible: CH's streaming sum()/avg()
// accumulate floats in scan/merge order, whereas the array path's
// arraySum()/arrayAvg() reduce over the arraySort-by-(ts, value) order.
// Float addition is non-associative, so the two differ in the final ULP on
// non-integer inputs (observed on avg_over_time(rate(...)) where the rate
// values are fractional — `0.14814814814814814` vs `...817`). Keeping them
// on the array path preserves byte-identical results; this optimization is
// pure-performance and must not perturb a single output bit.
//
// quantile/stddev/stdvar/first/last_over_time also return ok=false and
// stay on the array path (see emitRangeWindowOverTime for why).
//
// # Why a factory over the timestamp column rather than a ready Frag
//
// count_over_time is the one member here whose aggregate READS the sample
// timestamp: under chplan.RangeWindow.DistinctSampleRows (cerberus issue
// #2914) it counts distinct (timestamp, value) pairs rather than stored
// rows, which is the same rule windowSamplePairsFrag states for the array
// paths. That column's NAME is not a property of the plan — it depends on
// what the consuming SELECT itself projects — so the aggregate cannot be a
// ready Frag. Two independent things rebind it, and each emitter resolves
// them where it builds:
//
//   - fanoutTsSource, when the INPUT already exposes its timestamps under
//     the fan-out layer's own `anchor_ts` output name (a NESTED matrix).
//   - regroupSampleTsSource, when the CONSUMING SELECT projects the anchor
//     under r.TimestampColumn and would shadow the sample column of that
//     name.
//
// Either one, unhandled, resolves the aggregate against a value that is
// constant per group instead of per sample — silently, with no ClickHouse
// error. Both have been observed as a real wrong answer: a count_over_time
// of 1 where 5 was expected (the first), and distinct VALUES counted in
// place of distinct SAMPLES (the second, cerberus issue #2935).
//
// ReadsTimestamp is what lets an emitter act on that without guessing, and
// is declared beside the Frag that reads it so the two cannot drift.
//
// min / max / present read no timestamp and so ignore the parameter; they
// are also inherently immune to the collapse (repeating a value already in
// the multiset cannot move a minimum, a maximum, or "is the window
// non-empty"), which is why they need no DistinctSampleRows branch at all.
type overTimeDirectAgg struct {
	// Build renders the aggregate against the column named by its argument,
	// which must be the SAMPLE timestamp in scope where the caller places the
	// aggregate.
	Build func(tsCol string) Frag

	// ReadsTimestamp reports whether Build actually references that column.
	//
	// It is the ONE declaration of that fact, because two layers act on it:
	// the aggregate itself, and the emitter that must guarantee the name it
	// hands over still resolves to the sample timestamp there. Splitting it
	// into a separate predicate would let the two drift, which is exactly how
	// the shadowing below went unnoticed.
	ReadsTimestamp bool
}

func overTimeDirectAggFrag(r *chplan.RangeWindow) (overTimeDirectAgg, bool) {
	switch r.Func {
	case "min_over_time":
		return overTimeDirectAgg{Build: func(string) Frag { return nanSkippingExtremeFrag(chplan.FnMin, Col(r.ValueColumn)) }}, true
	case "max_over_time":
		return overTimeDirectAgg{Build: func(string) Frag { return nanSkippingExtremeFrag(chplan.FnMax, Col(r.ValueColumn)) }}, true
	case "count_over_time":
		return overTimeDirectAgg{
			Build: func(tsCol string) Frag {
				if r.DistinctSampleRows {
					// uniqExact over the PAIR, not over the timestamp: a
					// same-timestamp pair carrying different values is two
					// samples (cerberus issue #2905), so counting distinct
					// timestamps would over-collapse it. uniqExact rather than
					// uniq because a sample count is the divisor of every
					// averaging reducer and must be exact, not estimated.
					return Call("toFloat64", Call("uniqExact", Col(tsCol), Col(r.ValueColumn)))
				}
				return Call("toFloat64", Call("count"))
			},
			ReadsTimestamp: r.DistinctSampleRows,
		}, true
	case "present_over_time":
		return overTimeDirectAgg{Build: func(string) Frag { return Call("toFloat64", InlineLit(int64(1))) }}, true
	}
	return overTimeDirectAgg{}, false
}

// emitRangeWindowOverTimeDirect renders an incrementally-reducible
// *_over_time func (see overTimeDirectAggFrag) as a direct CH group
// aggregate over the window-membership rows — no per-window sample array.
//
// Instant mode (OuterRange == 0): the window predicate
// `(end - range, end]` is pushed into a WHERE over the input scan, then a
// single `GROUP BY <series>` applies the direct aggregate. A series with
// no rows in the window produces no group, which matches the array path's
// `WHERE length(window_vals) >= 1` empty-window drop. Compare the old
// shape (groupArray((ts,val)) → arrayFilter → window_vals → arraySum):
//
//	SELECT <series>, <agg(Value)> AS Value
//	FROM (<input>)
//	WHERE <ts> > end - range AND <ts> <= end
//	GROUP BY <series>
//
// Matrix mode (OuterRange > 0) is delegated to the matrix variant.
func (e *emitter) emitRangeWindowOverTimeDirect(r *chplan.RangeWindow, agg overTimeDirectAgg) error {
	if r.TimestampColumn == "" {
		return fmt.Errorf("%w: RangeWindow.TimestampColumn unset", ErrUnsupported)
	}
	if r.ValueColumn == "" {
		return fmt.Errorf("%w: RangeWindow.ValueColumn unset", ErrUnsupported)
	}
	if r.OuterRange > 0 && r.Step <= 0 {
		return fmt.Errorf("%w: RangeWindow.OuterRange > 0 requires Step > 0", ErrUnsupported)
	}

	// Memory-bounded fused path for PromQL subqueries
	// `<reducer>(rate|increase|delta(m[range])[outer:step])`: collapse the
	// inner matrix regroup + outer reducer regroup into a single
	// `GROUP BY <series>` over one per-series samples array (see
	// range_window_fused.go). Non-fusible shapes fall through unchanged.
	//
	// This is attempted BEFORE the matrix delegation below, not after: a
	// `/api/v1/query_range` outer reducer is exactly the shape whose inner
	// matrix is widened to the whole request window and therefore the shape
	// that most needs never to materialise it (#1505).
	if handled, err := e.tryEmitFusedSubquery(r); handled || err != nil {
		return err
	}

	if r.OuterRange > 0 {
		return e.emitRangeWindowOverTimeDirectMatrix(r, agg)
	}
	return e.emitRangeWindowOverTimeDirectInstant(r, agg)
}

// emitRangeWindowOverTimeDirectInstant is the OuterRange == 0 variant of
// emitRangeWindowOverTimeDirect — the single-anchor shape described there,
// split out so the fused emitter's differential coverage can render the
// materialized shape a fusible instant subquery would otherwise never reach.
func (e *emitter) emitRangeWindowOverTimeDirectInstant(r *chplan.RangeWindow, agg overTimeDirectAgg) error {
	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	inner, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}

	sb := NewQuery().From(inner)
	sb.Select(groupFrags...)
	// No fan-out layer in the instant shape, so the sample timestamp is the
	// child schema's RoleTimestamp (see overTimeDirectAggFrag).
	sb.Select(As(agg.Build(rangeWindowInputTimestampColumn(r)), r.ValueColumn))
	// The (end - range, end] window predicate the array path applied via
	// arrayFilter over the (ts, value) tuples becomes a row-level WHERE:
	// left-open / right-closed, identical bounds. This direct path is an
	// instant windowed-array leaf too (IsInstantWindowedLeaf), so it shares
	// the fail-closed contract — refuse to emit an unbounded scan unless the
	// IR scan-time bound was established.
	if err := requireInstantScanBound(r); err != nil {
		return err
	}
	winStart := Sub(end, Call("toIntervalNanosecond", InlineLit(rangeNS)))
	sb.Where(
		Gt(Col(rangeWindowInputTimestampColumn(r)), winStart),
		Lte(Col(rangeWindowInputTimestampColumn(r)), end),
	)
	sb.GroupBy(groupFrags...)

	return e.emitSelect(sb)
}

// emitRangeWindowOverTimeDirectMatrix is the OuterRange > 0 variant of
// emitRangeWindowOverTimeDirect: each series emits one row per anchor
// (across [End-OuterRange, End] spaced by Step, end-inclusive) whose
// window holds at least one sample. The sample-side arrayJoin fanout (the
// membership mechanism — each input row fans across only the anchors
// whose `(anchor - range, anchor]` window contains its timestamp; see
// sampleAnchorFanoutFrag) is kept; the per-(series, anchor) regroup
// applies the direct aggregate INSTEAD of rebuilding the window array via
// groupArray + arraySort + window_vals. Anchors whose window is empty
// produce no group (matching the array path's empty-window drop). A
// StepAlign window anchors on the epoch-aligned grid ([stepAlignGrid]), as
// the windowed-array matrix emitters do.
//
// SQL skeleton (with N = OuterRange/Step + 1):
//
//	SELECT <series>, anchor_ts, anchor_ts AS <ts>, <agg(Value)> AS Value
//	FROM (
//	  SELECT <series>, <ts>, Value,
//	    arrayJoin(arrayMap(i -> <end> - toIntervalNanosecond(i * <step_ns>),
//	              range(<covered-anchor index bounds>))) AS anchor_ts
//	  FROM (<input>)
//	)
//	GROUP BY <series>, anchor_ts
func (e *emitter) emitRangeWindowOverTimeDirectMatrix(r *chplan.RangeWindow, agg overTimeDirectAgg) error {
	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	stepNS := r.Step.Nanoseconds()
	numAnchors := outerAnchorCount(r)
	end, numAnchors = stepAlignGrid(r, end, stepNS, numAnchors)
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innerSub, srcTs := fanoutTsSource(innerSub, rangeWindowInputTimestampColumn(r))
	innerSub, srcTs = regroupSampleTsSource(innerSub, srcTs, r, agg)

	// Sample-fanout SELECT — one row per (sample, covered anchor).
	fanout := NewQuery().From(innerSub)
	fanout.Select(groupFrags...)
	fanout.Select(Col(srcTs))
	fanout.Select(Col(r.ValueColumn))
	fanout.Select(As(
		sampleAnchorFanoutFrag(end, Col(srcTs), stepNS, rangeNS, numAnchors),
		RangeWindowAnchorAlias,
	))
	maybePushInnerScanTimeBounds(fanout, r, srcTs, rangeNS)

	// Regroup SELECT — direct aggregate per (series, anchor). No array.
	regroup := NewQuery().From(fanout.Frag())
	regroup.Select(groupFrags...)
	regroup.Select(Col(RangeWindowAnchorAlias))
	// Surface anchor_ts under the schema timestamp column so a wrapping
	// Aggregate's per-step GROUP BY (ColumnRef{TimestampColumn}) resolves
	// — mirrors emitWindowedArrayMatrix's outer projection. See
	// projectAnchorAsTimestampColumn for the anchor_ts-as-TimestampColumn
	// fallback.
	projectAnchorAsTimestampColumn(regroup, r)
	// The aggregate is built against srcTs — the timestamp column that is
	// still the SAMPLE's own where this SELECT places the aggregate, after
	// both renames above. min / max / present read no timestamp and are
	// indifferent to it; count_over_time under DistinctSampleRows does read
	// it — see regroupSampleTsSource for what would shadow it otherwise.
	regroup.Select(As(agg.Build(srcTs), r.ValueColumn))
	regroupKeys := make([]Frag, 0, len(groupFrags)+1)
	regroupKeys = append(regroupKeys, groupFrags...)
	regroupKeys = append(regroupKeys, Col(RangeWindowAnchorAlias))
	regroup.GroupBy(regroupKeys...)

	return e.emitSelect(regroup)
}

// emitRangeWindowDeriv emits SQL for `deriv(v[range])`.
//
// PromQL: returns the per-second slope of a least-squares linear fit
// over the samples in the window. The fit's x-axis is the per-sample
// seconds-from-anchor (negative-going as you walk backwards in time);
// the y-axis is the sample value. We piggy-back on the same
// `simpleLinearRegression` aggregate used by predict_linear and pull
// out tuple element 2 (the slope; element 1 is the intercept).
//
// PromQL behaviour: < 2 samples in the window → drop the series (Prom
// emits no sample). We emit NaN there; the engine layer treats NaN as
// "drop". Additionally, the outer SELECT gets `WHERE length(window_pairs) >= 2`
// so single-sample series don't reach the projection.
//
// Mirrors emitRangeWindowPredictLinear's structure — same xs/ys
// arrayMap construction, same `simpleLinearRegression` arrayReduce
// idiom — but pulls slope only (no `+ slope * t` horizon arithmetic
// and no t scalar).
func (e *emitter) emitRangeWindowDeriv(r *chplan.RangeWindow) error {
	// In matrix mode each row's anchor is `anchor_ts` from the arrayJoin
	// fanout; in instant mode it's r.End (or now64(9) for zero-time).
	// Use the factory form so the per-sample seconds-from-anchor
	// computation references the correct per-row anchor.
	writer := func(anchor Frag) Frag {
		slope := Call("tupleElement", windowPairsSLRFrag(anchor), InlineLit(int64(1)))
		return Call(
			"if",
			Gt(Call("length", BareIdent("window_pairs")), InlineLit(int64(1))),
			slope,
			BareIdent("nan"),
		)
	}
	return e.emitWindowedArrayPairsAnchored(r, writer, 2)
}

// Prometheus's integral() quadrature strategies, the values of its optional
// second argument.
const (
	integralLeftPoint   = 0
	integralRightPoint  = 1
	integralTrapezoidal = 2
)

// emitRangeWindowIntegral emits SQL for `integral(v[range], strategy)`, the
// discrete integral of the window's float samples over time, as
// Prometheus's funcIntegral computes it:
//
//   - each adjacent sample pair (prev, curr) contributes
//     value * (curr.T - prev.T) in seconds, where value is prev's value
//     (left-point, strategy 0), curr's (right-point, 1) or their mean
//     (trapezoidal, 2, the default);
//   - a NaN value counts as zero;
//   - the trapezoidal mean is the compensated sum prev + curr halved, or
//     the compensated sum prev/2 + curr/2 when two finite values overflow;
//   - the contributions and their compensations are summed with
//     Prometheus's kahansum.Inc ([kahanIncFrag]), and the answer is the
//     sum plus its compensation, or the sum alone when it is infinite;
//   - a window of one sample answers 0, an empty window no sample.
//
// The strategy is r.Scalars[0] or r.ScalarExprs[0], absent for the
// one-argument form. A strategy that is not a whole number in [0, 2] is the
// trapezoidal rule, as Prometheus falls back to it (with a warning).
func (e *emitter) emitRangeWindowIntegral(r *chplan.RangeWindow) error {
	var strategy Frag
	switch {
	case len(r.ScalarExprs) == 1:
		sExpr := r.ScalarExprs[0]
		strategy = func(b *Builder) { _ = b.Expr(sExpr) }
	case len(r.Scalars) == 1:
		v := r.Scalars[0]
		strategy = func(b *Builder) { b.Arg(v) }
	case len(r.Scalars)+len(r.ScalarExprs) == 0:
		strategy = InlineLit(int64(integralTrapezoidal))
	default:
		return fmt.Errorf("%w: integral takes at most 1 scalar (strategy), got %d literals + %d exprs",
			ErrUnsupported, len(r.Scalars), len(r.ScalarExprs))
	}
	validStrategy := And(
		Call("isFinite", strategy),
		Eq(strategy, Call("trunc", strategy)),
		Gte(strategy, InlineLit(int64(integralLeftPoint))),
		Lte(strategy, InlineLit(int64(integralTrapezoidal))),
	)
	effective := If(validStrategy, strategy, InlineLit(int64(integralTrapezoidal)))
	nanAsZero := func(pair string) Frag {
		v := Call("tupleElement", BareIdent(pair), InlineLit(int64(2)))
		return If(Call("isNaN", v), zeroFloat64(), v)
	}
	prev, curr := nanAsZero("p"), nanAsZero("c")
	half := InlineLit(float64(2))
	// The trapezoid's (value, compensation): Prometheus's
	// kahansum.Inc(curr, prev, 0) halved, or kahansum.Inc(curr/2, prev/2, 0)
	// for two finite values whose sum overflows.
	halved := func(t Frag) Frag {
		return Call(
			"tuple",
			Div(Call("tupleElement", t, InlineLit(int64(1))), half),
			Div(Call("tupleElement", t, InlineLit(int64(2))), half),
		)
	}
	trapezoid := If(
		And(Call("isInfinite", Paren(Add(prev, curr))), Call("isFinite", prev), Call("isFinite", curr)),
		kahanIncFrag(Div(curr, half), Div(prev, half), zeroFloat64()),
		halved(kahanIncFrag(curr, prev, zeroFloat64())),
	)
	dt := secondsBetweenFrag(
		Call("tupleElement", BareIdent("p"), InlineLit(int64(1))),
		Call("tupleElement", BareIdent("c"), InlineLit(int64(1))),
	)
	// Each pair's (value, compensation) and its seconds apart.
	term := Call(
		"multiIf",
		Eq(effective, InlineLit(int64(integralLeftPoint))), Call("tuple", prev, zeroFloat64()),
		Eq(effective, InlineLit(int64(integralRightPoint))), Call("tuple", curr, zeroFloat64()),
		trapezoid,
	)
	pairs := func(body Frag) Frag {
		return Call(
			"arrayMap", Lambda2("p", "c", body),
			Call("arrayPopBack", BareIdent("window_pairs")),
			Call("arrayPopFront", BareIdent("window_pairs")),
		)
	}
	// sum, c = kahansum.Inc(value*dt, sum, c + compensation*dt), per pair.
	acc := func(n int64) Frag { return Call("tupleElement", BareIdent("acc"), InlineLit(n)) }
	v := func(n int64) Frag { return Call("tupleElement", BareIdent("v"), InlineLit(n)) }
	step := func(b *Builder) {
		b.Lambda([]string{"acc", "v", "d"}, func(b *Builder) {
			kahanIncFrag(Mul(v(1), BareIdent("d")), acc(1), Add(acc(2), Mul(v(2), BareIdent("d"))))(b)
		})
	}
	folded := Call("arrayFold", step, pairs(term), pairs(dt), Call("tuple", zeroFloat64(), zeroFloat64()))
	sum := Call("tupleElement", folded, InlineLit(int64(1)))
	value := If(
		Call("isInfinite", sum),
		sum,
		Add(sum, Call("tupleElement", folded, InlineLit(int64(2)))),
	)
	return e.emitWindowedArrayPairs(r, value, 1)
}

// kahanIncFrag renders Prometheus's kahansum.Inc(inc, sum, c) as a
// (sum, compensation) tuple: t = sum + inc, and the compensation grows by
// the rounding error of that addition, taken from the larger operand
// (Neumaier's variant), or resets to 0 when t is infinite.
func kahanIncFrag(inc, sum, c Frag) Frag {
	t := Paren(Add(sum, inc))
	return Call(
		"tuple",
		t,
		Call(
			"multiIf",
			Call("isInfinite", t), zeroFloat64(),
			Gte(Call("abs", sum), Call("abs", inc)), Add(c, Paren(Add(Paren(Sub(sum, t)), inc))),
			Add(c, Paren(Add(Paren(Sub(inc, t)), sum))),
		),
	)
}

// zeroFloat64 renders a Float64 zero, so the branches of a conditional over
// (sum, compensation) tuples share one type.
func zeroFloat64() Frag {
	return Call("toFloat64", InlineLit(int64(0)))
}

// emitRangeWindowResets emits SQL for `resets(v[range])`.
//
// PromQL: returns the count of counter-reset events in the window — a
// reset is any adjacent pair (prev, curr) where `curr < prev`. The
// result is rendered as a Float64 to match the wire type the engine
// projects.
//
// Empty window → drop the series (Prom emits no sample). Single-sample
// windows render 0 (no adjacent pairs to compare). The outer SELECT
// drops empty-window rows via `WHERE length(window_vals) >= 1`.
//
// Implementation: the standard arrayPopBack/arrayPopFront sandwich
// gives parallel `prev` / `curr` lists; an arrayMap with a per-pair
// `if(curr < prev, 1, 0)` indicator + arraySum reduces to the count.
//
// Float-only is intentionally complete, not partial. Upstream's
// funcResets (promql/functions.go, github.com/tsouza/prometheus fork)
// counts three conditions: a float-float pair with curr < prev (the one
// this emitter implements), a float<->histogram type transition
// (always a reset), and a histogram-histogram pair where
// curr.H.DetectReset(prev.H) fires (bucket count or schema/count
// regressing). Conditions 2 and 3 need a histogram-shaped sample to ever
// occur, and no lowering path can produce one HERE — which is a
// statement about this emitter's INPUT, not about what cerberus answers.
//
// `resets()` over an exponential-histogram selector IS answered, by
// internal/promql/histogram_native_resets.go. That lowering never builds
// a chplan.RangeWindow: it reduces the window with an Aggregate whose
// groupArrays feed the whole-histogram reset mask
// (histogram_native_reset.go, reference's DetectReset transcribed) and
// caps the result with a Project, so condition 3 is implemented in the
// plan rather than in this emitter and no histogram-valued window ever
// arrives at `window_vals`. Condition 2 stays unreachable everywhere:
// floats and exponential histograms live in disjoint tables, so a single
// series cannot mix the two sample kinds in cerberus's storage model.
//
// Classic-histogram `_bucket{le=...}` selectors don't need the extra
// conditions either — wrapHistogramBucketFanout already fans each `le`
// bucket into its own independent float series, so condition 1 alone
// answers correctly. Every RangeWindow{Func: "resets"} this emitter (and
// its native-grid counterpart, timeSeriesResetsToGrid in
// range_window_grid_native.go — itself a ClickHouse builtin with no
// histogram-valued signature) ever receives is therefore float-only by
// construction. See #1493 (closed) for the exact 3-condition kernel spec
// above, and #1772 (closed by the native lowering) for the shape that
// used to be rejected here.
func (e *emitter) emitRangeWindowResets(r *chplan.RangeWindow) error {
	if r.LagAdjacency {
		return e.emitRangeWindowResetsLagAdjacency(r)
	}
	value := Cast(
		Call(
			"arraySum",
			Call(
				"arrayMap",
				Lambda2("p", "c", If(
					Lt(BareIdent("c"), BareIdent("p")),
					InlineLit(int64(1)),
					InlineLit(int64(0)),
				)),
				Call("arrayPopBack", BareIdent("window_vals")),
				Call("arrayPopFront", BareIdent("window_vals")),
			),
		),
		"Float64",
	)
	return e.emitWindowedArray(r, value, 1)
}

// emitRangeWindowChanges emits SQL for `changes(v[range])`.
//
// PromQL: returns the count of value changes in the window — any
// adjacent pair (prev, curr) where `curr != prev`. Like resets, the
// result is a Float64 count.
//
// Empty window → drop the series. Single-sample windows render 0
// (no adjacent pairs). The outer SELECT drops empty-window rows via
// `WHERE length(window_vals) >= 1`.
//
// Implementation mirrors emitRangeWindowResets but with `c != p AND NOT
// (isNaN(c) AND isNaN(p))` as the per-pair indicator — matching Prom's
// funcChanges, whose `!(NaN(curr) && NaN(prev))` carve-out means a
// NaN-on-both-sides pair is never counted as a change (see #1489). A
// NaN paired with a finite value IS still a change on both sides: `!=`
// already evaluates true there (IEEE-754, both in Go and ClickHouse),
// so the carve-out only needs to suppress the both-NaN case.
func (e *emitter) emitRangeWindowChanges(r *chplan.RangeWindow) error {
	if r.LagAdjacency {
		return e.emitRangeWindowChangesLagAdjacency(r)
	}
	value := Cast(
		Call(
			"arraySum",
			Call(
				"arrayMap",
				Lambda2("p", "c", If(
					And(
						Neq(BareIdent("c"), BareIdent("p")),
						Not(Paren(And(Call("isNaN", BareIdent("c")), Call("isNaN", BareIdent("p"))))),
					),
					InlineLit(int64(1)),
					InlineLit(int64(0)),
				)),
				Call("arrayPopBack", BareIdent("window_vals")),
				Call("arrayPopFront", BareIdent("window_vals")),
			),
		),
		"Float64",
	)
	return e.emitWindowedArray(r, value, 1)
}

// emitRangeWindowDelta emits SQL for `delta(v[range])`: the
// extrapolation-corrected difference between the LAST and FIRST samples
// in the window. Unlike `increase`, delta is meant for gauges (no
// counter-reset arithmetic and no clamp-to-zero), but it still receives
// the same boundary-extrapolation correction Prom applies via its
// shared `extrapolatedRate(isCounter=false, isRate=false)` helper.
//
// PromQL `delta` returns NaN when the window holds fewer than 2
// samples — same as Prom's `funcDelta`.
func (e *emitter) emitRangeWindowDelta(r *chplan.RangeWindow) error {
	if r.FixedAccumulatorExtrapolated {
		return e.emitFixedAccumulatorExtrapolatedMatrix(r, extrapolationKindDelta)
	}
	return e.emitWindowedArrayExtrapolated(r, extrapolationKindDelta)
}

// emitRangeWindowIDelta emits SQL for `idelta(v[range])`: the
// difference between the LAST TWO samples in the window. Like
// `delta`, no counter-reset arithmetic.
//
// `idelta` returns NaN when the window holds fewer than 2 samples
// (matches Prom's `funcIdelta`).
func (e *emitter) emitRangeWindowIDelta(r *chplan.RangeWindow) error {
	if r.LagAdjacency {
		return e.emitRangeWindowIDeltaLagAdjacency(r)
	}
	n := Call("length", BareIdent("window_vals"))
	last := Subscript(BareIdent("window_vals"), n)
	prev := Subscript(BareIdent("window_vals"), Sub(n, InlineLit(int64(1))))
	expr := Call(
		"if",
		Gt(n, InlineLit(int64(1))),
		Sub(last, prev),
		BareIdent("nan"),
	)
	// PromQL idelta drops series whose window holds fewer than 2
	// samples (matches Prom's funcIdelta).
	return e.emitWindowedArray(r, expr, 2)
}

// emitRangeWindowIRate emits SQL for `irate(v[range])`: per-second
// instantaneous rate using ONLY the last two samples in the window.
//
//	irate = <pair increase> / (last_ts - prev_ts)
//
// The numerator is the pair's increase under the series' own
// AggregationTemporality (CounterOrDeltaPairDelta: the counter-reset-aware
// `if(c < p, c, c - p)` for a CUMULATIVE counter, the raw `c` for a DELTA
// one) and the denominator is the time between the two samples in
// seconds. PromQL's `funcIrate` returns NaN if there are fewer than 2
// samples in the window.
func (e *emitter) emitRangeWindowIRate(r *chplan.RangeWindow) error {
	if r.LagAdjacency {
		return e.emitRangeWindowIRateLagAdjacency(r)
	}
	// We need both the last two values and the last two timestamps,
	// so reach for `window_pairs` (Array(Tuple(ts, value))) via
	// emitWindowedArrayPairs rather than the values-only
	// emitWindowedArray path. PromQL irate drops series whose window
	// holds fewer than 2 samples (matches Prom's funcIrate).
	return e.emitWindowedArrayPairs(r, irateValueFrag(windowTemporalityRef(r)), 2)
}

// irateValueExpr renders the irate per-window value expression. Operates
// on `window_pairs` (Array(Tuple(DateTime64(9), Float64))). The two
// most recent samples are at positions length(window_pairs) - 1 and
// length(window_pairs); the rate is that pair's temporality-aware
// increase divided by the per-sample interval in seconds.
//
// temporality is the windowTemporalityAlias reference when the window's
// Input carries an AggregationTemporality column, nil otherwise — see
// CounterOrDeltaPairDelta for what each branch computes and why a DELTA
// counter's numerator is the raw current sample.
//
// CH note: dateDiff('second', earlier, later) returns an Int32 that
// loses sub-second precision. For sub-second sample intervals (rare
// in PromQL but possible with high-resolution scrapes), the
// dateDiff('nanosecond', earlier, later) flavour returns the gap in
// nanoseconds; divide by 1e9 to get fractional seconds. We use the
// nanosecond flavour so the result agrees with Prometheus's
// nanosecond-precision arithmetic.
func irateValueFrag(temporality Frag) Frag {
	wp := BareIdent("window_pairs")
	n := Call("length", wp)
	lastPair := func() Frag { return Subscript(wp, n) }
	prevPair := func() Frag { return Subscript(wp, Sub(n, InlineLit(int64(1)))) }
	lastVal := func() Frag { return Call("tupleElement", lastPair(), InlineLit(int64(2))) }
	prevVal := func() Frag { return Call("tupleElement", prevPair(), InlineLit(int64(2))) }
	lastTs := Call("tupleElement", lastPair(), InlineLit(int64(1)))
	prevTs := Call("tupleElement", prevPair(), InlineLit(int64(1)))
	// dateDiff('nanosecond', earlier, later) returns Int64.
	dt := func() Frag { return Call("dateDiff", InlineLit("nanosecond"), prevTs, lastTs) }
	// The pair's increase under the series' own temporality: the
	// counter-reset-aware difference for a CUMULATIVE counter (if the value
	// dropped, treat it as a reset and take the raw last value), the raw
	// last value for a DELTA one.
	delta := CounterOrDeltaPairDelta(prevVal, lastVal, temporality)
	// Guard against zero-second interval (two samples at the same
	// nanosecond) — return NaN rather than divide-by-zero.
	return Call(
		"if",
		And(Gt(n, InlineLit(int64(1))), Gt(dt(), InlineLit(int64(0)))),
		Div(Paren(delta), Paren(Div(Paren(dt()), BareIdent("1e9")))),
		BareIdent("nan"),
	)
}

// emitRangeWindowQuantileOverTime emits SQL for
// `quantile_over_time(phi, v[range])`.
//
// Literal phi (RangeWindow.Scalars[0]) feeds CH's parameterised
// `quantileExactInclusive(<phi>)(<arg>)` aggregate via `arrayReduce` —
// the only way to apply a parameterised aggregate to an array literal
// inside a SELECT expression without re-introducing an outer GROUP BY.
// Phi is rendered inline as a CH literal (query shape, not user data).
// quantileExactInclusive is CH's exact type-7/PERCENTILE.INC
// interpolation — the same algorithm as the computed-phi tower below —
// so the literal and computed arms agree by construction.
//
// Computed phi (RangeWindow.ScalarExprs[0] — `quantile_over_time(
// scalar(x), v[r])`) cannot ride arrayReduce's string-typed aggregate
// name, so the emitter renders Prometheus's quantile() interpolation
// (prometheus/promql/quantile.go) directly over the sorted window:
//
//	rank  = phi * (N - 1)
//	lower = sorted[floor(rank)]        (0-based)
//	upper = sorted[min(N-1, floor(rank)+1)]
//	value = lower*(1-weight) + upper*weight, weight = rank-floor(rank)
//
// with the runtime domain rules Prom applies before interpolating:
// NaN phi → NaN, phi < 0 → -Inf, phi > 1 → +Inf. (The literal path
// resolves the same rules at lowering time via outOfRangePhiInf.)
//
// PromQL drops series when the window is empty (matches Prom's
// funcQuantileOverTime).
func (e *emitter) emitRangeWindowQuantileOverTime(r *chplan.RangeWindow) error {
	if len(r.ScalarExprs) == 1 {
		phiE := r.ScalarExprs[0]
		// Linear-interpolation quantile over the sorted window, computed-phi
		// path. Mirrors Prom's quantile() helper: rank = phi*(n-1), the
		// value is the lower / upper sorted samples blended by the
		// fractional part of rank, with out-of-range phi mapping to
		// ±Inf / NaN (matches the literal-phi outOfRangePhiInf rules).
		phi := func(b *Builder) { _ = b.Expr(phiE) }
		sorted := Call("arraySort", BareIdent("window_vals"))
		nMinus := Call("toFloat64", Sub(Call("length", BareIdent("window_vals")), InlineLit(int64(1))))
		// CH evaluates each Frag fresh on every render, so rank / floorRank
		// are factories: rank = (phi * (n-1)); floorRank = floor(rank).
		rank := func() Frag { return Paren(Mul(phi, nMinus)) }
		floorRank := func() Frag { return Call("floor", rank()) }
		// 1-based CH array indices: lower = toUInt32(floor(rank)) + 1;
		// upper = toUInt32(least(n-1, floor(rank) + 1)) + 1.
		lowerIdx := Add(Call("toUInt32", floorRank()), InlineLit(int64(1)))
		upperIdx := Add(
			Call("toUInt32", Call("least", nMinus, Add(floorRank(), InlineLit(int64(1))))),
			InlineLit(int64(1)),
		)
		// weight = rank - floor(rank); blend = lower*(1-weight) + upper*weight.
		weight := func() Frag { return Paren(Sub(rank(), floorRank())) }
		lowerTerm := Mul(Subscript(sorted, lowerIdx), Paren(Sub(InlineLit(int64(1)), weight())))
		upperTerm := Mul(Subscript(sorted, upperIdx), weight())
		interp := Add(lowerTerm, upperTerm)
		frag := Call(
			"multiIf",
			Call("isNaN", phi), BareIdent("nan"),
			Lt(phi, InlineLit(int64(0))), InlineLit(math.Inf(-1)),
			Gt(phi, InlineLit(int64(1))), InlineLit(math.Inf(+1)),
			interp,
		)
		return e.emitWindowedArray(r, frag, 1)
	}
	if len(r.Scalars) != 1 {
		return fmt.Errorf("%w: quantile_over_time requires 1 scalar (phi), got %d", ErrUnsupported, len(r.Scalars))
	}
	phi := r.Scalars[0]
	// arrayReduce('quantileExactInclusive(<phi>)', window_vals) — the
	// literal-phi path; the aggregate name carries phi inline, so it rides
	// InlineLit as a single quoted string. The name itself comes from the
	// FnQuantile resolution entry via arrayReduceParametricFrag rather than
	// being retyped here. Empty window drops the series (nan).
	q, err := arrayReduceParametricFrag(chplan.FnQuantile, []Frag{InlineLit(phi)}, BareIdent("window_vals"))
	if err != nil {
		return err
	}
	frag := Call(
		"if",
		Gt(Call("length", BareIdent("window_vals")), InlineLit(int64(0))),
		q,
		BareIdent("nan"),
	)
	return e.emitWindowedArray(r, frag, 1)
}

// extrapolationKind selects the per-function flavour of Prom's shared
// `extrapolatedRate` helper. rate / increase / delta all funnel
// through the same boundary-extrapolation arithmetic but differ in
//
//  1. whether the raw window value is `counter_delta` (counter-reset
//     aware: rate / increase) or `last_val - first_val` (gauge: delta),
//  2. whether the counter clamp-to-zero shortcut runs (rate / increase
//     only — Prom's isCounter branch), and
//  3. whether the factor is per-second (rate only — Prom's isRate
//     branch).
//
// Mirrors prometheus/promql/functions.go::extrapolatedRate (the helper
// funcDelta / funcRate / funcIncrease share).
type extrapolationKind int

const (
	// extrapolationKindRate matches `funcRate(...) = extrapolatedRate(isCounter=true, isRate=true)`.
	extrapolationKindRate extrapolationKind = iota
	// extrapolationKindIncrease matches `funcIncrease(...) = extrapolatedRate(isCounter=true, isRate=false)`.
	extrapolationKindIncrease
	// extrapolationKindDelta matches `funcDelta(...) = extrapolatedRate(isCounter=false, isRate=false)`.
	extrapolationKindDelta
)

// isCounter reports whether the raw window value runs through Prom's
// counter-reset-aware delta + clamp-to-zero shortcut (rate / increase)
// or stays as a straight gauge delta (delta).
func (k extrapolationKind) isCounter() bool {
	return k == extrapolationKindRate || k == extrapolationKindIncrease
}

// isRate reports whether the extrapolation factor is per-second
// (only `rate` divides through `r.Range.Seconds()` at the end).
func (k extrapolationKind) isRate() bool { return k == extrapolationKindRate }

// deltaPrefixLookbackKey is the unexported context key carrying the
// operator-configured DELTA-temporality prefix-reconstruction lookback bound
// (config.Config.DeltaPrefixLookback / CERBERUS_DELTA_PREFIX_LOOKBACK) into
// the emit chokepoint. See deltaPrefixLookbackFromCtx.
type deltaPrefixLookbackKey struct{}

// defaultDeltaPrefixLookback is the fallback bound instantDeltaPrefixSource /
// emitWindowedArrayExtrapolatedMatrix apply when the caller never threaded
// WithDeltaPrefixLookback — the spec/golden lane, property tests, and any
// other caller of chsql.Emit outside internal/engine's wiring. It is
// deliberately the SAME value as config.defaultDeltaPrefixLookback (kept as
// an independent constant: chsql may not import internal/config, see
// .go-arch-lint.yml) so a plan built outside the engine's config wiring still
// gets the production-representative bounded scan rather than silently
// reverting to the pre-fix unbounded read. Production always threads an
// explicit value via internal/engine (config.Config.DeltaPrefixLookback,
// itself defaulting to this same 24h) — this constant is what the emitter
// falls back to only when nothing threaded the context value at all.
const defaultDeltaPrefixLookback = 24 * time.Hour

// WithDeltaPrefixLookback returns ctx carrying d as the explicit
// DELTA-temporality prefix-reconstruction lookback bound. Unlike
// WithSpansTable's empty-string no-op, a zero d IS meaningful here — it is
// the operator's explicit opt-out (CERBERUS_DELTA_PREFIX_LOOKBACK=0),
// restoring the exact pre-fix unbounded scan — so this always stamps ctx
// rather than leaving it unchanged on the zero value.
func WithDeltaPrefixLookback(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, deltaPrefixLookbackKey{}, d)
}

// deltaPrefixLookbackFromCtx recovers the bound WithDeltaPrefixLookback set,
// or defaultDeltaPrefixLookback when the caller never threaded one. The type
// assertion's ok correctly distinguishes "never set" (falls back to the
// default) from "explicitly set to the zero value" (an honored 0 —
// disabled), because context.WithValue was actually called in the latter
// case.
func deltaPrefixLookbackFromCtx(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(deltaPrefixLookbackKey{}).(time.Duration); ok {
		return d
	}
	return defaultDeltaPrefixLookback
}

// deltaPrefixReadEnabledKey is the unexported context key carrying the
// operator's explicit "the DELTA-prefix aggregate table is provisioned AND
// its one-time backfill is complete AND verified" declaration (cerberus
// issue #2389) into the emit chokepoint. See WithDeltaPrefixReadEnabled /
// deltaPrefixReadEnabledFromCtx and config.Config.DeltaPrefixReadEnabled's
// doc for why this is a DELIBERATELY SEPARATE knob from
// CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED (which only says the table + MV
// exist, not that historical data has been backfilled into them).
type deltaPrefixReadEnabledKey struct{}

// WithDeltaPrefixReadEnabled returns ctx carrying enabled as the query-path
// consumption gate for the exact, retention-independent DELTA-prefix
// aggregate mechanism (deltaPrefixAggregateSource). false (the default when
// nothing threads this at all — see deltaPrefixReadEnabledFromCtx) keeps
// every emitted query on today's instantDeltaPrefixSource-only,
// CERBERUS_DELTA_PREFIX_LOOKBACK-bounded approximation, byte-identical to
// pre-#2389 behaviour: this is what makes the new mechanism strictly
// opt-in.
func WithDeltaPrefixReadEnabled(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, deltaPrefixReadEnabledKey{}, enabled)
}

// deltaPrefixReadEnabledFromCtx recovers the bound WithDeltaPrefixReadEnabled
// set, or false when the caller never threaded one — the fail-closed
// default: a plan built outside internal/engine's wiring (the spec/golden
// lane, property tests, any other direct chsql.Emit caller) never takes the
// new aggregate-table path by accident.
func deltaPrefixReadEnabledFromCtx(ctx context.Context) bool {
	enabled, _ := ctx.Value(deltaPrefixReadEnabledKey{}).(bool)
	return enabled
}

// deltaPrefixLowerBoundFrag returns the `<tsCol> > <rangeStart> -
// toIntervalNanosecond(<lookbackNS>)` predicate that bounds a DELTA-
// temporality prefix-reconstruction scan, or nil when lookbackNS == 0 (the
// operator's explicit opt-out — see WithDeltaPrefixLookback), in which case
// the caller renders the exact pre-fix unbounded scan.
func deltaPrefixLowerBoundFrag(tsCol, rangeStart Frag, lookbackNS int64) Frag {
	if lookbackNS == 0 {
		return nil
	}
	return Gt(tsCol, Sub(rangeStart, Call("toIntervalNanosecond", InlineLit(lookbackNS))))
}

// deltaPresenceGuardFrag returns a scalar-subquery predicate that is TRUE only
// when at least one row inside the eval window carries DELTA temporality, or
// nil when the plan has no temporality column to test.
//
// It exists because the prefix-reconstruction scans below are pure waste on a
// CUMULATIVE-only metric: deltaFirstValFrag substitutes the reconstructed level
// ONLY for a series whose own per-series temporality is DELTA, so when no row in
// the window is DELTA no series can consume the prefix and its entire scan is
// computed and then discarded. Filtering the prefix scan by
// `AggregationTemporality = DELTA` directly does NOT help — that column carries
// no skip index, so ClickHouse still reads every granule to evaluate it.
//
// A SCALAR subquery does help, and that difference is the whole point:
// ClickHouse evaluates an uncorrelated scalar subquery once and substitutes the
// result as a literal, so on a CUMULATIVE-only metric the predicate folds to a
// constant false and the prefix scan is pruned entirely rather than filtered
// row-by-row. Measured against ClickHouse 26.6 on a 147M-row counter (44.5k
// series, 100% CUMULATIVE): 19,427,587 rows /
// 4,009 marks unguarded vs 107,511 rows / 24 marks guarded — a 181x reduction,
// with the guard's own scan confined to the eval window it already reads.
//
// The predicate is EXACT, not an approximation. A series is only eligible for
// prefix substitution if it has rows in the window (otherwise it produces no
// output at all) AND those rows are DELTA — precisely what this tests. It
// therefore changes no query's result, only what is read to produce it.
func (e *emitter) deltaPresenceGuardFrag(r *chplan.RangeWindow, windowLo, windowHi Frag) (Frag, error) {
	if rangeWindowTemporalityColumn(r) == "" {
		return nil, nil
	}
	src, err := e.subqueryFrag(r.Input)
	if err != nil {
		return nil, err
	}
	probe := NewQuery().From(src)
	probe.Select(Call("max", Eq(Col(rangeWindowTemporalityColumn(r)), InlineLit(schema.AggregationTemporalityDelta))))
	probe.Where(windowLo)
	probe.Where(windowHi)
	return Subquery(probe), nil
}

// instantDeltaPrefixSource joins the exactly window-bounded sample aggregate
// to a separate per-series scalar sum through the range's left edge. Keeping
// the two aggregates separate preserves the fail-closed groupArray scan bound:
// only the scalar prefix reads older observations.
//
// That scalar prefix's OWN scan is bounded below by e.deltaPrefixLookbackNS:
// reconstructing a DELTA series' pre-window cumulative level has no
// natural stopping point short of the series' own first-ever sample, so the
// unbounded form read a metric's ENTIRE retention on every rate()/increase()
// query against any Sum-typed counter whose table carries an
// AggregationTemporality column — Cumulative-temporality series included,
// even though deltaFirstValFrag only ever consumes the reconstructed value
// for a genuinely DELTA series. See config.Config.DeltaPrefixLookback's doc
// for the correctness tradeoff this bound accepts and WithDeltaPrefixLookback
// for how to disable it.
func (e *emitter) instantDeltaPrefixSource(
	r *chplan.RangeWindow,
	window *QueryBuilder,
	groupFrags []Frag,
	rangeStart Frag,
	end Frag,
	rangeNS int64,
) (Frag, error) {
	groupColumns, err := plainGroupColumnNames(r.GroupBy)
	if err != nil {
		return nil, err
	}
	prefixInput, err := e.subqueryFrag(r.Input)
	if err != nil {
		return nil, err
	}
	prefix := NewQuery().From(prefixInput)
	prefixKeys := make([]string, len(groupFrags))
	for i, groupFrag := range groupFrags {
		prefixKeys[i] = fmt.Sprintf("delta_prefix_key_%d", i)
		prefix.Select(As(groupFrag, prefixKeys[i]))
	}
	prefix.Select(As(Call("sum", Col(r.ValueColumn)), deltaPrefixBeforeWindowAlias))
	prefix.Where(Lte(Col(rangeWindowInputTimestampColumn(r)), rangeStart))
	if lower := deltaPrefixLowerBoundFrag(Col(rangeWindowInputTimestampColumn(r)), rangeStart, e.deltaPrefixLookbackNS); lower != nil {
		prefix.Where(lower)
	}
	// Prune the whole prefix scan on a CUMULATIVE-only metric — see
	// deltaPresenceGuardFrag. The guard reads the same eval window the
	// windowed-array scan above already bounds itself to.
	windowLo, windowHi := instantWindowScanBoundsFrags(rangeWindowInputTimestampColumn(r), end, rangeNS)
	guard, err := e.deltaPresenceGuardFrag(r, windowLo, windowHi)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		prefix.Where(guard)
	}
	prefix.GroupBy(groupFrags...)

	joined := NewQuery().From(aliasedFrag(window.Frag(), "w"))
	for _, groupColumn := range groupColumns {
		joined.Select(As(Qual("w", groupColumn), groupColumn))
	}
	joined.Select(As(Qual("w", "series_array"), "series_array"))
	joined.Select(As(Qual("w", windowTemporalityAlias), windowTemporalityAlias))
	joined.Select(As(Qual("p", deltaPrefixBeforeWindowAlias), deltaPrefixBeforeWindowAlias))
	if len(groupColumns) == 0 {
		joined.Join(CrossJoin, aliasedFrag(prefix.Frag(), "p"), nil)
		return joined.Frag(), nil
	}
	on := make([]Frag, len(groupColumns))
	for i, groupColumn := range groupColumns {
		on[i] = Eq(Qual("w", groupColumn), Qual("p", prefixKeys[i]))
	}
	joined.Join(LeftJoin, aliasedFrag(prefix.Frag(), "p"), And(on...))
	return joined.Frag(), nil
}

// deltaPrefixBucketStartFrag renders `toStartOfDay(<rangeStart>)` in the sum
// table's timestamp timezone (SumDayStart) — the bucket boundary
// DeltaPrefixAggregateInput's rows are keyed by
// (schema.Metrics.DeltaPrefixBucketColumn / DDL comment: `toStartOfDay
// (TimeUnix)`) and deltaPrefixAggregateSource's own split point between
// its two terms.
func deltaPrefixBucketStartFrag(rangeStart Frag) Frag {
	return SumDayStart(rangeStart)
}

// deltaPrefixAggregateSource is instantDeltaPrefixSource's sibling for the
// exact, retention-independent DELTA-prefix mechanism (cerberus issue
// #2389), selected only when e.deltaPrefixReadEnabled AND
// r.DeltaPrefixAggregateInput != nil (see emitWindowedArrayExtrapolated's
// call site). instantDeltaPrefixSource itself is UNTOUCHED — every
// deployment that has not opted into the new mechanism keeps emitting
// exactly the SQL it emits today, unconditionally.
//
// Where instantDeltaPrefixSource joins ONE per-series scalar (a single
// CERBERUS_DELTA_PREFIX_LOOKBACK-bounded scan of r.Input) onto the
// windowed-array source, this joins TWO, summed — deliberately DISJOINT by
// construction, so the sum is exact rather than an overlapping
// approximation:
//
//   - the aggregate term: sum(PartialSum) over r.DeltaPrefixAggregateInput
//     (the DELTA-prefix AggregatingMergeTree table, already shaped by
//     internal/promql/lower.go's augmentDeltaPrefixAggregateAttributes),
//     bounded to `BucketStart < toStartOfDay(rangeStart)` — every FULL day
//     strictly before the window's own day. Cost scales with day-count ×
//     per-metric raw-tuple multiplicity (Map key-order / sanitisation /
//     dedicated-column-overlay variance across collector redeploys — see
//     the design's Cost 1), never with retained SAMPLE count, which is
//     what makes this retention-independent in the sense the issue asks
//     for. No PK-pruning below MetricName exists for this predicate (Cost
//     2 — the series-identity key is computed at read time, not a table
//     column, so ClickHouse's sparse index cannot prune on it); see
//     docs/operations.md's DELTA-prefix runbook for the measured cost.
//   - the raw-remainder term: sum(Value) over r.Input, bounded to
//     `TimeUnix >= toStartOfDay(rangeStart) AND TimeUnix <= rangeStart` —
//     the current, still-open bucket's own contribution. Structurally the
//     SAME scan shape instantDeltaPrefixSource's own prefix sub-builder
//     already renders (a per-series sum(Value) scalar joined onto the
//     windowed-array source), just re-bounded to at most one bucket width
//     instead of the operator's CERBERUS_DELTA_PREFIX_LOOKBACK knob, which
//     this path does not consult AT ALL — see
//     config.Config.DeltaPrefixReadEnabled's doc for why that is a
//     DIFFERENT knob from the one gating this function's selection.
//
// A series with NO row in the aggregate term (never backfilled, or
// genuinely new — the two are indistinguishable from a single query)
// contributes 0 there via ClickHouse's ordinary LEFT JOIN default-value
// semantics (no COALESCE needed, matching instantDeltaPrefixSource's own
// no-COALESCE convention for the identical reason), so the sum degrades to
// "raw remainder only": exact for a genuinely new series, an UNDER-count
// relative to even the OLD lookback-bounded approximation for a long-lived
// series an operator enabled DeltaPrefixReadEnabled for before finishing
// (and verifying) backfill. That hazard is an OPERATIONAL precondition —
// the DELTA-prefix backfill runbook in docs/operations.md — not something
// a single query can detect on its own.
//
// groupFrags resolve against BOTH r.Input and r.DeltaPrefixAggregateInput
// by NAME, the same way instantDeltaPrefixSource's groupFrags already
// resolve against r.Input alone: both selector Projects alias their shaped
// Attributes column to schema.Metrics.AttributesColumn, so no new join-key
// derivation exists here — see chplan.RangeWindow.DeltaPrefixAggregateInput's
// doc and internal/promql/lower.go's augmentDeltaPrefixAggregateAttributes.
//
// NOTE ON invariant 12 (no result caching): both terms are ordinary
// ClickHouse table scans, re-aggregated fresh on every query, exactly like
// r.Input's own scan. Reading the operator-provisioned DELTA-prefix
// AggregatingMergeTree table is schema, not a cache of a prior query's
// answer.
func (e *emitter) deltaPrefixAggregateSource(
	r *chplan.RangeWindow,
	window *QueryBuilder,
	groupFrags []Frag,
	rangeStart Frag,
	end Frag,
	rangeNS int64,
) (Frag, error) {
	groupColumns, err := plainGroupColumnNames(r.GroupBy)
	if err != nil {
		return nil, err
	}
	bucketStart := deltaPrefixBucketStartFrag(rangeStart)

	// Prune both terms on a CUMULATIVE-only metric — see
	// deltaPresenceGuardFrag. Without this, the aggregate term in
	// particular is pure waste on the overwhelming majority of
	// production traffic (no per-series row is ever eligible to consume
	// it — deltaFirstValFrag only substitutes the reconstructed level for
	// a genuinely DELTA series) while ALSO being the one term
	// instantDeltaPrefixSource's own doc calls out as having no
	// PK-level pruning below MetricName (Cost 2 above), i.e. exactly the
	// unguarded shape the 181x measurement on deltaPresenceGuardFrag's
	// doc was taken against. The guard is EXACT (see that doc), so
	// applying it here changes no query's result, only what is read.
	windowLo, windowHi := instantWindowScanBoundsFrags(rangeWindowInputTimestampColumn(r), end, rangeNS)
	guard, err := e.deltaPresenceGuardFrag(r, windowLo, windowHi)
	if err != nil {
		return nil, err
	}

	aggInput, err := e.subqueryFrag(r.DeltaPrefixAggregateInput)
	if err != nil {
		return nil, err
	}
	agg := NewQuery().From(aggInput)
	aggKeys := make([]string, len(groupFrags))
	for i, groupFrag := range groupFrags {
		aggKeys[i] = fmt.Sprintf("delta_prefix_agg_key_%d", i)
		agg.Select(As(groupFrag, aggKeys[i]))
	}
	agg.Select(As(Call("sum", Col(deltaPrefixAggregateSumColumn)), deltaPrefixAggregateBeforeWindowAlias))
	agg.Where(Lt(Col(deltaPrefixAggregateBucketColumn), bucketStart))
	if guard != nil {
		agg.Where(guard)
	}
	agg.GroupBy(groupFrags...)

	rawInput, err := e.subqueryFrag(r.Input)
	if err != nil {
		return nil, err
	}
	raw := NewQuery().From(rawInput)
	rawKeys := make([]string, len(groupFrags))
	for i, groupFrag := range groupFrags {
		rawKeys[i] = fmt.Sprintf("delta_prefix_raw_key_%d", i)
		raw.Select(As(groupFrag, rawKeys[i]))
	}
	raw.Select(As(Call("sum", Col(r.ValueColumn)), deltaPrefixRawRemainderAlias))
	raw.Where(Gte(Col(rangeWindowInputTimestampColumn(r)), bucketStart))
	raw.Where(Lte(Col(rangeWindowInputTimestampColumn(r)), rangeStart))
	if guard != nil {
		raw.Where(guard)
	}
	raw.GroupBy(groupFrags...)

	joined := NewQuery().From(aliasedFrag(window.Frag(), "w"))
	for _, groupColumn := range groupColumns {
		joined.Select(As(Qual("w", groupColumn), groupColumn))
	}
	joined.Select(As(Qual("w", "series_array"), "series_array"))
	joined.Select(As(Qual("w", windowTemporalityAlias), windowTemporalityAlias))
	// ifNull guards a LEFT JOIN miss on either side (a never-backfilled /
	// CUMULATIVE-guarded-away aggregate term, or — TestDeltaPrefixAggregateSource_GapBeforeRawRemainder's
	// own scenario — a raw remainder with zero in-bucket samples) the same
	// way internal/chsql/nested_set_annotate.go's LEFT JOIN read already
	// does. Without it, a deployment running ClickHouse with
	// join_use_nulls=1 (cerberus does not itself pin this setting) sees a
	// NULL, not the intended numeric-type default 0, on the missing side;
	// NULL + x is NULL, so ordinary ClickHouse addition would silently
	// propagate that NULL through the whole reconstructed value instead of
	// degrading to "the other term alone", the documented behaviour both
	// TestDeltaPrefixAggregateSource_GapBeforeRawRemainder and
	// TestDeltaPrefixAggregateSource_NeverBackfilledSeries pin.
	joined.Select(As(
		Add(
			Call("ifNull", Qual("a", deltaPrefixAggregateBeforeWindowAlias), InlineLit(0)),
			Call("ifNull", Qual("p", deltaPrefixRawRemainderAlias), InlineLit(0)),
		),
		deltaPrefixBeforeWindowAlias,
	))
	if len(groupColumns) == 0 {
		joined.Join(CrossJoin, aliasedFrag(agg.Frag(), "a"), nil)
		joined.Join(CrossJoin, aliasedFrag(raw.Frag(), "p"), nil)
		return joined.Frag(), nil
	}
	aggOn := make([]Frag, len(groupColumns))
	rawOn := make([]Frag, len(groupColumns))
	for i, groupColumn := range groupColumns {
		aggOn[i] = Eq(Qual("w", groupColumn), Qual("a", aggKeys[i]))
		rawOn[i] = Eq(Qual("w", groupColumn), Qual("p", rawKeys[i]))
	}
	joined.Join(LeftJoin, aliasedFrag(agg.Frag(), "a"), And(aggOn...))
	joined.Join(LeftJoin, aliasedFrag(raw.Frag(), "p"), And(rawOn...))
	return joined.Frag(), nil
}

// emitWindowedArrayExtrapolated emits SQL for rate / increase / delta
// with Prom's `extrapolatedRate` boundary correction applied to the
// per-window value. Compared to emitWindowedArray, this path projects
// three extra columns at the mid layer — first_ts, last_ts, first_val —
// then adds an extrap layer that materialises Prom's
// `durationToStart`, `durationToEnd`, and `sampled_interval` quantities
// so the outer SELECT can express the per-window value as a single
// multiplication.
//
// SQL skeleton (instant eval, omitting matrix anchor_ts):
//
//	SELECT series_key,
//	       <raw_result> * <factor> [/ <range_seconds>] AS Value
//	FROM (
//	  SELECT series_key, window_vals, counter_delta,
//	         first_ts, last_ts, first_val,
//	         sampled_interval, duration_to_start, duration_to_end
//	  FROM (
//	    SELECT series_key, window_vals, counter_delta,
//	           first_ts, last_ts, first_val
//	    FROM (...standard window_pairs scaffolding...)
//	  )
//	)
//
// The `<factor>` is `(sampled_interval + duration_to_start + duration_to_end) / sampled_interval`,
// matching Prom's `factor := (sampledInterval + durationToStart + durationToEnd) / sampledInterval`
// in functions.go's `extrapolatedRate`.
//
// `<raw_result>` is `counter_delta` for rate / increase (Prom's
// counter-reset-aware accumulator) and `(last_val - first_val)` for
// delta (Prom's gauge `samples[N-1].F - samples[0].F`).
//
// When `r.OuterRange > 0`, the matrix variant is selected instead — same
// per-window arithmetic, but the window range is `(anchor_ts - range, anchor_ts]`
// and each series fans out one row per anchor.
func (e *emitter) emitWindowedArrayExtrapolated(r *chplan.RangeWindow, kind extrapolationKind) error {
	if r.TimestampColumn == "" {
		return fmt.Errorf("%w: RangeWindow.TimestampColumn unset", ErrUnsupported)
	}
	if r.ValueColumn == "" {
		return fmt.Errorf("%w: RangeWindow.ValueColumn unset", ErrUnsupported)
	}
	if r.OuterRange > 0 {
		if r.Step <= 0 {
			return fmt.Errorf("%w: RangeWindow.OuterRange > 0 requires Step > 0", ErrUnsupported)
		}
		return e.emitWindowedArrayExtrapolatedMatrix(r, kind)
	}

	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	// Prometheus divides a rate by its own window's length, which a window
	// cut back to the stored range extends on either side.
	rangeSeconds := (r.Range + r.StartBeyond + r.EndBeyond).Seconds()
	rangeStart := rangeStartFrag(end, rangeNS)
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	hasTemporality := windowTemporalityProjected(r)

	// Innermost SELECT — groupArray of (ts, value), sorted. When the
	// Input carries a TemporalityColumn, also read the series' single
	// AggregationTemporality reading via any() — a series has ONE
	// temporality for its lifetime (identified by chplan.RoleTemporality),
	// so any() over the window's rows is exact, not a lossy pick.
	innermost := NewQuery()
	innermost.Select(groupFrags...)
	innermost.Select(As(seriesArrayPairFrag(r, rangeWindowInputTimestampColumn(r), r.ValueColumn), "series_array"))
	if hasTemporality {
		innermost.Select(As(Call("any", Col(rangeWindowTemporalityColumn(r))), windowTemporalityAlias))
	}
	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innermost.From(innerSub)
	// GroupBy is a no-op on an empty slice, so no length guard is needed.
	innermost.GroupBy(groupFrags...)
	// Bound the innermost groupArray to the single eval window so CH prunes
	// granules instead of groupArray-ing the full per-series retention (the
	// arrayFilter below stays as the precise post-groupArray gate). The
	// bound is rendered byte-identically by instantWindowScanBoundsFrags;
	// pushInstantScanBound fail-closes if the IR scan-time bound
	// (RangeWindow.InstantScanBounded, established by
	// chplan.AttachInstantScanTimeBounds) was never set, so a future
	// windowed-array shape cannot silently regress to an unbounded scan.
	if err := pushInstantScanBound(innermost, r, end, rangeNS); err != nil {
		return err
	}

	windowSource := innermost.Frag()
	needsDeltaFirstLevel := hasTemporality && kind.isCounter()
	if needsDeltaFirstLevel {
		// The exact, retention-independent mechanism (cerberus issue #2389)
		// takes over ONLY when the operator has both populated
		// r.DeltaPrefixAggregateInput at lowering time (the schema names a
		// DELTA-prefix table) AND separately declared, via
		// WithDeltaPrefixReadEnabled, that its backfill is complete and
		// verified. Either condition absent falls through to
		// instantDeltaPrefixSource UNCHANGED — the default for every
		// deployment that hasn't opted in, byte-identical to pre-#2389 SQL.
		if r.DeltaPrefixAggregateInput != nil && e.deltaPrefixReadEnabled {
			windowSource, err = e.deltaPrefixAggregateSource(r, innermost, groupFrags, rangeStart, end, rangeNS)
		} else {
			windowSource, err = e.instantDeltaPrefixSource(r, innermost, groupFrags, rangeStart, end, rangeNS)
		}
		if err != nil {
			return err
		}
	}

	// Inner-middle SELECT — arrayFilter to the (end-range, end] window.
	innerMid := NewQuery().From(windowSource)
	innerMid.Select(groupFrags...)
	if hasTemporality {
		innerMid.Select(Col(windowTemporalityAlias))
	}
	if needsDeltaFirstLevel {
		innerMid.Select(Col(deltaPrefixBeforeWindowAlias))
	}
	innerMid.Select(As(windowFilterPairsFrag(end, rangeNS), "window_pairs"))

	// Mid SELECT — derives the per-window scalars the extrap layer
	// consumes. window_vals + counter_delta cover the standard shape;
	// first_ts / last_ts / first_val are the extra columns Prom's
	// extrapolatedRate needs to compute the boundary correction. The
	// window_pairs feeding it is timestamp-deduplicated first so a
	// duplicate (series, ts) sample does not inflate the sample count and
	// corrupt the extrapolation (see dedupWindowPairsByTsFrag). counter_delta
	// routes through CounterOrDeltaSum so a DELTA-temporality counter (or
	// classic histogram, via its bucket-domain transcription) sums the
	// window's raw samples instead of applying the counter-reset rule —
	// see chplan.RoleTemporality and issue #1628.
	temporalityRef := windowTemporalityRef(r)
	extraColumns := make([]string, 0, 1)
	if needsDeltaFirstLevel {
		extraColumns = append(extraColumns, deltaPrefixBeforeWindowAlias)
	}
	mid := NewQuery().From(dedupWindowPairsLayer(
		innerMid.Frag(), groupFrags, false, hasTemporality, r.NativeGroupArray, extraColumns...,
	))
	mid.Select(groupFrags...)
	mid.Select(As(windowValsFrag(), "window_vals"))
	mid.Select(As(CounterOrDeltaSum(BareIdent("window_pairs"), temporalityRef), "counter_delta"))
	mid.Select(As(firstTsFrag(), "first_ts"))
	mid.Select(As(lastTsFrag(), "last_ts"))
	firstVal := firstValFrag()
	if needsDeltaFirstLevel {
		firstVal = deltaFirstValFrag(
			temporalityRef,
			Add(Col(deltaPrefixBeforeWindowAlias), firstVal),
			firstVal,
		)
	}
	mid.Select(As(firstVal, "first_val"))

	// Extrap SELECT — materialises the Prom-side scalars derived from
	// the mid columns. Splitting them off keeps the outer expression a
	// single multiplication rather than a nested CASE-with-shared-
	// subexpression soup. Each scalar is plain dependent arithmetic;
	// CH evaluates the chain row-by-row.
	extrap := NewQuery().From(mid.Frag())
	extrap.Select(groupFrags...)
	extrap.Select(Col("window_vals"))
	extrap.Select(Col("counter_delta"))
	extrap.Select(Col("first_val"))
	extrap.Select(As(sampledIntervalFrag(), "sampled_interval"))
	extrap.Select(As(extrapThresholdClampFrag(secondsBetweenBeyondFrag(rangeStart, BareIdent("first_ts"), r.StartBeyond)), "duration_to_start"))
	extrap.Select(As(extrapThresholdClampFrag(secondsBetweenBeyondFrag(BareIdent("last_ts"), end, r.EndBeyond)), "duration_to_end"))

	// Outer SELECT — final value per series.
	outer := NewQuery().From(extrap.Frag())
	outer.Select(groupFrags...)
	outer.Select(As(extrapolatedValueFrag(kind, rangeSeconds), r.ValueColumn))
	outer.Where(windowLenAtLeastFrag("window_vals", 2))

	return e.emitSelect(outer)
}

// deltaMatrixLevelSource attaches the reconstructed DELTA level before each
// anchor window. The input is already one row per (series, anchor); an ordered
// window sum avoids packing those rows into nested arrays only to expand them
// again before extrapolation. deltaPrefixAlreadyDeduped is this caller's own
// r.NativeGroupArray verdict (cerberus issue #2862): true only when
// deltaPrefixPairsAlias was itself assembled via the native
// timeSeriesGroupArrayIf combinator (seriesArrayPairIfFrag), which already
// collapses duplicate timestamps — see deltaPrefixSumFrag.
func deltaMatrixLevelSource(regroupSource Frag, groupFrags []Frag, deltaPrefixAlreadyDeduped bool) Frag {
	increments := NewQuery().From(regroupSource)
	increments.Select(groupFrags...)
	increments.Select(Col(RangeWindowAnchorAlias))
	increments.Select(Col(windowTemporalityAlias))
	increments.Select(Col("window_pairs"))
	increments.Select(As(deltaPrefixSumFrag(Col(deltaPrefixPairsAlias), deltaPrefixAlreadyDeduped), deltaPrefixStepAlias))

	levels := NewQuery().From(increments.Frag())
	levels.Select(groupFrags...)
	levels.Select(Col(RangeWindowAnchorAlias))
	levels.Select(Col(windowTemporalityAlias))
	levels.Select(Col("window_pairs"))
	levels.Select(As(
		Window(
			Call("sum", Col(deltaPrefixStepAlias)),
			groupFrags,
			[]OrderKey{{Expr: Col(RangeWindowAnchorAlias)}},
		),
		deltaAnchorLevelsAlias,
	))
	return levels.Frag()
}

// deltaMatrixLevelSourceAggregate is deltaMatrixLevelSource's sibling for
// the exact, retention-independent DELTA-prefix aggregate mechanism
// (cerberus issue #2389) in query_range (matrix) mode — selected only when
// e.deltaPrefixReadEnabled AND r.DeltaPrefixAggregateInput != nil (see
// emitWindowedArrayExtrapolatedMatrix's useAggregateDeltaPrefix gate),
// mirroring exactly how deltaPrefixAggregateSource relates to
// instantDeltaPrefixSource for the instant path. deltaMatrixLevelSource
// itself is UNTOUCHED — every deployment that has not opted in keeps
// emitting exactly the SQL it emits today.
//
// Produces the SAME output shape as deltaMatrixLevelSource (groupFrags,
// anchor_ts, windowTemporalityAlias, passthroughCols, deltaAnchorLevelsAlias)
// so the caller's downstream layers need no changes — only how
// deltaAnchorLevelsAlias is computed differs. passthroughCols carries
// whatever per-(series, anchor) columns the caller's own regroupSource holds
// besides the group/anchor/temporality keys — the array-fold matrix emitter
// passes ["window_pairs"], while the fixed-accumulator sibling
// (range_window_fixed_accumulator.go's fixedAccumRegroupLayer) passes its own
// scalar accumulator alias list — this function never reads the columns'
// CONTENTS, only relays them, so genericising over the name list needs no
// behavioural change to the two DELTA-prefix streams themselves.
//
// Two DISJOINT, per-anchor cumulative streams are summed, mirroring
// deltaPrefixAggregateSource's own two-term split:
//
//   - the aggregate stream: each r.DeltaPrefixAggregateInput day-bucket row
//     (collapsed per (series, day) first, since DeltaPrefixSumColumn is a
//     SimpleAggregateFunction that may still hold several not-yet-merged
//     physical rows for one bucket) is assigned via
//     deltaPrefixAggregateBucketAnchorArrayFrag to the FIRST anchor
//     (ascending anchor_ts) whose OWN day is strictly after the bucket's
//     day. A running sum ordered by anchor_ts, PARTITIONED BY groupFrags
//     alone (no reset — a closed day's total carries forward across every
//     later day, exactly like deltaMatrixLevelSource's own unbounded
//     running sum), then carries that contribution to every later anchor.
//     Bucket rows are day-granular by construction, so this assignment
//     carries none of the raw stream's cross-day misattribution risk (see
//     deltaPrefixAggregateRawAnchorArrayFrag's doc).
//
//   - the raw stream: regroupSource's OWN deltaPrefixPairsAlias — already
//     fanned out by the caller via deltaPrefixAggregateRawAnchorArrayFrag,
//     restricted to same-day assignment — summed per anchor
//     (deltaPrefixStepAlias) and run through a cumulative window
//     PARTITIONED BY (groupFrags, deltaPrefixAnchorDayAlias): the day term
//     resets the running total at every day boundary, so a day's raw
//     contribution never survives past that day's own anchors — the
//     strictly-earlier-days total is the aggregate stream's job instead.
//
// The aggregate stream's own (series, anchor) key set is sparse — only
// anchors where a day-crossing actually lands ever get a row from the
// bucket fan-out. To carry the running total forward to every OTHER
// anchor too (the deltaAnchorLevelsAlias contract every consumer expects),
// it is UNION ALL'd against a zero-valued "carrier" row per (series,
// anchor) already present in regroupSource before the cumulative window
// runs — an anchor-injection shape (materialise a sentinel row per anchor
// so a windowed aggregate can be evaluated AT the anchor's own position,
// rather than nearest-preceding via a JOIN) applied here to a plain
// running total instead of a sliding RANGE-frame window.
//
// A series absent from the aggregate table entirely (never backfilled)
// degrades gracefully: the aggregate stream's fan-out simply never
// produces a row for it, so its running sum reads 0 throughout (the LEFT
// JOIN's ifNull below) and the reconstructed level is the raw, day-bounded
// remainder alone — an UNDER-count relative to the OLD lookback-bounded
// approximation for a long-lived series, the SAME documented operational
// tradeoff deltaPrefixAggregateSource's own doc accepts for the instant
// path (see docs/operations.md's DELTA-prefix backfill runbook).
// deltaMatrixLevelSourceAggregateDailyFanout builds
// deltaMatrixLevelSourceAggregate's aggregate stream: day-bucket rows fanned
// to their first-eligible anchor and collapsed onto that anchor, keyed by
// the returned aggDailyKeys aliases (parallel to groupFrags). Pruned on a
// CUMULATIVE-only metric exactly like deltaPresenceGuardFrag's instant-path
// callers: the guard's own probe spans the WHOLE matrix scan range
// (matrixWindowScanBoundsFrags), not one anchor's window. Split out of
// deltaMatrixLevelSourceAggregate itself only to keep that function's own
// three other stages (raw stream, density join, final select) readable —
// see its doc for the full two-stream design this is one half of.
func (e *emitter) deltaMatrixLevelSourceAggregateDailyFanout(
	r *chplan.RangeWindow,
	groupFrags []Frag,
	end Frag,
	stepNS, rangeNS, numAnchors int64,
) (*QueryBuilder, []string, error) {
	windowLo, windowHi := matrixWindowScanBoundsFrags(rangeWindowInputTimestampColumn(r), end, stepNS, rangeNS, numAnchors)
	guard, err := e.deltaPresenceGuardFrag(r, windowLo, windowHi)
	if err != nil {
		return nil, nil, err
	}
	latestDay := deltaPrefixBucketStartFrag(rangeStartFrag(end, rangeNS))

	aggInput, err := e.subqueryFrag(r.DeltaPrefixAggregateInput)
	if err != nil {
		return nil, nil, err
	}
	aggDaily := NewQuery().From(aggInput)
	aggDailyKeys := make([]string, len(groupFrags))
	for i, groupFrag := range groupFrags {
		aggDailyKeys[i] = fmt.Sprintf("%s%d", deltaPrefixAggregateMatrixKeyAliasPrefix, i)
		aggDaily.Select(As(groupFrag, aggDailyKeys[i]))
	}
	aggDaily.Select(Col(deltaPrefixAggregateBucketColumn))
	aggDaily.Select(As(Call("sum", Col(deltaPrefixAggregateSumColumn)), "day_sum"))
	aggDaily.Where(Lt(Col(deltaPrefixAggregateBucketColumn), latestDay))
	if guard != nil {
		aggDaily.Where(guard)
	}
	dailyGroupBy := make([]Frag, 0, len(groupFrags)+1)
	dailyGroupBy = append(dailyGroupBy, groupFrags...)
	dailyGroupBy = append(dailyGroupBy, Col(deltaPrefixAggregateBucketColumn))
	aggDaily.GroupBy(dailyGroupBy...)

	aggFanout := NewQuery().From(aggDaily.Frag())
	for _, key := range aggDailyKeys {
		aggFanout.Select(Col(key))
	}
	aggFanout.Select(As(
		Call("arrayJoin", deltaPrefixAggregateBucketAnchorArrayFrag(
			end, Col(deltaPrefixAggregateBucketColumn), stepNS, rangeNS, numAnchors,
		)),
		RangeWindowAnchorAlias,
	))
	aggFanout.Select(As(Col("day_sum"), deltaPrefixAggregateMatrixStepAlias))

	// A bucket-day can fan out to the SAME anchor as another bucket-day
	// (anchors spaced further apart than a day, so more than one day's
	// contribution lands on one anchor) — collapse those here, entirely
	// within the small aggregate-table-derived stream, before the density
	// join in the caller so that join can never fan rawLevels' own rows out.
	aggFanoutSummed := NewQuery().From(aggFanout.Frag())
	aggFanoutKeyCols := make([]Frag, len(aggDailyKeys))
	for i, key := range aggDailyKeys {
		aggFanoutKeyCols[i] = Col(key)
		aggFanoutSummed.Select(Col(key))
	}
	aggFanoutSummed.Select(Col(RangeWindowAnchorAlias))
	aggFanoutSummed.Select(As(Call("sum", Col(deltaPrefixAggregateMatrixStepAlias)), deltaPrefixAggregateMatrixStepAlias))
	aggFanoutGroupBy := make([]Frag, 0, len(aggFanoutKeyCols)+1)
	aggFanoutGroupBy = append(aggFanoutGroupBy, aggFanoutKeyCols...)
	aggFanoutGroupBy = append(aggFanoutGroupBy, Col(RangeWindowAnchorAlias))
	aggFanoutSummed.GroupBy(aggFanoutGroupBy...)

	return aggFanoutSummed, aggDailyKeys, nil
}

// deltaPrefixAlreadyDeduped is EXPLICIT, not derived from r.NativeGroupArray
// inside this function: this function is shared between
// emitWindowedArrayExtrapolatedMatrix's array-fold regroup (whose
// deltaPrefixPairsAlias is built by seriesArrayPairIfFrag, natively deduped
// exactly when r.NativeGroupArray) and
// range_window_fixed_accumulator.go's fixedAccumRegroupLayer (whose own
// deltaPrefixPairsAlias is ALWAYS built via the hand-rolled groupArrayIf —
// cerberus issue #2862 only adopted the native combinator at the array-fold
// site). Deriving the flag from r.NativeGroupArray here would wrongly skip
// the dedup pass for the fixed-accumulator caller whenever that boot-resolved
// flag happens to be on.
func (e *emitter) deltaMatrixLevelSourceAggregate(
	r *chplan.RangeWindow,
	regroupSource Frag,
	groupFrags []Frag,
	passthroughCols []string,
	deltaPrefixAlreadyDeduped bool,
	end Frag,
	stepNS, rangeNS, numAnchors int64,
) (Frag, error) {
	groupColumns, err := plainGroupColumnNames(r.GroupBy)
	if err != nil {
		return nil, err
	}
	selectPassthrough := func(q *QueryBuilder) {
		for _, col := range passthroughCols {
			q.Select(Col(col))
		}
	}
	selectPassthroughQualified := func(q *QueryBuilder, qualifier string) {
		for _, col := range passthroughCols {
			q.Select(As(Qual(qualifier, col), col))
		}
	}

	// Raw stream — deltaMatrixLevelSource's own shape, but the cumulative
	// window resets at every day boundary.
	increments := NewQuery().From(regroupSource)
	increments.Select(groupFrags...)
	increments.Select(Col(RangeWindowAnchorAlias))
	increments.Select(Col(windowTemporalityAlias))
	selectPassthrough(increments)
	increments.Select(As(deltaPrefixSumFrag(Col(deltaPrefixPairsAlias), deltaPrefixAlreadyDeduped), deltaPrefixStepAlias))
	increments.Select(As(
		deltaPrefixBucketStartFrag(rangeStartFrag(Col(RangeWindowAnchorAlias), rangeNS)),
		deltaPrefixAnchorDayAlias,
	))

	rawPartition := make([]Frag, 0, len(groupFrags)+1)
	rawPartition = append(rawPartition, groupFrags...)
	rawPartition = append(rawPartition, Col(deltaPrefixAnchorDayAlias))
	rawLevels := NewQuery().From(increments.Frag())
	rawLevels.Select(groupFrags...)
	rawLevels.Select(Col(RangeWindowAnchorAlias))
	rawLevels.Select(Col(windowTemporalityAlias))
	selectPassthrough(rawLevels)
	rawLevels.Select(As(
		Window(
			Call("sum", Col(deltaPrefixStepAlias)),
			rawPartition,
			[]OrderKey{{Expr: Col(RangeWindowAnchorAlias)}},
		),
		deltaPrefixRawDayLevelAlias,
	))

	aggFanoutSummed, aggDailyKeys, err := e.deltaMatrixLevelSourceAggregateDailyFanout(
		r, groupFrags, end, stepNS, rangeNS, numAnchors,
	)
	if err != nil {
		return nil, err
	}

	// Density — LEFT JOIN the (small, aggregate-table-derived) aggFanoutSummed
	// stream directly onto rawLevels' OWN (series, anchor) rows, instead of
	// UNION-ing in a synthetic zero-valued "carrier" scanned fresh from
	// regroupSource: rawLevels already IS that dense key set, and it is
	// referenced exactly ONCE in this whole function (right here) — a
	// second, independent regroupSource splice used to double this
	// function's own read of r.Input on top of rateWindowFanoutBoundedSourceFrag's
	// existing two reads (cerberus issue #2429's read budget). ifNull below
	// makes every row's contribution 0, never NULL, when aggFanoutSummed
	// has no hit for that (series, anchor) — density the union used to
	// provide via the carrier's own zero rows.
	preJoin := NewQuery().From(aliasedFrag(rawLevels.Frag(), "w"))
	for _, col := range groupColumns {
		preJoin.Select(As(Qual("w", col), col))
	}
	preJoin.Select(As(Qual("w", RangeWindowAnchorAlias), RangeWindowAnchorAlias))
	preJoin.Select(As(Qual("w", windowTemporalityAlias), windowTemporalityAlias))
	selectPassthroughQualified(preJoin, "w")
	preJoin.Select(As(Qual("w", deltaPrefixRawDayLevelAlias), deltaPrefixRawDayLevelAlias))
	preJoin.Select(As(
		Call("ifNull", Qual("af", deltaPrefixAggregateMatrixStepAlias), InlineLit(0)),
		deltaPrefixAggregateMatrixStepAlias,
	))
	onConds := make([]Frag, 0, len(groupColumns)+1)
	onConds = append(onConds, Eq(Qual("w", RangeWindowAnchorAlias), Qual("af", RangeWindowAnchorAlias)))
	for i, col := range groupColumns {
		onConds = append(onConds, Eq(Qual("w", col), Qual("af", aggDailyKeys[i])))
	}
	preJoin.Join(LeftJoin, aliasedFrag(aggFanoutSummed.Frag(), "af"), And(onConds...))

	aggLevels := NewQuery().From(preJoin.Frag())
	for _, col := range groupColumns {
		aggLevels.Select(Col(col))
	}
	aggLevels.Select(Col(RangeWindowAnchorAlias))
	aggLevels.Select(Col(windowTemporalityAlias))
	selectPassthrough(aggLevels)
	aggLevels.Select(Col(deltaPrefixRawDayLevelAlias))
	partition := make([]Frag, 0, len(groupColumns))
	for _, col := range groupColumns {
		partition = append(partition, Col(col))
	}
	aggLevels.Select(As(
		Window(
			Call("sum", Col(deltaPrefixAggregateMatrixStepAlias)),
			partition,
			[]OrderKey{{Expr: Col(RangeWindowAnchorAlias)}},
		),
		deltaPrefixAggregateMatrixLevelAlias,
	))

	// Final SELECT — add the two streams. aggLevels already carries both
	// the raw stream's own passthrough columns and the aggregate stream's
	// running total on the SAME row (the join above happened before the
	// window sum, not after), so no further join is needed here. ifNull
	// guards stay for parity with the join-miss safety the old two-stream
	// join relied on, even though preJoin's own ifNull already makes a
	// miss unreachable before the window sum ever runs.
	final := NewQuery().From(aggLevels.Frag())
	for _, col := range groupColumns {
		final.Select(Col(col))
	}
	final.Select(Col(RangeWindowAnchorAlias))
	final.Select(Col(windowTemporalityAlias))
	selectPassthrough(final)
	final.Select(As(
		Add(
			Call("ifNull", Col(deltaPrefixRawDayLevelAlias), InlineLit(0)),
			Call("ifNull", Col(deltaPrefixAggregateMatrixLevelAlias), InlineLit(0)),
		),
		deltaAnchorLevelsAlias,
	))
	return final.Frag(), nil
}

// matrixWindowScanBoundsFrags returns the two scan-prune predicates that
// bound the WHOLE matrix anchor grid's span (rangeStart(earliestAnchor),
// end] — deltaMatrixLevelSourceAggregate's / applyMatrixFanoutScanBoundAggregate's
// DELTA-presence guard probe window, wider than
// instantWindowScanBoundsFrags' single-anchor window but the same
// earliestAnchor derivation applyMatrixFanoutScanBound already uses.
func matrixWindowScanBoundsFrags(tsCol string, end Frag, stepNS, rangeNS, numAnchors int64) (Frag, Frag) {
	earliestAnchor := newAnchorGrid(stepNS, rangeNS, numAnchors).earliest(end, numAnchors)
	lo := Gt(Col(tsCol), rangeStartFrag(earliestAnchor, rangeNS))
	hi := Lte(Col(tsCol), end)
	return lo, hi
}

// applyMatrixFanoutScanBound restricts fanout's input scan to the
// offset-shifted (Start - Offset - range, End - Offset] window the anchor
// grid covers — same pushdown as emitWindowedArrayMatrix, against srcTs (the
// timestamp column present in fanout's FROM).
//
// The needsDeltaFirstLevel branch has a DELTA arm with the identical
// unbounded-below shape as instantDeltaPrefixSource — a DELTA-temporality row
// qualifies regardless of how far before the grid it sits, so without a bound
// this reads a metric's ENTIRE retention. deltaPrefixLowerBoundFrag applies
// the same operator-configured e.deltaPrefixLookbackNS bound; see
// instantDeltaPrefixSource's doc for the correctness tradeoff this accepts.
func (e *emitter) applyMatrixFanoutScanBound(
	fanout *QueryBuilder,
	r *chplan.RangeWindow,
	srcTs string,
	end Frag,
	stepNS, rangeNS, numAnchors int64,
	needsDeltaFirstLevel bool,
) {
	if !needsDeltaFirstLevel {
		maybePushInnerScanTimeBounds(fanout, r, srcTs, rangeNS)
		return
	}
	earliestAnchor := newAnchorGrid(stepNS, rangeNS, numAnchors).earliest(end, numAnchors)
	deltaBranch := Eq(Col(rangeWindowTemporalityColumn(r)), InlineLit(schema.AggregationTemporalityDelta))
	if lower := deltaPrefixLowerBoundFrag(Col(srcTs), rangeStartFrag(earliestAnchor, rangeNS), e.deltaPrefixLookbackNS); lower != nil {
		deltaBranch = And(deltaBranch, lower)
	}
	fanout.Where(
		Lte(Col(srcTs), end),
		Paren(Or(
			deltaBranch,
			Gt(Col(srcTs), rangeStartFrag(earliestAnchor, rangeNS)),
		)),
	)
}

// applyMatrixFanoutScanBoundAggregate is applyMatrixFanoutScanBound's
// sibling for the exact DELTA-prefix aggregate mechanism (cerberus issue
// #2389). Unlike the OLD approximation's unbounded-below DELTA branch, the
// exact mechanism's raw term only ever needs the CURRENT, still-open day of
// EVERY anchor in the grid — deltaMatrixLevelSourceAggregate's aggregate
// stream supplies every full day strictly before it — so the bound is a
// single tight `srcTs >= toStartOfDay(rangeStart(earliestAnchor))`, not
// e.deltaPrefixLookbackNS (a knob this mechanism does not consult at all,
// exactly like deltaPrefixAggregateSource's instant-path raw-remainder
// term).
//
// Unlike deltaPresenceGuardFrag's instant-path callers — which apply the
// guard to a prefix-reconstruction-ONLY scan that a CUMULATIVE series never
// consumes — fanout here is the primary per-series sample source: it also
// supplies window_pairs for the ordinary CUMULATIVE case (the common one),
// not just the DELTA-reconstruction remainder. ANDing the guard directly
// onto fanout therefore prunes the ENTIRE fanout, CUMULATIVE rows included,
// whenever the window carries no DELTA row at all — an empty matrix for
// every rate()/increase() query against an all-CUMULATIVE counter. The
// guard is instead OR'd against "this row's own temporality isn't DELTA":
// an ordinary CUMULATIVE row always survives regardless of the guard, and a
// DELTA row survives only when the guard confirms the window actually
// carries DELTA rows (always true for a DELTA row already inside the
// window this guard probes).
func (e *emitter) applyMatrixFanoutScanBoundAggregate(
	fanout *QueryBuilder,
	r *chplan.RangeWindow,
	srcTs string,
	end Frag,
	stepNS, rangeNS, numAnchors int64,
) error {
	earliestAnchor := newAnchorGrid(stepNS, rangeNS, numAnchors).earliest(end, numAnchors)
	earliestDay := deltaPrefixBucketStartFrag(rangeStartFrag(earliestAnchor, rangeNS))
	fanout.Where(
		Lte(Col(srcTs), end),
		Gte(Col(srcTs), earliestDay),
	)
	windowLo, windowHi := matrixWindowScanBoundsFrags(rangeWindowInputTimestampColumn(r), end, stepNS, rangeNS, numAnchors)
	guard, err := e.deltaPresenceGuardFrag(r, windowLo, windowHi)
	if err != nil {
		return err
	}
	if guard != nil {
		fanout.Where(Paren(Or(
			guard,
			Neq(Col(rangeWindowTemporalityColumn(r)), InlineLit(schema.AggregationTemporalityDelta)),
		)))
	}
	return nil
}

// emitWindowedArrayExtrapolatedMatrix is the OuterRange > 0 variant of
// emitWindowedArrayExtrapolated. Each series emits one row per anchor
// (across [End-OuterRange, End] spaced by Step, end-inclusive) whose
// `(anchor_ts - range, anchor_ts]` window holds 2+ samples; the
// per-row window bounds drive the extrapolation arithmetic.
//
// The window arrays are built via the same sample-side fanout +
// per-(series, anchor) regroup as emitWindowedArrayMatrix (see there
// for the memory-shape rationale — this emitter is the one behind the
// run-27277793810 `rate(...)` 2.12 GiB OOM). The regrouped
// `window_pairs` is element-for-element identical to the old
// arrayFilter output — same membership, same arraySort order — so the
// extrapolation quantities (first_ts / last_ts / first_val /
// sampled_interval / duration_to_start / duration_to_end) see exactly
// the per-anchor sample sets Prom's extrapolatedRate contract pins.
//
// DELTA-prefix reconstruction here (needsDeltaFirstLevel below) defaults to
// the query_range matrix path's own deltaPrefixAnchorArrayFrag /
// deltaMatrixLevelSource shape, bounded by e.deltaPrefixLookbackNS exactly
// as before cerberus issue #2389's exact mechanism — that shape is
// UNCHANGED and stays the fallback whenever r.DeltaPrefixAggregateInput is
// nil or e.deltaPrefixReadEnabled is false. When both are set,
// useAggregateDeltaPrefix below selects deltaPrefixAggregateRawAnchorArrayFrag
// / deltaMatrixLevelSourceAggregate instead — the matrix-path sibling of the
// instant path's deltaPrefixAggregateSource (see
// emitWindowedArrayExtrapolated), completing #2389's query-path integration
// for both eval shapes.
func (e *emitter) emitWindowedArrayExtrapolatedMatrix(r *chplan.RangeWindow, kind extrapolationKind) error {
	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	stepNS := r.Step.Nanoseconds()
	rangeSeconds := r.Range.Seconds()
	// End-inclusive anchor count. Truncating division matches Prom.
	numAnchors := outerAnchorCount(r)
	end, numAnchors = stepAlignGrid(r, end, stepNS, numAnchors)
	anchor := verbatim(RangeWindowAnchorAlias)
	rangeStart := rangeStartFrag(anchor, rangeNS)
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innerSub, srcTs := fanoutTsSource(innerSub, rangeWindowInputTimestampColumn(r))
	hasTemporality := windowTemporalityProjected(r)
	needsDeltaFirstLevel := hasTemporality && kind.isCounter()
	// useAggregateDeltaPrefix selects the exact, retention-independent
	// DELTA-prefix aggregate mechanism (cerberus issue #2389) for THIS
	// matrix query, mirroring emitWindowedArrayExtrapolated's own
	// r.DeltaPrefixAggregateInput != nil && e.deltaPrefixReadEnabled gate.
	// false falls through to deltaPrefixAnchorArrayFrag /
	// deltaMatrixLevelSource UNCHANGED — the default for every deployment
	// that hasn't opted in, byte-identical to pre-#2389 SQL.
	useAggregateDeltaPrefix := needsDeltaFirstLevel && r.DeltaPrefixAggregateInput != nil && e.deltaPrefixReadEnabled

	// Sample-fanout SELECT — one row per (sample, covered anchor).
	fanout := NewQuery().From(innerSub)
	fanout.Select(groupFrags...)
	fanout.Select(Col(srcTs))
	fanout.Select(Col(r.ValueColumn))
	if hasTemporality {
		fanout.Select(Col(rangeWindowTemporalityColumn(r)))
	}
	fanout.Select(As(
		windowedMatrixFanoutAnchorTsFrag(r, end, srcTs, stepNS, rangeNS, numAnchors, needsDeltaFirstLevel, useAggregateDeltaPrefix),
		RangeWindowAnchorAlias,
	))
	// Restrict the input scan to the offset-shifted
	// (Start - Offset - range, End - Offset] window the anchor grid
	// covers — same pushdown as emitWindowedArrayMatrix, against srcTs
	// (the timestamp column present in the fanout's FROM). See
	// maybePushInnerScanTimeBounds.
	if useAggregateDeltaPrefix {
		if err := e.applyMatrixFanoutScanBoundAggregate(fanout, r, srcTs, end, stepNS, rangeNS, numAnchors); err != nil {
			return err
		}
	} else {
		e.applyMatrixFanoutScanBound(fanout, r, srcTs, end, stepNS, rangeNS, numAnchors, needsDeltaFirstLevel)
	}

	fanoutSource := fanout.Frag()
	// #2429: cap how many (series, anchor) fanout rows can ever reach the
	// regroup GROUP BY below via a genuine LIMIT — that GROUP BY is a
	// blocking operator (it cannot emit any group until it has consumed
	// the entire fanned-out input), so this is the last point upstream of
	// it where a LIMIT still acts as a real pipeline short-circuit rather
	// than racing a value-check against an already-blocking stage. See
	// rateWindowFanoutBoundedSourceFrag's own doc comment for the full
	// history of designs that guarded the wrong (downstream) stage first.
	fanoutSource = rateWindowFanoutBoundedSourceFrag(
		fanoutSource, groupFrags, srcTs, r.ValueColumn, rangeWindowTemporalityColumn(r), hasTemporality,
		e.rateWindowFanoutRowBound(), RateWindowFanoutBudgetMessage,
	)

	// Regroup SELECT — rebuild the per-(series, anchor) window array. When
	// the Input carries a TemporalityColumn, also read the series' single
	// AggregationTemporality reading via any() — a series has ONE
	// temporality for its lifetime (identified by chplan.RoleTemporality),
	// so any() over the (series, anchor) group's rows is exact.
	regroup := NewQuery().From(fanoutSource)
	regroup.Select(groupFrags...)
	regroup.Select(Col(RangeWindowAnchorAlias))
	if hasTemporality {
		regroup.Select(As(Call("any", Col(rangeWindowTemporalityColumn(r))), windowTemporalityAlias))
	}
	if needsDeltaFirstLevel {
		windowStart := rangeStartFrag(Col(RangeWindowAnchorAlias), rangeNS)
		regroup.Select(As(
			seriesArrayPairIfFrag(r, srcTs, r.ValueColumn, Gt(Col(srcTs), windowStart)),
			"window_pairs",
		))
		regroup.Select(As(
			seriesArrayPairIfFrag(r, srcTs, r.ValueColumn, Lte(Col(srcTs), windowStart)),
			deltaPrefixPairsAlias,
		))
	} else {
		regroup.Select(As(seriesArrayPairFrag(r, srcTs, r.ValueColumn), "window_pairs"))
	}
	regroupKeys := make([]Frag, 0, len(groupFrags)+1)
	regroupKeys = append(regroupKeys, groupFrags...)
	regroupKeys = append(regroupKeys, Col(RangeWindowAnchorAlias))
	regroup.GroupBy(regroupKeys...)
	extraColumns := make([]string, 0, 1)
	if needsDeltaFirstLevel {
		extraColumns = append(extraColumns, deltaPrefixPairsAlias)
	}
	regroupSource := dedupWindowPairsLayer(
		regroup.Frag(), groupFrags, true, hasTemporality,
		matrixWindowPairsAlreadyDeduped(r), extraColumns...,
	)
	if needsDeltaFirstLevel {
		if useAggregateDeltaPrefix {
			regroupSource, err = e.deltaMatrixLevelSourceAggregate(
				r, regroupSource, groupFrags, []string{"window_pairs"}, r.NativeGroupArray, end, stepNS, rangeNS, numAnchors,
			)
			if err != nil {
				return err
			}
		} else {
			regroupSource = deltaMatrixLevelSource(regroupSource, groupFrags, r.NativeGroupArray)
		}
	}

	// Mid SELECT — window_vals + counter_delta + first/last_ts + first_val.
	// window_pairs is timestamp-deduplicated first so a duplicate
	// (series, ts) sample does not inflate the per-anchor sample count and
	// corrupt the extrapolation (see dedupWindowPairsByTsFrag). counter_delta
	// routes through CounterOrDeltaSum — see the instant-path emitter
	// (emitWindowedArrayExtrapolated) and issue #1628.
	temporalityRef := windowTemporalityRef(r)
	mid := NewQuery().From(regroupSource)
	mid.Select(groupFrags...)
	mid.Select(Col(RangeWindowAnchorAlias))
	mid.Select(As(windowValsFrag(), "window_vals"))
	mid.Select(As(CounterOrDeltaSum(BareIdent("window_pairs"), temporalityRef), "counter_delta"))
	mid.Select(As(firstTsFrag(), "first_ts"))
	mid.Select(As(lastTsFrag(), "last_ts"))
	firstVal := firstValFrag()
	if needsDeltaFirstLevel {
		firstVal = deltaFirstValFrag(
			temporalityRef,
			Add(Col(deltaAnchorLevelsAlias), firstVal),
			firstVal,
		)
	}
	mid.Select(As(firstVal, "first_val"))

	// Extrap SELECT — Prom-side scalars derived per-(series, anchor).
	extrap := NewQuery().From(mid.Frag())
	extrap.Select(groupFrags...)
	extrap.Select(Col(RangeWindowAnchorAlias))
	extrap.Select(Col("window_vals"))
	extrap.Select(Col("counter_delta"))
	extrap.Select(Col("first_val"))
	extrap.Select(As(sampledIntervalFrag(), "sampled_interval"))
	extrap.Select(As(durationToStartFrag(rangeStart), "duration_to_start"))
	extrap.Select(As(durationToEndFrag(anchor), "duration_to_end"))

	// Outer SELECT — per-(series, anchor) row.
	outer := NewQuery().From(extrap.Frag())
	outer.Select(groupFrags...)
	outer.Select(Col(RangeWindowAnchorAlias))
	// Also surface anchor_ts under the schema timestamp column name so an
	// outer Aggregate that injected `ColumnRef{TimestampColumn}` into its
	// per-step GROUP BY (see internal/promql/lower.go `bucket_ts` branch)
	// resolves the reference. Without this alias, `sum by (X) (rate(m[5m]))`
	// in range mode fails at CH with `Unknown expression identifier
	// 'bucket_ts'` — the inner Aggregate's `TimeUnix AS bucket_ts`
	// projection has no `TimeUnix` to read from. Keeping the bare
	// `anchor_ts` column intact so downstream `wrapWithSampleProjection`
	// (api/prom/handler.go) and the histogram/instant_fn callers that
	// still read `anchor_ts` directly continue to work. See
	// projectAnchorAsTimestampColumn for the anchor_ts-as-TimestampColumn
	// fallback.
	projectAnchorAsTimestampColumn(outer, r)
	outer.Select(As(extrapolatedValueFrag(kind, rangeSeconds), r.ValueColumn))
	outer.Where(windowLenAtLeastFrag("window_vals", 2))

	return e.emitSelect(outer)
}

// windowedMatrixFanoutAnchorTsFrag renders the per-sample anchor_ts fanout
// expression for emitWindowedArrayExtrapolatedMatrix's sample-fanout SELECT
// — an arrayJoin over every anchor a sample covers, plus (when
// needsDeltaFirstLevel) the counter-reset prefix anchors
// deltaPrefixAnchorArrayFrag / deltaPrefixAggregateRawAnchorArrayFrag
// contribute. Split out of emitWindowedArrayExtrapolatedMatrix to keep that
// function under golangci-lint's funlen ceiling.
func windowedMatrixFanoutAnchorTsFrag(
	r *chplan.RangeWindow, end Frag, srcTs string, stepNS, rangeNS, numAnchors int64,
	needsDeltaFirstLevel, useAggregateDeltaPrefix bool,
) Frag {
	if !needsDeltaFirstLevel {
		return sampleAnchorFanoutFrag(end, Col(srcTs), stepNS, rangeNS, numAnchors)
	}
	prefixArray := deltaPrefixAnchorArrayFrag(
		end, Col(srcTs), Col(rangeWindowTemporalityColumn(r)), stepNS, rangeNS, numAnchors,
	)
	if useAggregateDeltaPrefix {
		// The exact mechanism's raw term only ever needs the CURRENT,
		// still-open day's contribution (deltaMatrixLevelSourceAggregate's
		// aggregate stream supplies every full day strictly before it) —
		// deltaPrefixAggregateRawAnchorArrayFrag additionally requires the
		// assigned anchor to share the sample's own day, dropping (never
		// double-counting) a sample whose first-eligible anchor would
		// otherwise land on a later day already covered by the aggregate
		// table.
		prefixArray = deltaPrefixAggregateRawAnchorArrayFrag(end, Col(srcTs), Col(rangeWindowTemporalityColumn(r)), stepNS, rangeNS, numAnchors)
	}
	return Call(
		"arrayJoin",
		Call(
			"arrayConcat",
			sampleAnchorFanoutArrayFrag(end, Col(srcTs), stepNS, rangeNS, numAnchors),
			prefixArray,
		),
	)
}

// firstTsFrag renders `tupleElement(window_pairs[1], 1)` — the first
// sample's timestamp (DateTime64(9)) extracted from the per-window
// pair array. Mirrors Prom's `samples.Floats[0].T`.
func firstTsFrag() Frag {
	return tupleElemFrag(Subscript(BareIdent("window_pairs"), InlineLit(int64(1))), 1)
}

// lastTsFrag renders `tupleElement(window_pairs[length(window_pairs)], 1)`
// — the last sample's timestamp. Mirrors Prom's
// `samples.Floats[numSamplesMinusOne].T`.
func lastTsFrag() Frag {
	return tupleElemFrag(
		Subscript(BareIdent("window_pairs"), Call("length", BareIdent("window_pairs"))), 1,
	)
}

// firstValFrag renders `tupleElement(window_pairs[1], 2)` — the first
// sample's value, needed by the counter clamp-to-zero shortcut so the
// extrapolated rate doesn't dip below zero when the counter started
// inside the window.
func firstValFrag() Frag {
	return tupleElemFrag(Subscript(BareIdent("window_pairs"), InlineLit(int64(1))), 2)
}

// deltaPrefixSumFrag sums the values of a `delta_prefix_pairs`-shaped
// (timestamp, value) array. alreadyDeduped skips the dedupWindowPairsByTsFrag
// wrap: set only when pairs was itself assembled via a native, self-deduping
// timeSeriesGroupArray(If) aggregate (cerberus issues #2749 / #2862) — see
// each caller's own doc for why the flag is threaded explicitly rather than
// read off r.NativeGroupArray inside this shared helper.
func deltaPrefixSumFrag(pairs Frag, alreadyDeduped bool) Frag {
	if !alreadyDeduped {
		pairs = dedupWindowPairsByTsFrag(pairs)
	}
	return Call(
		"arraySum",
		Call("arrayMap", Lambda1("p", tupleElemFrag(BareIdent("p"), 2)), pairs),
	)
}

// deltaFirstValFrag selects reconstructedLevel only for OTel DELTA series and
// preserves rawFirst for CUMULATIVE / UNSPECIFIED series. Prometheus's
// counter-zero clamp interprets its first value as a cumulative counter level,
// so feeding it a single raw DELTA increment shortens duration_to_start after
// older observations age out of the range.
func deltaFirstValFrag(temporality, reconstructedLevel, rawFirst Frag) Frag {
	return If(
		Eq(temporality, InlineLit(schema.AggregationTemporalityDelta)),
		reconstructedLevel,
		rawFirst,
	)
}

// rangeStartFrag renders `<end> - toIntervalNanosecond(<rangeNS>)` —
// Prom's `rangeStart = enh.Ts - durationMilliseconds(ms.Range+vs.Offset)`
// (functions.go's `extrapolatedRate`). end may render arbitrary CH
// expressions; the
// rangeNS bound is inline.
func rangeStartFrag(end Frag, rangeNS int64) Frag {
	return Sub(end, Call("toIntervalNanosecond", InlineLit(rangeNS)))
}

// secondsBetweenBeyondFrag is [secondsBetweenFrag] widened by beyond, the
// part of the distance that lies outside the instants a DateTime64(9)
// holds: `toFloat64(dateDiff('nanosecond', from, to) + <beyond ns>) / 1e9`.
// The sum is Int64 nanoseconds, so the Float64 conversion rounds once, as
// for an unwidened distance; a zero beyond renders [secondsBetweenFrag].
func secondsBetweenBeyondFrag(from, to Frag, beyond time.Duration) Frag {
	if beyond == 0 {
		return secondsBetweenFrag(from, to)
	}
	return Div(
		Call("toFloat64", Add(Call("dateDiff", InlineLit("nanosecond"), from, to), InlineLit(beyond.Nanoseconds()))),
		BareIdent("1e9"),
	)
}

// secondsBetweenFrag renders `toFloat64(dateDiff('nanosecond', <from>, <to>)) / 1e9`
// — a nanosecond span in seconds (Float64). The single source for the
// sampled-interval and both duration-to-edge raw computations, shared by the
// materialized path (operands = aliases / window-edge Frags) and the fused path
// (operands = inline slice-derived ts). The `1e9` divisor stays in scientific
// (BareIdent) form to be byte-stable against the pinned goldens.
func secondsBetweenFrag(from, to Frag) Frag {
	return Div(
		Call("toFloat64", Call("dateDiff", InlineLit("nanosecond"), from, to)),
		BareIdent("1e9"),
	)
}

// sampledIntervalFrag renders the per-window sampled interval in
// seconds (Float64): `dateDiff('nanosecond', first_ts, last_ts) / 1e9`.
// Mirrors Prom's `sampledInterval := float64(lastT-firstT) / 1000`
// (functions.go's `extrapolatedRate`), substituting nanosecond precision
// for the
// millisecond timebase Prom carries.
func sampledIntervalFrag() Frag {
	return secondsBetweenFrag(BareIdent("first_ts"), BareIdent("last_ts"))
}

// durationToStartFrag renders the per-window distance from the left
// window edge to the first sample, applying Prom's extrapolation
// threshold, which `functions.go`'s `extrapolatedRate` computes as:
//
//	durationToStart := float64(firstT-rangeStart) / 1000
//	averageDurationBetweenSamples := sampledInterval / float64(numSamplesMinusOne)
//	extrapolationThreshold := averageDurationBetweenSamples * 1.1
//	if durationToStart >= extrapolationThreshold {
//	    durationToStart = averageDurationBetweenSamples / 2
//	}
//
// The counter clamp-to-zero shortcut that follows it in the same Prom
// function is applied
// downstream inside [extrapolatedValueFrag] because it has to share the
// counter_delta / first_val handles with the result accumulator —
// keeping the two halves co-located keeps the dependent-arithmetic
// chain readable in the emitted SQL.
//
// `sampled_interval` is a mid-layer alias the extrap layer carries
// through; `numSamplesMinusOne` is computed inline as
// `length(window_vals) - 1` (the outer WHERE clause's `length >= 2`
// gate guarantees the divisor is non-zero). rangeStart is supplied as
// a Frag so the instant + matrix paths can pin the appropriate
// window-left expression (instant: `end - range`; matrix:
// `anchor_ts - range`).
func durationToStartFrag(rangeStart Frag) Frag {
	raw := durationToStartRawFrag(rangeStart)
	return extrapThresholdClampFrag(raw)
}

// numSamplesMinusOneFrag renders `(length(window_vals) - 1)` — the
// sample-interval count the extrapolation arithmetic divides by; the
// outer WHERE `length >= 2` gate keeps it non-zero.
func numSamplesMinusOneFrag(arr Frag) Frag {
	return Paren(Sub(Call("length", arr), InlineLit(int64(1))))
}

// extrapolationThresholdFactor is Prom's `extrapolationThreshold =
// averageDurationBetweenSamples * 1.1` cutoff (functions.go): when the gap to a
// window edge exceeds it, the gap is replaced with half the average interval.
const extrapolationThresholdFactor = 1.1

// extrapThresholdClampExpr renders Prom's extrapolation-threshold clamp over
// operand Frags:
//
//	if(<raw> >= 1.1 * <sampledInterval> / <nm1>, <sampledInterval> / <nm1> / 2, <raw>)
//
// Shared by the materialized path (operands = mid-layer column aliases, single
// tokens) and the fused path (operands = inline slice-derived exprs); the
// arithmetic shape is identical, the caller supplies aliased-or-inline operands,
// so the rendered SQL is byte-identical for each path.
func extrapThresholdClampExpr(raw, sampledInterval, nm1 Frag) Frag {
	threshold := Div(Mul(InlineLit(extrapolationThresholdFactor), sampledInterval), nm1)
	halfAvg := Div(Div(sampledInterval, nm1), InlineLit(int64(2)))
	return Call("if", Gte(raw, threshold), halfAvg, raw)
}

// extrapThresholdClampFrag is the materialized-path adapter: it clamps `raw`
// against the `sampled_interval` mid-layer alias and the inline
// `length(window_vals) - 1`.
func extrapThresholdClampFrag(raw Frag) Frag {
	return extrapThresholdClampExpr(raw, BareIdent("sampled_interval"), numSamplesMinusOneFrag(BareIdent("window_vals")))
}

// durationToStartRawFrag renders the un-clamped duration-to-start in
// seconds: `toFloat64(dateDiff('nanosecond', rangeStart, first_ts)) / 1e9`.
// Mirrors Prom's `float64(firstT-rangeStart) / 1000`. The `1e9` divisor
// is an emitter-controlled query-shape constant kept in scientific form
// (BareIdent) to stay byte-stable against the pinned goldens.
func durationToStartRawFrag(rangeStart Frag) Frag {
	return secondsBetweenFrag(rangeStart, BareIdent("first_ts"))
}

// durationToEndFrag renders the per-window distance from the last
// sample to the right window edge, applying Prom's extrapolation
// threshold (no counter branch — Prom only clamps the LEFT edge to the
// counter's zero point).
//
// Mirrors the right-edge half of the same `extrapolatedRate` block:
//
//	durationToEnd := float64(rangeEnd-lastT) / 1000
//	if durationToEnd >= extrapolationThreshold {
//	    durationToEnd = averageDurationBetweenSamples / 2
//	}
//
// rangeEnd is supplied as a Frag so the instant + matrix paths can pin
// the appropriate window-right expression (instant: `end`; matrix:
// `anchor_ts`).
func durationToEndFrag(rangeEnd Frag) Frag {
	return extrapThresholdClampFrag(durationToEndRawFrag(rangeEnd))
}

// durationToEndRawFrag renders the un-clamped duration-to-end in
// seconds: `toFloat64(dateDiff('nanosecond', last_ts, rangeEnd)) / 1e9`.
// Mirrors Prom's `float64(rangeEnd-lastT) / 1000`.
func durationToEndRawFrag(rangeEnd Frag) Frag {
	return secondsBetweenFrag(BareIdent("last_ts"), rangeEnd)
}

// extrapolatedValueExpr renders Prom's per-window extrapolated value:
//
//	if(sampled_interval > 0,
//	   <raw_result> * ((sampled_interval + duration_to_start + duration_to_end) / sampled_interval [/ <range_seconds>]),
//	   nan)
//
// The `sampled_interval > 0` guard maps Prom's `len(samples.Floats) > 1`
// + non-collapsed-timestamp case to a NaN sample (the engine layer
// treats NaN as drop). It also dodges the divide-by-zero CH would
// otherwise hit when two samples landed at the same nanosecond.
//
// `<raw_result>` is `counter_delta` for rate / increase (counter-reset
// aware) and `(last_val - first_val)` for delta (gauge). For delta we
// reference `window_vals[length(window_vals)] - first_val` to avoid
// projecting a separate `last_val` alias.
//
// The optional `/ <range_seconds>` only applies to rate (Prom's
// `isRate` branch in functions.go's `extrapolatedRate`).
//
// The parenthesisation is load-bearing, not cosmetic. Reference builds the
// whole FACTOR first and applies it in a single multiplication
// (functions.go's `extrapolatedRate`):
//
//	factor := extrapolateToInterval / sampledInterval
//	if isRate { factor /= ms.Range.Seconds() }
//	resultFloat *= factor
//
// Multiplying by the undivided numerator and dividing the product
// afterwards — `(raw * num) / sampled_interval / range` — is the same value
// in exact arithmetic and a DIFFERENT float64, because (a*b)/c and a*(b/c)
// disagree by an ulp on most inputs. The compat harness compares float
// samples under an epsilon and the txtar goldens compare cerberus against
// its own arithmetic, so neither can see the drift; the identical inversion
// on the histogram-VALUED path (#2090), where bucket counts are compared
// against reference with no epsilon at all, is what made it visible. An ulp
// is observable wherever a rule compares a rate against a threshold, so the
// division stays on the factor. See
// TestExtrapolatedValueExpr_DividesFactorNotProduct.
//
// Shared by the materialized path (operands = mid-layer column aliases) and
// the fused path (operands = inline slice-derived exprs) — the arithmetic
// shape (counter-reset raw delta, the counter zero-crossing clamp, the
// factor, the rate `/ range_seconds`, the `sampled_interval > 0 ? … : nan`
// guard) is identical; the caller supplies aliased-or-inline operands so
// each path's SQL is byte-identical. `lastVal` is consumed only by the delta
// raw result.
func extrapolatedValueExpr(
	kind extrapolationKind, rangeSeconds float64,
	counterDelta, sampledInterval, firstVal, lastVal, durToStart, durToEnd Frag,
) Frag {
	// raw result: counter_delta for rate/increase, (last - first) for delta.
	//
	// counterDelta is embedded below as an operand of `*` (rawResult) and of
	// `/` (the counter zero-crossing clamp's denominator, both HIGHER
	// precedence than `+`), so a caller whose counterDelta is a compound
	// expression — rather than a bare identifier or a `Call(...)`, both
	// already atomic — MUST Paren-wrap it itself before passing it in; see
	// fixedAccumCounterDeltaFrag's own doc (range_window_fixed_accumulator.go)
	// for the caller this bites.
	rawResult := counterDelta
	if kind == extrapolationKindDelta {
		rawResult = Paren(Sub(lastVal, firstVal))
	}

	// duration_to_start, optionally clamped to the counter zero-crossing.
	// For counters Prom shortens it to the implied zero of the linear
	// extrapolation (functions.go) so the rate stays non-negative:
	//   if(counter_delta > 0 AND first_val >= 0,
	//      least(duration_to_start, sampled_interval * first_val / counter_delta),
	//      duration_to_start)
	durStart := durToStart
	if kind.isCounter() {
		durStart = Call(
			"if",
			And(
				Gt(counterDelta, InlineLit(int64(0))),
				Gte(firstVal, InlineLit(int64(0))),
			),
			Call("least", durToStart,
				Div(Mul(sampledInterval, firstVal), counterDelta)),
			durToStart,
		)
	}

	// factor numerator: sampled_interval + <durStart> + duration_to_end
	factorNum := Add(Add(sampledInterval, durStart), durToEnd)
	// The whole extrapolation factor, built and divided BEFORE it is applied
	// so the emitted arithmetic is reference's `factor := extrapolateToInterval
	// / sampledInterval; if isRate { factor /= range }` rather than a division
	// of the product (see this function's doc — the two differ by an ulp).
	factor := Div(Paren(factorNum), sampledInterval)
	if kind.isRate() {
		factor = Div(factor, InlineLit(rangeSeconds))
	}
	// <rawResult> * (<factor>) — reference's single `resultFloat *= factor`.
	value := Mul(rawResult, Paren(factor))

	return Call("if", Gt(sampledInterval, InlineLit(int64(0))), value, BareIdent("nan"))
}

// extrapolatedValueFrag is the materialized-path adapter: it binds the operands
// to the mid/extrap-layer column aliases. delta references
// `window_vals[length(window_vals)]` for last_val (no separate alias projected).
func extrapolatedValueFrag(kind extrapolationKind, rangeSeconds float64) Frag {
	lastVal := Subscript(BareIdent("window_vals"), Call("length", BareIdent("window_vals")))
	return extrapolatedValueExpr(kind, rangeSeconds,
		BareIdent("counter_delta"), BareIdent("sampled_interval"),
		BareIdent("first_val"), lastVal,
		BareIdent("duration_to_start"), BareIdent("duration_to_end"))
}

// emitWindowedArray writes the windowed-array SQL skeleton with the
// value Frag substituted in the outer SELECT position. The Frag can
// reference `window_vals` (Array(Float64)) and `counter_delta`
// (Float64); args bound inside it land at the outer SELECT position so
// positional `?` ordering follows the SQL stream.
//
// When r.OuterRange > 0 emission switches to the matrix path: each
// series emits one row per anchor (across [End-OuterRange, End] spaced
// by Step, end-inclusive) whose window holds at least minWindowSize
// samples, built via the sample-side fanout + regroup (see
// emitWindowedArrayMatrix). The outer SELECT additionally projects the
// anchor timestamp as `anchor_ts`.
//
// minWindowSize controls the PromQL "drop empty windows" semantics:
// when > 0, the outer SELECT adds `WHERE length(window_vals) >= N`
// so series (or (series, anchor) rows in the matrix shape) whose
// window holds fewer than N samples are dropped from the result —
// matching Prom's behaviour for rate / increase / delta / *_over_time,
// which all return no sample for those windows. Every matrix caller
// passes >= 1: the sample-side matrix shape produces no row at all for
// empty windows by construction (and PromQL/LogQL want exactly that).
func (e *emitter) emitWindowedArray(r *chplan.RangeWindow, value Frag, minWindowSize int) error {
	if r.TimestampColumn == "" {
		return fmt.Errorf("%w: RangeWindow.TimestampColumn unset", ErrUnsupported)
	}
	if r.ValueColumn == "" {
		return fmt.Errorf("%w: RangeWindow.ValueColumn unset", ErrUnsupported)
	}
	if r.OuterRange > 0 {
		if r.Step <= 0 {
			return fmt.Errorf("%w: RangeWindow.OuterRange > 0 requires Step > 0", ErrUnsupported)
		}
		return e.emitWindowedArrayMatrix(r, value, minWindowSize)
	}

	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	// Innermost SELECT — groupArray of (ts, value), sorted.
	innermost := NewQuery()
	innermost.Select(groupFrags...)
	innermost.Select(As(windowSamplePairsFrag(r, rangeWindowInputTimestampColumn(r), r.ValueColumn), "series_array"))
	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innermost.From(innerSub)
	// GroupBy is a no-op on an empty slice, so no length guard is needed.
	innermost.GroupBy(groupFrags...)
	// Bound the innermost groupArray to the single eval window so CH prunes
	// granules instead of groupArray-ing the full per-series retention (the
	// arrayFilter below stays as the precise post-groupArray gate). The
	// bound is rendered byte-identically by instantWindowScanBoundsFrags;
	// pushInstantScanBound fail-closes if the IR scan-time bound
	// (RangeWindow.InstantScanBounded, established by
	// chplan.AttachInstantScanTimeBounds) was never set, so a future
	// windowed-array shape cannot silently regress to an unbounded scan.
	if err := pushInstantScanBound(innermost, r, end, rangeNS); err != nil {
		return err
	}

	// Inner-middle SELECT — arrayFilter to the [end-range, end] window.
	innerMid := NewQuery().From(innermost.Frag())
	innerMid.Select(groupFrags...)
	innerMid.Select(As(windowFilterPairsFrag(end, rangeNS), "window_pairs"))

	// Middle SELECT — derives window_vals + counter_delta from window_pairs.
	mid := NewQuery().From(innerMid.Frag())
	mid.Select(groupFrags...)
	mid.Select(As(windowValsFrag(), "window_vals"))
	mid.Select(As(counterDeltaFrag(), "counter_delta"))

	// Outer SELECT — final value per series.
	outer := NewQuery().From(mid.Frag())
	outer.Select(groupFrags...)
	outer.Select(As(value, r.ValueColumn))
	if minWindowSize > 0 {
		outer.Where(windowLenAtLeastFrag("window_vals", minWindowSize))
	}

	return e.emitSelect(outer)
}

// emitWindowedArrayMatrix is the OuterRange > 0 variant: each series
// emits one row per anchor (across [End-OuterRange, End] spaced by
// Step, end-inclusive) whose window holds at least minWindowSize
// samples. The fanout is SAMPLE-SIDE: each input row arrayJoins across
// only the ≤ range/step + 1 anchors whose `(anchor - range, anchor]`
// window contains its timestamp (see sampleAnchorFanoutFrag), and a
// GROUP BY (series, anchor) rebuilds the per-window (ts, value) array.
// Subsequent layers operate on the per-(series, anchor) tuple exactly
// as before.
//
// SQL skeleton (with N = OuterRange/Step + 1):
//
//	SELECT series_key, anchor_ts, <valueFrag> AS value FROM (
//	  SELECT series_key, anchor_ts, <window_vals + counter_delta> FROM (
//	    SELECT series_key, anchor_ts, arraySort(groupArray((TimeUnix, Value))) AS window_pairs FROM (
//	      SELECT series_key, TimeUnix, Value,
//	        arrayJoin(arrayMap(i -> <end> - toIntervalNanosecond(i * <step_ns>),
//	                  range(<covered-anchor index bounds>))) AS anchor_ts
//	      FROM (<input>)
//	    ) GROUP BY series_key, anchor_ts
//	  )
//	)
//
// Memory shape: the previous emission grouped every series into one
// `series_array`, fanned THAT row across all N anchors, and re-filtered
// the full array per (series, anchor) — O(anchors × window_samples)
// peak (run 27277793810: CH hit its 2.12 GiB cap on a 24h/15s grid).
// The sample-side fanout materialises each sample only in the windows
// it belongs to — O(samples × range/step) total — while producing
// byte-identical window arrays per (series, anchor): same membership
// (the fanout predicate IS the window predicate), same arraySort
// ordering, same duplicate handling.
//
// Anchors whose window is empty produce no group here, whereas the old
// full-grid fanout materialised them and dropped them via the
// minWindowSize WHERE. Every matrix-mode caller passes
// minWindowSize >= 1 (PromQL/LogQL drop empty windows), so the two
// shapes agree row-for-row.
func (e *emitter) emitWindowedArrayMatrix(r *chplan.RangeWindow, value Frag, minWindowSize int) error {
	end := endExprFrag(r)
	rangeNS := r.Range.Nanoseconds()
	stepNS := r.Step.Nanoseconds()
	// End-inclusive anchor count. e.g. [5m:2m] = 5m/2m + 1 = 3 anchors
	// at end, end-2m, end-4m. Truncating division matches Prom semantics.
	numAnchors := outerAnchorCount(r)
	end, numAnchors = stepAlignGrid(r, end, stepNS, numAnchors)
	groupFrags, err := e.collectGroupByFrags(r.GroupBy)
	if err != nil {
		return err
	}

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return err
	}
	innerSub, srcTs := fanoutTsSource(innerSub, rangeWindowInputTimestampColumn(r))

	// Sample-fanout SELECT — one row per (sample, covered anchor).
	fanout := NewQuery().From(innerSub)
	fanout.Select(groupFrags...)
	fanout.Select(Col(srcTs))
	fanout.Select(Col(r.ValueColumn))
	fanout.Select(As(
		sampleAnchorFanoutFrag(end, Col(srcTs), stepNS, rangeNS, numAnchors),
		RangeWindowAnchorAlias,
	))
	// Restrict the input scan to the offset-shifted
	// (Start - Offset - range, End - Offset] window the anchor grid
	// covers, so CH prunes partitions / granules instead of fanning the
	// whole series history through sampleAnchorFanoutFrag. The bound
	// references srcTs (the timestamp column actually present in the
	// fanout's FROM — the same column the fanout / regroup read), and
	// ANDs with any predicate already on the input. Gated on Start/End
	// being set, so subquery-internal shapes stay byte-stable. See
	// maybePushInnerScanTimeBounds.
	maybePushInnerScanTimeBounds(fanout, r, srcTs, rangeNS)

	// Regroup SELECT — rebuild the per-(series, anchor) window array.
	regroup := NewQuery().From(fanout.Frag())
	regroup.Select(groupFrags...)
	regroup.Select(Col(RangeWindowAnchorAlias))
	regroup.Select(As(windowSamplePairsFrag(r, srcTs, r.ValueColumn), "window_pairs"))
	regroupKeys := make([]Frag, 0, len(groupFrags)+1)
	regroupKeys = append(regroupKeys, groupFrags...)
	regroupKeys = append(regroupKeys, Col(RangeWindowAnchorAlias))
	regroup.GroupBy(regroupKeys...)

	// Middle SELECT — window_vals + counter_delta per (series, anchor).
	mid := NewQuery().From(regroup.Frag())
	mid.Select(groupFrags...)
	mid.Select(Col(RangeWindowAnchorAlias))
	mid.Select(As(windowValsFrag(), "window_vals"))
	mid.Select(As(counterDeltaFrag(), "counter_delta"))

	// Outer SELECT — per-(series, anchor) row.
	outer := NewQuery().From(mid.Frag())
	outer.Select(groupFrags...)
	outer.Select(Col(RangeWindowAnchorAlias))
	// See emitWindowedArrayExtrapolatedMatrix and
	// projectAnchorAsTimestampColumn for the rationale: surface anchor_ts
	// under the schema timestamp column so a wrapping Aggregate's
	// per-step GROUP BY (ColumnRef{TimestampColumn}) resolves.
	projectAnchorAsTimestampColumn(outer, r)
	outer.Select(As(value, r.ValueColumn))
	if minWindowSize > 0 {
		outer.Where(windowLenAtLeastFrag("window_vals", minWindowSize))
	}

	return e.emitSelect(outer)
}

// collectGroupByFrags renders each GroupBy expression to an isolated
// captured SQL+args once, then returns a []Frag that replays only the
// SQL (no args) into the receiving Builder. Args captured during
// pre-render are appended to e.args at call time so they land in the
// final args slice at the position the first occurrence (the outermost
// SELECT-list) writes — matching the legacy collectGroupBy
// semantics.
//
// The pre-render-once + splice-only-string shape means group-by
// expressions can appear in both the SELECT-list and the GROUP BY
// clause without binding their args twice.
func (e *emitter) collectGroupByFrags(group []chplan.Expr) ([]Frag, error) {
	out := make([]Frag, 0, len(group))
	for _, g := range group {
		// Render to a separate buffer so we can reuse the string. Threaded
		// with e.strategies (not a bare &Builder{}) so a JSON-typed
		// MapAccess/FieldAccess would render correctly here too: every
		// current lowering path pre-computes JSON-strategy-dependent
		// expressions into a preceding chplan.Project before they reach
		// RangeWindow.GroupBy, so this only ever sees bare ColumnRefs
		// today, but a future lowering that feeds a raw attribute access
		// straight into GroupBy must not silently mis-render against a
		// JSON-typed column.
		sub := &Builder{strategies: e.strategies, env: e}
		if err := sub.Expr(g); err != nil {
			return nil, err
		}
		// Expr's error is already checked above; Build's sticky b.err is
		// therefore always nil here — see Builder.err.
		sql, args, _ := sub.Build()
		// Append captured args to the emitter so they land at the
		// position the outer SELECT-list will reference them. Since
		// every supported group-by expression is currently arg-free
		// (bare ColumnRef), `args` is empty in practice; the append
		// is harmless when it is non-empty for future expressions.
		e.args = append(e.args, args...)
		out = append(out, verbatim(sql))
	}
	return out, nil
}

// plainGroupColumnNames returns the unqualified column identity of the range
// window's series keys. The ordinary window emitters currently support bare
// ColumnRef keys only (collectGroupByFrags documents the same contract); this
// explicit check lets the instant DELTA prefix join qualify both sides without
// guessing at a rendered expression's output name.
func plainGroupColumnNames(group []chplan.Expr) ([]string, error) {
	columns := make([]string, len(group))
	for i, expr := range group {
		ref, ok := expr.(*chplan.ColumnRef)
		if !ok || ref.Qualifier != "" || ref.Name == "" {
			return nil, fmt.Errorf(
				"%w: DELTA prefix reconstruction requires unqualified ColumnRef group keys",
				ErrUnsupported,
			)
		}
		columns[i] = ref.Name
	}
	return columns, nil
}
