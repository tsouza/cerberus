package promql

import (
	"fmt"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerAbsent implements PromQL `absent(v instant-vector)` for ANY
// instant-vector argument. The function returns:
//
//   - an empty vector when `v` has any sample, and
//   - a single 1-row vector whose Value is 1.0 when `v` is empty. The
//     label set mirrors Prom's `createLabelsForAbsentFunction`
//     (promql/functions.go): the equality matchers explicitly named on
//     `v` when the argument is a bare selector, and the EMPTY label
//     set for every other shape (`absent(sum(up))` → `{} 1`).
//
// The chplan tree:
//
//	Project [synthesised Sample columns]
//	  Filter predicate=(_cerb_n = 0)
//	    Aggregate groupBy=[] funcs=[count() AS _cerb_n]   (DropEmptyOnNoGroup=false)
//	      Filter? predicate=<v's matchers>                (omitted when no
//	                                                       matchers — bare
//	                                                       Scan)
//	        Scan(<table>)
//
// The inner Aggregate sets `DropEmptyOnNoGroup=false` deliberately:
// CH's "1-row-per-aggregate-only-query" semantics emit a single
// `count = 0` row even when the filtered scan is empty, which is
// exactly the signal the outer Filter / Project chain needs to flip
// from "no result" to "synthesised absent row".
//
// Compared to Prom's `funcAbsent`, this lowering checks for the
// existence of *any* sample matching `v`'s matchers in the configured
// metric table — it does not apply the same instant-vector staleness
// window the bare-selector LWR wrap uses. For the compatibility-harness
// fixtures and the OTel-CH gauge tables, "metric has zero rows in the
// table" is the signal that matters.
//
// A bare `v` never reads a sample's value — reference's own funcAbsent
// only asks `len(vectorVals[0]) > 0`, so it answers just as readily over
// an exponential-histogram selector as over a float one. The
// VectorSelector arm below therefore routes through
// lowerAbsencePresenceSelector rather than lowerVectorSelector directly:
// the latter would hit expHistogramSelectorRouting's rejection for a
// selector shape absent() never actually needed a Value column from
// (cerberus issue #2443).
func lowerAbsent(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 1 {
		return nil, fmt.Errorf("promql: absent() expects 1 argument, got %d", len(c.Args))
	}
	// Unwrap `absent((v))` — the parser surfaces redundant parens as
	// ParenExpr nodes that the bare-selector check below would
	// otherwise treat as the general-expression shape.
	arg := unwrapParens(c.Args[0])

	var (
		inner chplan.Node
		attrs chplan.Expr
		err   error
	)
	if vs, ok := arg.(*parser.VectorSelector); ok && ctx.domain.readsNothing(vs) {
		return lowerAbsenceOfNoRead(vs, s, ctx)
	} else if ok {
		// `absent(v)` IS `absent_over_time(v[<instantLookback>])`: an
		// instant vector is the newest sample per series within the
		// staleness lookback, and reference's funcAbsent only asks
		// whether that vector is empty. Sharing lowerAbsentOverTime's
		// body gives this arm the per-anchor staleness window, the
		// `@`/`offset` handling and the range-mode per-step fan-out in
		// one place, instead of the table-wide `count() = 0` it used to
		// emit — which had no time bound at all, so a metric that had
		// stopped reporting hours ago still read as present, every step
		// of a range query got that same stale verdict, and `@`/`offset`
		// were ignored outright.
		window := ctx.domain.absenceWindow(vs, ctx.lookback())
		if latest, ok, err := lowerAbsenceOfLatestSample(vs, window, s, ctx); ok || err != nil {
			return latest, err
		}
		return lowerAbsenceOverWindow(vs, window, s, ctx)
	} else {
		// General instant-vector expression — `absent(sum(up))`,
		// `absent(up + up)`, `absent(rate(m[5m]))`, … . Reference
		// Prometheus accepts any instant-vector argument; the output
		// label rule (createLabelsForAbsentFunction,
		// promql/functions.go) derives labels ONLY when the argument is
		// a Vector/MatrixSelector — every other shape synthesises the
		// empty label set, so `absent(sum(up))` is `{} 1` when sum(up)
		// is empty.
		//
		// The emptiness check lowers the argument in instant context
		// (step = 0) and counts its rows — the same "does the lowered
		// expression produce anything" posture the selector path uses;
		// the range-mode StepGrid CrossJoin below fans the single
		// verdict across the request's steps.
		//
		// lowerVectorSetOpOperand rather than a bare lower(): absent()
		// only counts rows, never reads a Value/Histogram column, so any
		// row shape the operand dispatcher produces is a valid input to
		// the count() below — including the histogram-valued, mixed
		// float/histogram `or` (cerberus #2613), and dropping-shape
		// branches a bare lower() cannot reach on its own. Strictly
		// additive over the previous plain lower() call: the dispatcher's
		// own final fallback IS lower(), so every expr it used to handle
		// still resolves identically.
		innerCtx := ctx
		innerCtx.step = 0
		inner, err = lowerVectorSetOpOperand(arg, s, innerCtx, mixedAbsentFamily)
		if err != nil {
			return nil, err
		}
		attrs = emptyAttrsMap()
	}
	return absentOfEmptiness(inner, attrs, s, ctx), nil
}

// lowerAbsenceOfNoRead lowers `absent(v)` and `absent_over_time(v[r])` for
// a selector v that reads no sample: one whose `@` pin Prometheus
// evaluates at a wrapped instant (see [fitInstantDomain]), so that its
// storage read and its evaluation window never meet. Prometheus answers
// with the absence series at every step, labelled from v's matchers; the
// plan counts the rows of an expression ClickHouse evaluates to the empty
// vector, so the verdict is still computed in SQL.
func lowerAbsenceOfNoRead(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	innerCtx := ctx
	innerCtx.step = 0
	inner, err := lowerVectorSetOpOperand(emptyInstantVector(), s, innerCtx, mixedAbsentFamily)
	if err != nil {
		return nil, err
	}
	return absentOfEmptiness(inner, absentAttrsMap(vs.LabelMatchers), s, ctx), nil
}

// absentOfEmptiness builds the absence series of the instant-vector plan
// inner: one sample of value 1 labelled attrs at every step at which
// inner has no row.
func absentOfEmptiness(inner chplan.Node, attrs chplan.Expr, s schema.Metrics, ctx lowerCtx) chplan.Node {
	const cntAlias = "_cerb_n"
	agg := &chplan.Aggregate{
		Roles:   metricRoles(s),
		Input:   inner,
		GroupBy: nil,
		AggFuncs: []chplan.AggFunc{{
			Fn:    chplan.FnCount,
			Args:  nil,
			Alias: cntAlias,
		}},
		// FALSE so an empty filtered scan still produces the 1-row
		// `count = 0` we need to drive the no-series branch. With TRUE
		// the emitter would wrap the aggregate in `WHERE _cerb_n > 0`,
		// stripping the no-series row before the outer Filter ever
		// sees it.
		DropEmptyOnNoGroup: false,
	}

	// In range mode (ctx.step > 0) fan the 1-row count-check across the
	// query_range step grid via CROSS JOIN. The Cartesian product is
	// either N rows × 1 row (absent → emit N samples) or N rows × 0
	// rows (present → emit nothing). The outer Filter still operates
	// on `_cerb_n`; with CH 24.x CROSS JOIN the right side's columns
	// are visible to the outer SELECT.
	//
	// In instant mode the existing 1-row aggregate suffices: a single
	// sample at the eval anchor with Value = 1 / no rows when present.
	var filterInput chplan.Node = agg
	var timeExpr chplan.Expr
	if ctx.step > 0 {
		filterInput = &chplan.CrossJoin{
			Left:  &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step},
			Right: agg,
		}
		timeExpr = &chplan.ColumnRef{Name: "anchor_ts"}
	} else if !ctx.end.IsZero() {
		timeExpr = anchorBaseExpr(anchorAt(ctx.end.UTC()))
	} else {
		timeExpr = anchorBaseExpr(evalAnchor{})
	}

	onlyEmpty := &chplan.Filter{
		Input: filterInput,
		Predicate: &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  &chplan.ColumnRef{Name: cntAlias},
			Right: &chplan.LitInt{V: 0},
		},
	}

	// Synthesise the canonical Sample-row contract:
	//   MetricName=''                                  (absent drops __name__)
	//   Attributes=map(<eq-matchers from v>)           (Prom funcAbsent label rule)
	//   TimeUnix=<eval anchor>                         (now64(9) or anchor_ts)
	//   Value=1                                        (Prom's spec value)
	//
	// The Value LitFloat is wrapped centrally in `toFloat64(?)` by
	// [internal/chsql/Builder.Expr]'s LitFloat case so the column
	// types as Float64 on the wire — clickhouse-go/v2 would otherwise
	// render `float64(1.0)` as the bare SQL literal `1`, CH would
	// narrow to UInt8, and the downstream `chclient.Sample.Value`
	// (`*float64`) Scan would error with `converting UInt8 to
	// *float64 is unsupported`.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: onlyEmpty,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: attrs, Alias: s.AttributesColumn},
			{Expr: timeExpr, Alias: s.TimestampColumn},
			{Expr: &chplan.LitFloat{V: 1.0}, Alias: s.ValueColumn},
		},
	}
}

