// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// integerChainStep is one operation of an integer chain: the value so far
// combined with an operand whose integer and float values are integer and
// value, `acc op operand`, or `operand op acc` when flipped.
type integerChainStep struct {
	op             chplan.BinaryOp
	flipped        bool
	integer, value chplan.Expr
}

// integerChainCode is the operator of a step and its direction, the distinct
// bodies of an integer chain's fold.
type integerChainCode struct {
	op      chplan.BinaryOp
	flipped bool
}

// int64Type is the type accurateCastOrNull converts an integer `^` to.
const int64Type = "Int64"

// lowerIntegerChain lowers an integer arithmetic expression that is one
// chain (arithmeticSpine) of more than maxRegionedArithmeticOperations
// operations over attributes, intrinsic columns and integer literals: one
// arrayFold over the chain's operands, in one lambda that reads each
// attribute once (arithmeticScope). Its value so far is the operation's
// integer value, NULL where an operand under it is not an integer, and its
// float value, as an integerFold's: an operation over two integers computes
// as integerOperation does, raising Tempo's error for a `/` or `%` by zero;
// any other computes as the float lowering does over the float values. An
// integer `^` over two integers is the truncated float integerOperation
// computes, whose integer value is NULL where an Int64 cannot hold it.
//
// The fold writes each distinct operator once, and its arrays each run of a
// repeated element once (compactArray), so a chain repeating one operation
// writes it once however long the chain.
//
// ok is false for an expression that is not one such chain, whose operands
// lowerIntegerTree lowers.
func lowerIntegerChain(b *traceql.BinaryOperation, s schema.Traces, value bool) (expr chplan.Expr, ok bool, err error) {
	spine, err := spineOf(b, func(o *traceql.BinaryOperation) bool { return isArithmeticTraceQLOp(o.Op) })
	if err != nil {
		return nil, true, err
	}
	if len(spine.steps) <= maxRegionedArithmeticOperations {
		return nil, false, nil
	}
	c := &integerChain{s: s, scope: newArithmeticScope(&arithmeticNames{})}
	integer, float, ok, err := c.operand(spine.first)
	if err != nil || !ok {
		return nil, ok, err
	}
	var steps []integerChainStep
	for _, st := range spine.steps {
		if st.op == "" {
			// A negation is `0 - x`.
			for range st.negations {
				steps = append(steps, integerChainStep{op: chplan.OpSub, flipped: true, integer: &chplan.LitInt{V: 0}, value: &chplan.LitInt{V: 0}})
			}
			continue
		}
		i, v, ok, err := c.operand(st.operand)
		if err != nil || !ok {
			return nil, ok, err
		}
		steps = append(steps, integerChainStep{op: st.op, flipped: st.flipped, integer: i, value: v})
		c.powers = c.powers || st.op == chplan.OpPow
	}
	fold := c.fold(integer, float, steps, value)
	element := foldValueElement
	if !c.attributes && !c.powers {
		// Over no attribute every operation is an integer one, and its
		// integer value is exact where its float value rounds.
		element = foldIntegerElement
	}
	return c.scope.close(&chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{fold, &chplan.LitInt{V: int64(element)}}}), true, nil
}

// integerChain is the state of one lowerIntegerChain lowering: the scope its
// attributes are read in, and whether it reads an attribute or raises a
// power.
type integerChain struct {
	s                  schema.Traces
	scope              *arithmeticScope
	attributes, powers bool
}

