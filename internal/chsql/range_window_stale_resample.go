package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// nativeResampleFn is the ClickHouse-native aggregate that carries the latest
// in-window sample value forward to each grid point — the native counterpart
// to RangeLWR's argMax sample-fan-out. It is a member of the experimental
// timeSeries*ToGrid family (same allow_experimental_time_series_aggregate_
// functions gate as timeSeriesRateToGrid).
const nativeResampleFn = "timeSeriesResampleToGridWithStaleness"

// nativeResampleStateFn and nativeResampleMergeFn are [nativeResampleFn]'s
// partial-state combinator pair, which a merging
// [chplan.RangeWindowStaleResample] builds and merges per series name
// ([mergedStaleResampleFrag]).
const (
	nativeResampleStateFn = "timeSeriesResampleToGridWithStalenessState"
	nativeResampleMergeFn = "timeSeriesResampleToGridWithStalenessMerge"
)

// emitRangeWindowStaleResample renders a chplan.RangeWindowStaleResample — the
// experimental ClickHouse-native lowering of a range-mode bare instant-vector
// selector (the staleness / instant-vector-selection shape). It produces
// EXACTLY the canonical 4-column Sample row shape RangeLWR emits, so any
// surrounding plan tree (aggregations, arithmetic, instant fns) is byte-for-byte
// unaffected by the substitution:
//
//	SELECT MetricName, Attributes, anchor_ts AS TimeUnix,
//	       toFloat64(assumeNotNull(grid_val)) AS Value
//	FROM (
//	  SELECT MetricName, Attributes,
//	         timeSeriesResampleToGridWithStaleness(<start>, <end>, <step_s>, <stale_s>)(<ts>, <val>) AS grid,
//	         timeSeriesRange(<start>, <end>, <step_s>) AS grid_ts
//	  FROM (<inner Scan/Filter>)
//	  GROUP BY MetricName, Attributes
//	)
//	ARRAY JOIN grid AS grid_val, grid_ts AS anchor_ts
//	WHERE grid_val IS NOT NULL
//
// Load-bearing details, each matching a RangeLWR invariant:
//
//   - `ARRAY JOIN grid AS grid_val, grid_ts AS anchor_ts` explodes the two
//     parallel arrays IN LOCKSTEP, so each resampled value lands on the same
//     row as its timeSeriesRange anchor — the anchor_ts column is the same
//     `[Start, End]` grid RangeLWR walks.
//   - `WHERE grid_val IS NOT NULL` converts native NULL cells (no sample in
//     the staleness window — the aggregate returns Array(Nullable(Float64)))
//     into ABSENT rows, exactly the staleness gap RangeLWR produces when no
//     fanned sample reaches an anchor.
//   - `toFloat64(assumeNotNull(grid_val))` strips the Nullable so Value is a
//     non-nullable Float64 (load-bearing for prod clickhouse-go strictness; chDB
//     tolerates Nullable but prod 502s — e.g. count_values lifting Value into a
//     Map(String, Nullable(String)) label). `toFloat64` alone keeps the Nullable
//     (toFloat64(Nullable(Float64)) is still Nullable), so assumeNotNull is
//     required; the IS NOT NULL filter has already removed every NULL, so it
//     never drops a real value.
//   - anchor_ts is surfaced under the schema TimestampColumn name so the
//     canonical 4-column contract holds for downstream consumers.
//
// The grid bounds fold the Offset modifier the same way RangeLWR's membership
// base does: both Start and End shift left by Offset so the window slides back
// to `[End - Offset - Lookback, End - Offset]` per anchor, WITHOUT moving the
// emitted anchor timestamp (the timeSeriesRange axis stays on the unshifted
// grid). See the RangeWindowStaleResample doc for the closed-vs-half-open left-edge
// note (the one documented, fixture-invisible divergence from RangeLWR).
//
// The experimental setting is NOT emitted here — the engine detects the node in
// the plan (shared planHasTSGridNative path) and stamps
// allow_experimental_time_series_aggregate_functions=1 onto the per-query ctx.
func (e *emitter) emitRangeWindowStaleResample(r *chplan.RangeWindowStaleResample) error {
	if r.SeriesKey != nil {
		frame, err := e.staleResampleFrame(r)
		if err != nil {
			return err
		}
		return e.emitKeyedFrame(frame, r.SeriesKey, unkeyedColumns(r.RowType()))
	}
	grids, columns, err := e.staleResampleGrids(r)
	if err != nil {
		return err
	}

	// Outer SELECT — explode the parallel arrays in lockstep, drop NULL cells,
	// cast to a non-nullable Float64, and surface anchor_ts under the schema
	// timestamp column name (the canonical 4-column Sample contract).
	outer := NewQuery().From(grids)
	outer.Select(Col(columns.MetricName))
	outer.Select(Col(columns.Attributes))
	outer.Select(As(nativeAnchorTimestampFrag(), columns.Timestamp))
	outer.Select(As(Call("toFloat64", Call("assumeNotNull", Col(nativeGridValAlias))), columns.Value))
	outer.ArrayJoin(
		As(Col(nativeGridArrayAlias), nativeGridValAlias),
		As(Col(nativeGridTSAlias), RangeWindowAnchorAlias),
	)
	outer.Where(IsNotNull(Col(nativeGridValAlias)))

	return e.emitSelect(outer)
}

