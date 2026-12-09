// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// An unrolled fold (unrolledFold) computes as many operations in one step of
// ClickHouse's arrayFold as its lambda holds within foldBodyElements AST
// elements and foldBodyDepth AST levels, and at most maxFoldUnroll. A step of
// arrayFold costs about 25 ns a row whatever its lambda computes, about
// twenty integer divisions, and the arrays it folds over are materialised
// for each row. Each operation nests in the one before it, and ClickHouse
// refuses a statement deeper than max_ast_depth (1000 by default).
const (
	foldBodyElements = 512
	foldBodyDepth    = 256
	maxFoldUnroll    = 128
)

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

// The types of a chain fold's value so far, an integer operation's and a
// float one's, which an integer `^`'s truncated float (integerOperation) is
// too; and int64Type, which such a `^` converts to where an Int64 holds it.
const (
	nullableInt64Type   = "Nullable(Int64)"
	nullableFloat64Type = "Nullable(Float64)"
	int64Type           = "Int64"
)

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

// lowerIntegerChain lowers an integer arithmetic expression that is one
// chain (arithmeticSpine) of more than maxRegionedArithmeticOperations
// operations over attributes, intrinsic columns and integer literals, in
// arrayFolds over its operands, in one lambda that reads each attribute once
// (arithmeticScope).
//
// A chain over one attribute, read any number of times, is computed as
// lowerIntegerTree computes it: the operations before the attribute's first
// read are over integers alone, computed in integers; from there on every
// operation is over the attribute, so where its text is an integer the
// chain's value is the rest of the chain computed in integers, and anywhere
// else the rest computed in floats from the integer value so far. Each is a
// fold over the operands (integerChainFolds, chainFold), and ClickHouse
// computes only the one the span takes. A chain over more attributes is one
// fold whose value so far is the integer value and the float value
// (tupleChain).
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
	c := &integerChain{s: s, value: value, scope: newArithmeticScope(&arithmeticNames{})}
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
		integer, _ := c.integerChainFolds(first.integer, false, steps, nil)
		return c.scope.close(integer), true, nil
	}
	// The operations before the attribute read only literals and columns;
	// both branches read their value, bound once.
	prefix, prefixPower := c.integerChainFolds(first.integer, false, steps[:read], nil)
	if read > 0 {
		prefix = c.scope.bind("", prefix)
	}
	isInt := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(c.attributeInteger)}}
	integer, power := c.integerChainFolds(prefix, prefixPower, steps[read:], []chplan.Expr{isInt})
	if !power {
		integer = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{integer}}
	}
	start := first.value
	if first.attribute == "" {
		start = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(prefix)}}
	}
	float := c.chainFold(start, steps[read:], nullableFloat64Type, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		l, r := acc, x.value
		if code.flipped {
			l, r = r, l
		}
		return floatStep(code.op, l, r, c.value)
	})
	return c.scope.close(&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{chplan.CloneExpr(isInt), integer, float}}), true, nil
}

