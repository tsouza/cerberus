package tempo

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestBuildRootLookupPlan_SQLShape pins the SQL shape of the summary
// lookup the /api/search shaper issues for the traces it returns. The
// query must:
//
//  1. Group by TraceId and emit argMaxIf(SpanName, (Timestamp, SpanId),
//     <root test>) AS RootSpanName, so the latest root span wins when a
//     trace has several.
//  2. Test rootness as a ParentSpanId naming no parent (empty or all-zero)
//     and no child_of link to the span's own trace, and filter on the TraceIDs so the scan is bounded.
//  3. Project the canonical Sample shape (MetricName, Attributes,
//     TimeUnix, Value) so chclient.Sample decodes the rows positionally
//     — the resolveTraceRoots caller reads SpanName off MetricName and
//     service.name + __cerberus_traceID off the Attributes map.
func TestBuildRootLookupPlan_SQLShape(t *testing.T) {
	t.Parallel()
	plan := buildRootLookupPlan(schema.DefaultOTelTraces(), []string{
		"17",                               // shorter than 32 characters
		"abc",                              // shorter than 32 characters
		"0123456789abcdef0123456789abcdef", // 32 characters
	})

	sql, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}

	// Must aggregate via argMaxIf over (Timestamp, SpanId) so the latest
	// root span wins when a trace has several.
	if !strings.Contains(sql, "argMaxIf(`SpanName`, tuple(`Timestamp`, `SpanId`), ") {
		t.Errorf("SQL must pick the root by argMaxIf over (Timestamp, SpanId); got %s", sql)
	}
	// A span with a child_of link to its own trace is not a root.
	if !strings.Contains(sql, "not(arrayExists((lt, la) -> ((lt = `TraceId`) AND (la[?] = ?)), `Links.TraceId`, `Links.Attributes`))") {
		t.Errorf("SQL must exclude spans with a same-trace child_of link; got %s", sql)
	}
	// Must alias one aggregate as RootSpanName so the outer Project
	// can project it as MetricName.
	if !strings.Contains(sql, "RootSpanName") {
		t.Errorf("SQL must alias the SpanName argMin as RootSpanName; got %s", sql)
	}
	// Must alias the service-name aggregate as RootSvc.
	if !strings.Contains(sql, "RootSvc") {
		t.Errorf("SQL must alias the service.name argMin as RootSvc; got %s", sql)
	}
	// Must filter on ParentSpanId (the root-identifier column).
	if !strings.Contains(sql, "ParentSpanId") {
		t.Errorf("SQL must filter on ParentSpanId; got %s", sql)
	}
	// Must filter on TraceId (the per-trace scoping column).
	if !strings.Contains(sql, "TraceId") {
		t.Errorf("SQL must filter on TraceId; got %s", sql)
	}
	// Must group by TraceId so the aggregate yields one row per trace.
	if !strings.Contains(sql, "GROUP BY") {
		t.Errorf("SQL must group by TraceId; got %s", sql)
	}
	// Canonical Sample envelope columns.
	for _, alias := range []string{"MetricName", "Attributes", "TimeUnix", "Value"} {
		if !strings.Contains(sql, alias) {
			t.Errorf("SQL must project canonical Sample alias %q; got %s", alias, sql)
		}
	}

	// Trace-duration aggregates: the inner Aggregate must surface
	// TraceStartNs (min of toUnixTimestamp64Nano(Timestamp)) and
	// TraceEndNs (max of toUnixTimestamp64Nano(Timestamp) +
	// toInt64(Duration)) so the outer Project can derive
	// `TraceEndNs - TraceStartNs` as the trace-wide wall-clock span
	// in nanoseconds, threaded through the canonical Value slot for
	// the shaper's applyRootMetadata to pick up.
	for _, alias := range []string{"TraceStartNs", "TraceEndNs"} {
		if !strings.Contains(sql, alias) {
			t.Errorf("SQL must project trace-duration aggregate %q; got %s", alias, sql)
		}
	}
	if !strings.Contains(sql, "toUnixTimestamp64Nano") {
		t.Errorf("SQL must cast Timestamp to nanoseconds via toUnixTimestamp64Nano; got %s", sql)
	}
	if !strings.Contains(sql, "toInt64") {
		t.Errorf("SQL must cast Duration to Int64 so the sum stays signed; got %s", sql)
	}
	// The root test rides the aggregates' If condition, not the WHERE
	// clause, so the trace start / end aggregates still see every span.
	if strings.Contains(sql, "WHERE (`ParentSpanId`") || strings.Contains(sql, "AND (`ParentSpanId`") {
		t.Errorf("SQL must not filter rows on ParentSpanId; got %s", sql)
	}

	// Args must include each TraceID exactly as given: the ids are the
	// trace-id column's stored values, so the lookup matches them as
	// they are, whatever their length.
	wantIDs := map[string]bool{
		"17":                               false,
		"abc":                              false,
		"0123456789abcdef0123456789abcdef": false,
	}
	for _, a := range args {
		s, ok := a.(string)
		if !ok {
			continue
		}
		if _, present := wantIDs[s]; present {
			wantIDs[s] = true
		}
	}
	for id, found := range wantIDs {
		if !found {
			t.Errorf("TraceID %q missing from args %v", id, args)
		}
	}

	// Reserved key strings must be parameterised — searchKeyTraceID
	// + "service.name" both appear as args so the map() call binds
	// positionally.
	for _, key := range []string{searchKeyTraceID, "service.name"} {
		var sawKey bool
		for _, a := range args {
			if s, ok := a.(string); ok && s == key {
				sawKey = true
				break
			}
		}
		if !sawKey {
			t.Errorf("expected reserved key %q in args; got %v", key, args)
		}
	}

	// The parent test accepts the empty and the all-zero spelling: both
	// name no parent (reference Tempo stores an all-zero parent as empty).
	if !strings.Contains(sql, "(`ParentSpanId` IN (?, ?))") {
		t.Errorf("SQL must test ParentSpanId for membership in the parentless spellings; got %s", sql)
	}
	var sawEmptyParent, sawZeroParent bool
	for _, a := range args {
		switch a {
		case "":
			sawEmptyParent = true
		case "0000000000000000":
			sawZeroParent = true
		}
	}
	if !sawZeroParent {
		t.Errorf("expected the all-zero ParentSpanId literal in args; got %v", args)
	}
	if !sawEmptyParent {
		t.Errorf("expected empty-string ParentSpanId literal in args; got %v", args)
	}
}