// staleResampleGrids renders the level of r that holds one row per output
// series — after any MergeName merge — with its metric name and attributes
// columns, its resample grid ([nativeGridArrayAlias]) and its anchor axis
// ([nativeGridTSAlias]), and returns it with r's input columns.
func (e *emitter) staleResampleGrids(r *chplan.RangeWindowStaleResample) (Frag, chplan.StaleResampleColumns, error) {
	columns, ok := r.InputColumns()
	if !ok {
		return nil, columns, fmt.Errorf("%w: RangeWindowStaleResample requires a closed child schema with unique named metric-name/attributes/timestamp/value roles", ErrUnsupported)
	}
	if r.Step <= 0 {
		return nil, columns, fmt.Errorf("%w: RangeWindowStaleResample requires Step > 0 (range mode)", ErrUnsupported)
	}
	if r.Start.IsZero() || r.End.IsZero() {
		return nil, columns, fmt.Errorf("%w: RangeWindowStaleResample requires pinned Start/End (range mode)", ErrUnsupported)
	}

	// Offset folds onto both grid bounds (window slides back), mirroring the
	// rate native emit. nativeGridTimeBoundFrag renders the whole-second
	// DateTime literal timeSeriesResampleToGridWithStaleness's
	// start_timestamp/end_timestamp parameters are documented as accepting
	// (see its doc comment) — NOT the DateTime64(9) offsetShiftedTimeFrag
	// produces, which this family's argument coercion cannot always digest.
	offsetNS := r.Offset.Nanoseconds()
	startFrag := nativeGridTimeBoundFrag(r.Start, offsetNS)
	endFrag := nativeGridTimeBoundFrag(r.End, offsetNS)
	stepSeconds := int64(r.Step.Seconds())
	stalenessSeconds := int64(r.Lookback.Seconds())

	// timeSeriesResampleToGridWithStaleness(start, end, step_s, stale_s)(ts, value)
	// — the compiled C++ aggregate returning the per-grid-point latest in-window
	// value as Array(Nullable(Float64)). Two paren groups (params then args),
	// rendered by Parametric.
	resampleParams := []Frag{startFrag, endFrag, InlineLit(stepSeconds), InlineLit(stalenessSeconds)}
	gridAgg := Parametric(
		nativeResampleFn,
		resampleParams,
		timestampDateTime64(Col(columns.Timestamp)),
		Col(columns.Value),
	)
	// timeSeriesRange(start, end, step_s) — the parallel anchor-timestamp axis,
	// exploded 1:1 with gridAgg in the ARRAY JOIN below. It MUST render the
	// UNSHIFTED query grid [Start, End]: the anchor axis is surfaced as the
	// emitted Timestamp column, and Offset must NOT move the reported
	// timestamps — it shifts only the aggregate's membership window (gridAgg's
	// start/end). This mirrors the fan-out, which reports the query-grid anchor
	// while selecting from the (anchor-Offset-lookback, anchor-Offset] span.
	// Both arrays have identical length (same step, same span width), so the
	// i-th offset-shifted aggregate value lands on the i-th unshifted anchor.
	// nativeGridTimeBoundFrag(_, 0) renders the same whole-second literal
	// shape as startFrag/endFrag above (offset 0), keeping this axis and
	// gridAgg's in lockstep.
	gridStartFrag := nativeGridTimeBoundFrag(r.Start, 0)
	gridEndFrag := nativeGridTimeBoundFrag(r.End, 0)
	gridTS := Call("timeSeriesRange", gridStartFrag, gridEndFrag, InlineLit(stepSeconds))

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return nil, columns, err
	}

	// Inner SELECT — one row per series carrying the (grid, grid_ts) pair.
	// A merging node aggregates each stored series' resample STATE here and
	// merges the states of one series name below (mergedStaleResampleFrag).
	inner := NewQuery().From(innerSub)
	inner.Select(Col(columns.MetricName))
	inner.Select(Col(columns.Attributes))
	if r.MergeName == nil {
		inner.Select(As(gridAgg, nativeGridArrayAlias))
		inner.Select(As(gridTS, nativeGridTSAlias))
	} else {
		inner.Select(As(Parametric(nativeResampleStateFn, resampleParams, timestampDateTime64(Col(columns.Timestamp)), Col(columns.Value)), nativeGridStateAlias))
	}
	// Prune the inner scan to the offset-shifted half-open grid span
	// `(Start - Offset - Lookback, End - Offset]` BEFORE the per-series
	// GROUP BY so ClickHouse skips granules outside the eval window — the
	// resample aggregate otherwise consumes every retained sample of every
	// matching series. Gated on Start/End (always pinned on this node, but
	// kept for a single uniform contract with the fan-out shapes).
	maybePushRangeScanTimeBound(inner, columns.Timestamp, r.Start, r.End, offsetNS, r.Lookback.Nanoseconds())
	inner.GroupBy(Col(columns.MetricName), Col(columns.Attributes))
	grids := inner.Frag()
	if r.MergeName != nil {
		grids = mergedStaleResampleFrag(r.MergeName, columns, grids, resampleParams, gridTS)
	}
	return grids, columns, nil
}

