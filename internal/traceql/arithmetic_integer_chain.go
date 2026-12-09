// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"math"
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// A run of a chain that repeats a period of at most maxChainPeriod
// operations is an unrolled fold (chainFold): each step of ClickHouse's
// arrayFold computes as many periods as its lambda holds within
// foldBodyElements AST elements and foldBodyDepth AST levels. A step of
// arrayFold costs a row about as much as twenty integer divisions, whatever
// its lambda computes, and the arrays it folds over are materialised for
// each row; each operation nests in the one before it, and ClickHouse
// refuses a statement deeper than max_ast_depth (1000 by default). A chain
// split into more than maxChainSegments runs is one fold over its operands
// instead, as each run's fold nests in the next one's.
const (
	foldBodyElements = 512
	foldBodyDepth    = 256
	maxChainPeriod   = 16
	maxChainSegments = 8
)

// maxPowerTreeOperations is the longest integer chain holding a `^` that
// lowerIntegerTree lowers; a longer one is lowerIntegerChain's. The tree
// nests a chain of `^`, which groups to the right, past ClickHouse's
// max_ast_depth from about 3,500 operations. Measured on chDB 26.5 over
// 20,000 spans, the chain lowering computed `.a ^ 1 ^ …` of 2,049
// operations in 0.4x the tree's wall, and 2,200 operations alternating `^ 2`
// and `% 5` in 0.11x.
const maxPowerTreeOperations = 2048

// The AST a function call or an operator costs ClickHouse's parser: an
// element, and two levels (the function and its argument list) above its
// arguments. The emitter writes a `%` as Go's math.Mod over its operands
// (chsql's emitGoModulo), about moduloASTElements elements over operands
// moduloASTDepth levels below it.
const (
	callASTDepth      = 2
	moduloASTElements = 300
	moduloASTDepth    = 10
)

// The types of a chain fold's value so far: an integer operation's and a
// float one's; and int64Type, which an integer `^`'s truncated float
// converts to.
const (
	nullableInt64Type   = "Nullable(Int64)"
	nullableFloat64Type = "Nullable(Float64)"
	int64Type           = "Int64"
)

// goIntOverflow is Go's conversion of a float64 that no int holds, NaN or
// an infinity included, to int on amd64, the platform reference Tempo runs
// on: intPow's int(math.Pow(…)) for a power past the int64 range.
const goIntOverflow = math.MinInt64

// integerChainStep is one operation of an integer chain: the value so far
// combined with an operand, `acc op operand`, or `operand op acc` when
// flipped.
type integerChainStep struct {
	chainCode
	operand chainOperand
}

// chainCode is the operator of a step and its direction, the distinct
// bodies of a chain's fold.
type chainCode struct {
	op      chplan.BinaryOp
	flipped bool
}

// chainOperand is a lowered operand of an integer chain: its integer and
// float values, and the key of the attribute it reads, "" for an integer
// literal or an intrinsic column, which is always an integer.
type chainOperand struct {
	integer, value chplan.Expr
	attribute      string
}

// chainReads is which of its operands' values a chain fold reads.
type chainReads int

const (
	readsInteger chainReads = iota
	readsValue
	readsBoth
)

