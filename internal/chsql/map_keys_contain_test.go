package chsql_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestMapKeysContain_Renders pins how chplan.FnMapKeysContain renders: over
// a bare Map-strategy column, the presence of the key in the column's keys
// subcolumn; over a JSON-strategy column, the JSON existence check
// FnMapContainsKey renders; over anything else, mapContains.
func TestMapKeysContain_Renders(t *testing.T) {
	t.Parallel()
	call := func(m chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnMapKeysContain, Args: []chplan.Expr{m, &chplan.LitString{V: "tenant"}}}
	}
	column := &chplan.ColumnRef{Name: "LogAttributes"}
	for _, tc := range []struct {
		name       string
		strategies chsql.AttrStrategies
		expr       chplan.Expr
		want       string
	}{
		{"map column", nil, call(column), "has(`LogAttributes`.`keys`, ?)"},
		{"json column", chsql.AttrStrategies{"LogAttributes": chsql.AttrStrategyJSON}, call(column), "has(JSONAllPaths(`LogAttributes`), ?)"},
		{"qualified column", nil, call(&chplan.ColumnRef{Name: "LogAttributes", Qualifier: "l"}), "mapContains(`l`.`LogAttributes`, ?)"},
		{"computed map", nil, call(&chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{&chplan.LitString{V: "a"}, &chplan.LitString{V: "b"}}}), "mapContains(map(?, ?), ?)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if sql, _ := renderExpr(t, tc.strategies, tc.expr); sql != tc.want {
				t.Errorf("SQL = %q, want %q", sql, tc.want)
			}
		})
	}
}