// integerChain is the state of one lowerIntegerChain lowering: the scope its
// attributes are read in, the keys of those attributes, and the integer
// value of the last one read.
type integerChain struct {
	s                schema.Traces
	value            bool
	scope            *arithmeticScope
	attributes       []string
	attributeInteger chplan.Expr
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

// integerChainFolds is the integer value of steps over the integer value
// acc, which is the truncated float of a `^` when power: folds over runs of
// operations of one kind, the integer `^` computing in Float64 and the
// others in Int64. A `/` or `%` by 0 fails the query with Tempo's error
// where isInt holds. power reports whether the value is a `^`'s.
func (c *integerChain) integerChainFolds(acc chplan.Expr, power bool, steps []integerChainStep, isInt []chplan.Expr) (chplan.Expr, bool) {
	for i := 0; i < len(steps); {
		runPower := steps[i].op == chplan.OpPow
		end := i
		for end < len(steps) && (steps[end].op == chplan.OpPow) == runPower {
			end++
		}
		typ := nullableInt64Type
		switch {
		case runPower && !power:
			typ, acc = nullableFloat64Type, &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{acc}}
		case runPower:
			typ = nullableFloat64Type
		case power:
			// Tempo's int(math.Pow(…)) where an Int64 holds it.
			acc = &chplan.FuncCall{Fn: chplan.FnAccurateCastOrNull, Args: []chplan.Expr{acc, &chplan.InlineString{V: int64Type}}}
		}
		// Over divisors that are all non-zero literals, a `/` or `%` raises
		// nothing.
		raises := slices.ContainsFunc(steps[i:end], func(st integerChainStep) bool {
			lit, ok := st.operand.integer.(*chplan.LitInt)
			return st.flipped || !ok || lit.V == 0
		})
		acc = c.chainFold(acc, steps[i:end], typ, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
			l, r := acc, x.integer
			if code.flipped {
				l, r = r, l
			}
			if !raises {
				switch code.op {
				case chplan.OpDiv:
					return &chplan.FuncCall{Fn: chplan.FnIntDiv, Args: []chplan.Expr{l, r}}
				case chplan.OpMod:
					return &chplan.FuncCall{Fn: chplan.FnModulo, Args: []chplan.Expr{l, r}}
				}
			}
			return integerOperation(code.op, l, r, isInt)
		})
		power, i = runPower, end
	}
	return acc, power
}

// tupleChain is the float value of a chain over more than one attribute,
// from first: a chainFold whose value so far is a Tuple(Nullable(Int64),
// Nullable(Float64)) (integerFoldType) of the integer value, NULL where an
// operand under it is not an integer, and the float value, as an
// integerFold's. An operation over two integers computes as integerOperation
// does, raising Tempo's error for a `/` or `%` by zero; any other computes
// as the float lowering does over the float values. An integer `^` over two
// integers is the truncated float integerOperation computes, whose integer
// value is NULL where an Int64 cannot hold it.
func (c *integerChain) tupleChain(first chainOperand, steps []integerChainStep) chplan.Expr {
	tuple := func(integer, value chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{integer, value}}
	}
	fold := c.chainFold(tuple(first.integer, first.value), steps, integerFoldType, func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr {
		element := func(i int) chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{chplan.CloneExpr(acc), &chplan.LitInt{V: int64(i)}}}
		}
		li, ri, lv, rv := element(foldIntegerElement), x.integer, element(foldValueElement), x.value
		if code.flipped {
			li, ri, lv, rv = ri, li, rv, lv
		}
		dividend := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(li)}}
		integer := integerOperation(code.op, li, ri, []chplan.Expr{dividend})
		float := floatStep(code.op, lv, rv, c.value)
		isInteger := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}}
		if code.op == chplan.OpPow {
			return tuple(
				&chplan.FuncCall{Fn: chplan.FnAccurateCastOrNull, Args: []chplan.Expr{integer, &chplan.InlineString{V: int64Type}}},
				&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{isInteger, chplan.CloneExpr(integer), float}},
			)
		}
		return tuple(integer, &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			isInteger, &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(integer)}}, float,
		}})
	})
	return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{fold, &chplan.LitInt{V: foldValueElement}}}
}

