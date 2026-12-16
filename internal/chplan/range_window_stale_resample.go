package chplan

import "time"

// RangeWindowStaleResample is the experimental, ClickHouse-native lowering of a
// range-mode (query_range, Step > 0) BARE instant-vector selector — the
// staleness / instant-vector-selection shape. It is the opt-in counterpart
// to RangeLWR's bounded argMax sample-fan-out: instead of fanning every
// sample across the anchors whose staleness window covers it and collapsing
// each (series, anchor) bucket with argMax, the emitter renders ClickHouse's
// compiled `timeSeriesResampleToGridWithStaleness` aggregate, which carries
// the latest in-window sample value forward to every grid point in one C++
// pass.
//
// The node is produced by the PromQL lowering ONLY when ALL of:
//
//   - The wired resample strategy is active (the ts_grid_resample feature,
//     resolved from chopt.EnabledSet and injected into the lowering as a
//     strategy — never read per query). Default off.
//   - The query is in range mode: Step > 0 and both Start and End are pinned
//     (the materialised query_range grid). Instant queries (Step == 0) have
//     no grid and lower to the simple wrapInstantLatestPerSeries Aggregate.
//   - The selector is NOT pinned by an absolute `@` modifier (those route to
//     wrapRangeAbsoluteAtBroadcast upstream, so anchor.End is zero here and
//     only the offset shifts the window).
//
// Every other shape lowers to RangeLWR, so the default fan-out is
// structurally untouched when the feature is off.
//
// Row-shape contract. The emitter (internal/chsql/range_window_stale_resample.go)
// produces EXACTLY the row shape RangeLWR's emitter produces: one row per
// (series, anchor_ts) that had an in-window sample, with columns
// [RoleMetricName, RoleAttributes, RoleTimestamp = anchor_ts, RoleValue]. Grid cells
// with no sample in the staleness window are NULL in
// timeSeriesResampleToGridWithStaleness's Array(Nullable(Float64)) result and
// are filtered to ABSENT rows (matching PromQL's staleness-gap semantics,
// exactly what RangeLWR's "no fanned row -> no GROUP BY row" does).
//
// Window-edge note. RangeLWR's membership window is the half-open
// `(anchor - Offset - Lookback, anchor - Offset]` (strict left edge).
// timeSeriesResampleToGridWithStaleness used a CLOSED left edge
// `[anchor - Offset - Lookback, anchor - Offset]` before ClickHouse 25.9 (PR
// #86588, "Make the staleness window in timeSeries*() functions left-open and
// right-closed") — a sample landing EXACTLY on the left boundary was included
// natively but excluded by the fan-out. chopt.FeatureTSGridResample and
// chopt.FeatureTSGridLastOverTime both floor at (or above) that release — see
// each feature's own registry doc — so on every server either feature can
// actually select, the native window IS left-open, matching RangeLWR exactly:
// there is no window-edge divergence between the two paths in production.
// The closed-left form survives only as pre-25.9 history (and as the reason
// the family's floor is 25.9 rather than the release the aggregate first
// shipped in, 25.6) — it is called out here rather than silently dropped so
// a reader tracing the floor back from the registry finds the same story on
// both ends.
//
// Required ClickHouse setting. `timeSeriesResampleToGridWithStaleness` is a
// member of the experimental timeSeries*ToGrid family: a query carrying this
// node must run with `allow_experimental_time_series_aggregate_functions=1`.
// The engine detects the node in the emitted plan and stamps that setting onto
// the per-query ClickHouse context (shared with RangeWindowGridNative via
// planHasTSGridNative), so unrelated queries never carry the experimental knob.
type RangeWindowStaleResample struct {
	Input Node

	// Start / End define the query_range eval grid: params 1 and 2 of
	// timeSeriesResampleToGridWithStaleness (and the bounds of the parallel
	// timeSeriesRange ts axis). Both are pinned (non-zero) on this node — the
	// lowering only builds it in range mode.
	Start time.Time
	End   time.Time

	// Step is the query_range grid resolution — param 3 of
	// timeSeriesResampleToGridWithStaleness and the spacing of timeSeriesRange.
	// Always > 0 on this node (instant queries are not eligible).
	Step time.Duration

	// Lookback is the staleness horizon (instantLookback, default 5m) — param 4
	// of timeSeriesResampleToGridWithStaleness. The per-anchor window is
	// `[anchor - Offset - Lookback, anchor - Offset]` (see the window-edge note
	// above for the closed-vs-half-open distinction from RangeLWR).
	Lookback time.Duration

	// Offset is the PromQL `offset` modifier folded onto the grid: it shifts
	// both Start and End back at emit time so the membership window slides back
	// by Offset WITHOUT moving the emitted anchor timestamp. Zero means no
	// offset.
	Offset time.Duration

	// MergeName, when set, names a series by an expression of its stored
	// metric name rather than by the name itself: the resample state of
	// each stored name and label set is built first, and the states whose
	// MergeName agrees with one label set are merged into one series named
	// by it, which reads the union of their samples. Nil keys a series by
	// the stored name.
	MergeName Expr

	// SeriesKey, when set, adds the [SeriesKeyColumn] per-series key to the
	// output, ranking the output series (after any MergeName merge).
	SeriesKey *SeriesKey
}

