package chsql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// parenthesisDepth is the deepest the parentheses of sql nest.
func parenthesisDepth(sql string) int {
	depth, deepest := 0, 0
	for _, r := range sql {
		switch r {
		case '(':
			depth++
			deepest = max(deepest, depth)
		case ')':
			depth--
		}
	}
	return deepest
}

// logicalChainOf is the left-deep chain of op over n comparisons of column x
// with a literal, the i-th with literal(i).
func logicalChainOf(op chplan.BinaryOp, n int, literal func(int) int64) chplan.Expr {
	comparison := func(i int) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.LitInt{V: literal(i)}}
	}
	chain := comparison(0)
	for i := 1; i < n; i++ {
		chain = &chplan.Binary{Op: op, Left: chain, Right: comparison(i)}
	}
	return chain
}

// logicalChainHeights are the chain lengths TestLogicalChainNesting renders:
// every length up to twice the nested limit, and lengths past a TraceQL
// filter's, up to the tallest the default size cap admits.
func logicalChainHeights() []int {
	var heights []int
	for n := 1; n <= 2*maxNestedLogicalOperands; n++ {
		heights = append(heights, n)
	}
	return append(heights, 1_000, 10_000, 100_000)
}

// TestLogicalChainNesting pins how deep the SQL of a chain of one logical
// operator nests as a function of its length n: n parenthesis levels up to
// maxNestedLogicalOperands operands, one per operator and one for each
// comparison, and two past it however long the chain, the call's and a
// comparison's. A chain repeating one comparison renders as the comparison
// alone past the limit; the distinct comparisons of a longer chain are each
// written once.
func TestLogicalChainNesting(t *testing.T) {
	t.Parallel()
	const callDepth = 2
	for op, fn := range logicalFunctions {
		for _, n := range logicalChainHeights() {
			sql, args := renderExpr(t, logicalChainOf(op, n, func(i int) int64 { return int64(i) }))
			want := n
			if n > maxNestedLogicalOperands {
				want = callDepth
				if !strings.HasPrefix(sql, fn+"(") {
					t.Errorf("%s × %d: %.80s…, want one %s(…) call", op, n, sql, fn)
				}
			}
			if got := parenthesisDepth(sql); got != want {
				t.Errorf("%s × %d: nests %d levels, want %d", op, n, got, want)
			}
			if len(args) != n {
				t.Errorf("%s × %d distinct comparisons: %d bound literals, want each once", op, n, len(args))
			}

			repeated, args := renderExpr(t, logicalChainOf(op, n, func(int) int64 { return 0 }))
			if n > maxNestedLogicalOperands && (repeated != "(`x` = ?)" || len(args) != 1) {
				t.Errorf("%s × %d of one comparison: %.80s… with %d literals, want the comparison alone", op, n, repeated, len(args))
			}
		}
	}
}

// TestLogicalChainKeepsOperandOrder pins that a long chain writes its
// distinct operands in the order the chain reads them, each where it first
// appears, whichever side of each operator they sit on.
func TestLogicalChainKeepsOperandOrder(t *testing.T) {
	t.Parallel()
	comparison := func(v int64) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "x"}, Right: &chplan.LitInt{V: v}}
	}
	// A right-deep chain whose operands, read left to right, cycle through
	// the literals 1, 2, 0.
	const cycle = 3
	var chain chplan.Expr = comparison(0)
	for i := 2 * maxNestedLogicalOperands; i > 0; i-- {
		chain = &chplan.Binary{Op: chplan.OpOr, Left: comparison(int64(i % cycle)), Right: chain}
	}
	sql, args := renderExpr(t, chain)
	if want := "or((`x` = ?), (`x` = ?), (`x` = ?))"; sql != want {
		t.Errorf("got %s, want %s", sql, want)
	}
	if firsts := []any{int64(1), int64(2), int64(0)}; !slices.Equal(args, firsts) {
		t.Errorf("literals %v, want %v", args, firsts)
	}
}
