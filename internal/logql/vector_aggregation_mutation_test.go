package logql

import (
	"testing"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// This file pins the mutation-surviving lines in vector_aggregation.go
// that the `mutation` CI lane (phase4-logql-aggregation) flagged as
// LIVED. Each test below targets one (or more) gremlins mutant(s) and
// is written so the mutated line produces a DIFFERENT lowered plan than
// the original, making the assertion fail under mutation.
//
// The ARITHMETIC_BASE mutant on wrapVectorAggregateForSample's
// grouping-map capacity hint was adjudicated EQUIVALENT here, and that was
// wrong (cerberus issue #2984). The argument ran: the slice is built with
// append from length 0, so its final contents and ordering are identical
// whatever the pre-sized cap, and a cap is not reachable from the returned
// plan. The first half is true and the second is false — the slice becomes
// the map FuncCall the returned [chplan.Project] projects as its Attributes
// column, an exported Args under an exported Projections. Its verdict now
// lives with the kill, in
// [TestWrapVectorAggregateForSample_CapHintMutantKilled], which is where the
// citation went too: a mutant carries one verdict, so leaving the citation
// under a header here would leave it carrying two.

// surfacedIdentityHasKey walks the lowered topk/sort plan
// (TopK|OrderBy → Project(sampleShape) → RangeWindow → Project(identity))
// down to the inner range aggregation's identity projection and reports
// whether the synthesised augmented-identity map carries `target` as a
// surfaced key. A top-level outer-by column (e.g. ServiceName) is
// surfaced into that map ONLY when sortableShapedInner threads it down
// via withOuterGrouping.
//
// The labels are added to the base map by a mapConcat of a mapFilter of the
// synthesized map, or by a mapUpdate of the one with the other, over which the identity can have
// a mapFilter of its own; the even positions of the synthesized map are its keys.
func surfacedIdentityHasKey(t *testing.T, identityExpr chplan.Expr, target string) bool {
	t.Helper()
	unfiltered := func(e chplan.Expr) chplan.Expr {
		if f, ok := e.(*chplan.FuncCall); ok && f.Fn == chplan.FnMapFilter {
			return f.Args[1]
		}
		return e
	}
	added, ok := unfiltered(identityExpr).(*chplan.FuncCall)
	if !ok || added.Fn != chplan.FnMapMerge && added.Fn != chplan.FnMapUpdate || len(added.Args) < 2 {
		t.Fatalf("identity expr = %T (%q), want the labels added to a base map", identityExpr, funcName(identityExpr))
	}
	sm, ok := unfiltered(added.Args[1]).(*chplan.FuncCall)
	if !ok {
		sm, ok = added.Args[0].(*chplan.FuncCall)
	}
	if !ok || sm.Fn != chplan.FnMap {
		t.Fatalf("added labels = %T (%q), want *chplan.FuncCall(map)", added.Args[1], funcName(added.Args[1]))
	}
	for i := 0; i+1 < len(sm.Args); i += 2 {
		if k, ok := sm.Args[i].(*chplan.LitString); ok && k.V == target {
			return true
		}
	}
	return false
}

// lowerTopKIdentityExpr lowers `query` (a topk/bottomk) in instant mode
// and returns the inner range aggregation's identity projection expr as
// lowered — including the [canonicalIdentityExpr] key-order wrap, which
// callers peel with [requireCanonicalIdentity].
func lowerTopKIdentityExpr(t *testing.T, query string, s schema.Logs) chplan.Expr {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower(%q): %v", query, err)
	}
	topk, ok := plan.(*chplan.TopK)
	if !ok {
		t.Fatalf("lower(%q) -> %T, want *chplan.TopK", query, plan)
	}
	sampleProj, ok := topk.Input.(*chplan.Project)
	if !ok {
		t.Fatalf("TopK.Input = %T, want *chplan.Project (sample-shape wrap)", topk.Input)
	}
	rw, ok := sampleProj.Input.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("sample Project.Input = %T, want *chplan.RangeWindow", sampleProj.Input)
	}
	idProj, ok := rw.Input.(*chplan.Project)
	if !ok {
		t.Fatalf("RangeWindow.Input = %T, want *chplan.Project (identity wrap)", rw.Input)
	}
	if len(idProj.Projections) == 0 {
		t.Fatalf("identity Project has no projections")
	}
	return idProj.Projections[0].Expr
}

// TestSortableShapedInnerThreadsOuterByColumn: `topk(K, rate(...)) by
// (ServiceName)` threads its label, a top-level OTel-CH column, into the inner
// range aggregation's identity map, by
// lower.go:withOuterGrouping:`e.Grouping != nil && !e.Grouping.Without`.
func TestSortableShapedInnerThreadsOuterByColumn(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	const query = `topk(2, rate({app="api"}[5m])) by (ServiceName)`

	identity := requireCanonicalIdentity(t, lowerTopKIdentityExpr(t, query, s))
	if !surfacedIdentityHasKey(t, identity, s.ServiceNameColumn) {
		t.Fatalf("topk by (ServiceName): inner identity map is missing the surfaced %q key", s.ServiceNameColumn)
	}
}

