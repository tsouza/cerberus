package traceql

import (
	"fmt"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// metricsValueAlias is the column alias the lowered Aggregate gives the
// metric output. Matches the alias the spanset aggregate of a scalar filter
// (`| count() > 1`, `| sum(...) > 1s` &c.) uses in aggregate.go so
// downstream code (the upcoming /api/metrics/query_range handler) can refer
// to it uniformly.
const metricsValueAlias = "Value"

// lowerMetricsPipeline lowers `RootExpr.MetricsPipeline` — i.e. the
// `rate()` / `count_over_time()` / `*_over_time(attr)` / `quantile_over_time`
// metrics aggregators — into a chplan `Aggregate(<spanset-tree>)`
// subtree.
//
// The TraceQL grammar does NOT carry the time range in the AST; the
// query range comes from the HTTP `/api/metrics/query_range` request
// (start/end/step). The handler PR wraps the returned Aggregate with a
// `chplan.RangeWindow` carrying that range; this lowering is purely the
// inner reducer + spanset selection tree.
//
// Shape:
//
//	Aggregate{ AggFuncs: [<chFunc>(<arg>) AS Value],
//	           GroupBy: <by(...) attributes>,
//	           Input: <spanset Scan/Filter tree> }
//
// `prev` is the lowered spanset prefix — typically a `Scan(otel_traces)`
// or `Filter(<predicate>, Scan)` produced by lowerPipelineElement /
// lowerSpansetFilter — supplied by Lower() so the spanset matchers from
// the query's `{ ... }` selector survive into the SQL.
func lowerMetricsPipeline(prev chplan.Node, mp traceql.FirstStageElement, s schema.Traces) (chplan.Node, error) {
	if v, ok := mp.(*traceql.MetricsAggregate); ok {
		return lowerMetricsAggregate(prev, v, s)
	}
	if v, ok := mp.(*traceql.AverageOverTimeAggregator); ok {
		return lowerAverageOverTime(prev, v, s)
	}
	if v, ok := mp.(*traceql.MetricsCompare); ok {
		return lowerMetricsCompare(prev, v, s)
	}
	return nil, fmt.Errorf("traceql: metrics pipeline element %T is unsupported", mp)
}

// lowerMetricsAggregate maps a single `MetricsAggregate` (rate / sum /
// avg / min / max / count / quantile over_time) onto a
// chplan.MetricsAggregate.
//
// The IR carries the source TraceQL op symbolically (chplan.MetricsOp)
// rather than collapsing to a CH aggregate name at lowering time. This
// preserves the rate vs count_over_time distinction the wrapping
// chplan.RangeWindow needs for per-bucket normalisation in the
// `/api/metrics/query_range` matrix path; bare emission (no
// RangeWindow wrapper) still produces SQL byte-identical to the prior
// chplan.Aggregate shape via internal/chsql/range_window.go's
// emitMetricsAggregate.
//
// `quantile_over_time(attr, q1, q2, ...)` is supported for any number
// of phi values; the IR carries the full slice on
// chplan.MetricsAggregate.Quantiles and the chsql emit path (see
// internal/chsql/range_window.go) fans out one output series per phi
// tagged with a synthetic `__phi__` label.
//
// `histogram_over_time(attr)` lowers to a dedicated
// chplan.MetricsHistogramOverTime node — the per-bucket value is a
// distribution (one row per (group-by, bucket) tuple) rather than a
// scalar, so it warrants a distinct IR shape from the scalar
// MetricsAggregate. Bucketing mirrors Tempo's bucketizeFnFor: each
// span's <attr> is rounded up to the nearest power of two
// (Log2Bucketize, `2^ceil(log2(v))`); durations additionally divide
// the resulting power of two by 1e9 so the bucket label reads in
// seconds.
func lowerMetricsAggregate(prev chplan.Node, agg *traceql.MetricsAggregate, s schema.Traces) (chplan.Node, error) {
	op := agg.Op()
	if op == traceql.MetricsAggregateHistogramOverTime {
		return lowerMetricsHistogramOverTime(prev, agg, s)
	}
	cop, err := mapMetricsAggregateOp(op)
	if err != nil {
		return nil, err
	}

	attr, nullable, err := metricsAggregateAttr(op, agg.Attribute(), materializedCarriedBy(prev.RowType(), s))
	if err != nil {
		return nil, err
	}
	if nullable {
		prev = keepNumericObservations(prev, attr)
	}

	groupBy, groupAliases, groupDisplay, err := lowerMetricsGroupBy(agg.GroupBy(), prev.RowType(), s)
	if err != nil {
		return nil, err
	}

	var quantiles []float64
	if op == traceql.MetricsAggregateQuantileOverTime {
		qs := agg.Quantiles()
		if len(qs) == 0 {
			return nil, fmt.Errorf("traceql: quantile_over_time requires at least one quantile")
		}
		// Multi-quantile is accepted at the lowering layer (the in-house
		// ast exposes the full slice via Quantiles()); the
		// emitted plan carries all phi values on
		// chplan.MetricsAggregate.Quantiles. The chsql emitter
		// (internal/chsql/range_window.go::metricsAggregateCH plus
		// the bare/matrix emit fanout) renders one output series per
		// phi tagged with the synthetic `__phi__` label.
		quantiles = make([]float64, len(qs))
		copy(quantiles, qs)
	}

	// IsDuration drives the bucketise divisor in the chsql matrix-path
	// quantile emitter (and the post-processor in
	// internal/api/tempo/metrics_query_range.go) so the bucket edges fed
	// into the in-house log2QuantileWithBucket match what Tempo's
	// bucketizeDuration produces upstream — Log2Bucketize(d)
	// in nanos, divided by 1e9 so the bucket reads in seconds. Only
	// quantile_over_time consults IsDuration today; the rest of the
	// matrix path emits the same SQL whether or not the operand is a
	// duration intrinsic.
	isDuration := op == traceql.MetricsAggregateQuantileOverTime && agg.Attribute().Intrinsic == traceql.IntrinsicDuration

	return &chplan.MetricsAggregate{
		Op:                  cop,
		Attr:                attr,
		GroupBy:             groupBy,
		GroupByAliases:      groupAliases,
		GroupByDisplayNames: groupDisplay,
		Quantiles:           quantiles,
		IsDuration:          isDuration,
		ValueAlias:          metricsValueAlias,
		Inner:               prev,
		PerTraceLookback:    s.MaxTraceDuration,
	}, nil
}

// lowerAverageOverTime lowers the dedicated
// *traceql.AverageOverTimeAggregator node (cerberus's in-house ast type,
// modelled on Tempo's separate averageOverTimeAggregator) into a
// chplan.MetricsAggregate with Op=MetricsOpAvgOverTime.
//
// Tempo parses `| avg_over_time(attr)` into
// *averageOverTimeAggregator rather than *MetricsAggregate because
// avg_over_time uses a Kahan-summation weighted-average algorithm that
// doesn't fit MetricsAggregate's generic init() switch. For cerberus's
// purposes the lowering is identical — we emit `avg(<attr>)` in CH SQL
// — so we just unwrap the accessor fields and produce the same
// chplan.MetricsAggregate node.
func lowerAverageOverTime(prev chplan.Node, agg *traceql.AverageOverTimeAggregator, s schema.Traces) (chplan.Node, error) {
	attr, nullable, err := metricsAggregateAttr(traceql.MetricsAggregateAvgOverTime, agg.Attribute(), materializedCarriedBy(prev.RowType(), s))
	if err != nil {
		return nil, err
	}
	if nullable {
		prev = keepNumericObservations(prev, attr)
	}

	groupBy, groupAliases, groupDisplay, err := lowerMetricsGroupBy(agg.GroupBy(), prev.RowType(), s)
	if err != nil {
		return nil, err
	}

	return &chplan.MetricsAggregate{
		Op:                  chplan.MetricsOpAvgOverTime,
		Attr:                attr,
		GroupBy:             groupBy,
		GroupByAliases:      groupAliases,
		GroupByDisplayNames: groupDisplay,
		ValueAlias:          metricsValueAlias,
		Inner:               prev,
		PerTraceLookback:    s.MaxTraceDuration,
	}, nil
}

// mapMetricsAggregateOp turns a TraceQL MetricsAggregateOp into the
// chplan.MetricsOp enum the IR carries. The previous version returned
// a CH aggregate-function name directly — that mapping now lives in
// internal/chsql/range_window.go's metricsAggregateCH so the emitter
// can also pick the per-bucket reducer for the matrix path.
func mapMetricsAggregateOp(op traceql.MetricsAggregateOp) (chplan.MetricsOp, error) {
	switch op {
	case traceql.MetricsAggregateRate:
		return chplan.MetricsOpRate, nil
	case traceql.MetricsAggregateCountOverTime:
		return chplan.MetricsOpCountOverTime, nil
	case traceql.MetricsAggregateSumOverTime:
		return chplan.MetricsOpSumOverTime, nil
	case traceql.MetricsAggregateAvgOverTime:
		return chplan.MetricsOpAvgOverTime, nil
	case traceql.MetricsAggregateMinOverTime:
		return chplan.MetricsOpMinOverTime, nil
	case traceql.MetricsAggregateMaxOverTime:
		return chplan.MetricsOpMaxOverTime, nil
	case traceql.MetricsAggregateQuantileOverTime:
		return chplan.MetricsOpQuantileOverTime, nil
	case traceql.MetricsAggregateHistogramOverTime:
		// Handled by lowerMetricsHistogramOverTime — never falls through
		// to this switch.
		return chplan.MetricsOpHistogramOverTime, fmt.Errorf("traceql: histogram_over_time must lower via lowerMetricsHistogramOverTime")
	}
	return chplan.MetricsOpInvalid, fmt.Errorf("traceql: metrics aggregate op %s is unsupported", op)
}

// metricsAggregateAttr picks the chplan.Expr for the metric operand.
//
//   - rate / count_over_time: nil (no operand in the TraceQL source;
//     the emitter renders `count(1)`).
//   - *_over_time(attr) and quantile_over_time(attr, q): the lowered
//     attribute reference.
//
// The "no attribute supplied" sentinel is the zero-value `Attribute{}`
// (same convention Tempo's runtime uses at
// ast_metrics.go: `a.attr != (Attribute{})`).
//
// Unit conversion for `duration`: the OTel-CH `Duration` column is
// Int64 nanoseconds. Tempo's reference engine emits metric values in
// fractional seconds — its sumOverTimeAggregator / averageOverTimeAggregator
// / quantileOverTimeAggregator all read `Span.DurationNanos()` and
// divide by 1e9 before producing the per-bucket sample. To match Tempo's
// wire shape (so the differ's `metrics_avg_over_time_instant` and
// kin compare against a Tempo-side value in seconds, not raw ns), we
// wrap the lowered duration expression in `<expr> / 1e9` at lowering
// time when the operand is the `duration` intrinsic. The wrap applies
// to sum / avg / min / max / quantile aggregations — all the
// duration-aware *_over_time forms; rate / count_over_time fall out of
// the switch above before this code runs.
func metricsAggregateAttr(op traceql.MetricsAggregateOp, attr traceql.Attribute, s schema.Traces) (expr chplan.Expr, nullable bool, err error) {
	switch op {
	case traceql.MetricsAggregateRate, traceql.MetricsAggregateCountOverTime:
		return nil, false, nil
	}
	if attr == (traceql.Attribute{}) {
		return nil, false, fmt.Errorf("traceql: %s requires an attribute operand", op)
	}
	// The operand is the attribute's number (numericAttributeValue, read
	// as Float64), so the downstream CH aggregate
	// (`max`/`min`/`sum`/`avg`/`quantiles`) sees a number whichever carrier
	// holds the attribute.
	//
	// A span that never carried the attribute — or carried a value that is
	// not a number — contributes NULL and every ClickHouse aggregate skips
	// it. That is exactly what the reference does on this path:
	// FloatizeAttribute (pkg/traceql/engine_metrics.go) answers TypeNil for
	// both cases, NewOverTimeAggregator turns TypeNil into the NaN sentinel
	// (that constructor's default getSpanAttValue closure in
	// engine_metrics.go), and the min/max/sum reducers skip a NaN
	// (engine_metrics_functions.go).
	//
	// A step whose every matched span was skipped is the one shape the
	// aggregate alone does not map across: the reference reports the NaN
	// its aggregator was initialised with and drops it from the response,
	// while ClickHouse's aggregate answers NULL. The reported nullable
	// flag tells the caller to apply keepNumericObservations, which makes
	// that step indistinguishable from a step with no matching spans.
	attrExpr, err := lowerAttribute(attr, s)
	if err != nil {
		return nil, false, err
	}
	expr, nullable = numericAttributeValue(attrExpr, chplan.FnToFloat64OrNull)
	if attr.Intrinsic == traceql.IntrinsicDuration {
		expr = durationNsToSeconds(expr)
	}
	return expr, nullable, nil
}

// keepNumericObservations filters the metrics aggregate's input down to
// the spans whose coerced operand is a number, `isNotNull(<attr>)`.
//
// The aggregate already skips a NULL operand, so a step with at least one
// numeric span answers the same with or without this filter. What the
// filter changes is a step (or a by() group) whose every matched span
// carried no numeric value: without it ClickHouse still emits that step's
// row with a NULL Value, which the scan cannot bind into
// chclient.Sample.Value. The reference never reports such a step: its
// aggregator initialises every step to NaN, and the series-to-proto
// conversion (pkg/traceql/engine_metrics.go) skips a NaN sample and omits
// a series left with none. Filtering the input makes the step produce no
// row at all, the same as a step with no matching spans.
//
// The filter sits below the aggregate rather than on its Value alias
// (the dropNullValueRows shape in aggregate.go) because the range path's
// emitter matches a RangeWindow whose input is the MetricsAggregate
// itself.
func keepNumericObservations(prev chplan.Node, attr chplan.Expr) chplan.Node {
	return &chplan.Filter{
		Input: prev,
		Predicate: &chplan.FuncCall{
			Fn:   chplan.FnIsNotNull,
			Args: []chplan.Expr{attr},
		},
	}
}

// nanosecondsPerSecond is the divisor used to rebase Int64-ns duration
// values into fractional seconds for duration-based metrics
// aggregations. Mirrors Tempo's `nanosToSec` constant
// (pkg/traceql/engine_metrics.go: 1e9 in the
// average/sum/quantileOverTime aggregators) so cerberus emits values in
// the same unit Tempo's wire shape uses.
const nanosecondsPerSecond = 1e9

// durationNsToSeconds wraps the lowered duration expression in
// `<expr> / 1e9`. Kept as a tiny helper so the unit-conversion site is
// easy to spot — the only callers are metricsAggregateAttr (the
// MetricsAggregate operand) and any future second-stage shapers that
// need the same rebase.
//
// Why a typed chplan.Binary rather than a CH-side `toFloat64(...) /
// 1e9` FuncCall: the chsql emitter renders Binary{OpDiv} as the bare
// SQL `/` operator and ClickHouse already promotes the
// `Int64 / Float64` arithmetic to Float64 — no explicit cast required.
// The result feeds straight into `sum` / `avg` / `min` / `max` /
// `quantile`, which all accept Float64.
func durationNsToSeconds(e chplan.Expr) chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpDiv,
		Left:  e,
		Right: &chplan.LitFloat{V: nanosecondsPerSecond},
	}
}

