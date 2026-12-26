package logql

import (
	"context"
	"regexp"
	"strings"
	"testing"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/qlcommon"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// findCoalescingLookup reports whether the structured-over-stream
// coalescing resolution for `key` is present in `root`: an `if(...)`
// FuncCall somewhere in the tree whose subtree carries a
// `LogAttributes[<key>]` MapAccess (accepting the dotted OTel candidate
// for underscore-bearing keys, e.g. `query.kind` for `query_kind`).
func findCoalescingLookup(root chplan.Expr, key string) bool {
	want := map[string]bool{key: true}
	for _, c := range otelCandidatesForTest(key) {
		want[c] = true
	}
	sawIf := false
	sawLALookup := false
	walkExprTree(root, func(e chplan.Expr) {
		if fc, ok := e.(*chplan.FuncCall); ok && fc.Fn == chplan.FnIf {
			sawIf = true
		}
		ma, ok := e.(*chplan.MapAccess)
		if !ok {
			return
		}
		col, ok := ma.Map.(*chplan.ColumnRef)
		if !ok || col.Name != "LogAttributes" {
			return
		}
		kl, ok := ma.Key.(*chplan.LitString)
		if !ok || !want[kl.V] {
			return
		}
		sawLALookup = true
	})
	return sawIf && sawLALookup
}

// otelCandidatesForTest returns the dotted OTel candidate(s) for an
// underscore-bearing key so the coalescing matcher accepts either the
// underscored or dotted form (e.g. `query.kind` for `query_kind`).
func otelCandidatesForTest(key string) []string {
	switch key {
	case "query_kind":
		return []string{"query.kind"}
	default:
		return nil
	}
}

// TestStructuredOrStreamLookup_BarePrecedence pins the coalescing shape
// for a non-dotted key against the bare ResourceAttributes column:
// structured metadata (LogAttributes) preferred, stream label
// (ResourceAttributes) as fallback.
func TestStructuredOrStreamLookup_BarePrecedence(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()

	got := structuredOrStreamLookup(s, "env")
	fc, ok := got.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnIf || len(fc.Args) != 3 {
		t.Fatalf("want if(...) coalescing call, got %#v", got)
	}
	// guard: mapContains(LogAttributes, "env")
	guard, ok := fc.Args[0].(*chplan.FuncCall)
	if !ok || guard.Fn != chplan.FnMapContainsKey {
		t.Fatalf("want mapContains guard, got %#v", fc.Args[0])
	}
	// then: LogAttributes["env"]
	then, ok := fc.Args[1].(*chplan.MapAccess)
	if !ok {
		t.Fatalf("then-branch is %T, want MapAccess", fc.Args[1])
	}
	if col, _ := then.Map.(*chplan.ColumnRef); col == nil || col.Name != s.AttributesColumn {
		t.Errorf("then-branch reads %v, want %s", then.Map, s.AttributesColumn)
	}
	// else: ResourceAttributes["env"]
	els, ok := fc.Args[2].(*chplan.MapAccess)
	if !ok {
		t.Fatalf("else-branch is %T, want MapAccess", fc.Args[2])
	}
	if col, _ := els.Map.(*chplan.ColumnRef); col == nil || col.Name != s.ResourceAttributesColumn {
		t.Errorf("else-branch reads %v, want %s", els.Map, s.ResourceAttributesColumn)
	}
}

// TestStructuredOrStreamLookup_NoStructuredColumn verifies a custom
// schema with no structured-metadata column falls back to the plain
// stream-label lookup (regression-safe, no spurious LogAttributes ref).
func TestStructuredOrStreamLookup_NoStructuredColumn(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	s.AttributesColumn = ""

	got := structuredOrStreamLookup(s, "env")
	ma, ok := got.(*chplan.MapAccess)
	if !ok {
		t.Fatalf("want bare MapAccess (no coalesce), got %T", got)
	}
	if col, _ := ma.Map.(*chplan.ColumnRef); col == nil || col.Name != s.ResourceAttributesColumn {
		t.Errorf("reads %v, want %s", ma.Map, s.ResourceAttributesColumn)
	}
}

// TestLabelValue_ParserMerged verifies the
// parser-merged branch keeps the parsed/stream map as the dominant
// source (parsed > structured > stream) and only falls back to
// structured metadata when the live map lacks the key.
func TestLabelValue_ParserMerged(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	// A mapConcat carrier stands in for a `| logfmt` merged labels map.
	merged := &chplan.FuncCall{
		Fn: chplan.FnMapMerge,
		Args: []chplan.Expr{
			&chplan.ColumnRef{Name: s.ResourceAttributesColumn},
			&chplan.ColumnRef{Name: "extracted"},
		},
	}
	got := rowWithLabels(s, merged).labelValue("status")
	fc, ok := got.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnIf || len(fc.Args) != 3 {
		t.Fatalf("want if(...) coalescing call, got %#v", got)
	}
	// guard must be mapContains on the LIVE merged map (parsed+stream).
	guard, ok := fc.Args[0].(*chplan.FuncCall)
	if !ok || guard.Fn != chplan.FnMapContainsKey {
		t.Fatalf("want mapContains guard, got %#v", fc.Args[0])
	}
	if !guard.Args[0].Equal(merged) {
		t.Errorf("guard map is %v, want the live merged map", guard.Args[0])
	}
	// else-branch falls back to LogAttributes["status"].
	els, ok := fc.Args[2].(*chplan.MapAccess)
	if !ok {
		t.Fatalf("else-branch is %T, want MapAccess", fc.Args[2])
	}
	if col, _ := els.Map.(*chplan.ColumnRef); col == nil || col.Name != s.AttributesColumn {
		t.Errorf("else-branch reads %v, want %s (structured metadata)", els.Map, s.AttributesColumn)
	}
}

// TestStructuredMetadata_PipelineFilterResolvesLogAttributes checks the
// end-to-end lowering: a bare `| query_kind="Select"` filter resolves
// `query_kind` via the coalescing LogAttributes-preferred lookup.
func TestStructuredMetadata_PipelineFilterResolvesLogAttributes(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	expr, err := syntax.ParseExpr(`{service_name="clickhouse"} | query_kind="Select"`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	filt := selectionFilter(plan)
	if filt == nil {
		t.Fatalf("no Filter under the Project layers of %T", plan)
	}
	if !findCoalescingLookup(filt.Predicate, "query_kind") {
		t.Errorf("expected a LogAttributes-preferred coalescing lookup for query_kind; got %v", filt.Predicate)
	}
}

// TestStructuredMetadata_SelectorUnchanged is the parity guard: a stream
// SELECTOR `{tier="gold"}` must resolve against ResourceAttributes ONLY
// (the index) — never the LogAttributes structured-metadata map.
func TestStructuredMetadata_SelectorUnchanged(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	expr, err := syntax.ParseExpr(`{tier="gold"}`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	// No LogAttributes reference may appear anywhere in the predicate
	// that selects the rows — the selector matches the stream index only.
	// (The output projection reads LogAttributes for the returned lines'
	// structured metadata, which selects nothing.)
	filt := selectionFilter(plan)
	if filt == nil {
		t.Fatalf("no Filter under the Project layers of %T", plan)
	}
	sawLogAttrs := false
	walkChplanExpr(filt, func(e chplan.Expr) {
		if col, ok := e.(*chplan.ColumnRef); ok && col.Name == s.AttributesColumn {
			sawLogAttrs = true
		}
	})
	if sawLogAttrs {
		t.Errorf("stream selector lowered with a LogAttributes reference; selectors must be index-only")
	}
}

// TestStructuredMetadata_GroupByInflatesIdentity verifies an outer
// `sum by (query_kind)` inflates the structured-metadata key into the
// inner range-aggregation identity map (so the post-RangeWindow outer
// aggregate can read it back) with the coalescing precedence.
func TestStructuredMetadata_GroupByInflatesIdentity(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	expr, err := syntax.ParseExpr(`sum by (query_kind) (count_over_time({service_name="clickhouse"}[5m]))`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	// Emit SQL and assert the inner range-aggregation identity map
	// inflates `query_kind` via the coalescing lookup. The emitted SQL
	// is the unambiguous source of truth for the whole plan (the test
	// node-walk helpers don't descend through RangeWindow/Aggregate).
	// chsql.Emit parameterises string literals as `?`, so assert on the
	// structural coalescing shape: an `if(mapContains(\`LogAttributes\`,
	// ?), ...)` reading the structured-metadata column.
	sqlStr, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sqlStr, "if(mapContains(`LogAttributes`,") {
		t.Errorf("emitted SQL has no LogAttributes coalescing inflation for the group key:\n%s", sqlStr)
	}
	if !strings.Contains(sqlStr, "`LogAttributes`[?]") {
		t.Errorf("emitted SQL never reads a LogAttributes value:\n%s", sqlStr)
	}
}

// unwrapSourceDefinition matches the coalescing lookup that defines the
// unwrap source column: `if(mapContains(m, ?), m[?], fallback[?])`.
var unwrapSourceDefinition = regexp.MustCompile(
	"if\\(mapContains\\(`[A-Za-z_0-9]+`, \\?\\), `[A-Za-z_0-9]+`\\[\\?\\], `[A-Za-z_0-9]+`\\[\\?\\]\\) AS `" + unwrapSourceAlias + "`",
)

// TestStructuredMetadata_UnwrapResolvesLogAttributes is the regression
// guard for issue #1887: `| unwrap <structured-metadata field>` used to
// resolve its value against the bare labels map, which for a
// LogAttributes-only key reads "" on every row. The unwrap row semantics
// then drop every such sample ("an EMPTY unwrap source drops the sample
// before any conversion runs"), so the whole matrix came back empty even
// though the same field filtered and grouped correctly.
//
// The value expression must therefore go through the SAME coalescing
// lookup the filter/grouping sites use. The row stage defines that
// lookup once as the unwrap source column and the conversion reads the
// column: the signature is an `if(mapContains(...), ..., \`LogAttributes\`[?])`
// definition of [unwrapSourceAlias] and a `toFloat64OrZero` over it.
// Before the fix the emitted value expression was
// `toFloat64OrZero(\`ResourceAttributes\`[?])`.
func TestStructuredMetadata_UnwrapResolvesLogAttributes(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()

	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			// No parser stage: labelsExpr is the bare ResourceAttributes
			// column, so the lookup must take the full
			// structured-over-stream coalesce.
			name:  "bare",
			query: `avg_over_time({service_name="clickhouse"} | unwrap latency [1m])`,
		},
		{
			// A parser stage defines the merged labels as a column; the
			// unwrap source reads that column and must still fall back to
			// structured metadata for a key the parser did not extract.
			name:  "parser_merged",
			query: `avg_over_time({service_name="clickhouse"} | logfmt | unwrap latency [1m])`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := syntax.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr: %v", err)
			}
			plan, err := lower(expr, s, lowerCtx{})
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			sqlStr, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			sourceRef := "`" + unwrapSourceAlias + "`"
			if !strings.Contains(sqlStr, "toFloat64OrZero("+sourceRef+")") {
				t.Errorf("unwrap value expression does not convert the %s column:\n%s", unwrapSourceAlias, sqlStr)
			}
			def := unwrapSourceDefinition.FindString(sqlStr)
			if def == "" || !strings.Contains(def, "`LogAttributes`[?]") {
				t.Errorf("unwrap source %q does not coalesce through structured metadata; "+
					"a LogAttributes-only unwrap target would read \"\" and drop every sample:\n%s", def, sqlStr)
			}
		})
	}
}