// chainFold is the value acc takes under steps, of type typ, each step
// computed by step over the value so far and the step's operand.
//
// A run of steps that repeats one period of at most maxFoldUnroll steps
// (chainSegments), such as one operation by one operand, is an arrayFold
// over an array of one byte for each group of its steps: each step of the
// fold computes a whole number of periods, nested in its lambda with each
// operand written in place, as many as foldBodyElements AST elements and
// foldBodyDepth AST levels hold, and a fold of one step computes the steps
// past its last whole group. A step that reads the value so far more than once reads it
// bound, as the parameter of a lambda over a one-element array, so that the
// nesting writes it once. Any other run is one arrayFold over the steps'
// operands and their distinct codes, whose lambda computes step for each
// code, written compactly (compactArray).
func (c *integerChain) chainFold(acc chplan.Expr, steps []integerChainStep, typ string, step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) chplan.Expr {
	if len(steps) == 0 {
		return acc
	}
	typed := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnCast, Args: []chplan.Expr{e, &chplan.LitString{V: typ}}}
	}
	bound := c.boundStep(step)
	for _, seg := range chainSegments(steps) {
		run := steps[seg.start:seg.end]
		if seg.period == 0 {
			acc = c.codedFold(acc, run, typed, step)
			continue
		}
		elements, levels := 0, 0
		for _, st := range run[:seg.period] {
			e, l := stepAST(bound(st.chainCode, &chplan.BareIdent{Name: c.scope.names.name()}, st.operand))
			elements, levels = elements+e, levels+l
		}
		unroll := seg.period * max(1, min(foldBodyElements/elements, foldBodyDepth/levels, maxFoldUnroll/seg.period))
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
		body := step(code, param, x)
		reads := 0
		chplan.InspectExpr(body, func(n chplan.Expr) bool {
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

// codedFold is one arrayFold over steps' codes and operands: its lambda
// computes step for each of their distinct codes, chosen by the code's
// index, and reads each operand's integer and float values.
func (c *integerChain) codedFold(acc chplan.Expr, steps []integerChainStep, typed func(chplan.Expr) chplan.Expr, step func(code chainCode, acc chplan.Expr, x chainOperand) chplan.Expr) chplan.Expr {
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
	accParam, codeParam, intParam, valueParam := names.name(), names.name(), names.name(), names.name()
	x := chainOperand{integer: &chplan.BareIdent{Name: intParam}, value: &chplan.BareIdent{Name: valueParam}}
	body := step(codes[len(codes)-1], &chplan.BareIdent{Name: accParam}, x)
	for code := len(codes) - 2; code >= 0; code-- {
		body = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: codeParam}, Right: &chplan.LitInt{V: int64(code)}},
			step(codes[code], &chplan.BareIdent{Name: accParam}, x),
			body,
		}}
	}
	params, arrays := []string{accParam}, []chplan.Expr(nil)
	if len(codes) > 1 {
		params, arrays = append(params, codeParam), append(arrays, compactArray(indexes))
	}
	params, arrays = append(params, intParam, valueParam), append(arrays, compactArray(integers), compactArray(values))
	args := append([]chplan.Expr{&chplan.Lambda{Params: params, Body: typed(body)}}, arrays...)
	return &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: append(args, typed(acc))}
}

// chainSegment is a run of a chain's steps, steps[start:end], that repeats
// a period of period steps, or that repeats none when period is 0.
type chainSegment struct{ start, end, period int }

// chainSegments splits steps into runs that each repeat one period of at
// most maxFoldUnroll steps, the longest that one starting there does and at
// least two periods and compactArrayRun steps long, and runs that repeat
// none between them.
func chainSegments(steps []integerChainStep) []chainSegment {
	same := func(i, j int) bool {
		a, b := steps[i], steps[j]
		return a.chainCode == b.chainCode && a.operand.integer.Equal(b.operand.integer) && a.operand.value.Equal(b.operand.value)
	}
	var segs []chainSegment
	loose := func(end int) {
		if n := len(segs); n > 0 && segs[n-1].period == 0 {
			segs[n-1].end = end
			return
		}
		start := 0
		if n := len(segs); n > 0 {
			start = segs[n-1].end
		}
		segs = append(segs, chainSegment{start: start, end: end})
	}
	for i := 0; i < len(steps); {
		best := chainSegment{start: i, end: i}
		for period := 1; period <= maxFoldUnroll && i+period <= len(steps); period++ {
			end := i + period
			for end < len(steps) && same(end, end-period) {
				end++
			}
			if end-i > best.end-best.start {
				best = chainSegment{start: i, end: end, period: period}
			}
			if best.end == len(steps) {
				break
			}
		}
		if n := best.end - best.start; n < 2*best.period || n < compactArrayRun {
			loose(i + 1)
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