// histogramBucketAlias is the SELECT-list alias for the bucket column
// synthesised by histogram_over_time. Mirrors Tempo's internal label
// name `__bucket` (pkg/traceql/ast_metrics.go: `internalLabelBucket`)
// so downstream query_range wrapping code can pick the bucket out of
// the row by a stable name.
const histogramBucketAlias = "__bucket"

// lowerMetricsHistogramOverTime maps `| histogram_over_time(<attr>) [by(...)]`
// to a chplan.MetricsHistogramOverTime node.
//
// Bucketing follows Tempo's `bucketizeFnFor`: duration attrs (the
// `duration` intrinsic, or attributes typed as TypeDuration) emit
// `pow(2, ceil(log2(toFloat64(<attr>)))) / 1e9` so the bucket reads in
// seconds; other numeric attrs emit the raw next power of two
// `pow(2, ceil(log2(toFloat64(<attr>))))`. The runtime drops spans with
// <attr> < 2 (bucketizeDuration / bucketizeAttribute return
// NewStaticNil()); the SQL emitter mirrors that with a WHERE filter on
// the operand.
//
// An attribute operand is read as an integer (numericAttributeValue with
// FnToInt64OrNull). bucketizeAttribute buckets only a TypeInt (or
// TypeDuration) value and drops every other span — a float, a string, an
// absent attribute (FloatizeAttribute's TypeNil). The String carriers keep
// the value's text but not its type, so a span counts when that text is an
// integer: an int attribute counts, as in reference, and so do a string
// whose text is an integer and a float the exporter wrote without a
// fraction ("4" for 4.0), which reference drops (#4595). Every other span
// reads NULL, which the `>= 2` filter drops with the spans below 2.
func lowerMetricsHistogramOverTime(prev chplan.Node, agg *traceql.MetricsAggregate, s schema.Traces) (chplan.Node, error) {
	attr := agg.Attribute()
	if attr == (traceql.Attribute{}) {
		return nil, fmt.Errorf("traceql: histogram_over_time requires an attribute operand")
	}
	attrExpr, err := lowerAttribute(attr, materializedCarriedBy(prev.RowType(), s))
	if err != nil {
		return nil, err
	}
	attrExpr, _ = numericAttributeValue(attrExpr, chplan.FnToInt64OrNull)

	groupBy, groupAliases, groupDisplay, err := lowerMetricsGroupBy(agg.GroupBy(), prev.RowType(), s)
	if err != nil {
		return nil, err
	}

	return &chplan.MetricsHistogramOverTime{
		Attr:                attrExpr,
		IsDuration:          attr.Intrinsic == traceql.IntrinsicDuration,
		GroupBy:             groupBy,
		GroupByAliases:      groupAliases,
		GroupByDisplayNames: groupDisplay,
		BucketAlias:         histogramBucketAlias,
		ValueAlias:          metricsValueAlias,
		Inner:               prev,
		PerTraceLookback:    s.MaxTraceDuration,
	}, nil
}

