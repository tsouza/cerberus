package chsql_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// The NestedSetAnnotate emitter must render its input subquery exactly
// once (the FROM arm) and scope the recursive anchor's trace-id IN by
// a cheap plan-derived superset (traceScopeFrag) instead of a second
// full rendering. A second rendering doubles the evaluation of
// expensive inputs — the structural-join + `||` Drilldown structure
// tab query blew past the #756 1 GiB per-query memory cap on exactly
// that doubled closure walk (PR #775's documented caveat).

func nsAnnotateOver(input chplan.Node) *chplan.NestedSetAnnotate {
	return &chplan.NestedSetAnnotate{
		Input: &chplan.Project{
			Input: input,
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: "TraceId"}},
				{Expr: &chplan.ColumnRef{Name: "SpanId"}},
				{Expr: &chplan.ColumnRef{Name: "ParentSpanId"}},
			},
			Roles: []chplan.Column{
				{Name: "TraceId", Role: chplan.RoleTraceID},
				{Name: "SpanId", Role: chplan.RoleSpanID},
			},
		},
		SpansTable:         "otel_traces",
		TraceIDColumn:      "TraceId",
		SpanIDColumn:       "SpanId",
		ParentSpanIDColumn: "ParentSpanId",
		TimestampColumn:    "Timestamp",
	}
}

func nsFilterScan(col, val string) chplan.Node {
	return &chplan.Filter{
		Input: &chplan.Scan{
			Table:   "otel_traces",
			Columns: []string{"TraceId", "SpanId", "ParentSpanId"},
			Roles: []chplan.Column{
				{Name: "TraceId", Role: chplan.RoleTraceID},
				{Name: "SpanId", Role: chplan.RoleSpanID},
				{Name: "ParentSpanId", Role: chplan.RoleParentSpanID},
			},
		},
		Predicate: &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  &chplan.ColumnRef{Name: col},
			Right: &chplan.LitString{V: val},
		},
	}
}

func nsStructuralJoin(op chplan.StructuralOp) *chplan.StructuralJoin {
	return &chplan.StructuralJoin{
		Left:               nsFilterScan("ParentSpanId", ""),
		Right:              nsFilterScan("SpanKind", "Server"),
		Op:                 op,
		TraceIDColumn:      "TraceId",
		SpanIDColumn:       "SpanId",
		ParentSpanIDColumn: "ParentSpanId",
	}
}

func TestNestedSetAnnotateResolvesChildIdentitiesAndPreservesLookupColumns(t *testing.T) {
	t.Parallel()
	input := &chplan.Project{
		Input: &chplan.Scan{Table: "source"},
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "physical_trace"}, Alias: "child_trace"},
			{Expr: &chplan.ColumnRef{Name: "physical_span"}, Alias: "child_span"},
		},
		Roles: []chplan.Column{
			{Name: "child_trace", Role: chplan.RoleTraceID},
			{Name: "child_span", Role: chplan.RoleSpanID},
		},
	}
	plan := &chplan.NestedSetAnnotate{
		Input:              input,
		SpansTable:         "lookup_spans",
		TraceIDColumn:      "lookup_trace",
		SpanIDColumn:       "lookup_span",
		ParentSpanIDColumn: "lookup_parent",
		TimestampColumn:    "lookup_time",
	}
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"m.`child_trace` = ns.`lookup_trace`",
		"m.`child_span` = ns.`lookup_span`",
		"FROM `lookup_spans`",
		"`lookup_parent`",
		"`lookup_time`",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestNestedSetAnnotateRejectsMalformedChildIdentitySchemas(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		input  chplan.Node
		needle string
	}{
		{name: "nil", input: nil, needle: "input is nil"},
		{name: "open without identities", input: &chplan.Scan{Table: "source"}, needle: "requires distinct"},
		{name: "missing trace", input: identityProject(
			chplan.Column{Name: "span", Role: chplan.RoleSpanID},
		), needle: "requires distinct"},
		{name: "missing span", input: identityProject(
			chplan.Column{Name: "trace", Role: chplan.RoleTraceID},
		), needle: "requires distinct"},
		{name: "ambiguous trace", input: identityProject(
			chplan.Column{Name: "trace_a", Role: chplan.RoleTraceID},
			chplan.Column{Name: "trace_b", Role: chplan.RoleTraceID},
			chplan.Column{Name: "span", Role: chplan.RoleSpanID},
		), needle: "requires distinct"},
		{name: "shared name", input: identityProject(
			chplan.Column{Name: "identity", Role: chplan.RoleTraceID},
			chplan.Column{Name: "identity", Role: chplan.RoleSpanID},
		), needle: "requires distinct"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := nsAnnotateOver(tc.input)
			plan.Input = tc.input
			_, _, err := chsql.Emit(context.Background(), plan)
			if err == nil || !strings.Contains(err.Error(), tc.needle) {
				t.Fatalf("Emit error = %v, want substring %q", err, tc.needle)
			}
		})
	}
}