// operand lowers a chain's operand to its integer and float values: an
// attribute's text parsed as an Int64 and as a Float64, each read once in
// the chain's scope; an intrinsic column, which is its own integer value;
// an integer literal; or a run of unary minuses over one of those. ok is
// false for any other operand.
func (c *integerChain) operand(e traceql.FieldExpression) (integer, value chplan.Expr, ok bool, err error) {
	if u, isUnary := asUnaryOperation(e); isUnary && u.Op == traceql.OpSub {
		inner, negations := unaryMinusRun(u)
		integer, value, ok, err := c.operand(inner)
		if err != nil || !ok {
			return nil, nil, ok, err
		}
		return negated(integer, negations), negated(value, negations), true, nil
	}
	if st, isStatic := fieldExprStatic(e); isStatic {
		if st.Type != traceql.TypeInt {
			return nil, nil, false, nil
		}
		lit, err := lowerStatic(st)
		if err != nil {
			return nil, nil, false, err
		}
		return lit, chplan.CloneExpr(lit), true, nil
	}
	a, isAttr := fieldExprAttribute(e)
	if !isAttr {
		return nil, nil, false, nil
	}
	read, err := lowerAttributeValue(a, c.s)
	if err != nil {
		return nil, nil, false, err
	}
	if a.Intrinsic != traceql.IntrinsicNone {
		if _, column := read.(*chplan.ColumnRef); !column {
			return nil, nil, false, nil
		}
		return read, chplan.CloneExpr(read), true, nil
	}
	parsed, ok := numericAttributeValue(read, chplan.FnToInt64OrNull)
	if !ok || attributeHasNoBacking(a, c.s) {
		return nil, nil, false, nil
	}
	c.attributes = true
	return c.scope.bind("integer:"+a.String(), parsed), c.scope.bind("float:"+a.String(), coerceFieldAccess(read)), true, nil
}

// fold is the arrayFold of steps from the integer and float values integer
// and value, whose value so far is a Tuple(Nullable(Int64),
// Nullable(Float64)) (integerFoldType).
func (c *integerChain) fold(integer, value chplan.Expr, steps []integerChainStep, valuePosition bool) chplan.Expr {
	names := c.scope.names
	accParam, codeParam, intParam, valueParam := names.name(), names.name(), names.name(), names.name()
	element := func(i int) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{&chplan.BareIdent{Name: accParam}, &chplan.LitInt{V: int64(i)}}}
	}
	typed := func(integer, value chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnCast, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{integer, value}},
			&chplan.LitString{V: integerFoldType},
		}}
	}
	var codes []integerChainCode
	indexes := make([]chplan.Expr, len(steps))
	integers := make([]chplan.Expr, len(steps))
	values := make([]chplan.Expr, len(steps))
	for i, st := range steps {
		code := integerChainCode{op: st.op, flipped: st.flipped}
		index := slices.Index(codes, code)
		if index < 0 {
			index = len(codes)
			codes = append(codes, code)
		}
		indexes[i], integers[i], values[i] = &chplan.LitInt{V: int64(index)}, st.integer, st.value
	}
	body := func(code integerChainCode) chplan.Expr {
		li, ri := element(foldIntegerElement), chplan.Expr(&chplan.BareIdent{Name: intParam})
		lv, rv := element(foldValueElement), chplan.Expr(&chplan.BareIdent{Name: valueParam})
		if code.flipped {
			li, ri, lv, rv = ri, li, rv, lv
		}
		dividend := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(li)}}
		integer := integerOperation(code.op, li, ri, []chplan.Expr{dividend})
		float := floatStep(code.op, lv, rv, valuePosition)
		if code.op == chplan.OpPow {
			// The truncated float integerOperation computes is the
			// operation's value, and its integer value where an Int64 holds it.
			return typed(
				&chplan.FuncCall{Fn: chplan.FnAccurateCastOrNull, Args: []chplan.Expr{integer, &chplan.InlineString{V: int64Type}}},
				&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
					&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
					chplan.CloneExpr(integer),
					float,
				}},
			)
		}
		return typed(integer, &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
			&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
			float,
		}})
	}
	lambdaBody := body(codes[len(codes)-1])
	for code := len(codes) - 2; code >= 0; code-- {
		lambdaBody = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: codeParam}, Right: &chplan.LitInt{V: int64(code)}},
			body(codes[code]),
			lambdaBody,
		}}
	}
	params, arrays := []string{accParam}, []chplan.Expr(nil)
	if len(codes) > 1 {
		params, arrays = append(params, codeParam), append(arrays, compactArray(indexes))
	}
	params = append(params, intParam, valueParam)
	arrays = append(arrays, compactArray(integers), compactArray(values))
	args := append([]chplan.Expr{&chplan.Lambda{Params: params, Body: lambdaBody}}, arrays...)
	return &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: append(args, typed(integer, value))}
}
