package chsql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestCompactFormNamesLambdas checks which lambdas the compact form declares
// on the statement: one that reads its parameter and columns, and not one that
// holds a subquery, which may read a CTE of the scope it is written in.
func TestCompactFormNamesLambdas(t *testing.T) {
	t.Parallel()
	const param = "sample"
	add := func(l, r chplan.Expr) chplan.Expr { return &chplan.Binary{Op: chplan.OpAdd, Left: l, Right: r} }
	bare, value := &chplan.BareIdent{Name: param}, &chplan.ColumnRef{Name: "Value"}
	newest := &chplan.ScalarSubquery{Input: &chplan.Project{
		Input:       &chplan.Scan{Table: "otel_metrics_gauge"},
		Projections: []chplan.Projection{{Expr: &chplan.FuncCall{Fn: chplan.FnMax, Args: []chplan.Expr{value}}, Alias: "Value"}},
	}}
	for name, c := range map[string]struct {
		body  chplan.Expr
		named bool
	}{
		"columns":  {add(add(bare, value), value), true},
		"subquery": {add(add(bare, value), newest), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sql, _, err := chsql.EmitCompact(context.Background(), &chplan.Project{
				Input: &chplan.Scan{Table: "otel_metrics_sum"},
				Projections: []chplan.Projection{{Alias: "Value", Expr: &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
					&chplan.Lambda{Params: []string{param}, Body: c.body},
					&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{value}},
				}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if named := strings.Contains(sql, "arrayMap(_fn_1"); named != c.named {
				t.Errorf("the lambda is named: %v, want %v; SQL:\n%s", named, c.named, sql)
			}
		})
	}
}
