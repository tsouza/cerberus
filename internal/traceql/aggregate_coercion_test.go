package traceql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

func TestNumericAttributeValueLeavesNonAttributeFuncCallAlone(t *testing.T) {
	t.Parallel()

	expr := &chplan.FuncCall{Fn: chplan.FnToFloat64OrNull, Args: []chplan.Expr{
		&chplan.FieldAccess{Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "payload_bytes"},
	}}
	got, isAttr := numericAttributeValue(expr, chplan.FnToFloat64OrNull)
	if got != expr {
		t.Fatalf("numericAttributeValue(non-attribute FuncCall) = %T %p, want original %T %p", got, got, expr, expr)
	}
	if isAttr {
		t.Fatal("numericAttributeValue(non-attribute FuncCall) reported an attribute read")
	}
}

// TestNumericAttributeValueConvertsEachArmByItsCarrier pins the per-arm
// conversion: a String-valued arm (the attribute map, a String
// materialized column) is parsed, a numeric materialized column is read
// as it is, and an unscoped read whose span side alone is a numeric column
// converts each side on its own.
func TestNumericAttributeValueConvertsEachArmByItsCarrier(t *testing.T) {
	t.Parallel()

	mapArm := &chplan.FieldAccess{Source: &chplan.ColumnRef{Name: "ResourceAttributes"}, Path: "http.status_code"}
	stringColumn := &chplan.FieldAccess{
		Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "rpc.method",
		MaterializedColumn: "__cerberus_materialized_rpc.method",
	}
	numericColumn := &chplan.FieldAccess{
		Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "http.status_code",
		MaterializedColumn: "__cerberus_materialized_http.status_code", MaterializedColumnNumeric: true,
	}
	parse := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToInt64OrNull, Args: []chplan.Expr{e}}
	}
	cond := &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: "SpanAttributes"}, &chplan.LitString{V: "http.status_code"},
	}}
	unscoped := func(span, resource chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{cond, span, resource}}
	}

	for _, tc := range []struct {
		name string
		in   chplan.Expr
		want chplan.Expr
	}{
		{"map", mapArm, parse(mapArm)},
		{"string_materialized_column", stringColumn, parse(stringColumn)},
		{"numeric_materialized_column", numericColumn, numericColumn},
		{"unscoped_mixed", unscoped(numericColumn, mapArm), unscoped(numericColumn, parse(mapArm))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, isAttr := numericAttributeValue(tc.in, chplan.FnToInt64OrNull)
			if !isAttr {
				t.Fatal("numericAttributeValue did not report an attribute read")
			}
			if !got.Equal(tc.want) {
				t.Errorf("numericAttributeValue = %#v, want %#v", got, tc.want)
			}
		})
	}
}
