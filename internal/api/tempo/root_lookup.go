package tempo

import (
	"context"
	"fmt"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
)

// rootMetadata is what the summary lookup (resolveTraceRoots) answers for
// one trace: its root span's name and service, and its whole extent.
//
// ServiceName and SpanName are both empty for a trace none of whose spans
// passes traceql.RootSpanCond. TraceDurationNs is the trace's extent
// in nanoseconds, from its earliest span start to its latest span end
// across every span of the trace, matched or not.
type rootMetadata struct {
	ServiceName     string
	SpanName        string
	TraceDurationNs int64
	// SpansOutsideWindow reports whether the trace has a span matching the
	// outside predicate a resolveTraceRootsWithin lookup carried; false for a
	// lookup that carried none.
	SpansOutsideWindow bool
}

// searchKeySpansOutside is the Attributes key the root lookup carries the
// count of a trace's spans matching its outside predicate under, when it
// carries one. Namespaced under `__cerberus_*`, like searchKeyTraceID, so it
// cannot collide with the canonical `service.name` key beside it.
const searchKeySpansOutside = "__cerberus_spansOutside"

// spansOutsideCol aliases the root lookup's count of a trace's spans matching
// its outside predicate.
const spansOutsideCol = "SpansOutside"

// resolveSummaryTraces sets every summary of summaries, shaped from run, to
// its whole trace's root and extent (applyRootMetadata): the answer run
// already carries for its chosen traces when the search read it
// (SearchRun), and otherwise one summary lookup (resolveTraceRoots) for the
// summaries' traces.
func (h *Handler) resolveSummaryTraces(ctx context.Context, run SearchRun, summaries []TraceSummary) error {
	if run.rootsLooked {
		applyRootMetadata(summaries, run.roots)
		return nil
	}
	roots, err := h.resolveTraceRoots(ctx, summaryTraceIDs(summaries))
	if err != nil {
		return err
	}
	applyRootMetadata(summaries, roots)
	return nil
}

// summaryTraceIDs returns the trace ids of summaries, in order.
func summaryTraceIDs(summaries []TraceSummary) []string {
	ids := make([]string, len(summaries))
	for i := range summaries {
		ids[i] = summaries[i].TraceID
	}
	return ids
}

// resolveTraceRoots runs the summary lookup for the traces traceIDs: one
// statement that reads every span of those traces and answers, per trace,
// the root span reference Tempo reports in a search summary
// (rootTraceName, rootServiceName) and the trace's whole extent
// (durationMs). A search's own rows hold only the spans its query matched,
// which need not include the root and need not cover the trace, so the
// search summaries read both from this lookup for every trace they return.
//
// The statement is buildRootLookupPlan's:
//
//	SELECT
//	  argMaxIf(SpanName, (Timestamp, SpanId), <RootSpanCond>) AS RootSpanName,
//	  argMaxIf(ServiceName, (Timestamp, SpanId), <RootSpanCond>) AS RootSvc,
//	  min(toUnixTimestamp64Nano(Timestamp)) AS TraceStartNs,
//	  max(toUnixTimestamp64Nano(Timestamp) + toInt64(Duration)) AS TraceEndNs
//	FROM otel_traces
//	WHERE TraceId IN ('<id-1>', '<id-2>', ...)
//	GROUP BY TraceId
//
// under an outer Project into the chclient.Sample envelope (MetricName /
// Attributes / TimeUnix / Value), Value carrying TraceEndNs - TraceStartNs.
//
// Result is keyed by trace id as the search summaries carry it. Returns an
// empty map when traceIDs is empty; never returns nil on success.
func (h *Handler) resolveTraceRoots(ctx context.Context, traceIDs []string) (map[string]rootMetadata, error) {
	return h.resolveTraceRootsWithin(ctx, traceIDs, nil)
}