// TestBuildRootLookupPlan_FlatParseDepth pins the O(1)-parse-depth
// IN-list shape of the trace-ID filter. The pre-fix shape rendered a
// nested OR-chain of equality predicates — one ClickHouse AST level
// per trace ID — and blew `max_parser_depth` (default 1000, error
// code 306) once a search returned >1000 traces needing root
// enrichment (compose-smoke run 27307036248: "Maximum parse depth
// (1000) exceeded", missing=1006), silently dropping the root
// decoration from the response.
//
// Parenthesis nesting in the emitted SQL is a faithful proxy for CH
// parse depth here (every OR-chain level emitted a paren pair), so the
// regression contract is: the maximum paren depth at N=2000 IDs must
// equal the depth at N=2 — i.e. depth must not scale with ID count.
func TestBuildRootLookupPlan_FlatParseDepth(t *testing.T) {
	t.Parallel()

	depthFor := func(n int) int {
		t.Helper()
		ids := make([]string, 0, n)
		for i := range n {
			// Distinct, full-width hex IDs (no leading-zero stripping
			// ambiguity) so each contributes one IN element.
			ids = append(ids, fmt.Sprintf("%032x", i+1))
		}
		plan := buildRootLookupPlan(schema.DefaultOTelTraces(), ids)
		sql, args, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("Emit with %d IDs: %v", n, err)
		}
		if len(args) < n {
			t.Fatalf("expected >= %d bound args (one per trace ID), got %d", n, len(args))
		}
		depth, maxDepth := 0, 0
		for _, c := range sql {
			switch c {
			case '(':
				depth++
				if depth > maxDepth {
					maxDepth = depth
				}
			case ')':
				depth--
			}
		}
		return maxDepth
	}

	d2 := depthFor(2)
	d2000 := depthFor(2000)
	if d2000 != d2 {
		t.Errorf("paren depth scales with trace-ID count: depth(N=2000)=%d, depth(N=2)=%d — the trace filter must stay a flat IN list", d2000, d2)
	}

	// The trace filter must render as a single flat IN over the
	// TraceId column, not an OR-chain.
	plan := buildRootLookupPlan(schema.DefaultOTelTraces(), []string{"17", "abc"})
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sql, "`TraceId` IN (") {
		t.Errorf("expected flat `TraceId IN (...)` filter; got %s", sql)
	}
	if strings.Contains(sql, " OR ") {
		t.Errorf("expected no OR-chain anywhere in the lookup SQL; got %s", sql)
	}
}