func identityProject(columns ...chplan.Column) chplan.Node {
	projections := make([]chplan.Projection, len(columns))
	for i, column := range columns {
		projections[i] = chplan.Projection{Expr: &chplan.ColumnRef{Name: column.Name}}
	}
	return &chplan.Project{
		Input:       &chplan.Scan{Table: "source"},
		Projections: projections,
		Roles:       columns,
	}
}

// TestNestedSetAnnotate_StructuralInput_RenderedOnce pins the
// dedup contract for a bare structural-join input: the recursive
// closure CTE appears exactly once (FROM arm), and the anchor scope
// is the UNION ALL of the two arm scans.
func TestNestedSetAnnotate_StructuralInput_RenderedOnce(t *testing.T) {
	t.Parallel()
	sql, _, err := chsql.Emit(context.Background(), nsAnnotateOver(nsStructuralJoin(chplan.StructuralDescendant)))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if got := strings.Count(sql, "WITH RECURSIVE _struct_closure"); got != 1 {
		t.Errorf("structural closure CTE must render exactly once, got %d:\n%s", got, sql)
	}
	wantScope := "IN ((SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`ParentSpanId` = ?))) UNION ALL (SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`SpanKind` = ?))))"
	if !strings.Contains(sql, wantScope) {
		t.Errorf("anchor trace scope must be the UNION ALL of the arm scans;\nwant substring: %s\ngot:\n%s", wantScope, sql)
	}
}

// TestNestedSetAnnotate_UnionOfStructural_RenderedOnce pins the exact
// Drilldown structure-tab plan shape — SetOperation(StructuralJoin,
// Project(Filter(Scan))) — and asserts both closure CTE flavours of
// the `&>>` arm render exactly once each.
func TestNestedSetAnnotate_UnionOfStructural_RenderedOnce(t *testing.T) {
	t.Parallel()
	plain := &chplan.Project{
		Input: nsFilterScan("ParentSpanId", ""),
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "TraceId"}},
			{Expr: &chplan.ColumnRef{Name: "SpanId"}},
			{Expr: &chplan.ColumnRef{Name: "ParentSpanId"}},
		},
	}
	input := &chplan.SetOperation{
		Left:          nsStructuralJoin(chplan.StructuralUnionDescendant),
		Right:         plain,
		Op:            chplan.SetUnion,
		TraceIDColumn: "TraceId",
		SpanIDColumn:  "SpanId",
	}
	sql, _, err := chsql.Emit(context.Background(), nsAnnotateOver(input))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// Closure CTE names carry a per-emit sequence suffix
	// (`_struct_closure_<n>` / `_struct_closure_inv_<n>`) so nested
	// structural joins don't collide; match the prefixes. The forward
	// closure name is a prefix of the inverse one, so count the inverse
	// first and subtract it from the forward count.
	invCount := strings.Count(sql, "WITH RECURSIVE _struct_closure_inv_")
	fwdCount := strings.Count(sql, "WITH RECURSIVE _struct_closure_") - invCount
	if fwdCount != 1 {
		t.Errorf("forward closure CTE must render exactly once, got %d:\n%s", fwdCount, sql)
	}
	if invCount != 1 {
		t.Errorf("inverse closure CTE must render exactly once, got %d:\n%s", invCount, sql)
	}
	// The Project passes TraceId through bare, so the `||` arm's scope
	// recurses past it down to the Filter(Scan) leaf.
	wantPlainScope := "UNION ALL (SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`ParentSpanId` = ?))))"
	if !strings.Contains(sql, wantPlainScope) {
		t.Errorf("plain `||` arm scope must recurse through the bare-TraceId Project;\nwant substring: %s\ngot:\n%s", wantPlainScope, sql)
	}
}

