package tempo

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// This file wires `| compare({...}, topN[, start, end])` into
// `GET /api/metrics/query_range` + `GET /api/metrics/query` (and, via
// ExecMetricsRange / ExecMetricsInstant in grpc_exports.go, the gRPC
// streaming RPCs). The plan + SQL layers live in
// chplan.MetricsCompare / chsql's emitRangeWindowCompare, and the SQL
// returns the complete answer of upstream Tempo's BaselineAggregator
// (pkg/traceql/engine_metrics_compare.go): the top-N value series of each
// (cohort, attribute), its totals series, and a zero-filled sample at
// every grid anchor of each. This file reshapes those rows into the wire
// series:
//
//   - the `__meta_type` label scheme: `{__meta_type="baseline" |
//     "selection", <attr>=<val>}` for value series and
//     `{__meta_type="baseline_total" | "selection_total", <attr>="nil"}`
//     for totals (the "nil" value mirrors the zero-Static label
//     upstream's BaselineAggregator round-trips as the string "nil");
//   - a deterministic series order: value series by (cohort, attribute,
//     top-N rank), then totals series by (cohort, attribute). A value's
//     rank is its top-N sort key, the negated total count, so equal ranks
//     are ordered by value as the top-N cut breaks them.
//
// Upstream also tracks a `{__meta_error="__too_many_values__"}` series
// per attribute that exceeded topN — but those series carry no samples
// and SeriesSet.ToProto drops sample-less series, so they never reach
// the HTTP wire. Cerberus therefore doesn't synthesise them.

// compareMetaTypeLabel is Tempo's `__meta_type` label key
// (pkg/traceql/engine_metrics.go: internalLabelMetaType).
const compareMetaTypeLabel = "__meta_type"

// The four __meta_type values (engine_metrics_compare.go).
const (
	compareMetaBaseline       = "baseline"
	compareMetaSelection      = "selection"
	compareMetaBaselineTotal  = "baseline_total"
	compareMetaSelectionTotal = "selection_total"
)

// Internal row-stream label keys — the Sample projection in
// wrapCompareForSample surfaces the SQL columns under these names;
// compareSeriesFromRows consumes and never re-emits them.
const (
	compareRowSelLabel   = "__is_sel"
	compareRowAttrLabel  = "__attr"
	compareRowValLabel   = "__val"
	compareRowTotalLabel = "__is_total"
	compareRowRankLabel  = "__rank"
)

// wrapCompareForSample wraps the matrix-shape RangeWindow with the
// Sample projection the engine's row decoder expects. The cohort flag,
// attribute name, attribute value, totals flag and top-N rank ride the
// Attributes map under the internal compareRow* keys;
// compareSeriesFromRows turns them into the wire `__meta_type` scheme.
func wrapCompareForSample(rw *chplan.RangeWindow, m *chplan.MetricsCompare) chplan.Node {
	selAlias, attrAlias, valAlias, valueAlias := compareAliases(m)
	label := func(key, column string) []chplan.Expr {
		return []chplan.Expr{
			&chplan.LitString{V: key},
			&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}},
		}
	}
	args := make([]chplan.Expr, 0, compareRowLabelCount*2)
	args = append(args, label(compareRowSelLabel, selAlias)...)
	args = append(args, label(compareRowAttrLabel, attrAlias)...)
	args = append(args, label(compareRowValLabel, valAlias)...)
	args = append(args, label(compareRowTotalLabel, chplan.MetricsCompareTotalColumn)...)
	args = append(args, label(compareRowRankLabel, chplan.MetricsCompareRankColumn)...)
	attrs := &chplan.FuncCall{Fn: chplan.FnMap, Args: args}
	return &chplan.Project{
		Input: rw,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: sampleMetricNameCol},
			{Expr: attrs, Alias: sampleAttributesCol},
			{Expr: &chplan.ColumnRef{Name: "anchor_ts"}, Alias: sampleTimeUnixCol},
			{Expr: &chplan.ColumnRef{Name: valueAlias}, Alias: "Value"},
		},
	}
}

// compareAliases resolves the output aliases with the same defaults
// the lowering and the chsql emitter pin.
func compareAliases(m *chplan.MetricsCompare) (sel, attr, val, value string) {
	sel, attr, val, value = m.SelAlias, m.AttrAlias, m.ValAlias, m.ValueAlias
	if sel == "" {
		sel = "is_selection"
	}
	if attr == "" {
		attr = "attr"
	}
	if val == "" {
		val = "val"
	}
	if value == "" {
		value = "Value"
	}
	return sel, attr, val, value
}

// compareRowLabelCount is the number of compareRow* labels a row carries.
const compareRowLabelCount = 5

// compareSeriesKey identifies one wire series of the compare() row stream.
type compareSeriesKey struct {
	total bool
	sel   bool
	attr  string
	val   string
}

