package chsql

import (
	"fmt"
	"hash/maphash"
	"math"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
)

// logical_chain.go writes a long chain of one logical operator, a run of
// `AND` (or of `OR`) nodes each the operand of the next, as one call over
// the chain's distinct operands.
//
// A Binary renders as `(<left> <op> <right>)`, so a chain of n operands
// nests n-1 levels deep, and ClickHouse's parser spends about five of its
// max_parser_depth levels (1000 by default) on each: measured on chDB 26.5,
// a bare filter `WHERE ((… AND …) AND …)` parses at 197 levels and is
// refused at 198 (Code 306). A TraceQL filter of a few hundred `&&`
// comparisons lowers to such a chain. `and(a, b, c, …)` and `or(…)` take
// their operands as siblings, so the call nests no deeper however long the
// chain is, and ClickHouse evaluates it as the nested form, three-valued
// logic and short-circuiting included.
//
// `x AND x` is x, and `x OR x` is x, so the call writes each distinct
// operand once, the first time the chain reads it. A chain repeating a few
// operands, as one that fills a query's size cap with the same comparison
// does, then costs the statement its distinct operands rather than its
// height, which keeps it within ClickHouse's max_query_size and
// max_ast_elements.

// maxNestedLogicalOperands is the most operands a chain of one logical
// operator renders nested, as `((a AND b) AND c)`; a longer chain renders
// as one call over its distinct operands. Every chain of the spec corpus
// has at most 31 operands, so each renders as it did, and the nesting a
// chain this long costs, about 155 parser levels, leaves most of
// ClickHouse's 1000 to the rest of the statement.
const maxNestedLogicalOperands = 32

// logicalFunctions are the ClickHouse functions a long chain of each
// logical operator renders as.
var logicalFunctions = map[chplan.BinaryOp]string{
	chplan.OpAnd: "and",
	chplan.OpOr:  "or",
}

// longLogicalChain returns the operands of the chain of bx's operator that
// bx heads, left to right, when it is a logical operator's chain of more
// than maxNestedLogicalOperands operands.
func longLogicalChain(bx *chplan.Binary) ([]chplan.Expr, bool) {
	if _, ok := logicalFunctions[bx.Op]; !ok || chainOperandsAtMost(bx, bx.Op, maxNestedLogicalOperands) {
		return nil, false
	}
	return appendChainOperands(nil, bx, bx.Op), true
}

// chainOperandsAtMost reports whether the chain of op that e heads has at
// most limit operands, counting no further than the first past it.
func chainOperandsAtMost(e chplan.Expr, op chplan.BinaryOp, limit int) bool {
	count := 0
	var walk func(chplan.Expr) bool
	walk = func(e chplan.Expr) bool {
		if bx, ok := e.(*chplan.Binary); ok && bx.Op == op {
			return walk(bx.Left) && walk(bx.Right)
		}
		count++
		return count <= limit
	}
	return walk(e)
}

// appendChainOperands appends to out, left to right, the operands of the
// chain of op that e heads.
func appendChainOperands(out []chplan.Expr, e chplan.Expr, op chplan.BinaryOp) []chplan.Expr {
	if bx, ok := e.(*chplan.Binary); ok && bx.Op == op {
		return appendChainOperands(appendChainOperands(out, bx.Left, op), bx.Right, op)
	}
	return append(out, e)
}

// exprLogicalChain renders a long chain of op over operands as one call
// over the distinct operands, or as the one operand when they all are the
// same.
func (b *Builder) exprLogicalChain(op chplan.BinaryOp, operands []chplan.Expr) error {
	distinct := distinctExprs(operands)
	if len(distinct) == 1 {
		return b.Expr(distinct[0])
	}
	args := make([]Frag, len(distinct))
	for i, x := range distinct {
		args[i] = func(b *Builder) { _ = b.Expr(x) }
	}
	Call(logicalFunctions[op], args...)(b)
	return b.err
}

// distinctExprs returns exprs without each one Equal to an earlier one, in
// order. Each expression is hashed once (exprHash) and compared with
// Equal only to the earlier ones that hash alike, so the cost is linear in
// the expressions.
func distinctExprs(exprs []chplan.Expr) []chplan.Expr {
	seed := maphash.MakeSeed()
	byHash := make(map[uint64][]chplan.Expr, len(exprs))
	out := make([]chplan.Expr, 0, len(exprs))
	for _, x := range exprs {
		h := exprHash(seed, x)
		seen := false
		for _, y := range byHash[h] {
			if y.Equal(x) {
				seen = true
				break
			}
		}
		if !seen {
			byHash[h] = append(byHash[h], x)
			out = append(out, x)
		}
	}
	return out
}

// exprHash hashes the shape of e: the type of every sub-expression
// chplan.InspectExpr reaches, in order, with the name, operator or value
// the common ones carry. Two Equal expressions hash alike; two that differ
// only where the hash does not look are told apart by Equal.
func exprHash(seed maphash.Seed, e chplan.Expr) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		_, _ = fmt.Fprintf(&h, "%T\x00", x)
		switch v := x.(type) {
		case *chplan.ColumnRef:
			_, _ = h.WriteString(v.Qualifier + "\x00" + v.Name)
		case *chplan.LitString:
			_, _ = h.WriteString(v.V)
		case *chplan.InlineString:
			_, _ = h.WriteString(v.V)
		case *chplan.LitInt:
			_, _ = h.WriteString(strconv.FormatInt(v.V, 10))
		case *chplan.LitFloat:
			_, _ = h.WriteString(strconv.FormatUint(math.Float64bits(v.V), 16))
		case *chplan.LitBool:
			_, _ = h.WriteString(strconv.FormatBool(v.V))
		case *chplan.BareIdent:
			_, _ = h.WriteString(v.Name)
		case *chplan.Binary:
			_, _ = h.WriteString(string(v.Op))
		case *chplan.FuncCall:
			_, _ = h.WriteString(string(v.Fn))
		case *chplan.FieldAccess:
			_, _ = h.WriteString(v.Path + "\x00" + v.MaterializedColumn)
		}
		_ = h.WriteByte(0)
		return true
	})
	return h.Sum64()
}