// TestNestedSetAnnotate_ProjectWithoutBareTraceID_FallsBack pins the
// conservative fallback: a Project that renames TraceId away cannot be
// recursed through (the scope SELECT needs the column by name), so the
// scope wraps the Project node itself.
func TestNestedSetAnnotate_ProjectWithoutBareTraceID_FallsBack(t *testing.T) {
	t.Parallel()
	renamed := &chplan.Project{
		Input: nsFilterScan("SpanKind", "Server"),
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: "TraceId"}, Alias: "tid"},
			{Expr: &chplan.ColumnRef{Name: "SpanId"}},
		},
	}
	sql, _, err := chsql.Emit(context.Background(), nsAnnotateOver(renamed))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	wantScope := "IN (SELECT `TraceId` FROM (SELECT `TraceId` AS `tid`, `SpanId` FROM"
	if !strings.Contains(sql, wantScope) {
		t.Errorf("aliased-away TraceId must fall back to wrapping the Project;\nwant substring: %s\ngot:\n%s", wantScope, sql)
	}
}

// TestNestedSetAnnotate_LimitInput_ScopeDropsLimit pins the Limit
// recursion: dropping a LIMIT only widens the trace scope (superset
// stays correct), so the scope reads the Limit's input directly.
func TestNestedSetAnnotate_LimitInput_ScopeDropsLimit(t *testing.T) {
	t.Parallel()
	limited := &chplan.Limit{Input: nsFilterScan("ParentSpanId", ""), Count: 5}
	sql, _, err := chsql.Emit(context.Background(), nsAnnotateOver(limited))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	wantScope := "IN (SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`ParentSpanId` = ?)))"
	if !strings.Contains(sql, wantScope) {
		t.Errorf("Limit input's scope must recurse past the LIMIT;\nwant substring: %s\ngot:\n%s", wantScope, sql)
	}
	if got := strings.Count(sql, "LIMIT 5"); got != 1 {
		t.Errorf("the FROM arm must keep its LIMIT exactly once, got %d:\n%s", got, sql)
	}
}

// drilldownUnionInput builds the Drilldown structure-tab input shape:
// `({ParentSpanId=”} &>> {SpanKind=Server}) || ({ParentSpanId=”})`.
func drilldownUnionInput() *chplan.SetOperation {
	return &chplan.SetOperation{
		Left:          nsStructuralJoin(chplan.StructuralUnionDescendant),
		Right:         nsFilterScan("ParentSpanId", ""),
		Op:            chplan.SetUnion,
		TraceIDColumn: "TraceId",
		SpanIDColumn:  "SpanId",
	}
}

// TestNestedSetAnnotate_TraceLimit_BoundsAnchorScope pins the bounded
// numbering: a non-zero TraceLimit narrows the anchor's trace-id IN scope to
// the SELF-CONTAINED top-N root subquery (`SELECT TraceId FROM otel_traces
// WHERE ParentSpanId=” GROUP BY TraceId ORDER BY min(Timestamp) DESC,
// TraceId ASC LIMIT N`) — exactly the set /api/search's TruncateSummaries
// keeps (newest by start time, ties by TraceId). It is self-contained (no
// `IN <input scope>` conjunct) so the SAME frag can gate the row-source
// leaves (chplan.BoundedTraceScope) without an emit cycle; the
// numbering==gate identity is pinned in
// TestNestedSetAnnotate_TraceLimit_NumberingMatchesLeafGate.
func TestNestedSetAnnotate_TraceLimit_BoundsAnchorScope(t *testing.T) {
	t.Parallel()
	n := nsAnnotateOver(drilldownUnionInput())
	n.TraceLimit = 200
	sql, _, err := chsql.Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// The anchor scope is the self-contained newest-N root selection, hoisted
	// to one single-evaluation binding (#1672) the anchor tests with has().
	// The ordering (DESC, TraceId ASC) and the GROUP BY min(Timestamp) match
	// sortSummariesStartDesc / toTraceSummaries' StartTimeUnixNano.
	wantBinding := "WITH (SELECT groupArray(`TraceId`) FROM " + unwindowedTopN + ") AS _cerberus_trace_scope"
	if got := strings.Count(sql, wantBinding); got != 1 {
		t.Errorf("top-N binding must be defined exactly once, got %d;\nwant substring: %s\ngot:\n%s", got, wantBinding, sql)
	}
	wantBound := "WHERE `ParentSpanId` IN ('', '0000000000000000') AND has(_cerberus_trace_scope, `TraceId`)"
	if !strings.Contains(sql, wantBound) {
		t.Errorf("bounded anchor scope missing;\nwant substring: %s\ngot:\n%s", wantBound, sql)
	}
	// The whole point of the binding: the top-N subquery text appears once in
	// the statement, not once per site that scopes itself by it.
	if got := strings.Count(sql, unwindowedTopN); got != 1 {
		t.Errorf("top-N subquery text must appear exactly once, got %d occurrences:\n%s", got, sql)
	}
	// The bound is a single extra subquery over the root scan — the
	// recursive numbering CTE still renders exactly once.
	if got := strings.Count(sql, "WITH RECURSIVE _cerberus_ns_paths"); got != 1 {
		t.Errorf("numbering CTE must render exactly once, got %d:\n%s", got, sql)
	}
}