// lowerAbsentOverTime implements PromQL `absent_over_time(v[range])`.
// The function emits the absence-indicator series whose labels are
// derived from the input vector-selector's equality matchers (same
// rule as instant `absent(...)`, mirroring Prom's
// `createLabelsForAbsentFunction`). Samples are placed at every
// per-step anchor whose `(anchor - range, anchor]` lookback window
// has zero matching samples in the table; anchors with any matching
// sample contribute no output.
//
// Lowered shape:
//
//	AbsentOverTime synth=<matcher-eq-set> range=<R> step=<step>
//	               start=<start> end=<end> offset=<offset>
//	  Filter? predicate=<v's matchers without the time bound>
//	    Scan(<table>)
//
// The chsql emitter for AbsentOverTime renders the per-anchor lookback
// check via a groupArray of the per-sample timestamps + arrayCount(t
// -> in_window, sample_ts_arr). See
// internal/chsql/absent_over_time.go for the SQL skeleton.
//
// The dedicated AbsentOverTime node emits Prom's single-synthesised-
// series shape directly. Routing this through the regular per-series
// RangeWindow path would emit `if(length(window_vals) > 0, NaN, 1.0)`
// per (series, anchor) — wrong labels (original series labels, not
// the matcher-synthesised set) AND wrong shape (per-series NaN rows
// the matrix pivot didn't drop).
func lowerAbsentOverTime(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 1 {
		return nil, fmt.Errorf("promql: absent_over_time() expects 1 argument, got %d", len(c.Args))
	}
	arg := peelWrappers(c.Args[0])
	ms, ok := arg.(*parser.MatrixSelector)
	if !ok {
		return nil, fmt.Errorf("promql: absent_over_time() argument must be a range-vector selector, got %T", arg)
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, fmt.Errorf("promql: matrix selector's inner must be a VectorSelector, got %T", ms.VectorSelector)
	}

	if ctx.domain.readsNothing(vs) {
		return lowerAbsenceOfNoRead(vs, s, ctx)
	}
	return lowerAbsenceOverWindow(vs, ms.Range, s, ctx)
}

