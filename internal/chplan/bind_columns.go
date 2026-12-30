package chplan

import "fmt"

// BindColumns returns a copy of e with each read of a column named in bound
// replaced by a copy of the expression bound to that name: a lambda's
// parameter, in the body of a lambda that receives the column, or the value
// the column is defined as. The plan of a [ScalarSubquery] or an [InSubquery]
// reads columns of its own scope and is copied as it is.
//
// The switch is exhaustive over every concrete Expr type, as [CloneExpr]'s.
func BindColumns(e Expr, bound map[string]Expr) Expr {
	return bindColumns(cloneExpr(e), bound)
}

// bindColumns is [BindColumns] in place, on a tree it owns.
func bindColumns(e Expr, bound map[string]Expr) Expr {
	all := func(exprs []Expr) {
		for i := range exprs {
			exprs[i] = bindColumns(exprs[i], bound)
		}
	}
	switch v := e.(type) {
	case *ColumnRef:
		if to, ok := bound[v.Name]; ok {
			return cloneExpr(to)
		}
	case nil, *LitString, *InlineString, *LitInt, *LitFloat, *LitBool, *LitNull, *BareIdent, *BoundedTraceScope, *ScalarSubquery:
	case *Binary:
		v.Left, v.Right = bindColumns(v.Left, bound), bindColumns(v.Right, bound)
	case *FuncCall:
		all(v.Args)
	case *InList:
		v.Left = bindColumns(v.Left, bound)
		all(v.List)
	case *FieldAccess:
		v.Source = bindColumns(v.Source, bound)
	case *MapAccess:
		v.Map, v.Key = bindColumns(v.Map, bound), bindColumns(v.Key, bound)
	case *Subscript:
		v.Container, v.Key = bindColumns(v.Container, bound), bindColumns(v.Key, bound)
	case *LineContent:
		v.Source = bindColumns(v.Source, bound)
	case *LabelJoin:
		v.Map = bindColumns(v.Map, bound)
	case *LabelReplace:
		v.Map = bindColumns(v.Map, bound)
	case *Lambda:
		v.Body = bindColumns(v.Body, bound)
	case *MapWithoutKeys:
		v.Map = bindColumns(v.Map, bound)
	case *MapWithoutEmptyValues:
		v.Map = bindColumns(v.Map, bound)
	case *NestedArrayExists:
		v.Value = bindColumns(v.Value, bound)
	case *InSubquery:
		v.Left = bindColumns(v.Left, bound)
	case *WindowExpr:
		all(v.Args)
		all(v.PartitionBy)
	default:
		panic(fmt.Sprintf("chplan.BindColumns: unhandled Expr type %T — extend the switch in bind_columns.go", e))
	}
	return e
}