// unwindowedTopN is the newest-N root selection a TraceLimit of 200 derives
// when no request window narrows it — the exact text both the numbering walk
// and a leaf BoundedTraceScope gate bind, asserted byte-for-byte below.
const unwindowedTopN = "(SELECT `TraceId` FROM `otel_traces` WHERE `ParentSpanId` IN ('', '0000000000000000') GROUP BY `TraceId` ORDER BY min(`Timestamp`) DESC, `TraceId` LIMIT 200)"

// TestNestedSetAnnotate_TraceLimit_NumberingMatchesLeafGate pins the
// load-bearing identity: the top-N binding the numbering anchor scope emits is
// BYTE-IDENTICAL to the one a leaf-scan BoundedTraceScope gate emits, and each
// statement defines it exactly once. If they ever drift, the numbering would
// number a different trace set than the row source produces, stranding kept
// rows at the 0/0/0 LEFT-JOIN default; if the definition duplicated, the
// #1672 collapse would have silently come undone.
func TestNestedSetAnnotate_TraceLimit_NumberingMatchesLeafGate(t *testing.T) {
	t.Parallel()
	const binding = "WITH (SELECT groupArray(`TraceId`) FROM " + unwindowedTopN + ") AS _cerberus_trace_scope"

	// Numbering side: a bounded NestedSetAnnotate's anchor scope.
	n := nsAnnotateOver(drilldownUnionInput())
	n.TraceLimit = 200
	nsSQL, _, err := chsql.Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit numbering: %v", err)
	}
	if got := strings.Count(nsSQL, binding); got != 1 {
		t.Errorf("numbering side must define the top-N binding exactly once, got %d;\nwant: %s\ngot:\n%s", got, binding, nsSQL)
	}
	if !strings.Contains(nsSQL, "has(_cerberus_trace_scope, `TraceId`)") {
		t.Errorf("numbering anchor scope does not test the binding;\ngot:\n%s", nsSQL)
	}

	// Gate side: a leaf Filter carrying a BoundedTraceScope, emitted directly.
	gated := &chplan.Filter{
		Input: &chplan.Scan{Table: "otel_traces"},
		Predicate: &chplan.BoundedTraceScope{
			SpansTable:         "otel_traces",
			TraceIDColumn:      "TraceId",
			ParentSpanIDColumn: "ParentSpanId",
			TimestampColumn:    "Timestamp",
			TraceLimit:         200,
		},
	}
	gateSQL, _, err := chsql.Emit(context.Background(), gated)
	if err != nil {
		t.Fatalf("Emit gate: %v", err)
	}
	if got := strings.Count(gateSQL, binding); got != 1 {
		t.Errorf("gate side must define the top-N binding exactly once, got %d;\nwant: %s\ngot:\n%s", got, binding, gateSQL)
	}
	if !strings.Contains(gateSQL, "has(_cerberus_trace_scope, `TraceId`)") {
		t.Errorf("leaf gate does not test the binding;\ngot:\n%s", gateSQL)
	}
}