// TestBuildRootLookupPlan_NoTraces verifies the helper renders a
// valid SQL even with no trace IDs — defensive guarantee against an
// empty `missing` list bypassing the caller's `len(traceIDs) == 0`
// short-circuit (callers should not reach this with empty input, but
// the helper must stay total).
func TestBuildRootLookupPlan_NoTraces(t *testing.T) {
	t.Parallel()
	plan := buildRootLookupPlan(schema.DefaultOTelTraces(), nil)
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit on empty traceIDs: %v", err)
	}
	if sql == "" {
		t.Errorf("expected non-empty SQL even for empty traceIDs; got empty string")
	}
}

// TestApplyRootMetadata_PatchesSummaries verifies the per-trace patch
// merges recovered roots into the summary slice without touching
// summaries whose TraceID is absent from the lookup map.
func TestApplyRootMetadata_PatchesSummaries(t *testing.T) {
	t.Parallel()
	summaries := []TraceSummary{
		{TraceID: "a", RootServiceName: "fallback-svc-a", RootTraceName: "fallback-name-a"},
		{TraceID: "b", RootServiceName: "fallback-svc-b", RootTraceName: "fallback-name-b"},
		{TraceID: "c", RootServiceName: "fallback-svc-c", RootTraceName: "fallback-name-c"},
	}
	roots := map[string]rootMetadata{
		"a": {ServiceName: "real-svc-a", SpanName: "real-name-a"},
		"c": {ServiceName: "real-svc-c", SpanName: "real-name-c"},
	}
	applyRootMetadata(summaries, roots)

	if summaries[0].RootTraceName != "real-name-a" || summaries[0].RootServiceName != "real-svc-a" {
		t.Errorf("summary a: got %+v, want recovered metadata", summaries[0])
	}
	if summaries[1].RootTraceName != "fallback-name-b" || summaries[1].RootServiceName != "fallback-svc-b" {
		t.Errorf("summary b: got %+v, want untouched fallback metadata", summaries[1])
	}
	if summaries[2].RootTraceName != "real-name-c" || summaries[2].RootServiceName != "real-svc-c" {
		t.Errorf("summary c: got %+v, want recovered metadata", summaries[2])
	}
}

// TestApplyRootMetadata_RootlessTraceClearsFallback pins that a lookup row
// with no root identity — a trace none of whose spans is a root — replaces
// the earliest-span fallback with the empty root fields reference Tempo
// reports, rather than keeping a non-root span's name and service.
func TestApplyRootMetadata_RootlessTraceClearsFallback(t *testing.T) {
	t.Parallel()
	const traceDuration = 2 * time.Second
	summaries := []TraceSummary{
		{TraceID: "a", RootServiceName: "orphan", RootTraceName: "orphan.entry"},
	}
	applyRootMetadata(summaries, map[string]rootMetadata{"a": {TraceDurationNs: traceDuration.Nanoseconds()}})
	if summaries[0].RootServiceName != "" || summaries[0].RootTraceName != "" || int64(summaries[0].DurationMs) != traceDuration.Milliseconds() {
		t.Errorf("rootless trace: got %+v, want empty root fields and durationMs %d", summaries[0], traceDuration.Milliseconds())
	}
}