// resolveTraceRootsWithin is resolveTraceRoots whose lookup also counts, per
// trace, the spans matching outside (when non-nil) and reports a positive
// count as rootMetadata.SpansOutsideWindow. The count reads the Timestamp
// column the trace-extent aggregates already read, so it adds no column to
// the lookup.
func (h *Handler) resolveTraceRootsWithin(ctx context.Context, traceIDs []string, outside chplan.Expr) (map[string]rootMetadata, error) {
	if len(traceIDs) == 0 {
		return map[string]rootMetadata{}, nil
	}

	plan := buildRootLookupPlanWithin(h.Schema, traceIDs, outside)
	// The root-lookup plan scans the spans table bounded by a literal
	// `TraceId IN (<ids>)` set (form-b). Thread the spans table onto the
	// emit context so chsql.Emit's RequireSpansScansBounded verifies that bound
	// is present — a regression that dropped the IN filter would fail closed
	// rather than full-scan otel_traces.
	//
	// The traces SchemaStrategies are threaded here too (cerberus issue
	// #3062): this is a second hand-rolled direct-chsql.Emit path that
	// bypasses the engine's automatic threading (see rootServiceName, a
	// bare chplan.MapAccess against ResourceAttributesColumn for a schema
	// with no dedicated service.name column) — without this line a
	// JSON-typed ResourceAttributes column would fail this query with
	// ILLEGAL_TYPE_OF_ARGUMENT exactly like runPhaseA's own
	// bypass did before it was fixed. Unlike that one, a failure here
	// WARN-degrades (handleSearch drops root enrichment on error) rather
	// than 502ing the whole search — but degrading a working feature by
	// omission is still wrong to leave unfixed.
	ctx = chsql.WithSpansTable(ctx, h.Schema.SpansTable)
	ctx = chsql.WithSchemaStrategies(ctx, h.tracesStrategies(ctx))
	sql, args, physicalScans, err := chsql.EmitCounted(ctx, plan)
	if err != nil {
		return nil, fmt.Errorf("root lookup: emit: %w", err)
	}

	// Engine bypass, so the data-shard fan-out weight is stamped here (one
	// spans scan today; counted rather than assumed so a second arm can
	// never under-charge the gate).
	ctx = chclient.WithDataShardFanoutMultiplier(ctx, physicalScans)
	samples, err := h.Client.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("root lookup: execute: %w", err)
	}

	out := make(map[string]rootMetadata, len(samples))
	for _, s := range samples {
		// The aggregate's Attributes map carries the canonical 32-char
		// TraceID under searchKeyTraceID (`__cerberus_traceID`) and the
		// root span's service.name under the canonical `service.name`
		// key.
		tid := s.Labels[searchKeyTraceID]
		if tid == "" {
			continue
		}
		// Sample.Value carries the trace-wide duration in nanoseconds
		// (TraceEndNs - TraceStartNs), cast to float64 by the outer
		// Project so the chclient cursor decodes positionally. The
		// difference is non-negative by construction (max ≥ min, every
		// Duration non-negative); a negative read can only come from a
		// negative stored Duration and reads as an instant trace.
		var durationNs int64
		if s.Value > 0 {
			durationNs = int64(s.Value)
		}
		out[tid] = rootMetadata{
			ServiceName:        s.Labels["service.name"],
			SpanName:           s.MetricName,
			TraceDurationNs:    durationNs,
			SpansOutsideWindow: s.Labels[searchKeySpansOutside] != "" && s.Labels[searchKeySpansOutside] != "0",
		}
	}
	return out, nil
}

// buildRootLookupPlan returns the chplan tree resolveTraceRoots emits.
// Extracted so the SQL shape can be tested in isolation without going
// through the chclient stub.
//
// The shape is rendered through the canonical wrap-projection format
// (MetricName, Attributes, TimeUnix, Value) so the existing
// chclient.Sample decoding picks it up without a new path. MetricName
// carries the root span's name, the Attributes map the trace id (the
// search-path identity key) and the root span's service.name. TimeUnix is
// a constant placeholder (`now64(9)`): the lookup contributes per-trace
// metadata, not per-row timing. Value carries the trace's extent in
// nanoseconds (latest span end minus earliest span start across every
// span of the trace) as float64.
//
// The filter is TraceId-only (no ParentSpanId restriction) so the extent
// aggregates see every span of each trace; the root aggregates carry the
// root-span test as their If condition, so one GROUP BY computes both.
func buildRootLookupPlan(s schema.Traces, traceIDs []string) chplan.Node {
	return buildRootLookupPlanWithin(s, traceIDs, nil)
}