// TestNestedSetAnnotate_TraceLimit_WindowedNumberingMatchesLeafGate extends the
// byte-identity invariant to the WINDOWED top-N (#1109 GAP-3 rank-in-window):
// when WindowStartNano/EndNano are set, BOTH the numbering scope and the leaf
// gate must emit the SAME windowed top-N subquery (`... WHERE ParentSpanId=”
// AND Timestamp >= ... AND Timestamp <= ... GROUP BY ...`). A divergence here
// would rank the numbering and the row source over different windows and strand
// kept rows at 0/0/0.
func TestNestedSetAnnotate_TraceLimit_WindowedNumberingMatchesLeafGate(t *testing.T) {
	t.Parallel()
	const (
		startNano int64 = 1767225600000000000
		endNano   int64 = 1767225602000000000
	)
	const topN = "(SELECT `TraceId` FROM `otel_traces` WHERE `ParentSpanId` IN ('', '0000000000000000') AND `Timestamp` >= fromUnixTimestamp64Nano(1767225600000000000) AND `Timestamp` <= fromUnixTimestamp64Nano(1767225602000000000) GROUP BY `TraceId` ORDER BY min(`Timestamp`) DESC, `TraceId` LIMIT 200)"
	const binding = "WITH (SELECT groupArray(`TraceId`) FROM " + topN + ") AS _cerberus_trace_scope"

	n := nsAnnotateOver(drilldownUnionInput())
	n.TraceLimit = 200
	n.WindowStartNano = startNano
	n.WindowEndNano = endNano
	// Production's chplan.WindowTraceEvaluation stamps a window on EVERY
	// recursive scan in the tree — the outer NestedSetAnnotate's numbering
	// walk AND the structural-union row source's own closure. Mirror that here
	// so the emitted statement is fully partition-bounded: a windowed numbering
	// over a windowless walk or structural closure is a shape the lowering
	// never produces, and the universal emit guard (spansscan) rejects the
	// windowless recursive otel_traces scan it would otherwise emit. The
	// asserted windowed top-N (driven by NestedSetAnnotate.Window*) is
	// independent of the walk's window.
	n.ScanStartNano = startNano
	n.ScanEndNano = endNano
	sj := n.Input.(*chplan.Project).Input.(*chplan.SetOperation).Left.(*chplan.StructuralJoin)
	sj.TimestampColumn = "Timestamp"
	sj.WindowStartNano = startNano
	sj.WindowEndNano = endNano
	nsSQL, _, err := chsql.Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit numbering: %v", err)
	}
	if got := strings.Count(nsSQL, binding); got != 1 {
		t.Errorf("windowed numbering side must define the windowed top-N binding exactly once, got %d;\nwant: %s\ngot:\n%s", got, binding, nsSQL)
	}
	if !strings.Contains(nsSQL, "has(_cerberus_trace_scope, `TraceId`)") {
		t.Errorf("windowed numbering scope does not test the binding;\ngot:\n%s", nsSQL)
	}

	gated := &chplan.Filter{
		Input: &chplan.Scan{Table: "otel_traces"},
		Predicate: &chplan.BoundedTraceScope{
			SpansTable:         "otel_traces",
			TraceIDColumn:      "TraceId",
			ParentSpanIDColumn: "ParentSpanId",
			TimestampColumn:    "Timestamp",
			TraceLimit:         200,
			WindowStartNano:    startNano,
			WindowEndNano:      endNano,
		},
	}
	gateSQL, _, err := chsql.Emit(context.Background(), gated)
	if err != nil {
		t.Fatalf("Emit gate: %v", err)
	}
	if got := strings.Count(gateSQL, binding); got != 1 {
		t.Errorf("windowed gate side must define the windowed top-N binding exactly once, got %d;\nwant: %s\ngot:\n%s", got, binding, gateSQL)
	}
	if !strings.Contains(gateSQL, "has(_cerberus_trace_scope, `TraceId`)") {
		t.Errorf("windowed leaf gate does not test the binding;\ngot:\n%s", gateSQL)
	}
}