// lowerAbsenceOverWindow builds the "no sample matching vs in the trailing
// `window` before each anchor" plan shared by `absent_over_time(v[range])`
// and instant `absent(v)`.
//
// The two functions are the same question over a different window.
// Reference's funcAbsent asks `len(vectorVals[0]) > 0` of the INSTANT
// vector, and an instant vector is by definition the newest sample per
// series within the staleness lookback — so `absent(v)` is exactly
// `absent_over_time(v[<instantLookback>])`, including its label synthesis
// (createLabelsForAbsentFunction lifts matchers off a Vector and a Matrix
// selector identically). Sharing one body is what keeps the two from
// drifting: absent() previously lowered to a table-wide `count() = 0` with
// no time bound at all, so a metric that had stopped reporting hours ago
// still read as present and `@`/`offset` were ignored outright.
func lowerAbsenceOverWindow(
	vs *parser.VectorSelector,
	window time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}

	// Build the inner filtered Scan with the modifier stripped — the
	// AbsentOverTime node embeds its own per-anchor window bound, and
	// any duplicate time predicate on the inner Filter would over-narrow
	// the global prefilter the emitter applies above the inner scan.
	vsNoMod := *vs
	vsNoMod.Timestamp = nil
	vsNoMod.OriginalOffset = 0
	vsNoMod.Offset = 0
	vsNoMod.StartOrEnd = 0
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	inner, err := lowerAbsencePresenceSelector(&vsNoMod, s, rangeCtx)
	if err != nil {
		return nil, err
	}

	endTime := absenceEnd(anchor, ctx)

	a := &chplan.AbsentOverTime{
		Input:            inner,
		SynthLabels:      synthLabelsFromMatchers(vs.LabelMatchers),
		Range:            window,
		End:              endTime,
		Offset:           anchor.Offset,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
	}
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		// Fan the per-anchor lookback check across the request's step
		// grid. The emitter pivots between the single-anchor (Step == 0)
		// and arrayJoin-fanout (Step > 0) shapes via this Step value.
		a.Start = ctx.start.UTC()
		a.End = ctx.end.UTC()
		a.Step = ctx.step
	case gridBroadcast:
		// `@`-pinned: reference PromQL checks the SAME pinned window at
		// every step, so the absence verdict is evaluated once and
		// broadcast. Fanning out instead would overwrite the pinned
		// `a.End` with the grid end and answer a different question at
		// every step.
		return wrapAbsentOverTimeAtBroadcast(a, ctx, s), nil
	case gridSingleAnchor:
	}
	return a, nil
}

