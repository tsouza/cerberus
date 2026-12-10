package chsql

import (
	"encoding/binary"
	"hash/maphash"
	"math"
	"slices"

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
// max_ast_elements. Operands are told apart by a hash of their nodes and
// compared with Equal only where the hashes agree (distinctExprs); an
// operand holding a node the hash does not read whole is kept as it is,
// never compared, so the cost stays linear in the chain.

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
// same. In a statement's compact form, the comparisons of one template are
// one operand (Builder.chainParts).
func (b *Builder) exprLogicalChain(op chplan.BinaryOp, operands []chplan.Expr) error {
	distinct := distinctExprs(operands, b.exprKeys())
	if len(distinct) == 1 {
		return b.Expr(distinct[0])
	}
	args := b.chainParts(op, distinct)
	if len(args) == 1 {
		args[0](b)
		return b.err
	}
	Call(logicalFunctions[op], args...)(b)
	return b.err
}

// distinctExprs returns exprs without each one Equal to an earlier one, in
// order. An expression whose key is exact is compared with Equal only to
// the earlier ones of the same hash; any other is kept and never compared.
// keys hashes each node once however many chains read it, so the cost is
// linear in the expressions' nodes.
func distinctExprs(exprs []chplan.Expr, keys *exprKeys) []chplan.Expr {
	byHash := make(map[uint64][]chplan.Expr, len(exprs))
	out := make([]chplan.Expr, 0, len(exprs))
	for _, x := range exprs {
		key := keys.of(x)
		if !key.exact {
			out = append(out, x)
			continue
		}
		if slices.ContainsFunc(byHash[key.hash], x.Equal) {
			continue
		}
		byHash[key.hash] = append(byHash[key.hash], x)
		out = append(out, x)
	}
	return out
}

// exprKey is an expression's hash, and whether the hash reads every node of
// it whole (exact): every field of each, the nodes beneath included.
type exprKey struct {
	hash  uint64
	exact bool
}

// exprKeys hashes expressions node by node, from their nodes' own fields
// and the hashes of the nodes beneath, remembering each node's key, so a
// node the operands of several nested chains hold is hashed once.
type exprKeys struct {
	seed  maphash.Seed
	known map[chplan.Expr]exprKey
}

func newExprKeys() *exprKeys {
	return &exprKeys{seed: maphash.MakeSeed(), known: map[chplan.Expr]exprKey{}}
}

// of returns e's key.
func (k *exprKeys) of(e chplan.Expr) exprKey {
	if e == nil {
		return exprKey{exact: true}
	}
	if key, ok := k.known[e]; ok {
		return key
	}
	var h maphash.Hash
	h.SetSeed(k.seed)
	exact := k.write(&h, e)
	key := exprKey{hash: h.Sum64(), exact: exact}
	k.known[e] = key
	return key
}

// write writes e's node to h, its kind, its own fields and the keys of the
// nodes beneath, and reports whether that reads it whole. It reads the
// nodes a comparison lowers to; any other node is not read, and an
// expression holding one is not exact. So is a negative zero, which Equal
// takes for zero and the Builder writes as its own.
func (k *exprKeys) write(h *maphash.Hash, e chplan.Expr) bool {
	field := func(s string) {
		writeKeyWord(h, uint64(len(s)))
		_, _ = h.WriteString(s)
	}
	sub := func(x chplan.Expr) bool {
		key := k.of(x)
		writeKeyWord(h, key.hash)
		return key.exact
	}
	bit := func(b bool) {
		if b {
			_ = h.WriteByte(1)
		} else {
			_ = h.WriteByte(0)
		}
	}
	switch v := e.(type) {
	case *chplan.ColumnRef:
		field("column")
		field(v.Name)
		field(v.Qualifier)
	case *chplan.LitString:
		field("string")
		field(v.V)
	case *chplan.InlineString:
		field("inline string")
		field(v.V)
	case *chplan.LitInt:
		field("int")
		writeKeyWord(h, uint64(v.V)) //nolint:gosec // G115: the hash reads the integer's bits.
	case *chplan.LitFloat:
		if v.V == 0 && math.Signbit(v.V) {
			return false
		}
		field("float")
		writeKeyWord(h, math.Float64bits(v.V))
	case *chplan.LitBool:
		field("bool")
		bit(v.V)
	case *chplan.LitNull:
		field("null")
	case *chplan.BareIdent:
		field("ident")
		field(v.Name)
	case *chplan.Binary:
		field("binary")
		field(string(v.Op))
		return sub(v.Left) && sub(v.Right)
	case *chplan.FuncCall:
		field("call")
		field(string(v.Fn))
		return k.subs(h, v.Args)
	case *chplan.InList:
		field("in")
		bit(v.Negated)
		return sub(v.Left) && k.subs(h, v.List)
	case *chplan.MapAccess:
		field("map access")
		return sub(v.Map) && sub(v.Key)
	case *chplan.Subscript:
		field("subscript")
		return sub(v.Container) && sub(v.Key)
	case *chplan.FieldAccess:
		field("field access")
		field(v.Path)
		field(v.MaterializedColumn)
		bit(v.MaterializedColumnNumeric)
		return sub(v.Source)
	case *chplan.NestedArrayExists:
		field("nested exists")
		field(v.Column)
		field(v.SubField)
		field(v.Key)
		field(string(v.Op))
		writeKeyWord(h, uint64(v.Presence)) //nolint:gosec // G115: the hash reads the enum's bits.
		bit(v.Numeric)
		return sub(v.Value)
	default:
		return false
	}
	return true
}

// subs writes the keys of xs to h, after their count, and reports whether
// each is exact.
func (k *exprKeys) subs(h *maphash.Hash, xs []chplan.Expr) bool {
	writeKeyWord(h, uint64(len(xs)))
	exact := true
	for _, x := range xs {
		key := k.of(x)
		writeKeyWord(h, key.hash)
		exact = exact && key.exact
	}
	return exact
}

// writeKeyWord writes w to h, little end first.
func writeKeyWord(h *maphash.Hash, w uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], w)
	_, _ = h.Write(b[:])
}
