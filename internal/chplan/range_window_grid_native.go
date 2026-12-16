package chplan

import (
	"slices"
	"time"
)

// RangeWindowGridNative is the experimental, ClickHouse-native lowering of a
// `rate(<counter>[<Range>])` range query (query_range, Step > 0). It is
// the opt-in counterpart to RangeWindow's arrayJoin fan-out: instead of
// fanning every sample across its covered anchors and re-grouping into
// per-window arrays, the emitter renders ClickHouse's compiled
// `timeSeriesRateToGrid` aggregate, which computes the Prometheus
// `extrapolatedRate` value at every grid point in one C++ pass.
//
// The node is produced by the PromQL lowering ONLY when ALL of:
//
//   - The wired native-rate strategy is active (the ts_grid_range feature,
//     resolved from chopt.EnabledSet and injected into the lowering as a
//     RangeLowerers strategy — never read per query). Default off.
//   - Func names a member of the timeSeries*ToGrid family a Native*Lowerer
//     is wired for: "rate", "increase", "changes", "resets", "deriv",
//     "predict_linear", "delta", "irate", "idelta" (see
//     internal/chsql.nativeTSGridFn). "increase" reuses rate's own
//     timeSeriesRateToGrid aggregate, multiplied back by the window seconds
//     at emit time — Prometheus's `increase()` IS `extrapolatedRate()`
//     without the final `/range` divide. "delta" rides its own
//     timeSeriesDeltaToGrid aggregate; a chDB differential sweep proved it
//     applies NO counter-reset correction (matching PromQL's
//     extrapolatedRate(isCounter=false, isRate=false) — see
//     chopt.FeatureTSGridDelta's own doc for the sweep's findings). "irate"
//     / "idelta" ride timeSeriesInstantRateToGrid /
//     timeSeriesInstantDeltaToGrid, reducing every window to its trailing
//     pair only; a chDB differential sweep proved irate DOES counter-reset-
//     correct that pair (matching PromQL's funcIrate) while idelta does NOT
//     (matching funcIdelta) — see chopt.FeatureTSGridIrate's own doc for the
//     sweep's findings.
//   - The query is in range mode: Step > 0 and both Start and End are
//     pinned (the materialised query_range grid). Instant queries
//     (Step == 0) have no grid and are never eligible.
//   - The inner relation is a plain Scan / Filter (a row-shape relation
//     carrying one named RoleTimestamp / RoleValue pair) — the
//     same shape RangeWindow's row-shape matrix emitter handles. Inputs
//     that route through MetricsAggregate / MetricsHistogramOverTime /
//     MetricsCompare keep their own emit branches and never lower here.
//
// Every other shape lowers to RangeWindow, so the default fan-out is
// structurally untouched when the flag is off.
//
// Row-shape contract. The emitter (internal/chsql/range_window_grid_native.go)
// produces EXACTLY the row shape RangeWindow's matrix path
// (emitWindowedArrayExtrapolatedMatrix) produces: one row per
// (series, anchor_ts) with columns [GroupBy..., anchor_ts (under both the
// RangeWindowAnchorAlias and the schema TimestampColumn name), Value]. The
// wrapping outer-sum Aggregate is therefore byte-for-byte unaffected by
// the substitution. Grid cells with < 2 samples are NULL in
// timeSeriesRateToGrid's Array(Nullable(Float64)) result and are filtered
// to ABSENT rows (matching PromQL's drop-series semantics, exactly what
// the fan-out's `WHERE length(window_vals) >= 2` does).
//
// Deferred label shaping. With Recollapse populated the emitter renders a
// THREE-level shape instead of the two-level one above — the OTel →
// Prometheus label-shaping tower moves ABOVE the aggregate so it runs once
// per raw series rather than once per raw row. See the Recollapse field for
// the level-by-level contract; the row shape handed to the wrapping
// Aggregate is identical either way.
//
// Required ClickHouse setting. `timeSeriesRateToGrid` is experimental: a
// query carrying this node must run with
// `allow_experimental_time_series_aggregate_functions=1`. The engine
// detects the node in the emitted plan and stamps that setting onto the
// per-query ClickHouse context (see internal/engine + internal/chclient),
// so unrelated queries never carry the experimental knob.
type RangeWindowGridNative struct {
	Input Node

	// Func is the PromQL range function ("rate", "increase", "changes",
	// "resets", "deriv", "predict_linear", "delta", "irate", or "idelta"
	// today — see internal/chsql.nativeTSGridFn); the field is retained (rather than
	// implied) so the emitter's per-Func aggregate-name map can generalise
	// to the rest of the timeSeries*ToGrid family behind its own sibling
	// feature without an IR change.
	Func string

	// Range is the [duration] window from the PromQL source — the
	// staleness / window parameter of timeSeriesRateToGrid (param 4).
	Range time.Duration

	// Step is the query_range grid resolution — param 3 of
	// timeSeriesRateToGrid and the spacing of timeSeriesRange. Always > 0
	// on this node (instant queries are not eligible).
	Step time.Duration

	// Start / End define the query_range eval grid: params 1 and 2 of
	// timeSeriesRateToGrid (and the bounds of the parallel
	// timeSeriesRange ts axis). Both are pinned (non-zero) on this node —
	// the lowering only builds it in range mode.
	Start time.Time
	End   time.Time

	// Offset is the PromQL `offset` modifier folded onto the grid: it
	// shifts both Start and End back at emit time so the window becomes
	// [End - Offset - Range, End - Offset]. Zero means no offset.
	Offset time.Duration

	// TimestampColumn / ValueColumn name the public matrix outputs. The
	// emitter resolves the physical per-sample timestamp / value pair from
	// RoleTimestamp / RoleValue on Input. Keeping the output names explicit
	// preserves configured datasource and wrapper contracts.
	TimestampColumn string
	ValueColumn     string

	// GroupBy lists the per-series grouping expressions (typically
	// `[ColumnRef("Attributes")]` for OTel-CH). May be empty, in which
	// case all rows form one series. Same semantics as RangeWindow.GroupBy.
	GroupBy []Expr

	// Recollapse defers the per-raw-row label-shaping tower — the
	// mapSort(mapConcat(mapUpdate(...))) OTel → Prometheus attribute reshape
	// that otherwise sits in a Project BENEATH this node — to a second
	// grouping level ABOVE the aggregate, so it evaluates once per raw
	// SERIES instead of once per raw ROW. When it is non-empty the emitter
	// renders a THREE-level shape in place of the usual two:
	//
	//	inner : GROUP BY <GroupBy>     -> <fn>ToGridState(...)  AS grid_state
	//	middle: GROUP BY <shaped keys> -> <fn>ToGridMerge(...)(grid_state) AS grid
	//	outer : ARRAY JOIN grid, grid_ts, renaming each shaped key to its Alias
	//
	// Shaping is NON-INJECTIVE — several raw series can shape onto one
	// output series — so the middle level re-collapses them by MERGING the
	// aggregate's partial states, which pools the underlying samples. That
	// is why the rewrite goes through the -State / -Merge combinator pair
	// and not through element-wise arithmetic on two finished grids: for a
	// grid point whose window straddles both halves of a collapsing pair,
	// only the pooled sample set gives the value a single-pass aggregate
	// would have produced.
	//
	// Invariants (enforced at emit time):
	//   - every column a Recollapse Expr reads is a GroupBy key, so the
	//     inner level projects it and the middle level can see it;
	//   - each Alias is non-empty, unique, and IS the output column name
	//     (e.g. "Attributes"); the synthetic per-key intermediate the middle
	//     level projects under is emitter-owned and never appears in a plan;
	//   - GroupBy keys no Recollapse Expr reads are pass-through series
	//     identity keys (e.g. MetricName) carried through all three levels.
	//
	// Empty (the default) selects the two-level shape and emits byte-for-byte
	// what the pre-hoist emitter produced.
	Recollapse []Projection

	// Scalars carries the literal scalar arguments the native aggregate takes
	// beyond the shared (start, end, step, window) parametric prefix. Only
	// predict_linear uses it today: a single whole-second horizon t threaded
	// into timeSeriesPredictLinearToGrid's 5th parametric arg. Empty for
	// rate / changes / resets / deriv, which take no extra parameter. Mirrors
	// RangeWindow.Scalars; the PromQL lowering gates predict_linear to a
	// whole-second literal before populating it (computed / fractional horizons
	// stay on the fan-out RangeWindow).
	Scalars []float64

	// SeriesKey, when set, adds the [SeriesKeyColumn] per-series key to the
	// output. Only the two-level shape (no Recollapse) carries one.
	SeriesKey *SeriesKey
}