// StaleResampleColumns is the closed four-role sample contract a
// RangeWindowStaleResample consumes from its child.
type StaleResampleColumns struct {
	MetricName string
	Attributes string
	Timestamp  string
	Value      string
}

// InputColumns resolves the node's four input columns from its child's closed
// row schema. It fails closed when a required role is absent, unnamed,
// duplicated, or shares its physical name with another declared role.
func (r *RangeWindowStaleResample) InputColumns() (StaleResampleColumns, bool) {
	if r == nil || r.Input == nil {
		return StaleResampleColumns{}, false
	}
	row := r.Input.RowType()
	if row.Open {
		return StaleResampleColumns{}, false
	}
	var out StaleResampleColumns
	required := map[ColumnRole]*string{
		RoleMetricName: &out.MetricName,
		RoleAttributes: &out.Attributes,
		RoleTimestamp:  &out.Timestamp,
		RoleValue:      &out.Value,
	}
	nameCount := make(map[string]int, len(row.Columns))
	for _, column := range row.Columns {
		nameCount[column.Name]++
		if target, ok := required[column.Role]; ok {
			if column.Name == "" || *target != "" {
				return StaleResampleColumns{}, false
			}
			*target = column.Name
		}
	}
	for _, name := range []string{out.MetricName, out.Attributes, out.Timestamp, out.Value} {
		if name == "" || nameCount[name] != 1 {
			return StaleResampleColumns{}, false
		}
	}
	return out, true
}

func (*RangeWindowStaleResample) planNode() {}

func (r *RangeWindowStaleResample) Children() []Node { return []Node{r.Input} }

// Equal compares two RangeWindowStaleResample nodes field-by-field. It is written as
// a single scalar-fields conjunction plus a recursive Input compare (rather than
// RangeLWR's early-return ladder) — the two nodes carry the identical data shape
// (Start/End/Step/Lookback/Offset), so the compact
// form keeps the comparison total without the boilerplate parallel that couples
// the native and fan-out leaves.
func (r *RangeWindowStaleResample) Equal(other Node) bool {
	o, ok := other.(*RangeWindowStaleResample)
	if !ok {
		return false
	}
	scalarsEqual := r.Start.Equal(o.Start) && r.End.Equal(o.End) &&
		r.Step == o.Step && r.Lookback == o.Lookback && r.Offset == o.Offset
	if !scalarsEqual {
		return false
	}
	if (r.MergeName == nil) != (o.MergeName == nil) || (r.MergeName != nil && !r.MergeName.Equal(o.MergeName)) || !r.SeriesKey.Equal(o.SeriesKey) {
		return false
	}
	if r.Input == nil || o.Input == nil {
		return r.Input == nil && o.Input == nil
	}
	return r.Input.Equal(o.Input)
}