// mergedStaleResampleFrag merges states, one resample state per stored
// series ([nativeGridStateAlias]), into one grid per series name — mergeName
// over the stored name — and label set: the grid of the union of their
// samples, beside the anchor axis gridTS. It runs over one row per stored
// series, never per sample.
func mergedStaleResampleFrag(mergeName chplan.Expr, columns chplan.StaleResampleColumns, states Frag, params []Frag, gridTS Frag) Frag {
	name := func(b *Builder) { _ = b.Expr(mergeName) }
	// The merged name rides under its own alias and is renamed one level
	// up: aliased as the stored-name column in the SELECT that groups by
	// it, the alias would shadow the column the GROUP BY key reads.
	merged := NewQuery().From(states)
	merged.Select(As(name, nativeMergedNameAlias))
	merged.Select(Col(columns.Attributes))
	merged.Select(As(Parametric(nativeResampleMergeFn, params, Col(nativeGridStateAlias)), nativeGridArrayAlias))
	merged.Select(As(gridTS, nativeGridTSAlias))
	merged.GroupBy(name, Col(columns.Attributes))
	renamed := NewQuery().From(merged.Frag())
	renamed.Select(As(Col(nativeMergedNameAlias), columns.MetricName))
	renamed.Select(Col(columns.Attributes))
	renamed.Select(Col(nativeGridArrayAlias))
	renamed.Select(Col(nativeGridTSAlias))
	return renamed.Frag()
}

// nativeMergedNameAlias is the series name a merging resample groups its
// stored names' states by ([mergedStaleResampleFrag]).
const nativeMergedNameAlias = "merged_name"
