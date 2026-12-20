package chsql_test

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// keyFold is `arrayMap(k -> if(mapContains(m, k), m[k], 'nil'), keys)`
// over the column m.
func keyFold(keys ...chplan.Expr) chplan.Expr {
	m, k := &chplan.ColumnRef{Name: "SpanAttributes"}, &chplan.BareIdent{Name: "k"}
	return &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{"k"}, Body: &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{m, k}},
			&chplan.MapAccess{Map: m, Key: k},
			&chplan.LitString{V: "nil"},
		}}},
		&chplan.FuncCall{Fn: chplan.FnArray, Args: keys},
	}}
}

// TestJSONKeyUnroll pins when a key-folded arrayMap renders one element per
// key: over a JSON-strategy column, whose path reads need literal keys, and
// only over literal keys.
func TestJSONKeyUnroll(t *testing.T) {
	t.Parallel()
	json := chsql.AttrStrategies{"SpanAttributes": chsql.AttrStrategyJSON}
	lits := []chplan.Expr{&chplan.LitString{V: "http.method"}, &chplan.LitString{V: "http.route"}}

	t.Run("a Map column keeps the fold", func(t *testing.T) {
		t.Parallel()
		sql, _ := renderExpr(t, nil, keyFold(lits...))
		if !strings.HasPrefix(sql, "arrayMap(k -> ") {
			t.Errorf("rendered %q, want the arrayMap", sql)
		}
	})
	t.Run("a JSON column reads each literal key", func(t *testing.T) {
		t.Parallel()
		sql, args := renderExpr(t, json, keyFold(lits...))
		if !strings.HasPrefix(sql, "array(") || strings.Contains(sql, "arrayMap") || strings.Count(sql, "JSONAllPaths") != len(lits) {
			t.Errorf("rendered %q, want one JSON path read per key", sql)
		}
		if strings.Contains(sql, "`SpanAttributes`[") {
			t.Errorf("rendered %q: a JSON column read by subscript", sql)
		}
		if len(args) == 0 {
			t.Errorf("rendered %q with no bound keys", sql)
		}
	})
	t.Run("non-literal keys are not unrolled", func(t *testing.T) {
		t.Parallel()
		sql, _ := renderExpr(t, json, keyFold(&chplan.ColumnRef{Name: "other"}))
		if !strings.HasPrefix(sql, "arrayMap(k -> ") {
			t.Errorf("rendered %q, want the arrayMap left as written", sql)
		}
	})
}
