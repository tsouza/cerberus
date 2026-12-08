// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"
	"strconv"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// This file lowers long arithmetic expressions so that the lowered plan and
// the emitted SQL grow linearly with the expression, and so that ClickHouse
// can parse the statement however long the expression is.
//
// ClickHouse has no binding construct of its own: an alias is substituted
// where it is read, so a value read twice is written, and analysed, twice.
// The one construct that evaluates a value once and lets an expression read
// it any number of times is a lambda parameter: v is bound to p for body as
// `arrayMap(p -> body, [v])[1]`, which ClickHouse evaluates over
// one-element arrays, at the cost of one lambda per binding. A long chain of
// one operator (lowerFloatArithmeticChain) is computed in segments, each a
// lambda over the segment before it and the operands it reads
// (chainSegment). A long integer arithmetic expression (lowerIntegerTree)
// binds a value only where it would otherwise write it a second time
// (letChain). Everything else is the nested ClickHouse expression the
// shorter lowering writes, operation for operation.

// maxInlineArithmeticOperators is the most operators an integer arithmetic
// expression (lowerIntegerArithmetic) lowers with each operand's integer
// value and predicates repeated at each operation above it; a longer one is
// lowered by lowerIntegerTree.
const maxInlineArithmeticOperators = 3

// maxNestedArithmeticLevels is the most operations the lowering nests in one
// ClickHouse expression before it binds the value computed so far, and the
// longest chain lowerFloatArithmeticChain leaves to the nested lowering. ClickHouse
// refuses a statement nested deeper than max_parser_depth and max_ast_depth
// (1000 by default), and each nested arithmetic operation costs it a few
// levels of both.
const maxNestedArithmeticLevels = 64

// maxInlineAttributeReads is the most times lowerIntegerTree writes one
// attribute's read into an expression; an attribute read more often is read
// once, bound to a parameter. A read is a map subscript, or an unscoped
// read's choice between two, under a number conversion: about a hundred
// bytes of SQL, so a chain over one attribute would otherwise outgrow the
// statement-size bound long before the query-length cap.
const maxInlineAttributeReads = 64

// maxDuplicatedExprNodes is the size, in plan expression nodes, of the
// largest value the lowering writes a second time where it reads a value
// twice: a literal, a column, a parameter, or a field of one. A larger
// value is bound once.
const maxDuplicatedExprNodes = 4

// maxIntegerConjuncts is the longest conjunction of integer predicates
// (one per attribute) the lowering writes at each operation before it binds
// the conjunction once.
const maxIntegerConjuncts = 8

// The prefixes of the lambda parameters letChain binds: an attribute read,
// and a value computed from earlier ones.
const (
	attributeReadParamPrefix = "__ta"
	boundValueParamPrefix    = "__tv"
)

// boundElement is the position of the one element arrayMap returns over the
// one-element arrays letChain binds.
const boundElement = 1

// letChain is a sequence of bindings, each a lambda parameter for a value
// computed once: the attribute reads, which read no other binding, and the
// values computed from them, each of which may read the ones bound before it.
type letChain struct {
	readParams  []string
	readValues  []chplan.Expr
	valueParams []string
	values      []chplan.Expr
}

// bindRead binds an attribute read and returns the parameter that reads it.
func (c *letChain) bindRead(v chplan.Expr) chplan.Expr {
	p := attributeReadParamPrefix + strconv.Itoa(len(c.readParams))
	c.readParams = append(c.readParams, p)
	c.readValues = append(c.readValues, v)
	return &chplan.BareIdent{Name: p}
}

// bind binds v and returns the parameter that reads it.
func (c *letChain) bind(v chplan.Expr) chplan.Expr {
	p := boundValueParamPrefix + strconv.Itoa(len(c.valueParams))
	c.valueParams = append(c.valueParams, p)
	c.values = append(c.values, v)
	return &chplan.BareIdent{Name: p}
}