// lowerAbsenceOfLatestSample lowers `absent(<selector>)` over the selector's
// instant selection — the latest sample per series and step — instead of
// over every raw sample in the lookback. The two agree unless a stale
// marker is the latest sample: the instant selection then has no sample
// for that series, so `absent()` fires at the marker, while any raw sample
// earlier in the lookback would still read as present. It applies whenever
// the schema can carry stale markers (a Flags column); ok is false
// otherwise, and the caller falls back to [lowerAbsenceOverWindow], which
// is exact without markers.
//
// The AbsentOverTime window then only has to recognise the instant
// selection's own rows: a single-anchor selection emits them at their
// sample timestamps inside the lookback, and the range-mode selection
// emits them at the step anchor itself, already shifted by any `offset`,
// so a one-step window with no offset of its own selects exactly the rows
// of each anchor. An `@`-pinned selection is evaluated once, in instant
// form, and its verdict broadcast.
//
// window is the span before the anchor a single-anchor selection's row must
// lie in: the instant lookback, or the shorter lookback the instant-domain
// fit cut it back to the stored range ([domainFit.absenceWindow]).
func lowerAbsenceOfLatestSample(vs *parser.VectorSelector, window time.Duration, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if s.StaleMarkerFlagsColumn() == "" {
		return nil, false, nil
	}
	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, true, err
	}
	shape := rangeGridShapeFor(vs, ctx)
	latestCtx := ctx.withAbsencePresenceSelector()
	if shape == gridBroadcast {
		latestCtx.step = 0
	}
	// A native-histogram selector has no scalar Value pipeline; its
	// instant selection is the newest-sample-timestamp pick
	// `timestamp(<selector>)` lowers, which drops a series whose newest
	// sample is a stale marker and emits the same rows the scalar
	// selection does: at the sample's own time in instant form, at the step
	// anchor in range form.
	lowerLatest := lowerVectorSelector
	if pinsExpHistogramMetric(metricNameFromMatchers(vs.LabelMatchers), s) {
		lowerLatest = lowerTimestampOverExpHistogramBareSelector
	}
	inner, err := lowerLatest(vs, s, latestCtx)
	if err != nil {
		return nil, true, err
	}
	a := &chplan.AbsentOverTime{
		Input:            inner,
		SynthLabels:      synthLabelsFromMatchers(vs.LabelMatchers),
		Range:            window,
		End:              absenceEnd(anchor, ctx),
		Offset:           anchor.Offset,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
	}
	switch shape {
	case gridFanout:
		a.Start = ctx.start.UTC()
		a.End = ctx.end.UTC()
		a.Step = ctx.step
		a.Range = ctx.step
		a.Offset = 0
	case gridBroadcast:
		return wrapAbsentOverTimeAtBroadcast(a, ctx, s), true, nil
	case gridSingleAnchor:
	}
	return a, true, nil
}