// lowerIntegerChain lowers an integer arithmetic expression that is one
// chain (arithmeticSpine) of operations over attributes, intrinsic columns
// and integer literals, longer than lowerIntegerTree lowers
// (maxRegionedArithmeticOperations, or maxPowerTreeOperations for a chain
// holding a `^`), in arrayFolds over its operands (chainFold), in one lambda
// that reads each attribute once (arithmeticScope). An operation over two
// integers computes as BinaryOperation.execute does: Go's int64 arithmetic,
// Tempo's error for a `/` or `%` by zero, and for `x ^ y` int(math.Pow(y,
// x)) (integerPower); any other computes in float64.
//
// A chain over one attribute, read any number of times, is computed as
// lowerIntegerTree computes it: the operations before the attribute's first
// read are over integers alone, computed in integers; from there on every
// operation is over the attribute, so where its text is an integer the
// chain's value is the rest of the chain computed in integers, and anywhere
// else the rest computed in floats from the integer value so far. ClickHouse
// computes only the one of the two the span takes. A chain over more
// attributes computes, at each operation, the pair of its integer value and
// its float value (tupleChain).
//
// ok is false for an expression that is not one such chain, whose operands
// lowerIntegerTree lowers.
func lowerIntegerChain(b *traceql.BinaryOperation, s schema.Traces, value bool) (expr chplan.Expr, ok bool, err error) {
	spine, err := spineOf(b, func(o *traceql.BinaryOperation) bool { return isArithmeticTraceQLOp(o.Op) })
	if err != nil {
		return nil, true, err
	}
	powers := slices.ContainsFunc(spine.steps, func(st spineStep) bool { return st.op == chplan.OpPow })
	if len(spine.steps) <= maxRegionedArithmeticOperations && (!powers || len(spine.steps) <= maxPowerTreeOperations) {
		return nil, false, nil
	}
	c := &integerChain{s: s, value: value, scope: newArithmeticScope(&arithmeticNames{}), shared: true}
	first, ok, err := c.operand(spine.first)
	if err != nil || !ok {
		return nil, ok, err
	}
	var steps []integerChainStep
	for _, st := range spine.steps {
		if st.op == "" {
			// A negation is `0 - x`.
			zero := chainOperand{integer: &chplan.LitInt{V: 0}, value: &chplan.LitInt{V: 0}}
			for range st.negations {
				steps = append(steps, integerChainStep{chainCode{op: chplan.OpSub, flipped: true}, zero})
			}
			continue
		}
		x, ok, err := c.operand(st.operand)
		if err != nil || !ok {
			return nil, ok, err
		}
		steps = append(steps, integerChainStep{chainCode{op: st.op, flipped: st.flipped}, x})
	}
	if len(steps) > 1 && !steps[0].flipped && steps[1].flipped {
		// `first op x` is x under the flipped operation by first, so a chain
		// grouped to the right, such as a run of `^`, has one direction.
		first, steps[0] = steps[0].operand, integerChainStep{chainCode{op: steps[0].op, flipped: true}, first}
	}
	if len(c.attributes) > 1 {
		return c.scope.close(c.tupleChain(first, steps)), true, nil
	}
	read := slices.IndexFunc(steps, func(st integerChainStep) bool { return st.operand.attribute != "" })
	if first.attribute != "" {
		read = 0
	}
	if read < 0 {
		return c.scope.close(c.integerValue(first.integer, steps, nil)), true, nil
	}
	// The operations before the attribute read only literals and columns;
	// both branches read their value, bound once.
	// The prefix is bound in the scope itself, so it reads no array bound
	// there.
	c.shared = false
	prefix := c.integerValue(first.integer, steps[:read], nil)
	c.shared = true
	if read > 0 {
		prefix = c.scope.bind("", prefix)
	}
	isInt := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(c.attributeInteger)}}
	integer := &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{c.integerValue(prefix, steps[read:], []chplan.Expr{isInt})}}
	start := first.value
	if first.attribute == "" {
		start = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(prefix)}}
	}
	float := c.chainFold(start, steps[read:], nullableFloat64Type, readsValue, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		l, r := acc, x.value
		if code.flipped {
			l, r = r, l
		}
		return floatStep(code.op, l, r, c.value)
	})
	return c.scope.close(&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{chplan.CloneExpr(isInt), integer, float}}), true, nil
}

// integerChain is the state of one lowerIntegerChain lowering: the scope its
// attributes are read in, the keys of those attributes, the integer value of
// the last one read, and the arrays bound in the scope.
type integerChain struct {
	s                schema.Traces
	value            bool
	scope            *arithmeticScope
	attributes       []string
	attributeInteger chplan.Expr
	// shared binds each distinct array a codedFold folds over in scope once,
	// so the integer and the float folds of a chain over literals write
	// their arrays once; bound are those arrays and their parameters.
	shared bool
	bound  [][2]chplan.Expr
}