// bindLarge is v when v is small enough to write twice, and the parameter
// bound to v otherwise.
func (c *letChain) bindLarge(v chplan.Expr) chplan.Expr {
	if !exprExceeds(v, maxDuplicatedExprNodes) {
		return v
	}
	return c.bind(v)
}

// wrap is body with every binding in scope: the attribute reads in one
// arrayMap over all of them, and each value in an arrayMap of its own, inside
// the ones it reads.
func (c *letChain) wrap(body chplan.Expr) chplan.Expr {
	for i := len(c.values) - 1; i >= 0; i-- {
		body = bindAll([]chplan.Expr{c.values[i]}, []string{c.valueParams[i]}, body)
	}
	if len(c.readValues) > 0 {
		body = bindAll(c.readValues, c.readParams, body)
	}
	return body
}

// bindAll is body with each params[i] bound to values[i]:
// `arrayMap((p0, p1, …) -> body, [v0], [v1], …)[1]`.
func bindAll(values []chplan.Expr, params []string, body chplan.Expr) chplan.Expr {
	args := make([]chplan.Expr, 0, len(values)+1)
	args = append(args, &chplan.Lambda{Params: params, Body: body})
	for _, v := range values {
		args = append(args, &chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{v}})
	}
	mapped := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: args}
	return &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{mapped, &chplan.LitInt{V: boundElement}}}
}

// exprExceeds reports whether e holds more than limit expression nodes,
// counting no further than the first one past it.
func exprExceeds(e chplan.Expr, limit int) bool {
	count := 0
	chplan.InspectExpr(e, func(chplan.Expr) bool {
		count++
		return count <= limit
	})
	return count > limit
}

// arithmeticOperatorsExceed reports whether e holds more than limit
// arithmetic operators (binary arithmetic and unary minus), counting no
// further than the first one past limit.
func arithmeticOperatorsExceed(e traceql.FieldExpression, limit int) bool {
	count := 0
	var walk func(traceql.FieldExpression) bool
	walk = func(e traceql.FieldExpression) bool {
		if b, ok := e.(*traceql.BinaryOperation); ok && isArithmeticTraceQLOp(b.Op) {
			if count++; count > limit {
				return true
			}
			return walk(b.LHS) || walk(b.RHS)
		}
		if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpSub {
			if count++; count > limit {
				return true
			}
			return walk(u.Expression)
		}
		return false
	}
	return walk(e)
}

// unaryMinusRun returns the operand under a run of unary minuses that starts
// at u, and the number of negations the run lowers to. `0 - (0 - x)` is x
// for every x but -0.0, which it reads as 0.0, and so is any longer even run;
// any odd run is `0 - x`. So a run lowers to one negation when it is odd and
// two when it is even, whatever its length.
func unaryMinusRun(u traceql.UnaryOperation) (operand traceql.FieldExpression, negations int) {
	run := 1
	operand = u.Expression
	for inner, ok := asUnaryOperation(operand); ok && inner.Op == traceql.OpSub; inner, ok = asUnaryOperation(operand) {
		run++
		operand = inner.Expression
	}
	const oddRunNegations, evenRunNegations = 1, 2
	if run%2 == 1 {
		return operand, oddRunNegations
	}
	return operand, evenRunNegations
}

// negation is `0 - x`, the lowering of one unary minus.
func negation(x chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: 0}, Right: x}
}

// plainAttribute reports whether a is a span, resource or unscoped attribute
// of the span itself, an operand none of lowerBinaryOperation's
// interceptions claims an operation over.
func plainAttribute(a traceql.Attribute) bool {
	if a.Intrinsic != traceql.IntrinsicNone || a.Parent {
		return false
	}
	switch a.Scope {
	case traceql.AttributeScopeNone, traceql.AttributeScopeSpan, traceql.AttributeScopeResource:
		return true
	}
	return false
}