// TestSortableShapedInnerSkipsThreadingForWithout: the labels of a `without` are
// none that `topk(K, rate(...)) without (ServiceName)` reads, so
// lower.go:withOuterGrouping:`e.Grouping != nil && !e.Grouping.Without`
// threads none.
func TestSortableShapedInnerSkipsThreadingForWithout(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	const query = `topk(2, rate({app="api"}[5m])) without (ServiceName)`

	identity := requireCanonicalIdentity(t, lowerTopKIdentityExpr(t, query, s))
	if surfacedIdentityHasKey(t, identity, s.ServiceNameColumn) {
		t.Fatalf("topk without (ServiceName): inner identity map unexpectedly surfaced the %q key — the without-clause must NOT thread outer-by labels", s.ServiceNameColumn)
	}
}

// TestTopKPartitionNilForUngrouped kills the INVERT_LOGICAL mutant on the
// early-return guard
// vector_aggregation.go:`g == nil || (!g.Without && len(g.Groups) == 0)`
// in topKPartition. The LogQL parser materialises a non-nil empty
// Grouping for an ungrouped `topk(K, v)` (mustNewVectorAggregationExpr
// defaults gr = &Grouping{}), so for `topk(2, rate(...))`:
//
//	g != nil, g.Without == false, len(g.Groups) == 0
//
// ORIGINAL `||`: `false || (true && true)` = true ⇒ returns nil (one
// global K-window, matching reference Loki's single empty grouping key).
//
// MUTANT `&&`: `false && (…)` = false ⇒ falls through to the by-branch,
// building an empty-but-non-nil partition slice. The assertion that the
// result is nil then fails.
func TestTopKPartitionNilForUngrouped(t *testing.T) {
	t.Parallel()

	const query = `topk(2, rate({app="api"}[5m]))`
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}
	vae, ok := expr.(*syntax.VectorAggregationExpr)
	if !ok {
		t.Fatalf("ParseExpr(%q) -> %T, want *syntax.VectorAggregationExpr", query, expr)
	}

	got := topKPartition(vae)
	if got != nil {
		t.Fatalf("topKPartition(ungrouped topk) = %#v (len %d), want nil — the no-meaningful-grouping guard was inverted, building a spurious partition slice", got, len(got))
	}
}

// innermostRangeWindowIdentity descends a lowered plan to the DEEPEST
// [chplan.RangeWindow] and returns its identity projection expr. A nested
// vector aggregation (`sum by (X) (sum(rate(...)))`) lowers to
// Project → Aggregate → …outer shape… → RangeWindow → Project(identity),
// and it is that innermost identity projection that records whether the
// enclosing by-clause labels reached the range aggregation.
func innermostRangeWindowIdentity(t *testing.T, plan chplan.Node) chplan.Expr {
	t.Helper()
	var found *chplan.RangeWindow
	var walk func(chplan.Node)
	walk = func(n chplan.Node) {
		switch v := n.(type) {
		case nil:
			return
		case *chplan.RangeWindow:
			found = v
			walk(v.Input)
		case *chplan.Project:
			walk(v.Input)
		case *chplan.Aggregate:
			walk(v.Input)
		case *chplan.TopK:
			walk(v.Input)
		case *chplan.Filter:
			walk(v.Input)
		}
	}
	walk(plan)
	if found == nil {
		t.Fatalf("lowered plan has no *chplan.RangeWindow: %T", plan)
	}
	idProj, ok := found.Input.(*chplan.Project)
	if !ok {
		t.Fatalf("RangeWindow.Input = %T, want *chplan.Project (identity wrap)", found.Input)
	}
	if len(idProj.Projections) == 0 {
		t.Fatalf("identity Project has no projections")
	}
	return idProj.Projections[0].Expr
}

// lowerNestedIdentity parses and lowers `query` in instant mode and
// returns the innermost range aggregation's identity projection expr,
// with the [canonicalIdentityExpr] key-order wrap already peeled.
func lowerNestedIdentity(t *testing.T, query string, s schema.Logs) chplan.Expr {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}
	plan, err := lower(expr, s, lowerCtx{})
	if err != nil {
		t.Fatalf("lower(%q): %v", query, err)
	}
	return requireCanonicalIdentity(t, innermostRangeWindowIdentity(t, plan))
}

// TestUngroupedInnerAggregationDropsOuterByLabels: an aggregation without a
// grouping leaves no label, so what is around it reads none of the series of its
// operand, and their identity holds none for it.
func TestUngroupedInnerAggregationDropsOuterByLabels(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	const query = `sum by (ServiceName) (sum(rate({app="api"}[5m])))`

	if surfacedIdentityHasKey(t, lowerNestedIdentity(t, query, s), s.ServiceNameColumn) {
		t.Fatalf("%s: the innermost identity holds %q, which no aggregation reads there", query, s.ServiceNameColumn)
	}
}

// TestInnerAggregationKeepsOuterByLabels: a `topk` answers series of its operand
// and a `without` leaves labels of them, so the operand's identity holds the
// labels that what is around it reads.
func TestInnerAggregationKeepsOuterByLabels(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	for _, query := range []string{
		`sum by (ServiceName) (topk(2, rate({app="api"}[5m])))`,
		`sum by (ServiceName) (max without (env) (rate({app="api"}[5m])))`,
	} {
		if !surfacedIdentityHasKey(t, lowerNestedIdentity(t, query, s), s.ServiceNameColumn) {
			t.Errorf("%s: the innermost identity has no %q", query, s.ServiceNameColumn)
		}
	}
}
