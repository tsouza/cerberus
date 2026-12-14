package promql_test

import (
	"context"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// parseExprExp parses a PromQL expression with experimental functions
// enabled (sort_by_label / sort_by_label_desc are experimental in the
// reference parser).
func parseExprExp(t *testing.T, q string) parser.Expr {
	t.Helper()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	expr, err := p.ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	return expr
}

// TestLowerSortByLabel_OrderKeys pins the lowering shape: sort_by_label
// lowers to a chplan.OrderBy whose keys are the named label-value
// expressions (MapAccess on the Attributes column) in arg order, all
// ASC; sort_by_label_desc is identical but DESC. Later labels become
// additional tie-breaker keys, and a last key in the same direction orders
// series equal on every named label by their whole label set. This is the
// pure-Go pin that runs in the
// default `check` lane (no chDB); the order-correctness against
// reference Prometheus is pinned by the chdb-tagged parity test.
func TestLowerSortByLabel_OrderKeys(t *testing.T) {
	s := schema.DefaultOTelMetrics()

	cases := []struct {
		name     string
		query    string
		wantDesc bool
		wantKeys []string // label names, in ORDER BY slot order
	}{
		{"asc_single", `sort_by_label(http_requests, "handler")`, false, []string{"handler"}},
		{"desc_single", `sort_by_label_desc(http_requests, "handler")`, true, []string{"handler"}},
		{"asc_variadic", `sort_by_label(http_requests, "handler", "method", "code")`, false, []string{"handler", "method", "code"}},
		{"desc_variadic", `sort_by_label_desc(http_requests, "handler", "method")`, true, []string{"handler", "method"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr := parseExprExp(t, tc.query)
			plan, err := promql.Lower(context.Background(), expr, s)
			if err != nil {
				t.Fatalf("Lower(%q): %v", tc.query, err)
			}
			ob, ok := plan.(*chplan.OrderBy)
			if !ok {
				t.Fatalf("Lower(%q): top node = %T, want *chplan.OrderBy", tc.query, plan)
			}
			if len(ob.Keys) != len(tc.wantKeys)+1 {
				t.Fatalf("Lower(%q): got %d order keys, want %d label keys and the label-set key", tc.query, len(ob.Keys), len(tc.wantKeys))
			}
			assertLabelSetKey(t, ob.Keys[len(ob.Keys)-1], tc.wantDesc)
			for i, wantLabel := range tc.wantKeys {
				k := ob.Keys[i]
				if k.Desc != tc.wantDesc {
					t.Errorf("key[%d]: Desc=%v, want %v", i, k.Desc, tc.wantDesc)
				}
				// The sort key is the natural-sort wrapper over the
				// label-value expression (see naturalSortKeyExpr). Unwrap
				// to the underlying label-value expr before asserting it
				// resolves to the right Attributes lookup.
				inner := unwrapNaturalSortKey(t, k.Expr)
				ma, ok := inner.(*chplan.MapAccess)
				if !ok {
					t.Fatalf("key[%d]: inner Expr=%T, want *chplan.MapAccess", i, inner)
				}
				keyLit, ok := ma.Key.(*chplan.LitString)
				if !ok {
					t.Fatalf("key[%d]: MapAccess.Key=%T, want *chplan.LitString", i, ma.Key)
				}
				if keyLit.V != wantLabel {
					t.Errorf("key[%d]: label=%q, want %q", i, keyLit.V, wantLabel)
				}
				col, ok := ma.Map.(*chplan.ColumnRef)
				if !ok || col.Name != s.AttributesColumn {
					t.Errorf("key[%d]: MapAccess.Map=%v, want ColumnRef(%q)", i, ma.Map, s.AttributesColumn)
				}
			}
		})
	}
}

// TestLowerSortByLabel_MetricNameKey pins that a `__name__` sort label
// resolves to the dedicated MetricName column (a bare ColumnRef), not a
// MapAccess on Attributes — matching reference Prometheus, which sorts
// on the series' metric name.
func TestLowerSortByLabel_MetricNameKey(t *testing.T) {
	s := schema.DefaultOTelMetrics()
	expr := parseExprExp(t, `sort_by_label(http_requests, "__name__")`)
	plan, err := promql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	ob, ok := plan.(*chplan.OrderBy)
	if !ok || len(ob.Keys) != 2 {
		t.Fatalf("plan = %T with keys; want OrderBy with the label key and the label-set key", plan)
	}
	inner := unwrapNaturalSortKey(t, ob.Keys[0].Expr)
	col, ok := inner.(*chplan.ColumnRef)
	if !ok || col.Name != s.MetricNameColumn {
		t.Errorf("inner key expr = %v, want ColumnRef(%q)", inner, s.MetricNameColumn)
	}
}

// unwrapNaturalSortKey peels the natural-sort key wrapper
// (`arrayStringConcat(arrayMap(c -> …, extractAll(<value>, …)))` — see
// naturalSortKeyExpr) and returns the underlying label-value expression
// — the first argument of the inner `extractAll`. It fails the test if
// the wrapper shape doesn't match, so a regression that drops the
// natural-sort wrapper (reverting to a plain lexicographic ORDER BY) is
// caught here, not just by the chDB parity fixture.
func unwrapNaturalSortKey(t *testing.T, e chplan.Expr) chplan.Expr {
	t.Helper()
	concat, ok := e.(*chplan.FuncCall)
	if !ok || concat.Fn != chplan.FnArrayStringConcat || len(concat.Args) != 1 {
		t.Fatalf("key expr = %T (%v), want arrayStringConcat(...)", e, e)
	}
	mapFn, ok := concat.Args[0].(*chplan.FuncCall)
	if !ok || mapFn.Fn != chplan.FnArrayMap || len(mapFn.Args) != 2 {
		t.Fatalf("arrayStringConcat arg = %T, want arrayMap(lambda, extractAll(...))", concat.Args[0])
	}
	extract, ok := mapFn.Args[1].(*chplan.FuncCall)
	if !ok || extract.Fn != chplan.FnRegexExtractAll || len(extract.Args) != 2 {
		t.Fatalf("arrayMap arg[1] = %T, want extractAll(<value>, pattern)", mapFn.Args[1])
	}
	return extract.Args[0]
}

// TestLowerSortByLabel_NoLabel pins the single-argument acceptance
// relaxed for #1783. Reference Prometheus type-checks sort_by_label's
// label list as variadic-from-zero and answers `sort_by_label(v)` through
// funcSortByLabel's comparator, which with no label names falls through to
// its final labels.Compare: the vector ordered by label set, descending for
// sort_by_label_desc. Cerberus lowers it to an OrderBy on the label-set key
// alone.
func TestLowerSortByLabel_NoLabel(t *testing.T) {
	s := schema.DefaultOTelMetrics()

	for _, c := range []struct {
		query string
		desc  bool
	}{
		{`sort_by_label(http_requests)`, false},
		{`sort_by_label_desc(http_requests)`, true},
	} {
		expr := parseExprExp(t, c.query)
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower(%q): %v", c.query, err)
		}
		ob, ok := plan.(*chplan.OrderBy)
		if !ok || len(ob.Keys) != 1 {
			t.Fatalf("Lower(%q) = %T, want an OrderBy on the label-set key alone", c.query, plan)
		}
		assertLabelSetKey(t, ob.Keys[0], c.desc)
	}
}

// assertLabelSetKey fails unless key is the whole-label-set key in the
// direction desc names: the served (name, value) pair array, bound once
// and read through arrayElement, never a natural-sort key over one label.
func assertLabelSetKey(t *testing.T, key chplan.OrderKey, desc bool) {
	t.Helper()
	if key.Desc != desc {
		t.Errorf("label-set key: Desc=%v, want %v", key.Desc, desc)
	}
	call, ok := key.Expr.(*chplan.FuncCall)
	if !ok || call.Fn != chplan.FnArrayElement {
		t.Fatalf("label-set key = %T (%v), want the arrayElement-bound served label pairs", key.Expr, key.Expr)
	}
}

// Every remaining rejection site in sort.go is parser-unreachable (both
// are classed `internal` in the rejection-parity catalogue: the PromQL
// parser enforces sort()'s arity and sort_by_label's one mandatory
// instant-vector argument), so there is no argument-shape rejection left
// for a lowering test to exercise. Acceptance is pinned above.