// absenceEnd resolves an absence check's eval anchor: a non-zero
// `@`/`@start`/`@end` modifier pins anchor.End directly; otherwise ctx.end
// (the query's eval time for instant queries). A zero result falls back to
// CH's `now64(9)` at emit time.
func absenceEnd(anchor evalAnchor, ctx lowerCtx) time.Time {
	if anchor.anchored() {
		return anchor.End()
	}
	return ctx.end.UTC()
}

// pinsExpHistogramMetric reports whether metricName, a pinned `__name__`
// ("" when unpinned), names an exponential-histogram metric the schema
// stores in its own table — the selectors whose presence is read from that
// table's rows rather than through the scalar Value pipeline.
func pinsExpHistogramMetric(metricName string, s schema.Metrics) bool {
	return metricName != "" && s.ExpHistogramTable != "" && s.IsExpHistogramMetric(metricName)
}

// lowerAbsencePresenceSelector builds the matcher-filtered presence stream
// shared by instant `absent(<selector>)` (lowerAbsent, above) and
// `absent_over_time(<selector>[range])` (lowerAbsentOverTime, below), both of
// which only need to know whether ANY row matches the selector's label
// predicates — never a sample's value. Exponential-histogram rows do not
// carry the scalar Value column the ordinary selector pipeline expects, so
// routing either function through the standard lowerVectorSelector path hits
// expHistogramSelectorRouting's rejection for a shape neither caller actually
// needs (cerberus issue #2443, the absent() sibling of #2226's
// absent_over_time() fix).
//
// Keep the ordinary path for every non-native selector so its established
// table unions and label routing remain unchanged. A pinned native-histogram
// selector instead scans the exponential-histogram table directly, applies
// its predicates while all raw label/resource columns are still in scope,
// and projects only the timestamp column — enough for absent_over_time's
// per-anchor lookback check and for absent's plain row count alike. In
// particular, this path must never synthesize or reference s.ValueColumn.
func lowerAbsencePresenceSelector(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	metricName := metricNameFromMatchers(vs.LabelMatchers)
	if metricName == "" {
		// Unpinned `__name__` matcher (regex, negated, or absent) —
		// metricNameFromMatchers can't name a single metric, so
		// IsExpHistogramMetric below would always see "" and never take
		// the pinned fast path. lowerVectorSelector routes this shape
		// through lowerRegexHistogramSelector, whose union already
		// carries a presence-only bare exp-histogram arm gated on
		// ctx.absencePresenceSelector (added for this exact caller,
		// cerberus issue #2443's regex/negated-matcher sibling) — without
		// it, a regex matching a live exp-histogram metric's own bare
		// name contributes zero rows and absent()/absent_over_time()
		// silently reports it ABSENT.
		return lowerVectorSelector(vs, s, ctx.withAbsencePresenceSelector())
	}
	if !pinsExpHistogramMetric(metricName, s) {
		return lowerVectorSelector(vs, s, ctx)
	}

	// Presence over a window is a range selection: a stale-marker row is
	// not a sample. (With an established Flags column, instant absent()
	// reads the instant selection instead — [lowerAbsenceOfLatestSample].)
	var input chplan.Node = &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	if pred := withHistogramRangeStaleDrop(buildPredicate(vs.LabelMatchers, s), s); pred != nil {
		input = &chplan.Filter{Input: input, Predicate: pred}
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		},
	}, nil
}

// wrapAbsentOverTimeAtBroadcast broadcasts an INSTANT-shape
// AbsentOverTime pinned by an absolute `@` across the request's step
// grid. The pinned window is evaluated ONCE, yielding either zero rows
// (a sample fell in the window — `absent_over_time` is empty) or the one
// synthesised series; a CrossJoin with the StepGrid then repeats that
// verdict at every step timestamp, so 0 rows stay 0 and 1 row becomes one
// row per step.
//
// The instant emitter already projects the canonical Sample quadruple
// `(MetricName, Attributes, TimeUnix, Value)` (see
// internal/chsql/absent_over_time.go), so the outer Project forwards
// three of them unchanged and re-sources TimeUnix from the grid anchor —
// the same 4-column contract the fan-out shape emits. This is the
// AbsentOverTime sibling of wrapRangeWindowAtBroadcast; it needs its own
// spelling because AbsentOverTime is not a RangeWindow and carries no
// `anchor_ts` column of its own.
func wrapAbsentOverTimeAtBroadcast(a *chplan.AbsentOverTime, ctx lowerCtx, s schema.Metrics) chplan.Node {
	grid := &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step}
	joined := &chplan.CrossJoin{Left: grid, Right: a}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: joined,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{
				Expr:  &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn},
				Alias: s.TimestampColumn,
			},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// synthLabelsFromMatchers builds the matcher-derived label set Prom's
