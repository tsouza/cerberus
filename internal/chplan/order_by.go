package chplan

// OrderBy sorts the rows of its input by one or more keys. Emits a
// SQL `ORDER BY <key1> [DESC], <key2> [DESC], ...` clause.
//
// The IR carries a small struct per key rather than parallel slices so
// the (expression, direction) pair stays atomic — easier to reason
// about during rewrites.
type OrderBy struct {
	Input Node
	Keys  []OrderKey
}

// OrderKey is one sort key. Desc=false means ASC (the SQL default).
type OrderKey struct {
	Expr Expr
	Desc bool
}

func (*OrderBy) planNode() {}

func (o *OrderBy) Children() []Node { return []Node{o.Input} }

func (o *OrderBy) Equal(other Node) bool {
	p, ok := other.(*OrderBy)
	if !ok {
		return false
	}
	if len(o.Keys) != len(p.Keys) {
		return false
	}
	for i := range o.Keys {
		if o.Keys[i].Desc != p.Keys[i].Desc {
			return false
		}
		if !o.Keys[i].Expr.Equal(p.Keys[i].Expr) {
			return false
		}
	}
	return o.Input.Equal(p.Input)
}

// RowsOrdered reports whether n's rows arrive in an order the plan gives
// them: n is an OrderBy, or a TopK that emits its rows in its ranking's
// order, read through Projects and Filters, which keep the order of the rows
// they pass. Any other plan's rows arrive in whatever order ClickHouse
// produces them, which varies between evaluations.
//
// A limitk (TopK.Unordered) picks rows by label set and ranks none, so its
// rows count as unordered. So do those of a computed-K TopK with a
// partition: it ranks within a window, and the partitions arrive in no
// order.
func RowsOrdered(n Node) bool {
	switch v := n.(type) {
	case *OrderBy:
		return true
	case *TopK:
		return !v.Unordered && (v.KExpr == nil || len(v.By) == 0)
	case *Project:
		return RowsOrdered(v.Input)
	case *Filter:
		return RowsOrdered(v.Input)
	}
	return false
}