// buildRootLookupPlanWithin is buildRootLookupPlan whose aggregate also counts
// each trace's spans matching outside, when non-nil, as
// countIf(outside) AS SpansOutside, carried in the Attributes map under
// searchKeySpansOutside.
func buildRootLookupPlanWithin(s schema.Traces, traceIDs []string, outside chplan.Expr) chplan.Node {
	// Filter predicate: TraceId IN (<id-1>, <id-2>, ...)
	// as a single flat chplan.InList. The flatness is load-bearing: the
	// previous shape rendered a nested OR-chain of Eq predicates, whose
	// ClickHouse parser AST deepens by one level per trace ID — at
	// ~1000 IDs the query trips `max_parser_depth` (default 1000) with
	// code 306 ("Maximum parse depth exceeded"; observed in
	// compose-smoke run 27307036248 with missing=1006) and the search
	// response silently loses its root decoration. The IN tuple's
	// elements are AST siblings, so parse depth stays constant no
	// matter how many traces the lookup reads. The ids are the search summaries' trace ids,
	// the trace-id column's values as stored, so the list matches a
	// stored id shorter than the canonical 32 hex characters too.
	var traceMatch chplan.Expr = inStringList(s.TraceIDColumn, traceIDs)
	if s.TraceIDTsEnabled {
		// The trace-id → time-range lookup table bounds the read to the
		// traces' own time span, a superset of every span's timestamp, so
		// ClickHouse prunes partitions and granules by Timestamp before it
		// probes the TraceId index — as a trace-by-id read does
		// (traceIDTsWindow).
		lo, hi := chplan.TraceIDTsBounds(s.TraceIDTsTable, s.TraceIDTsStartColumn, s.TraceIDTsEndColumn, s.TimestampColumn,
			func() chplan.Expr { return inStringList(s.TraceIDColumn, traceIDs) })
		traceMatch = &chplan.Binary{Op: chplan.OpAnd, Left: traceMatch, Right: &chplan.Binary{Op: chplan.OpAnd, Left: lo, Right: hi}}
	}

	// rootCond is reference Tempo's root-span test, and rootOrder the order
	// its argMaxIf aggregates pick the root by among the spans that pass it;
	// the trace-scoped root intrinsics apply the same two.
	rootCond := traceql_lower.RootSpanCond(s)
	rootOrder := traceql_lower.RootSpanOrder(s)

	// argMaxIf(SpanName, (Timestamp, SpanId), rootCond) AS RootSpanName.
	aggSpanName := chplan.AggFunc{
		Fn:          chplan.FnArgMax,
		Combinators: []chplan.AggCombinator{chplan.CombIf},
		Args: []chplan.Expr{
			&chplan.ColumnRef{Name: s.SpanNameColumn},
			rootOrder,
			rootCond,
		},
		Alias: "RootSpanName",
	}
	// argMaxIf(ServiceName, (Timestamp, SpanId), rootCond) AS RootSvc.
	aggSvc := chplan.AggFunc{
		Fn:          chplan.FnArgMax,
		Combinators: []chplan.AggCombinator{chplan.CombIf},
		Args:        []chplan.Expr{rootServiceName(s), rootOrder, rootCond},
		Alias:       "RootSvc",
	}
	// min(toUnixTimestamp64Nano(Timestamp)) AS TraceStartNs — the
	// earliest span-start across the trace, in nanoseconds since the
	// Unix epoch. Casting up-front lets the difference fall out as a
	// plain integer (DateTime64 lacks a typed interval subtraction
	// in the chplan IR).
	aggTraceStart := chplan.AggFunc{
		Fn: chplan.FnMin,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn:   chplan.FnToUnixNanos,
				Args: []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
			},
		},
		Alias: traceStartNsCol,
	}
	// max(toUnixTimestamp64Nano(Timestamp) + toInt64(Duration)) AS TraceEndNs —
	// the latest span-end across the trace. Coercing Duration to Int64
	// keeps the sum Int64 so subtracting TraceStartNs (Int64) yields
	// a signed integer CH doesn't refuse to subtract.
	aggTraceEnd := chplan.AggFunc{
		Fn: chplan.FnMax,
		Args: []chplan.Expr{
			&chplan.Binary{
				Op: chplan.OpAdd,
				Left: &chplan.FuncCall{
					Fn:   chplan.FnToUnixNanos,
					Args: []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
				},
				Right: &chplan.FuncCall{
					Fn:   chplan.FnToInt64,
					Args: []chplan.Expr{&chplan.ColumnRef{Name: s.DurationColumn}},
				},
			},
		},
		Alias: traceEndNsCol,
	}
	agg := &chplan.Aggregate{
		Input:          &chplan.Filter{Input: traceql_lower.SpanScan(s), Predicate: traceMatch},
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}},
		GroupByAliases: []string{"TraceId"},
		AggFuncs:       []chplan.AggFunc{aggSpanName, aggSvc, aggTraceStart, aggTraceEnd},
	}
	if outside != nil {
		agg.AggFuncs = append(agg.AggFuncs, chplan.AggFunc{
			Fn:          chplan.FnCount,
			Combinators: []chplan.AggCombinator{chplan.CombIf},
			Args:        []chplan.Expr{outside},
			Alias:       spansOutsideCol,
		})
	}

	// Outer Project rewrites to canonical Sample shape so chclient
	// decodes positionally: MetricName (RootSpanName), Attributes
	// (map carrying TraceID + service.name), TimeUnix (now64), Value
	// (TraceEndNs - TraceStartNs as float64). Reading the columns
	// produced by the Aggregate by bare name works because Aggregate
	// emits `<expr> AS <alias>` + `<func> AS <alias>` in the SELECT
	// list.
	attrsMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
		&chplan.LitString{V: searchKeyTraceID},
		stripLeadingHexZeros("TraceId"),
		&chplan.LitString{V: "service.name"},
		&chplan.ColumnRef{Name: "RootSvc"},
	}}
	if outside != nil {
		attrsMap.Args = append(
			attrsMap.Args,
			&chplan.LitString{V: searchKeySpansOutside},
			&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: spansOutsideCol}}},
		)
	}
	traceDurationNs := &chplan.Binary{
		Op:    chplan.OpSub,
		Left:  &chplan.ColumnRef{Name: traceEndNsCol},
		Right: &chplan.ColumnRef{Name: traceStartNsCol},
	}
	return &chplan.Project{
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "RootSpanName"}, Alias: sampleMetricNameCol},
			{Expr: attrsMap, Alias: sampleAttributesCol},
			{Expr: chplan.NowNano(), Alias: sampleTimeUnixCol},
			{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{traceDurationNs}}, Alias: "Value"},
		},
	}
}