// lowerMetricsGroupBy turns a TraceQL `by (<attr>, <attr>, ...)` list
// into the chplan grouping expressions + parallel alias slice + parallel
// display-name slice.
//
// Each `by` attribute lowers via the same accessor lowerAttribute uses
// for spanset matchers, so resource.* / span.* / intrinsics all resolve
// to the right carrier (column ref for intrinsics, FieldAccess for map
// keys).
//
// Two parallel name slices come back:
//
//   - aliases: the SQL SELECT-list alias. For a scoped attribute this is
//     the bare `attr.Name` (e.g. `service.name` for `resource.service.name`)
//     so the emitter renders `AS \`service.name\“ — keeping the column
//     name short and identifying the carrier-side payload only. Locking
//     in the bare form preserves the existing TXTAR SQL fixtures.
//   - display: the Tempo-canonical wire label name (`attr.String()`).
//     For a resource-scoped attribute this is `resource.service.name`;
//     for a span-scoped attribute, `span.http.method`; for an intrinsic
//     such as `kind`, just `kind`. The Tempo metrics-query handler
//     uses this name when projecting the response's `Labels` map so the
//     wire shape matches upstream Tempo's `pkg/traceql.Labels.String`
//     output (which calls `Attribute.String()` per the engine_metrics
//     `labelsFor` loop). The SQL emitter ignores this slice; only the
//     /api/metrics handler reads it.
//
// A group key is an output, so a materialized attribute read in it keeps
// its column only where readAttributeOutputFrom allows it over row, the
// row type of the spans being grouped: a numeric-kind column, or one row
// does not carry, is read through the attribute map instead.
//
// Returns (nil, nil, nil, nil) when the `by(...)` list is empty — that
// matches chplan.Aggregate's convention for "no grouping".
func lowerMetricsGroupBy(attrs []traceql.Attribute, row chplan.Schema, s schema.Traces) ([]chplan.Expr, []string, []string, error) {
	if len(attrs) == 0 {
		return nil, nil, nil, nil
	}
	exprs := make([]chplan.Expr, 0, len(attrs))
	aliases := make([]string, 0, len(attrs))
	display := make([]string, 0, len(attrs))
	for _, a := range attrs {
		if a == (traceql.Attribute{}) {
			return nil, nil, nil, fmt.Errorf("traceql: empty by(...) group key")
		}
		expr, err := lowerAttribute(a, s)
		if err != nil {
			return nil, nil, nil, err
		}
		readAttributeOutputFrom(expr, row)
		exprs = append(exprs, wireNormalizeGroupValue(a, expr))
		// SQL alias is the bare attribute path (`a.Name` is set by
		// traceql.NewAttribute / NewScopedAttribute / NewIntrinsic to
		// either the carrier-map key, e.g. `service.name`, or the
		// intrinsic's source-text name, e.g. `kind`). Locking in the
		// bare form keeps every TXTAR SQL fixture stable across this
		// change. The Tempo-canonical wire name (the scope-prefixed
		// `Attribute.String()` form) ships on GroupByDisplayNames so
		// the /api/metrics handler can surface it without the chsql
		// emitter caring.
		aliases = append(aliases, a.Name)
		display = append(display, a.String())
	}
	return exprs, aliases, display, nil
}

// wireNormalizeGroupValue maps a group-by expression's ClickHouse
// payload to reference Tempo's wire form for the enum-typed
// intrinsics. OTel-CH stores TitleCase enum words for SpanKind /
// StatusCode ("Server", "Unspecified", "Error") while reference
// Tempo renders group-by label values through
// `Static.EncodeToString` — lowercase "server" / "unspecified" /
// "error" (pkg/traceql engine.go AsAnyValue → EncodeToString; Kind /
// Status stringers in enum_statics.go). Wrapping the group expression
// in `lower(...)` makes both the GROUP BY key and the projected label
// value match reference. Mirrors valueText's treatment of the same
// columns on the /api/search envelope's span and spanset attributes.
func wireNormalizeGroupValue(a traceql.Attribute, e chplan.Expr) chplan.Expr {
	switch a.Intrinsic {
	case traceql.IntrinsicKind, traceql.IntrinsicStatus:
		return &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{e}}
	}
	return e
}