func (*RangeWindowGridNative) planNode() {}

func (r *RangeWindowGridNative) Children() []Node { return []Node{r.Input} }

// InputWindow returns the bounds the INPUT relation must cover for this node
// to answer every anchor in [start, end]. Each anchor reduces the samples in
// `(anchor - Offset - Range, anchor - Offset]`, so the input covers
// [OffsetSpan] of [start, end].
//
// It is the SINGLE owner of that arithmetic for this node kind — the twin of
// [RangeWindow.InputWindow] — read by every pass that has to predict, widen or
// re-anchor the inner spine (the solver's signal walk, [ReanchorRange]). Three
// independent copies of `start.Add(-Offset-Range)` is exactly how the #1464
// class of bug (one pass widening by Range and another by Offset+Range) gets
// reintroduced: the two then disagree about the inner grid, the grid-prediction
// guard reads a divergence that is not there, and a routable plan silently
// falls back to route A.
func (r *RangeWindowGridNative) InputWindow(start, end time.Time) (time.Time, time.Time) {
	if r.Step <= 0 {
		return start, end
	}
	return OffsetSpan(start, end, r.Offset, r.Range)
}

func (r *RangeWindowGridNative) Equal(other Node) bool {
	o, ok := other.(*RangeWindowGridNative)
	if !ok {
		return false
	}
	if r.Func != o.Func || r.Range != o.Range || r.Step != o.Step || r.Offset != o.Offset {
		return false
	}
	if !r.Start.Equal(o.Start) || !r.End.Equal(o.End) {
		return false
	}
	if r.TimestampColumn != o.TimestampColumn || r.ValueColumn != o.ValueColumn {
		return false
	}
	if len(r.Scalars) != len(o.Scalars) {
		return false
	}
	for i := range r.Scalars {
		if r.Scalars[i] != o.Scalars[i] {
			return false
		}
	}
	if len(r.GroupBy) != len(o.GroupBy) {
		return false
	}
	for i := range r.GroupBy {
		if !r.GroupBy[i].Equal(o.GroupBy[i]) {
			return false
		}
	}
	if len(r.Recollapse) != len(o.Recollapse) || !r.SeriesKey.Equal(o.SeriesKey) {
		return false
	}
	for i := range r.Recollapse {
		if !r.Recollapse[i].Equal(o.Recollapse[i]) {
			return false
		}
	}
	if r.Input == nil || o.Input == nil {
		return r.Input == o.Input
	}
	return r.Input.Equal(o.Input)
}