// rootServiceName is a span's service.name as the summary lookup reads it:
// the schema's dedicated service.name column, which the OTel-CH exporter
// fills from the resource attribute and which the lookup reads for every span
// of a trace at a fraction of the whole ResourceAttributes map's bytes, or the
// resource attribute where the schema names no such column.
func rootServiceName(s schema.Traces) chplan.Expr {
	if s.ServiceNameColumn != "" {
		return &chplan.ColumnRef{Name: s.ServiceNameColumn}
	}
	return &chplan.MapAccess{
		Map: &chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		Key: &chplan.LitString{V: "service.name"},
	}
}

// inStringList returns `<col> IN (<v1>, <v2>, ...)` as a single flat
// chplan.InList over string literals. Returns a guaranteed-false
// (`1 = 0`) predicate when vals is empty — CH rejects an empty IN
// list, and the caller (resolveTraceRoots) guards against the empty
// case anyway, so the branch only keeps the helper total over its
// input.
//
// Replaces the previous orEqLiterals OR-chain: that shape nested one
// Binary per value and blew ClickHouse's max_parser_depth (default
// 1000, error code 306) once a search returned >1000 traces needing
// root enrichment. InList parses at constant depth regardless of
// len(vals); see chplan.InList for the contract.
func inStringList(col string, vals []string) chplan.Expr {
	if len(vals) == 0 {
		// Guaranteed-false: 1 = 0. CH evaluates this at planning time
		// and short-circuits the filter; we should never hit this
		// branch but it keeps the helper total over its input.
		return &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  &chplan.LitInt{V: 1},
			Right: &chplan.LitInt{V: 0},
		}
	}
	list := make([]chplan.Expr, 0, len(vals))
	for _, v := range vals {
		list = append(list, &chplan.LitString{V: v})
	}
	return &chplan.InList{
		Left: &chplan.ColumnRef{Name: col},
		List: list,
	}
}

// applyRootMetadata sets each summary whose TraceID appears in roots to
// the summary lookup's answer for its trace: RootTraceName,
// RootServiceName and DurationMs. A summary with no entry (the lookup
// failed or found no row for the trace) keeps the values toTraceSummaries
// read off the search's own rows.
//
// A lookup row answers for the whole trace, so its root identity replaces
// the search rows' even when empty: a trace none of whose spans is a root
// carries no root span name and no root service, the fields reference Tempo
// reads off the root span. FinishTraceSummaries then reports the empty
// rootServiceName as rootSpanNotYetReceivedText. Its extent replaces the
// matched spans' extent the same way, an instant trace's zero included.
//
// Modifies the summaries slice in place; the slice header itself
// (length, capacity, ordering) is unchanged.
func applyRootMetadata(summaries []TraceSummary, roots map[string]rootMetadata) {
	for i := range summaries {
		root, ok := roots[summaries[i].TraceID]
		if !ok {
			continue
		}
		summaries[i].RootTraceName = root.SpanName
		summaries[i].RootServiceName = root.ServiceName
		summaries[i].DurationMs = int(time.Duration(root.TraceDurationNs).Milliseconds())
	}
}