// operand lowers a chain's operand: an attribute's text parsed as an Int64
// and as a Float64, each read once in the chain's scope; an intrinsic
// column, which is its own integer value; an integer literal; or a run of
// unary minuses over one of those. ok is false for any other operand.
func (c *integerChain) operand(e traceql.FieldExpression) (x chainOperand, ok bool, err error) {
	if u, isUnary := asUnaryOperation(e); isUnary && u.Op == traceql.OpSub {
		inner, negations := unaryMinusRun(u)
		x, ok, err := c.operand(inner)
		if err != nil || !ok {
			return chainOperand{}, ok, err
		}
		x.integer, x.value = negated(x.integer, negations), negated(x.value, negations)
		return x, true, nil
	}
	if st, isStatic := fieldExprStatic(e); isStatic {
		if st.Type != traceql.TypeInt {
			return chainOperand{}, false, nil
		}
		lit, err := lowerStatic(st)
		if err != nil {
			return chainOperand{}, false, err
		}
		return chainOperand{integer: lit, value: chplan.CloneExpr(lit)}, true, nil
	}
	a, isAttr := fieldExprAttribute(e)
	if !isAttr {
		return chainOperand{}, false, nil
	}
	read, err := lowerAttributeValue(a, c.s)
	if err != nil {
		return chainOperand{}, false, err
	}
	if a.Intrinsic != traceql.IntrinsicNone {
		if _, column := read.(*chplan.ColumnRef); !column {
			return chainOperand{}, false, nil
		}
		return chainOperand{integer: read, value: chplan.CloneExpr(read)}, true, nil
	}
	parsed, ok := numericAttributeValue(read, chplan.FnToInt64OrNull)
	if !ok || attributeHasNoBacking(a, c.s) {
		return chainOperand{}, false, nil
	}
	key := a.String()
	if !slices.Contains(c.attributes, key) {
		c.attributes = append(c.attributes, key)
	}
	x = chainOperand{
		integer:   c.scope.bind("integer:"+key, parsed),
		value:     c.scope.bind("float:"+key, coerceFieldAccess(read)),
		attribute: key,
	}
	c.attributeInteger = x.integer
	return x, true, nil
}

// integerValue is the integer value of steps over the integer value acc,
// every operand an integer: a chainFold in Int64. A `/` or `%` by 0 fails
// the query with Tempo's error where isInt holds; in a chain whose operands
// are all non-zero literals it raises nothing.
func (c *integerChain) integerValue(acc chplan.Expr, steps []integerChainStep, isInt []chplan.Expr) chplan.Expr {
	raises := slices.ContainsFunc(steps, func(st integerChainStep) bool {
		lit, ok := st.operand.integer.(*chplan.LitInt)
		return st.flipped || !ok || lit.V == 0
	})
	return c.chainFold(acc, steps, nullableInt64Type, readsInteger, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		l, r := acc, x.integer
		if code.flipped {
			l, r = r, l
		}
		if code.op == chplan.OpPow {
			// Both operands are integers here.
			return &chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{integerPower(l, r), goIntOverflowValue()}}
		}
		conds := isInt
		if !raises {
			conds = nil
		}
		return chainIntegerOperation(code.op, l, r, conds, raises)
	})
}

// chainIntegerOperation is integerOperation's int∘int arithmetic over l and
// r for an operation other than `^`, raising Tempo's error for a `/` or `%`
// by 0 where every isInt holds when raises. A `/` or `%` by a divisor other
// than a literal is Go's: math.MinInt64 / -1 wraps to math.MinInt64 and
// math.MinInt64 % -1 is 0, where ClickHouse fails over a divisor column of
// -1, so a divisor of -1 divides by 1 and negates.
func chainIntegerOperation(op chplan.BinaryOp, l, r chplan.Expr, isInt []chplan.Expr, raises bool) chplan.Expr {
	if op != chplan.OpDiv && op != chplan.OpMod {
		return integerOperation(op, l, r, isInt)
	}
	fn, message := chplan.FnIntDiv, DivisionByZeroMessage
	if op == chplan.OpMod {
		fn, message = chplan.FnModulo, ModuloByZeroMessage
	}
	if _, literal := r.(*chplan.LitInt); literal && !raises {
		return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{l, r}}
	}
	divisor := r
	if raises {
		divisor = nonZeroDivisor(r, isInt, message)
	}
	minusOne := func() chplan.Expr {
		return &chplan.Binary{Op: chplan.OpEq, Left: chplan.CloneExpr(divisor), Right: &chplan.LitInt{V: -1}}
	}
	safe := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{minusOne(), &chplan.LitInt{V: 1}, chplan.CloneExpr(divisor)}}
	result := chplan.Expr(&chplan.FuncCall{Fn: fn, Args: []chplan.Expr{l, safe}})
	if op == chplan.OpDiv {
		sign := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{minusOne(), &chplan.LitInt{V: -1}, &chplan.LitInt{V: 1}}}
		result = &chplan.Binary{Op: chplan.OpMul, Left: result, Right: sign}
	}
	return result
}