// TestStructuredMetadata_UnwrapDurationRowSemanticsCoalesce covers the
// second half of issue #1887: the row-semantics guard that drops empty
// unwrap sources (and the duration-conversion error stamp) reads the
// unwrap source through its own lookup. It must coalesce too, or a
// duration conversion over structured metadata drops every row at the
// filter before the value expression is ever evaluated.
func TestStructuredMetadata_UnwrapDurationRowSemanticsCoalesce(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()

	expr, err := syntax.ParseExpr(`avg_over_time({service_name="clickhouse"} | unwrap duration(latency) [1m])`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	sqlStr, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// The drop-empty guard compares the unwrap source against ''. With the
	// coalescing lookup that comparison reads the `if(mapContains(...))`
	// shape; before the fix it compared `ResourceAttributes`[?] directly,
	// which is always '' for a structured-metadata-only key.
	if !strings.Contains(sqlStr, "if(mapContains(`LogAttributes`,") {
		t.Errorf("unwrap row-semantics guard does not coalesce through structured metadata:\n%s", sqlStr)
	}
	if strings.Contains(sqlStr, "(`ResourceAttributes`[?] != ?)") {
		t.Errorf("unwrap drop-empty guard still reads the stream-label map directly:\n%s", sqlStr)
	}
}

// TestStructuredOuterByKeys_FiltersTopLevelAndDetectedLevel pins the
// outer-by key classifier: top-level columns and the detected_level
// family are excluded (handled elsewhere); structured/stream keys pass
// through, deduplicated and order-preserved.
func TestStructuredOuterByKeys_FiltersTopLevelAndDetectedLevel(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	in := []string{"query_kind", "ServiceName", "level", "detected_level", "query_kind", "region"}
	got := structuredOuterByKeys(in, s)
	want := []string{"query_kind", "region"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// After a stage the labels map answers a label under its own name first,
// which is where a stage writes one; a stream label ResourceAttributes
// stores in another spelling follows, read from ResourceAttributes; and the
// structured metadata answers a label neither holds.
func TestLabelValue_AfterAStageReadsEverySpelling(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	stage := &chplan.ColumnRef{Name: pipelineLabelsAlias(0)}
	resource := &chplan.ColumnRef{Name: s.ResourceAttributesColumn}

	own, ok := rowWithLabels(s, stage).labelValue("query_type").(*chplan.FuncCall)
	if !ok || own.Fn != chplan.FnIf || len(own.Args) != 3 {
		t.Fatalf("want if(mapContains(labels, key), labels[key], <rest>), got %#v", own)
	}
	if want := (&chplan.MapAccess{Map: stage, Key: &chplan.LitString{V: "query_type"}}); !own.Args[1].Equal(want) {
		t.Errorf("the lookup reads %v first, want %v", own.Args[1], want)
	}
	stored, ok := own.Args[2].(*chplan.FuncCall)
	if !ok || stored.Fn != chplan.FnIf || len(stored.Args) != 3 {
		t.Fatalf("want if(<stored in another spelling>, <value>, <structured>), got %#v", own.Args[2])
	}
	spellings := []string{"query.type", "query/type"}
	if want := mapHasAny(resource, spellings); !stored.Args[0].Equal(want) {
		t.Errorf("the stream label is present when %v, want %v", stored.Args[0], want)
	}
	if want := qlcommon.OTelDottedFallbackChain(resource, spellings); !stored.Args[1].Equal(want) {
		t.Errorf("the stream label is %v, want %v", stored.Args[1], want)
	}
	if !stored.Args[2].Equal(attributeLookupColumn(s.AttributesColumn, "query_type")) {
		t.Errorf("structured arm is %v, want the LogAttributes lookup over every spelling", stored.Args[2])
	}
}

// Without a structured-metadata column a label no other spelling exists of
// is the labels map's own key and nothing else.
func TestLabelValue_AfterAStageWithoutStructuredColumn(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	s.AttributesColumn = ""
	stage := &chplan.ColumnRef{Name: pipelineLabelsAlias(1)}

	got := rowWithLabels(s, stage).labelValue("status")
	if want := (&chplan.MapAccess{Map: stage, Key: &chplan.LitString{V: "status"}}); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The schema's ResourceAttributes column keeps the chain over the key's
// OTel spellings: its keys follow the OTel semantic conventions.
func TestAttributeLookupColumn_ResourceAttributesKeepsSpellings(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	got := attributeLookupColumn(s.ResourceAttributesColumn, "query_type")
	fc, ok := got.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnIf {
		t.Fatalf("want the if(mapContains(...)) spelling chain, got %#v", got)
	}
	sawDotted := false
	walkExprTree(got, func(e chplan.Expr) {
		if ma, ok := e.(*chplan.MapAccess); ok {
			if k, ok := ma.Key.(*chplan.LitString); ok && k.V == "query.type" {
				sawDotted = true
			}
		}
	})
	if !sawDotted {
		t.Errorf("chain %v does not read the dotted spelling query.type", got)
	}
}
