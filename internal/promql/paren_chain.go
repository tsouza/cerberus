package promql

import (
	"slices"

	"github.com/prometheus/prometheus/promql/parser"
)

// CollapseParenChains returns e with every run of directly nested
// parentheses reduced to one pair: `((x))` becomes `(x)`, wherever it sits.
// A ParenExpr evaluates to the expression it wraps, so the result answers
// exactly what e answers.
//
// Every pass the lowering runs over a query recurses once per ParenExpr, so
// without the collapse a query's parentheses alone set how deep each pass
// recurses: a form body of a few megabytes nests a million of them. After
// it, the depth of every pass is the depth of the query's operators,
// functions and aggregations.
//
// The walk keeps its own stack, so it runs in constant goroutine stack and
// linear time however deeply e nests. A query holding no nested pair is
// returned as it is; otherwise every node of the result is a copy and e
// itself is never modified.
func CollapseParenChains(e parser.Expr) parser.Expr {
	if !hasParenChain(e) {
		return e
	}
	root := e
	slots := []*parser.Expr{&root}
	for len(slots) > 0 {
		slot := slots[len(slots)-1]
		slots = slots[:len(slots)-1]
		node := shallowCopyExpr(*slot)
		if p, ok := node.(*parser.ParenExpr); ok {
			p.Expr = unwrapParens(p.Expr)
		}
		*slot = node
		slots = appendChildSlots(slots, node)
	}
	return root
}

// hasParenChain reports whether a ParenExpr anywhere in e directly wraps
// another, walking e with its own stack.
func hasParenChain(e parser.Expr) bool {
	// The common query is a few nodes deep; walking it in these stack-held
	// buffers keeps the check allocation-free for every query it fits.
	var stackBuf [chainScanBuffer]parser.Expr
	var slotBuf [chainScanBuffer]*parser.Expr
	stack := append(stackBuf[:0], e)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if p, ok := n.(*parser.ParenExpr); ok {
			if _, nested := p.Expr.(*parser.ParenExpr); nested {
				return true
			}
		}
		for _, slot := range appendChildSlots(slotBuf[:0], n) {
			stack = append(stack, *slot)
		}
	}
	return false
}

// chainScanBuffer sizes [hasParenChain]'s stack-held buffers: the pending
// nodes of a typical query, and the arguments of a typical call.
const chainScanBuffer = 16

// appendChildSlots appends to dst the fields of n that hold its child
// expressions. A selector or literal has none.
func appendChildSlots(dst []*parser.Expr, n parser.Expr) []*parser.Expr {
	switch n := n.(type) {
	case *parser.ParenExpr:
		return append(dst, &n.Expr)
	case *parser.UnaryExpr:
		return append(dst, &n.Expr)
	case *parser.StepInvariantExpr:
		return append(dst, &n.Expr)
	case *parser.SubqueryExpr:
		return append(dst, &n.Expr)
	case *parser.BinaryExpr:
		return append(dst, &n.LHS, &n.RHS)
	case *parser.AggregateExpr:
		dst = append(dst, &n.Expr)
		if n.Param != nil {
			dst = append(dst, &n.Param)
		}
		return dst
	case *parser.Call:
		for i := range n.Args {
			dst = append(dst, &n.Args[i])
		}
	}
	return dst
}

// shallowCopyExpr returns a copy of n whose [appendChildSlots] fields can be
// rewritten without touching n. A node with no child expressions is
// returned as it is.
func shallowCopyExpr(n parser.Expr) parser.Expr {
	switch n := n.(type) {
	case *parser.ParenExpr:
		cp := *n
		return &cp
	case *parser.UnaryExpr:
		cp := *n
		return &cp
	case *parser.StepInvariantExpr:
		cp := *n
		return &cp
	case *parser.SubqueryExpr:
		cp := *n
		return &cp
	case *parser.BinaryExpr:
		cp := *n
		return &cp
	case *parser.AggregateExpr:
		cp := *n
		return &cp
	case *parser.Call:
		cp := *n
		cp.Args = slices.Clone(n.Args)
		return &cp
	}
	return n
}