// integerPower is `l ^ r` over two integers as an Int64: intPow(r, l), the
// truncated float of ClickHouse's pow that integerOperation computes (which
// rounds past 2^53 where Go's math.Pow may not, #4743), NULL where no Int64
// holds it or an operand is NULL.
func integerPower(l, r chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnAccurateCastOrNull, Args: []chplan.Expr{
		integerOperation(chplan.OpPow, l, r, nil), &chplan.InlineString{V: int64Type},
	}}
}

// goIntOverflowValue is goIntOverflow as an Int64.
func goIntOverflowValue() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToInt64, Args: []chplan.Expr{&chplan.LitInt{V: goIntOverflow}}}
}

// tupleChain is the float value of a chain over more than one attribute,
// from first: a chainFold whose value so far is a Tuple(Nullable(Int64),
// Nullable(Float64)) (integerFoldType) of the integer value, NULL where an
// operand under it is not an integer, and the float value, as an
// integerFold's. An operation over two integers computes as integerValue
// computes it, raising Tempo's error for a `/` or `%` by zero; any other
// computes as the float lowering does over the float values.
func (c *integerChain) tupleChain(first chainOperand, steps []integerChainStep) chplan.Expr {
	tuple := func(integer, value chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{integer, value}}
	}
	fold := c.chainFold(tuple(first.integer, first.value), steps, integerFoldType, readsBoth, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		element := func(i int) chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{chplan.CloneExpr(acc), &chplan.LitInt{V: int64(i)}}}
		}
		li, ri, lv, rv := element(foldIntegerElement), x.integer, element(foldValueElement), x.value
		if code.flipped {
			li, ri, lv, rv = ri, li, rv, lv
		}
		isInteger := func(e chplan.Expr) chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(e)}}
		}
		var integer chplan.Expr
		if code.op == chplan.OpPow {
			integer = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
				&chplan.Binary{Op: chplan.OpAnd, Left: isInteger(li), Right: isInteger(ri)},
				&chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{integerPower(li, ri), goIntOverflowValue()}},
				&chplan.LitNull{},
			}}
		} else {
			integer = chainIntegerOperation(code.op, li, ri, []chplan.Expr{isInteger(li)}, true)
		}
		return tuple(integer, &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			isInteger(integer), &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(integer)}}, floatStep(code.op, lv, rv, c.value),
		}})
	})
	return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{fold, &chplan.LitInt{V: foldValueElement}}}
}

// chainFold is the value acc takes under steps, of type typ, each step
// computed by step over the value so far and the values reads of the step's
// operand.
//
// A run of steps that repeats one period of at most maxChainPeriod steps
// (chainSegments), such as one operation by one operand, is an arrayFold
// over an array of one byte for each group of its steps: each step of the
// fold computes a whole number of periods, nested in its lambda with each
// operand written in place, as many as foldBodyElements AST elements and
// foldBodyDepth AST levels hold, and a fold of one step computes the steps
// past its last whole group. A step that reads the value so far more than
// once reads it bound, as the parameter of a lambda over a one-element
// array, so that the nesting writes it once. Any other run, a period whose
// steps alone pass those bounds, and a chain of more than maxChainSegments
// runs are each one arrayFold over the steps' operands and distinct codes,
// whose lambda computes step for each code (codedFold).
func (c *integerChain) chainFold(acc chplan.Expr, steps []integerChainStep, typ string, reads chainReads, step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) chplan.Expr {
	if len(steps) == 0 {
		return acc
	}
	typed := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnCast, Args: []chplan.Expr{e, &chplan.LitString{V: typ}}}
	}
	segs := chainSegments(steps)
	if len(segs) > maxChainSegments {
		return c.codedFold(acc, steps, typed, reads, step)
	}
	bound := c.boundStep(step)
	for _, seg := range segs {
		run := steps[seg.start:seg.end]
		elements, levels := 0, 0
		for _, st := range run[:seg.period] {
			e, l := stepAST(bound(st.chainCode, &chplan.BareIdent{Name: c.scope.names.name()}, st.operand))
			elements, levels = elements+e, levels+l
		}
		if seg.period == 0 || elements > foldBodyElements || levels > foldBodyDepth {
			acc = c.codedFold(acc, run, typed, reads, step)
			continue
		}
		unroll := seg.period * min(foldBodyElements/elements, foldBodyDepth/levels)
		groups := len(run) / unroll
		if groups > 0 {
			acc = c.unrolledFold(acc, run[:unroll], groups, typed, bound)
		}
		if rest := run[groups*unroll:]; len(rest) > 0 {
			acc = c.unrolledFold(acc, rest, 1, typed, bound)
		}
	}
	return acc
}