// TestApplyRootMetadata_EmptyRootsNoop confirms the helper is a no-op
// when no roots were recovered (lookup returned nothing for any
// trace) — the caller's earliest-span fallback survives intact.
func TestApplyRootMetadata_EmptyRootsNoop(t *testing.T) {
	t.Parallel()
	summaries := []TraceSummary{
		{TraceID: "a", RootServiceName: "fallback", RootTraceName: "fallback"},
	}
	applyRootMetadata(summaries, nil)
	if summaries[0].RootServiceName != "fallback" || summaries[0].RootTraceName != "fallback" {
		t.Errorf("empty roots must leave summaries untouched; got %+v", summaries[0])
	}
}

// TestApplyRootMetadata_PatchesDurationMs covers the duration arm: the
// summary lookup's whole-trace extent (rootMetadata.TraceDurationNs)
// replaces the extent toTraceSummaries read off the matched rows, an
// instant trace's zero included, and a trace the lookup has no row for
// keeps its rows' extent.
func TestApplyRootMetadata_PatchesDurationMs(t *testing.T) {
	t.Parallel()
	summaries := []TraceSummary{
		// trace a: the rows' extent is 20ms; the trace spans 150ms.
		{TraceID: "a", DurationMs: 20},
		// trace b: an instant trace; the rows read 80ms off a stale
		// fallback, and the lookup's zero replaces it.
		{TraceID: "b", DurationMs: 80},
		// trace c: no lookup row — DurationMs untouched.
		{TraceID: "c", DurationMs: 60},
	}
	roots := map[string]rootMetadata{
		"a": {ServiceName: "checkout", SpanName: "POST /api/checkout", TraceDurationNs: 150_000_000},
		"b": {ServiceName: "frontend", SpanName: "GET /healthz"},
	}
	applyRootMetadata(summaries, roots)

	if got := summaries[0].DurationMs; got != 150 {
		t.Errorf("trace a DurationMs: got %d, want 150 (the trace's whole extent)", got)
	}
	if got := summaries[1].DurationMs; got != 0 {
		t.Errorf("trace b DurationMs: got %d, want 0 (an instant trace's extent)", got)
	}
	if got := summaries[2].DurationMs; got != 60 {
		t.Errorf("trace c DurationMs: got %d, want 60 (no lookup row; the rows' extent stays)", got)
	}
}

// TestBuildRootLookupPlan_TraceIDTsWindow pins that the summary lookup reads
// the traces' time span off the trace-id lookup table when the schema enables
// it, so the spans read is pruned by Timestamp, and that it reads no such
// table otherwise.
func TestBuildRootLookupPlan_TraceIDTsWindow(t *testing.T) {
	t.Parallel()
	ids := []string{"0123456789abcdef0123456789abcdef"}
	for _, enabled := range []bool{false, true} {
		s := schema.DefaultOTelTraces()
		s.TraceIDTsEnabled = enabled
		sql, _, err := chsql.Emit(context.Background(), buildRootLookupPlan(s, ids))
		if err != nil {
			t.Fatalf("Emit(TraceIDTsEnabled=%v): %v", enabled, err)
		}
		reads := strings.Contains(sql, s.TraceIDTsTable)
		if reads != enabled {
			t.Errorf("TraceIDTsEnabled=%v: lookup reads %s = %v:\n%s", enabled, s.TraceIDTsTable, reads, sql)
		}
		bounded := strings.Contains(sql, "`Timestamp` >= (SELECT")
		if bounded != enabled {
			t.Errorf("TraceIDTsEnabled=%v: lookup bounds Timestamp = %v:\n%s", enabled, bounded, sql)
		}
	}
}
