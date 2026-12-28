package chplan

import (
	"reflect"
	"testing"
)

// TestBindColumnsReachesEveryOperand pins that [BindColumns] replaces a
// column read by any operand of any Expr type, and leaves its input as it
// was: every field that holds an expression reads the bound column.
func TestBindColumnsReachesEveryOperand(t *testing.T) {
	t.Parallel()
	const column, param = "bound", "param"
	reads := func(e Expr, name string, isParam bool) int {
		n := 0
		InspectExpr(e, func(sub Expr) bool {
			switch v := sub.(type) {
			case *ColumnRef:
				if !isParam && v.Name == name {
					n++
				}
			case *BareIdent:
				if isParam && v.Name == name {
					n++
				}
			}
			return true
		})
		return n
	}
	exprType, exprsType := reflect.TypeFor[Expr](), reflect.TypeFor[[]Expr]()
	for _, e := range allExprKinds() {
		v := reflect.ValueOf(e).Elem()
		for i := range v.NumField() {
			switch field := v.Field(i); {
			case !field.CanSet():
			case field.Type() == exprType:
				field.Set(reflect.ValueOf(&ColumnRef{Name: column}))
			case field.Type() == exprsType:
				field.Set(reflect.ValueOf([]Expr{&ColumnRef{Name: "other"}, &ColumnRef{Name: column}}))
			}
		}
		if ref, ok := e.(*ColumnRef); ok {
			ref.Name = column
		}
		before := reads(e, column, false)
		got := BindColumns(e, map[string]Expr{column: &BareIdent{Name: param}})
		if left := reads(got, column, false); left != 0 {
			t.Errorf("BindColumns(%T) leaves %d of %d reads of the column", e, left, before)
		}
		if bound := reads(got, param, true); bound != before {
			t.Errorf("BindColumns(%T) binds %d reads, want %d", e, bound, before)
		}
		if after := reads(e, column, false); after != before {
			t.Errorf("BindColumns(%T) changed its input", e)
		}
	}
}