// boundStep is step reading the value so far once: as itself where step
// reads it once, and otherwise bound to the parameter of a lambda over a
// one-element array (arithmeticScope).
func (c *integerChain) boundStep(step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
	return func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		param := &chplan.BareIdent{Name: c.scope.names.name()}
		reads := 0
		chplan.InspectExpr(step(code, param, x), func(n chplan.Expr) bool {
			if id, ok := n.(*chplan.BareIdent); ok && id.Name == param.Name {
				reads++
			}
			return true
		})
		if reads <= 1 {
			return step(code, acc, x)
		}
		scope := newArithmeticScope(c.scope.names)
		return scope.close(step(code, scope.bind("", acc), x))
	}
}

// unrolledFold is the arrayFold of groups steps, each computing steps in
// turn, nested in its lambda with each operand written in place, over an
// array of groups bytes.
func (c *integerChain) unrolledFold(acc chplan.Expr, steps []integerChainStep, groups int, typed func(chplan.Expr) chplan.Expr, step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) chplan.Expr {
	accParam := c.scope.names.name()
	body := chplan.Expr(&chplan.BareIdent{Name: accParam})
	for _, st := range steps {
		x := st.operand
		x.integer, x.value = chplan.CloneExpr(x.integer), chplan.CloneExpr(x.value)
		body = step(st.chainCode, body, x)
	}
	counter := &chplan.FuncCall{Fn: chplan.FnArrayWithConstant, Args: []chplan.Expr{&chplan.LitInt{V: int64(groups)}, &chplan.LitInt{V: 0}}}
	lambda := &chplan.Lambda{Params: []string{accParam, c.scope.names.name()}, Body: typed(body)}
	return &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: []chplan.Expr{lambda, counter, typed(acc)}}
}

// codedFold is one arrayFold over steps' codes and the values reads of
// their operands: its lambda computes step for each of their distinct codes,
// chosen by the code's index.
func (c *integerChain) codedFold(acc chplan.Expr, steps []integerChainStep, typed func(chplan.Expr) chplan.Expr, reads chainReads, step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) chplan.Expr {
	names := c.scope.names
	var codes []chainCode
	indexes := make([]chplan.Expr, len(steps))
	integers := make([]chplan.Expr, len(steps))
	values := make([]chplan.Expr, len(steps))
	for i, st := range steps {
		index := slices.Index(codes, st.chainCode)
		if index < 0 {
			index = len(codes)
			codes = append(codes, st.chainCode)
		}
		indexes[i], integers[i], values[i] = &chplan.LitInt{V: int64(index)}, st.operand.integer, st.operand.value
	}
	accParam, codeParam := names.name(), names.name()
	params, arrays := []string{accParam}, []chplan.Expr(nil)
	if len(codes) > 1 {
		params, arrays = append(params, codeParam), append(arrays, c.array(indexes))
	}
	if reads == readsBoth && !slices.ContainsFunc(steps, func(st integerChainStep) bool { return !st.operand.integer.Equal(st.operand.value) }) {
		// Over literals and columns an operand's float value is its integer
		// value.
		reads = readsInteger
	}
	intParam, valueParam := names.name(), names.name()
	if reads != readsValue {
		params, arrays = append(params, intParam), append(arrays, c.array(integers))
	}
	if reads != readsInteger {
		params, arrays = append(params, valueParam), append(arrays, c.array(values))
	}
	operand := func() chainOperand {
		x := chainOperand{integer: &chplan.BareIdent{Name: intParam}, value: &chplan.BareIdent{Name: valueParam}}
		switch reads {
		case readsInteger:
			x.value = &chplan.BareIdent{Name: intParam}
		case readsValue:
			x.integer = &chplan.BareIdent{Name: valueParam}
		}
		return x
	}
	body := step(codes[len(codes)-1], &chplan.BareIdent{Name: accParam}, operand())
	for code := len(codes) - 2; code >= 0; code-- {
		body = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: codeParam}, Right: &chplan.LitInt{V: int64(code)}},
			step(codes[code], &chplan.BareIdent{Name: accParam}, operand()),
			body,
		}}
	}
	args := append([]chplan.Expr{&chplan.Lambda{Params: params, Body: typed(body)}}, arrays...)
	return &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: append(args, typed(acc))}
}

