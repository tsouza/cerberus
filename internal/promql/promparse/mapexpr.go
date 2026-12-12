package promparse

import "github.com/prometheus/prometheus/promql/parser"

// MapExpr returns e with fn applied to every node, children first: fn
// receives a node whose children are already mapped and returns the node
// to put in its place, a copy of any node it changes. A node whose
// subtree fn leaves as it is is returned as it is, and e itself is never
// modified.
func MapExpr(e parser.Expr, fn func(parser.Expr) parser.Expr) parser.Expr {
	switch n := e.(type) {
	case *parser.MatrixSelector:
		if vs := MapExpr(n.VectorSelector, fn); vs != n.VectorSelector {
			cp := *n
			cp.VectorSelector = vs
			e = &cp
		}
	case *parser.SubqueryExpr:
		if inner := MapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.Call:
		if args := mapExprs(n.Args, fn); args != nil {
			cp := *n
			cp.Args = args
			e = &cp
		}
	case *parser.AggregateExpr:
		inner, param := MapExpr(n.Expr, fn), n.Param
		if n.Param != nil {
			param = MapExpr(n.Param, fn)
		}
		if inner != n.Expr || param != n.Param {
			cp := *n
			cp.Expr, cp.Param = inner, param
			e = &cp
		}
	case *parser.BinaryExpr:
		if lhs, rhs := MapExpr(n.LHS, fn), MapExpr(n.RHS, fn); lhs != n.LHS || rhs != n.RHS {
			cp := *n
			cp.LHS, cp.RHS = lhs, rhs
			e = &cp
		}
	case *parser.ParenExpr:
		if inner := MapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.UnaryExpr:
		if inner := MapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.StepInvariantExpr:
		if inner := MapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	}
	return fn(e)
}

// mapExprs returns args with [MapExpr] applied to each, or nil when no
// argument changes.
func mapExprs(args parser.Expressions, fn func(parser.Expr) parser.Expr) parser.Expressions {
	var out parser.Expressions
	for i, a := range args {
		mapped := MapExpr(a, fn)
		if mapped == a {
			continue
		}
		if out == nil {
			out = append(parser.Expressions(nil), args...)
		}
		out[i] = mapped
	}
	return out
}