// compareSeriesFromRows reshapes the compare() matrix rows — one per
// (series, anchor), already top-N cut, totalled and zero-filled by the SQL
// (chsql's emitRangeWindowCompare) — into the wire series set: the
// `__meta_type` label scheme, samples ascending by anchor, and value series
// listed by (cohort, attribute, top-N rank) ahead of the totals series by
// (cohort, attribute).
func compareSeriesFromRows(samples []chclient.Sample) ([]MetricsSeries, error) {
	type seriesRows struct {
		rank    int
		samples []MetricsSample
	}
	byKey := map[compareSeriesKey]*seriesRows{}
	for _, s := range samples {
		rank, err := strconv.Atoi(s.Labels[compareRowRankLabel])
		if err != nil {
			return nil, fmt.Errorf("compare() row carries a non-integer rank %q: %w", s.Labels[compareRowRankLabel], err)
		}
		k := compareSeriesKey{
			total: compareRowFlag(s.Labels[compareRowTotalLabel]),
			sel:   compareRowFlag(s.Labels[compareRowSelLabel]),
			attr:  s.Labels[compareRowAttrLabel],
			val:   s.Labels[compareRowValLabel],
		}
		rows, ok := byKey[k]
		if !ok {
			rows = &seriesRows{rank: rank}
			byKey[k] = rows
		}
		rows.samples = append(rows.samples, MetricsSample{TimestampMs: s.Timestamp.UnixMilli(), Value: s.Value})
	}

	keys := make([]compareSeriesKey, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.total != b.total {
			return !a.total
		}
		if a.sel != b.sel {
			return !a.sel
		}
		if a.attr != b.attr {
			return a.attr < b.attr
		}
		if ra, rb := byKey[a].rank, byKey[b].rank; ra != rb {
			return ra < rb
		}
		return a.val < b.val
	})

	series := make([]MetricsSeries, 0, len(keys))
	for _, k := range keys {
		rows := byKey[k].samples
		sort.Slice(rows, func(i, j int) bool { return rows[i].TimestampMs < rows[j].TimestampMs })
		series = append(series, MetricsSeries{
			Labels: []MetricsLabel{
				{Key: compareMetaTypeLabel, Value: compareMetaType(k.sel, k.total)},
				{Key: k.attr, Value: k.val},
			},
			Samples:   rows,
			Exemplars: []Exemplar{},
		})
	}
	return series, nil
}

// compareRowFlag reads a 0/1 flag column the Sample projection
// stringified; a Bool column stringifies as "true".
func compareRowFlag(v string) bool { return v == "1" || v == "true" }

// compareMetaType is the `__meta_type` value of a series of the given
// cohort and kind.
func compareMetaType(sel, total bool) string {
	switch {
	case sel && total:
		return compareMetaSelectionTotal
	case sel:
		return compareMetaSelection
	case total:
		return compareMetaBaselineTotal
	default:
		return compareMetaBaseline
	}
}

// execCompareRange runs the matrix-shape pipeline for a lowered
// compare() plan and returns its wire series list. Every Tempo
// entrypoint reaches it through metricsPipelineRouter.Compare, so the range
// and instant surfaces cannot drift apart on the compare() series set.
//
// `shape` is the engine.Meta response-shape tag: the matrix tag for a range
// request, the instant tag for the single-anchor collapse, so the
// telemetry/corpus bucket names the request the caller actually made.
func (h *Handler) execCompareRange(
	ctx context.Context,
	q string,
	plan chplan.Node,
	cmp *chplan.MetricsCompare,
	start, end time.Time,
	step time.Duration,
	shape string,
) ([]MetricsSeries, map[string]string, error) {
	rw := &chplan.RangeWindow{
		Input:           plan,
		Range:           step,
		Step:            step,
		Start:           start,
		End:             end,
		TimestampColumn: h.Schema.TimestampColumn,
	}
	wrapped := wrapCompareForSample(rw, cmp)

	res, qerr := h.Engine.QueryPlan(ctx, metricsLang{spansTable: h.Schema.SpansTable, strategies: h.tracesStrategies(ctx)}, wrapped, engine.Meta{
		IsMetric:      true,
		ResponseShape: shape,
	})
	if qerr != nil {
		return nil, nil, qerr
	}
	h.Logger.Debug("cerberus tempo metrics compare exec",
		"traceql", telemetry.SanitizeForLog(q), "shape", shape,
		"start", start, "end", end, "step", step,
		"sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	series, err := compareSeriesFromRows(res.Samples)
	if err != nil {
		return nil, nil, err
	}
	return series, res.Headers, nil
}

// metricsSeriesToInstant collapses a reshaped matrix-shape series
// list to Tempo's instant envelope — with a single anchor (step = end -
// start) each series carries exactly one sample whose value becomes the
// InstantSeries.Value (translateQueryRangeToInstant semantics). Shared by
// the instant router's compare() and histogram_over_time() branches, which
// both evaluate through the matrix emitter and collapse afterwards.
func metricsSeriesToInstant(series []MetricsSeries) []MetricsInstantSeries {
	out := make([]MetricsInstantSeries, 0, len(series))
	for _, s := range series {
		v := 0.0
		if len(s.Samples) > 0 {
			v = s.Samples[0].Value
		}
		out = append(out, MetricsInstantSeries{Labels: s.Labels, Value: v})
	}
	return out
}