// funcAbsentOverTime / funcAbsent lift onto the synthesised output
// series. Reuses the same rules `absentAttrsMap` applies but returns
// the ordered (key, value) pair list directly so the chsql emitter can
// thread each kv through `Lit(...)` for `?`-bound rendering.
//
// Skip `__name__`; include only equality matchers; drop labels appearing
// more than once on the same name (`absent_over_time(x{job="a",
// job="b"}[5m])` → `{}`).
func synthLabelsFromMatchers(matchers []*labels.Matcher) []chplan.SynthLabel {
	has := make(map[string]bool, len(matchers))
	order := make([]string, 0, len(matchers))
	values := make(map[string]string, len(matchers))
	for _, m := range matchers {
		if m.Name == model.MetricNameLabel {
			continue
		}
		if m.Type != labels.MatchEqual {
			if has[m.Name] {
				delete(values, m.Name)
			}
			continue
		}
		if has[m.Name] {
			delete(values, m.Name)
			continue
		}
		has[m.Name] = true
		values[m.Name] = m.Value
		order = append(order, m.Name)
	}
	out := make([]chplan.SynthLabel, 0, len(order))
	for _, name := range order {
		v, ok := values[name]
		if !ok {
			continue
		}
		out = append(out, chplan.SynthLabel{Key: name, Value: v})
	}
	return out
}

// absentAttrsMap renders the absent-output label set as a CH
// Map(String, String) literal, mirroring Prom's
// `createLabelsForAbsentFunction` rules:
//
//   - skip `__name__` (absent always drops the metric name);
//   - include only equality matchers (regex / not-equal don't pin a
//     unique label value, so Prom skips them);
//   - duplicate-name matchers (`up{job="a", job="b"}`) drop the
//     label entirely — the `has` map tracks the first name seen and
//     a second occurrence triggers a delete.
//
// Returns the canonical empty-map literal (`CAST(map(), 'Map(String,
// String)')`) when no eligible equality matchers exist, matching the
// shape used by time() / vector() / aggregations-without-by.
func absentAttrsMap(matchers []*labels.Matcher) chplan.Expr {
	type kv struct {
		k, v string
	}
	has := make(map[string]bool, len(matchers))
	order := make([]string, 0, len(matchers))
	values := make(map[string]string, len(matchers))
	for _, m := range matchers {
		if m.Name == model.MetricNameLabel {
			continue
		}
		if m.Type != labels.MatchEqual {
			// Non-equality matchers don't pin a unique value; drop
			// the label so the output reflects "only the explicitly-
			// set equality matchers" rule.
			if has[m.Name] {
				delete(values, m.Name)
			}
			continue
		}
		if has[m.Name] {
			// Duplicate name with equality matchers — Prom drops the
			// label entirely. (`absent(x{job="a",job="b"})` returns
			// `{} 1`.)
			delete(values, m.Name)
			continue
		}
		has[m.Name] = true
		values[m.Name] = m.Value
		order = append(order, m.Name)
	}
	pairs := make([]kv, 0, len(order))
	for _, name := range order {
		v, ok := values[name]
		if !ok {
			continue
		}
		pairs = append(pairs, kv{k: name, v: v})
	}
	if len(pairs) == 0 {
		return emptyAttrsMap()
	}
	args := make([]chplan.Expr, 0, len(pairs)*2)
	for _, p := range pairs {
		args = append(args, &chplan.LitString{V: p.k}, &chplan.LitString{V: p.v})
	}
	return &chplan.FuncCall{Fn: chplan.FnMap, Args: args}
}

// unwrapParens peels off any wrapping ParenExpr nodes. PromQL's parser
// preserves syntactic parens as ParenExpr; absent() expects a bare
// instant-vector selector underneath but the user may write
// `absent((up))`.
func unwrapParens(e parser.Expr) parser.Expr {
	for {
		p, ok := e.(*parser.ParenExpr)
		if !ok {
			return e
		}
		e = p.Expr
	}
}