// TestNestedSetAnnotate_TraceLimit_ZeroUnbounded pins the no-churn
// invariant: TraceLimit == 0 (every non-search caller — metrics, tests,
// property harness) emits the exact unbounded SQL, with no LIMIT / GROUP BY
// / ORDER BY injected into the anchor scope.
func TestNestedSetAnnotate_TraceLimit_ZeroUnbounded(t *testing.T) {
	t.Parallel()
	n := nsAnnotateOver(drilldownUnionInput()) // TraceLimit defaults to 0
	sql, _, err := chsql.Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// The anchor scope is the bare UNION-ALL superset, no newest-N wrap.
	wantUnbounded := "WHERE `ParentSpanId` IN ('', '0000000000000000') AND `TraceId` GLOBAL IN (((SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`ParentSpanId` = ?))) UNION ALL (SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`SpanKind` = ?)))) UNION ALL (SELECT `TraceId` FROM (SELECT `TraceId`, `SpanId`, `ParentSpanId` FROM `otel_traces` WHERE (`ParentSpanId` = ?)))) UNION ALL"
	if !strings.Contains(sql, wantUnbounded) {
		t.Errorf("unbounded anchor scope changed;\nwant substring: %s\ngot:\n%s", wantUnbounded, sql)
	}
	if strings.Contains(sql, "ORDER BY min(`Timestamp`)") {
		t.Errorf("TraceLimit=0 must not inject the newest-N ordering:\n%s", sql)
	}
}

// TestBoundedTraceScope_ComplementChoosesOverlappingRoots pins the choice a
// scope with a trace window wider than its request window renders: the
// newest TraceLimit roots starting in the request window first, then, while
// places remain, the newest roots starting in the trace window whose traces
// overlap the request window. Each side reads root spans bounded on both
// ends by its own window.
func TestBoundedTraceScope_ComplementChoosesOverlappingRoots(t *testing.T) {
	t.Parallel()
	const (
		windowStart int64 = 1767225600000000000
		windowEnd   int64 = 1767225602000000000
		traceStart  int64 = 1767222000000000000
		traceEnd    int64 = 1767229202000000000
	)
	gated := &chplan.Filter{
		Input: &chplan.Scan{Table: "otel_traces"},
		Predicate: &chplan.BoundedTraceScope{
			SpansTable:         "otel_traces",
			TraceIDColumn:      "TraceId",
			ParentSpanIDColumn: "ParentSpanId",
			TimestampColumn:    "Timestamp",
			DurationColumn:     "Duration",
			TraceLimit:         200,
			WindowStartNano:    windowStart,
			WindowEndNano:      windowEnd,
			TraceStartNano:     traceStart,
			TraceEndNano:       traceEnd,
		},
	}
	sql, args, err := chsql.Emit(context.Background(), gated)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"AS _cerberus_chosen_first",
		"length(_cerberus_chosen_first) < 200",
		"has(_cerberus_trace_scope, `TraceId`)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL missing %q:\n%s", want, sql)
		}
	}
	// Root rows bounded on both ends: the Rank's, and the Complement's,
	// declared once and read by the complement and by its overlap test.
	const roots = "WHERE (`Timestamp` >= fromUnixTimestamp64Nano(?)) AND (`Timestamp` <= fromUnixTimestamp64Nano(?)) AND (`ParentSpanId` IN (?, ?))"
	if got := strings.Count(sql, roots); got != 2 {
		t.Fatalf("%d windowed root-row reads, want 2:\n%s", got, sql)
	}
	if got := strings.Count(sql, "FROM _cerberus_complement"); got != 2 {
		t.Fatalf("%d readings of the declared complement, want 2:\n%s", got, sql)
	}
	wantArgs := []string{
		fmt.Sprint(windowStart), fmt.Sprint(windowEnd), "", "0000000000000000",
		fmt.Sprint(traceStart), fmt.Sprint(traceEnd), "", "0000000000000000",
	}
	if len(args) < len(wantArgs) {
		t.Fatalf("args = %v, want a prefix %v", args, wantArgs)
	}
	for i, want := range wantArgs {
		if got := fmt.Sprint(args[i]); got != want {
			t.Fatalf("args = %v, want the Rank's request window then the Complement's trace window, prefix %v", args, wantArgs)
		}
	}
}