// array is elems written compactly (compactArray): when shared, and when it
// reads no attribute, bound in the chain's scope once for every fold that
// folds over it.
func (c *integerChain) array(elems []chplan.Expr) chplan.Expr {
	arr := compactArray(elems)
	readsScope := false
	chplan.InspectExpr(arr, func(e chplan.Expr) bool {
		_, param := e.(*chplan.BareIdent)
		readsScope = readsScope || param
		return !readsScope
	})
	if !c.shared || readsScope {
		// An array over the scope's parameters is written in its lambda.
		return arr
	}
	for _, b := range c.bound {
		if b[0].Equal(arr) {
			return chplan.CloneExpr(b[1])
		}
	}
	ref := c.scope.bind("", arr)
	c.bound = append(c.bound, [2]chplan.Expr{arr, ref})
	return chplan.CloneExpr(ref)
}

// chainSegment is a run of a chain's steps, steps[start:end], that repeats
// a period of period steps, or that repeats none when period is 0.
type chainSegment struct{ start, end, period int }

// chainSegments splits steps into runs that each repeat one period of at
// most maxChainPeriod steps, at least two periods and compactArrayRun steps
// long and the longest such run starting there, and runs that repeat none
// between them, split where operands start or stop reading an attribute, so
// that a run over literals folds over one array of them (codedFold).
func chainSegments(steps []integerChainStep) []chainSegment {
	same := func(i, j int) bool {
		a, b := steps[i], steps[j]
		return a.chainCode == b.chainCode && a.operand.integer.Equal(b.operand.integer) && a.operand.value.Equal(b.operand.value)
	}
	var segs []chainSegment
	for i := 0; i < len(steps); {
		best := chainSegment{start: i, end: i}
		for period := 1; period <= maxChainPeriod && i+period <= len(steps); period++ {
			end := i + period
			for end < len(steps) && same(end, end-period) {
				end++
			}
			if n := end - i; n >= 2*period && n >= compactArrayRun && n > best.end-best.start {
				best = chainSegment{start: i, end: end, period: period}
			}
			if best.end == len(steps) {
				break
			}
		}
		if best.period == 0 {
			if n := len(segs); n > 0 && segs[n-1].period == 0 && (steps[i].operand.attribute == "") == (steps[i-1].operand.attribute == "") {
				segs[n-1].end = i + 1
			} else {
				segs = append(segs, chainSegment{start: i, end: i + 1})
			}
			i++
			continue
		}
		segs = append(segs, best)
		i = best.end
	}
	return segs
}

// stepAST is the AST elements one step, step, costs ClickHouse's parser, and
// the AST levels it nests the value so far under.
func stepAST(step chplan.Expr) (elements, levels int) {
	var depth func(e chplan.Expr) int
	depth = func(e chplan.Expr) int {
		elements++
		level, children := callASTDepth, []chplan.Expr(nil)
		switch n := e.(type) {
		case *chplan.FuncCall:
			children = n.Args
		case *chplan.Lambda:
			children = []chplan.Expr{n.Body}
		case *chplan.Binary:
			children = []chplan.Expr{n.Left, n.Right}
			if n.Op == chplan.OpMod {
				elements += moduloASTElements
				level = moduloASTDepth
			}
		}
		below := 0
		for _, child := range children {
			below = max(below, depth(child))
		}
		return below + level
	}
	return elements, max(1, depth(step))
}