// arithmeticChain is the chain of one operator an arithmetic operation
// heads: the operation's operand that is the same operator, and that one's,
// down to the first operand that is not. operands is in evaluation order:
// the chain starts from operands[0] and applies the operator with each later
// one. A left-associative chain `((x0 op x1) op x2)` steps `acc op x`; a
// right-associative one `x2 op (x1 op x0)` steps `x op acc`.
type arithmeticChain struct {
	operands []traceql.FieldExpression
	right    bool
}

// chainOf returns the chain b heads: down its left operand when that is the
// same operator, otherwise down its right operand.
func chainOf(b *traceql.BinaryOperation) arithmeticChain {
	sameOp := func(e traceql.FieldExpression) (*traceql.BinaryOperation, bool) {
		o, ok := e.(*traceql.BinaryOperation)
		return o, ok && o.Op == b.Op
	}
	if _, left := sameOp(b.LHS); left {
		rights := []traceql.FieldExpression{b.RHS}
		cur := b.LHS
		for o, ok := sameOp(cur); ok; o, ok = sameOp(cur) {
			rights = append(rights, o.RHS)
			cur = o.LHS
		}
		operands := []traceql.FieldExpression{cur}
		for i := len(rights) - 1; i >= 0; i-- {
			operands = append(operands, rights[i])
		}
		return arithmeticChain{operands: operands}
	}
	lefts := []traceql.FieldExpression{b.LHS}
	cur := b.RHS
	for o, ok := sameOp(cur); ok; o, ok = sameOp(cur) {
		lefts = append(lefts, o.LHS)
		cur = o.RHS
	}
	operands := []traceql.FieldExpression{cur}
	for i := len(lefts) - 1; i >= 0; i-- {
		operands = append(operands, lefts[i])
	}
	return arithmeticChain{operands: operands, right: true}
}

// lowerFloatArithmeticChain lowers an arithmetic operation that heads a
// chain of more than maxNestedArithmeticLevels operations of one operator
// as the nested lowering lowers it, one Binary per operation over the
// coerced operands, in segments of at most maxNestedArithmeticLevels
// operations (chainSegment).
//
// It lowers only a chain the nested lowering lowers that way at every level:
// one whose operands are span, resource or unscoped attributes, number
// literals or arithmetic, which none of lowerBinaryOperation's interceptions
// (absent carriers, intrinsics, event and link attributes) claims; and,
// under `/`, `%` or `^`, one whose first operation is not
// lowerIntegerArithmetic's, so that no later one is either. handled is false
// for any other operation.
func lowerFloatArithmeticChain(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces, value bool) (chplan.Expr, bool, error) {
	if !isArithmeticTraceQLOp(b.Op) {
		return nil, false, nil
	}
	chain := chainOf(b)
	if len(chain.operands)-1 <= maxNestedArithmeticLevels ||
		slices.ContainsFunc(chain.operands, func(e traceql.FieldExpression) bool { return !floatChainOperand(e) }) {
		return nil, false, nil
	}
	if integerOperatorDiffers(op) && numberKind(chain.operands[0]) == GroupValueInt && numberKind(chain.operands[1]) == GroupValueInt {
		return nil, false, nil
	}
	// Each attribute is lowered once, and read again in every segment
	// that reads it.
	reads := map[traceql.Attribute]chplan.Expr{}
	lowerOperand := func(seg *chainSegment, operand traceql.FieldExpression) (chplan.Expr, error) {
		a, isAttr := fieldExprAttribute(operand)
		if read, ok := reads[a]; isAttr && ok {
			return seg.read(a, chplan.CloneExpr(read)), nil
		}
		x, err := lowerFieldExprAt(operand, s, value)
		if err != nil {
			return nil, err
		}
		x = coerceFieldAccess(x)
		if _, isStatic := fieldExprStatic(operand); isStatic {
			return x, nil
		}
		if isAttr {
			reads[a] = x
			return seg.read(a, chplan.CloneExpr(x)), nil
		}
		return seg.bind(x), nil
	}
	seg := &chainSegment{}
	acc, err := lowerOperand(seg, chain.operands[0])
	if err != nil {
		return nil, true, err
	}
	for i, operand := range chain.operands[1:] {
		// nullOperandModulo reads both operands a second time, so a
		// value-position `%` reads the value so far as a parameter at
		// every operation.
		if i > 0 && (i%maxNestedArithmeticLevels == 0 || value && op == chplan.OpMod) {
			closed := seg.close(acc)
			seg = &chainSegment{}
			acc = seg.bind(closed)
		}
		x, err := lowerOperand(seg, operand)
		if err != nil {
			return nil, true, err
		}
		acc = chain.step(acc, x, func(l, r chplan.Expr) chplan.Expr {
			result := chplan.Expr(&chplan.Binary{Op: op, Left: l, Right: r})
			if value {
				result = nullOperandModulo(result)
			}
			return result
		})
	}
	return seg.close(acc), true, nil
}