// GroupByColumns returns the name of every GroupBy key, positionally aligned
// with GroupBy. The second result is the first key that is NOT a plain column
// reference, and is nil exactly when the name list is complete.
//
// The deferred-shaping shape needs those names: the inner (state) level projects
// GroupBy verbatim and every level above it references the keys BY NAME, so a
// computed key has no name to reference.
func (r *RangeWindowGridNative) GroupByColumns() ([]string, Expr) {
	cols := make([]string, len(r.GroupBy))
	for i, g := range r.GroupBy {
		ref, ok := g.(*ColumnRef)
		if !ok {
			return nil, g
		}
		cols[i] = ref.Name
	}
	return cols, nil
}

// RecollapseReadColumns names, in first-read order, every column some
// Recollapse expression reads. It is the ONE walk both the emitter's
// containment guard and [RangeWindowGridNative.PartitionRecollapseGroupBy] answer
// from: two separate walks could be relaxed apart, and a node that cleared the
// containment guard while being partitioned as if a shaping input were
// pass-through would drop that input out of the merge identity and pool
// distinct series silently.
//
// Lambda parameters inside the shaping tower are [BareIdent], never
// [ColumnRef], so the `k` in `k -> replaceRegexpAll(k, …)` is correctly not
// counted as a column read.
func (r *RangeWindowGridNative) RecollapseReadColumns() []string {
	var (
		read []string
		seen map[string]struct{}
	)
	for _, p := range r.Recollapse {
		InspectExpr(p.Expr, func(x Expr) bool {
			ref, ok := x.(*ColumnRef)
			if !ok {
				return true
			}
			if _, dup := seen[ref.Name]; dup {
				return true
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(r.Recollapse))
			}
			seen[ref.Name] = struct{}{}
			read = append(read, ref.Name)
			return true
		})
	}
	return read
}

// PartitionRecollapseGroupBy splits groupCols — the GroupBy key names as
// [RangeWindowGridNative.GroupByColumns] returns them — into the PASS-THROUGH keys
// (the ones no shaping expression reads) and the shaping INPUTS. The
// pass-through keys stay part of the node's OUTPUT series identity (MetricName
// is the canonical one) and are projected verbatim at all three levels; the
// shaping inputs are raw keys the middle level's tower consumes and never
// surface above it. Both slices hold indexes into GroupBy in ascending order,
// so the emitted key order is the plan's own.
func (r *RangeWindowGridNative) PartitionRecollapseGroupBy(groupCols []string) (pass, shapingInputs []int) {
	read := r.RecollapseReadColumns()
	for i, name := range groupCols {
		if slices.Contains(read, name) {
			shapingInputs = append(shapingInputs, i)
			continue
		}
		pass = append(pass, i)
	}
	return pass, shapingInputs
}