// chainSegmentParamPrefix prefixes the parameters of a chainSegment.
const chainSegmentParamPrefix = "__ts"

// chainSegment is a run of at most maxNestedArithmeticLevels operations of a
// chain, computed in a lambda over the values it reads:
// `arrayMap((p0, p1, …) -> <operations over p0, p1, …>, [v0], [v1], …)[1]`.
// The values are the segment before it, the attribute reads and the
// arithmetic operands, each written in the array arguments, where the
// lambda body holds parameters alone. So no lambda body holds another
// segment, or a column a lambda cannot resolve, such as a nested-set
// position: an alias over a joined table.
type chainSegment struct {
	params []string
	values []chplan.Expr
	reads  map[traceql.Attribute]chplan.Expr
}

// bind adds v to the segment's values and returns its parameter.
func (c *chainSegment) bind(v chplan.Expr) chplan.Expr {
	p := chainSegmentParamPrefix + strconv.Itoa(len(c.params))
	c.params = append(c.params, p)
	c.values = append(c.values, v)
	return &chplan.BareIdent{Name: p}
}

// read is the parameter that reads a in the segment, bound to read the first
// time the segment reads a.
func (c *chainSegment) read(a traceql.Attribute, read chplan.Expr) chplan.Expr {
	if ref, ok := c.reads[a]; ok {
		return chplan.CloneExpr(ref)
	}
	if c.reads == nil {
		c.reads = map[traceql.Attribute]chplan.Expr{}
	}
	c.reads[a] = c.bind(read)
	return chplan.CloneExpr(c.reads[a])
}

// close is the segment's lambda over its values, computing body.
func (c *chainSegment) close(body chplan.Expr) chplan.Expr {
	if len(c.params) == 0 {
		return body
	}
	return bindAll(c.values, c.params, body)
}

// step applies the operator, apply, to the value so far and an operand in
// the chain's order.
func (c arithmeticChain) step(acc, x chplan.Expr, apply func(l, r chplan.Expr) chplan.Expr) chplan.Expr {
	if c.right {
		return apply(x, acc)
	}
	return apply(acc, x)
}

// floatChainOperand reports whether e is an operand lowerFloatArithmeticChain
// lowers: a span, resource or unscoped attribute, a number literal, or
// arithmetic.
func floatChainOperand(e traceql.FieldExpression) bool {
	if a, ok := fieldExprAttribute(e); ok {
		return plainAttribute(a)
	}
	if st, ok := fieldExprStatic(e); ok {
		return st.Type == traceql.TypeInt || st.Type == traceql.TypeFloat
	}
	if b, ok := e.(*traceql.BinaryOperation); ok {
		return isArithmeticTraceQLOp(b.Op)
	}
	u, ok := asUnaryOperation(e)
	return ok && u.Op == traceql.OpSub
}
