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

// maxArithmeticScopeNodes is the most plan expression nodes the values an
// integer expression carries between its operations (integerTree) may hold
// before the lowering binds them in a region of their own
// (arithmeticScope). An operation reads some of them twice: a divisor, the
// integer predicates and the divisors its raise follows, and the integer
// value it reads in a float context as well. So the values grow faster than the expression, and
// binding them past this size keeps the plan linear.
const maxArithmeticScopeNodes = 128

// lowerIntegerTree lowers an integer arithmetic expression of more than
// maxInlineArithmeticOperators operators (lowerIntegerArithmetic) to the
// value lowerIntegerArithmetic's nested lowering computes, in plan and SQL
// linear in the expression.
//
// The nested lowering repeats each operation's operands: its integer value
// both in the integer result and in the float branch of every operation
// above it, and each operand's integer predicates at every operation. Here
// every operation is lowered once to its integer value, NULL where an
// attribute under it is not an integer. Its float value, what the operation
// computes on a span where one is not, is the float lowering of the
// expression (floatArithmetic), apart from an operation whose integer value
// can be read in a float context: one below an operation that reads an
// attribute it does not. There the float value is
// `if(<every attribute under it is an integer>, <its integer value>, <its
// float operation>)`. A chain over one attribute reads its integer value
// once, at the top, beside the float lowering of the whole chain.
//
// A `/` or `%` by zero fails the query with Tempo's error where both
// operands are integers. In an expression of `/` alone, or of `%` alone, a
// divisor other than a non-zero literal is made NULL where it is 0, and the
// error is raised where the integer value leaves the integers: an integer
// value that is NULL although every attribute under it is an integer was
// divided by zero on the way. In an expression with both, each operation
// raises its own error where every attribute under its dividend is an
// integer and its divisor 0, as integerOperation raises it. That raise reads
// the divisor and the divisors that raise under the dividend, so ClickHouse
// evaluates it after every raise under both operands, as Tempo raises the
// error of an operation after evaluating both of them.
//
// ok is false when an operand is not one lowerIntegerOperand lowers, which
// keeps the float lowering for the whole expression, as
// lowerIntegerArithmetic keeps it.
func lowerIntegerTree(b *traceql.BinaryOperation, s schema.Traces, value bool) (expr chplan.Expr, ok bool, err error) {
	t := &integerTree{
		s:       s,
		value:   value,
		names:   &arithmeticNames{},
		attrIDs: map[traceql.Attribute]int{},
		attrs:   map[*traceql.BinaryOperation][]int{},
		growth:  map[*traceql.BinaryOperation]bool{},
		pure:    map[*traceql.BinaryOperation]bool{},

		integerPredicates: map[int]conjunct{},
	}
	var divides, modulos bool
	if !t.analyze(b, &divides, &modulos) {
		return nil, false, nil
	}
	attrs := t.attrs[b]
	if t.mark(b, len(attrs)) {
		// Where an operation's integer value can be read in a float context,
		// the float values are computed in a fold (integerFold), which raises
		// nothing, and each operation raises its own error.
		switch {
		case divides && !modulos:
			t.deferred = DivisionByZeroMessage
		case modulos && !divides:
			t.deferred = ModuloByZeroMessage
		}
	}
	root, ok, err := t.lower(b)
	if err != nil || !ok {
		return nil, ok, err
	}
	if len(attrs) > 0 && root.value == nil && root.pending == nil && root.scope != nil {
		// The float value is the float lowering of the whole expression, and
		// the integer value a region's lambda: each is written where the
		// if() reads it, so ClickHouse computes each only on the spans its
		// branch takes.
		v, err := t.valueOf(&intValue{expr: b})
		if err != nil {
			return nil, true, err
		}
		preds := make([]conjunct, len(attrs))
		for i, id := range attrs {
			preds[i] = t.integerPredicates[id]
		}
		integer := root.scope.close(t.checked(root.integer, root.conj))
		return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			conjunction(preds),
			&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{integer}},
			v,
		}}, true, nil
	}
	result := t.checked(chplan.CloneExpr(root.integer), nil)
	if len(attrs) > 0 {
		v, err := t.valueOf(root)
		if err != nil {
			return nil, true, err
		}
		result = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			conjunction(root.conj),
			&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{t.checked(root.integer, root.conj)}},
			v,
		}}
	}
	if root.scope == nil {
		return result, true, nil
	}
	return root.scope.close(result), true, nil
}

// folds reports whether b, of operator op over l, is computed in an
// integerFold: an operation the fold computes as the integer lowering does
// (any but `^`, whose integer value is a float), whose float value is not
// the float lowering of its subtree, that is a `%`, reads an integer value
// in a float context, or is over a fold. One over no attribute is always an
// integer, and its float value is its integer one.
func (t *integerTree) folds(b *traceql.BinaryOperation, op chplan.BinaryOp, l *intValue) bool {
	if t.pure[b] || op == chplan.OpPow || len(t.attrs[b]) == 0 {
		return false
	}
	return op == chplan.OpMod || t.growth[b] || l.pending != nil
}

// integerTree is the state of one lowerIntegerTree lowering.
type integerTree struct {
	s     schema.Traces
	value bool
	names *arithmeticNames
	// attrIDs numbers the attributes the expression reads; attrs is the set
	// of them under each operation, sorted.
	attrIDs map[traceql.Attribute]int
	attrs   map[*traceql.BinaryOperation][]int
	// growth marks each `/`, `%` or `^` whose integer value can be read in a
	// float context, and pure each operation with no such operation in its
	// subtree, whose float value is the float lowering of the subtree.
	growth map[*traceql.BinaryOperation]bool
	pure   map[*traceql.BinaryOperation]bool
	// integerPredicates holds each attribute's integer predicate, written
	// in place.
	integerPredicates map[int]conjunct
	// deferred is the error a divisor other than a non-zero literal raises
	// where the integer value leaves the integers, or "" when each operation
	// raises its own.
	deferred string
}

// intValue is a lowered operand of integer arithmetic: its integer value,
// NULL where an attribute under it is not an integer; its float value, or
// nil for the float lowering of expr, computed where it is read
// (integerTree.valueOf); the integer predicates of the attributes under it;
// those attributes, sorted. Its expressions are written over scope's
// parameters, or in place when scope is nil, and nest depth operations since
// it was last bound.
type intValue struct {
	expr    traceql.FieldExpression
	integer chplan.Expr
	value   chplan.Expr
	conj    []conjunct
	attrs   []int
	scope   *arithmeticScope
	depth   int
	// raised are divisors under x that raise their own error, written in
	// x's scope, which an operation over x reads to raise after them.
	raised []chplan.Expr
	// pending is x's float value while it is a fold the operation above x
	// may extend; value is nil then.
	pending *pendingFold
	// leaf is the key of an attribute or intrinsic read, and columns whether
	// the expressions read a column at all.
	leaf    string
	columns bool
}

// pendingFold is a float value computed as the fold integerFold writes from
// integer and value over its operations, kept open for further ones. ops are
// the distinct operators so far; the operations of regions the fold has
// passed through are carried as the arrays of their operator indexes,
// integer operands and float operands (each nil before the first region
// closes), and those of the current region are steps.
type pendingFold struct {
	integer, value          chplan.Expr
	ops                     []chplan.BinaryOp
	codes, integers, values chplan.Expr
	steps                   []integerFoldStep
}

// arrays are the fold's operator indexes, integer operands and float
// operands: the carried arrays followed by the current region's steps.
func (f *pendingFold) arrays() (codes, integers, values chplan.Expr) {
	stepCodes := make([]chplan.Expr, len(f.steps))
	stepIntegers := make([]chplan.Expr, len(f.steps))
	stepValues := make([]chplan.Expr, len(f.steps))
	for i, st := range f.steps {
		stepCodes[i] = &chplan.LitInt{V: int64(slices.Index(f.ops, st.op))}
		stepIntegers[i], stepValues[i] = st.integer, st.value
	}
	join := func(carried chplan.Expr, step []chplan.Expr) chplan.Expr {
		arr := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnArray, Args: step})
		switch {
		case carried == nil:
			return arr
		case len(step) == 0:
			return carried
		}
		return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{carried, arr}}
	}
	return join(f.codes, stepCodes), join(f.integers, stepIntegers), join(f.values, stepValues)
}

// integerFoldStep is one operation of an integerFold, by an operand whose
// integer and float values are integer and value.
type integerFoldStep struct {
	op             chplan.BinaryOp
	integer, value chplan.Expr
}

// integerFoldType is the type of an integerFold's value so far: the integer
// value and the float one.
const integerFoldType = "Tuple(Nullable(Int64), Nullable(Float64))"

// The positions of the integer and the float value in an integerFold's
// value so far.
const (
	foldIntegerElement = iota + 1
	foldValueElement
)

// integerFold is the float value of a left-nested run of operations over an
// operation whose integer and float values are integer and value: one
// arrayFold over the run's operands, whose value so far is both. Each step
// computes the operation's integer value as integerOperation does, NULL
// where an operand is not an integer or a divisor is 0, and its float value:
// the integer one where it is an integer, otherwise the float operation over
// the float values. Its lambda writes each operator once, so the modulo
// emulation is written once for the run. It raises nothing: the integer
// value of the run (integerTree.integerOperation) raises its errors.
func (t *integerTree) integerFold(f *pendingFold) chplan.Expr {
	accParam, opParam, intParam, valueParam := t.names.name(), t.names.name(), t.names.name(), t.names.name()
	acc := &chplan.BareIdent{Name: accParam}
	element := func(i int) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{chplan.CloneExpr(acc), &chplan.LitInt{V: int64(i)}}}
	}
	byOperator := func(step func(chplan.BinaryOp) chplan.Expr) chplan.Expr {
		body := step(f.ops[len(f.ops)-1])
		for code := len(f.ops) - 2; code >= 0; code-- {
			body = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
				&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: opParam}, Right: &chplan.LitInt{V: int64(code)}},
				step(f.ops[code]),
				body,
			}}
		}
		return body
	}
	integer := byOperator(func(op chplan.BinaryOp) chplan.Expr {
		x := chplan.Expr(&chplan.BareIdent{Name: intParam})
		if op == chplan.OpDiv || op == chplan.OpMod {
			fn := chplan.FnIntDiv
			if op == chplan.OpMod {
				fn = chplan.FnModulo
			}
			return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{element(foldIntegerElement), &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{x, &chplan.LitInt{V: 0}}}}}
		}
		return &chplan.Binary{Op: op, Left: element(foldIntegerElement), Right: x}
	})
	float := byOperator(func(op chplan.BinaryOp) chplan.Expr {
		return floatStep(op, element(foldValueElement), &chplan.BareIdent{Name: valueParam}, t.value)
	})
	value := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
		&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
		float,
	}}
	typed := func(integer, value chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnCast, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{integer, value}},
			&chplan.LitString{V: integerFoldType},
		}}
	}
	codes, integers, values := f.arrays()
	lambda := &chplan.Lambda{Params: []string{accParam, opParam, intParam, valueParam}, Body: typed(integer, value)}
	fold := &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: []chplan.Expr{lambda, codes, integers, values, typed(f.integer, f.value)}}
	return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{fold, &chplan.LitInt{V: foldValueElement}}}
}

// conjunct is one integer predicate, keyed by the attribute or binding it
// tests.
type conjunct struct {
	key  string
	expr chplan.Expr
}

// conjunction is the AND of conj.
func conjunction(conj []conjunct) chplan.Expr {
	exprs := make([]chplan.Expr, len(conj))
	for i, c := range conj {
		exprs[i] = chplan.CloneExpr(c.expr)
	}
	return conjoinAll(exprs)
}

// analyze records the attributes under each operation of e, and whether e
// divides or takes a modulo. It reports false for an operand
// lowerIntegerTree does not lower.
func (t *integerTree) analyze(e traceql.FieldExpression, divides, modulos *bool) bool {
	if b, ok := e.(*traceql.BinaryOperation); ok {
		if !isArithmeticTraceQLOp(b.Op) || !t.analyze(b.LHS, divides, modulos) ||
			!t.analyze(b.RHS, divides, modulos) {
			return false
		}
		*divides = *divides || b.Op == traceql.OpDiv
		*modulos = *modulos || b.Op == traceql.OpMod
		t.attrs[b] = mergeSorted(t.attrsOf(b.LHS), t.attrsOf(b.RHS))
		return true
	}
	if u, ok := asUnaryOperation(e); ok {
		return u.Op == traceql.OpSub && t.analyze(u.Expression, divides, modulos)
	}
	if a, ok := fieldExprAttribute(e); ok {
		if _, known := t.attrIDs[a]; !known && a.Intrinsic == traceql.IntrinsicNone {
			t.attrIDs[a] = len(t.attrIDs)
		}
		return true
	}
	_, isStatic := fieldExprStatic(e)
	return isStatic
}

// attrsOf is the sorted set of attributes under e, after analyze.
func (t *integerTree) attrsOf(e traceql.FieldExpression) []int {
	if b, ok := e.(*traceql.BinaryOperation); ok {
		return t.attrs[b]
	}
	if u, ok := asUnaryOperation(e); ok {
		return t.attrsOf(u.Expression)
	}
	if a, ok := fieldExprAttribute(e); ok && a.Intrinsic == traceql.IntrinsicNone {
		return []int{t.attrIDs[a]}
	}
	return nil
}

// mergeSorted is the sorted union of two sorted sets.
func mergeSorted(a, b []int) []int {
	out := make([]int, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j == len(b) || (i < len(a) && a[i] < b[j]):
			out = append(out, a[i])
			i++
		case i == len(a) || b[j] < a[i]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i, j = i+1, j+1
		}
	}
	return out
}

// mark records growth and pure for the operations of e, read by an
// operation over consumer attributes: the nearest `/`, `%` or `^` above it.
// It reports whether e's float value is the float lowering of e.
//
// A `/`, `%` or `^` over fewer attributes than its consumer can be an
// integer where its consumer is not, which then computes in float64 over its
// integer value. One over no attribute is always an integer, and
// lowerIntegerArithmetic answers its bare integer value. A `+`, `-` or `*`
// computes the same number over integers either way, so its operands are
// read by its own consumer.
func (t *integerTree) mark(e traceql.FieldExpression, consumer int) bool {
	if u, ok := asUnaryOperation(e); ok {
		return t.mark(u.Expression, consumer)
	}
	b, ok := e.(*traceql.BinaryOperation)
	if !ok {
		return true
	}
	attrs := len(t.attrs[b])
	differs := b.Op == traceql.OpDiv || b.Op == traceql.OpMod || b.Op == traceql.OpPower
	child := consumer
	if differs {
		child = attrs
	}
	l, r := t.mark(b.LHS, child), t.mark(b.RHS, child)
	t.growth[b] = differs && (attrs == 0 || attrs < consumer)
	t.pure[b] = l && r && !t.growth[b]
	return t.pure[b]
}

// lower lowers e.
func (t *integerTree) lower(e traceql.FieldExpression) (*intValue, bool, error) {
	if b, ok := e.(*traceql.BinaryOperation); ok {
		return t.lowerOperation(b)
	}
	if u, ok := asUnaryOperation(e); ok {
		inner, negations := unaryMinusRun(u)
		x, ok, err := t.lower(inner)
		if err != nil || !ok {
			return nil, ok, err
		}
		if x.pending != nil {
			if _, err := t.valueOf(x); err != nil {
				return nil, true, err
			}
		}
		x.expr, x.leaf = e, ""
		x.integer = negated(x.integer, negations)
		if x.value != nil {
			x.value = negated(x.value, negations)
		}
		x.depth += negations
		return x, true, nil
	}
	if a, ok := fieldExprAttribute(e); ok {
		return t.lowerAttribute(e, a)
	}
	st, _ := fieldExprStatic(e)
	lit, err := lowerStatic(st)
	if err != nil {
		return nil, false, err
	}
	return &intValue{expr: e, integer: lit, value: chplan.CloneExpr(lit)}, true, nil
}

// lowerAttribute lowers an attribute operand as lowerIntegerOperand and
// lowerFieldExprAt lower it: an intrinsic column is its own integer value;
// an attribute's integer value is its text parsed as an Int64, its value
// the text parsed as a Float64, and its predicate that the integer value is
// not NULL.
func (t *integerTree) lowerAttribute(e traceql.FieldExpression, a traceql.Attribute) (*intValue, bool, error) {
	read, err := lowerAttributeValue(a, t.s)
	if err != nil {
		return nil, false, err
	}
	if a.Intrinsic != traceql.IntrinsicNone {
		if _, column := read.(*chplan.ColumnRef); !column {
			return nil, false, nil
		}
		return &intValue{
			expr: e, integer: read, value: chplan.CloneExpr(read),
			leaf: "intrinsic:" + a.String(), columns: true,
		}, true, nil
	}
	integer, ok := numericAttributeValue(read, chplan.FnToInt64OrNull)
	if !ok || attributeHasNoBacking(a, t.s) {
		return nil, false, nil
	}
	key := "attribute:" + strconv.Itoa(t.attrIDs[a])
	if _, ok := t.integerPredicates[t.attrIDs[a]]; !ok {
		t.integerPredicates[t.attrIDs[a]] = conjunct{key: key, expr: &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}}}
	}
	return &intValue{
		expr:    e,
		integer: integer,
		value:   coerceFieldAccess(chplan.CloneExpr(read)),
		conj:    []conjunct{{key: key, expr: &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}}}},
		attrs:   []int{t.attrIDs[a]},
		leaf:    key,
		columns: true,
	}, true, nil
}

// lowerOperation lowers an arithmetic operation.
func (t *integerTree) lowerOperation(b *traceql.BinaryOperation) (*intValue, bool, error) {
	op, err := mapBinaryOp(b.Op)
	if err != nil {
		return nil, false, err
	}
	l, ok, err := t.lower(b.LHS)
	if err != nil || !ok {
		return nil, ok, err
	}
	r, ok, err := t.lower(b.RHS)
	if err != nil || !ok {
		return nil, ok, err
	}
	x := &intValue{
		expr:    b,
		scope:   t.unify(l, r),
		conj:    mergeConjuncts(l.conj, r.conj),
		attrs:   t.attrs[b],
		depth:   max(l.depth, r.depth) + 1,
		columns: l.columns || r.columns,
	}
	x.integer, x.raised = t.integerOperation(op, l, r)
	switch {
	case t.folds(b, op, l):
		err = t.extendFold(x, op, l, r)
	case !t.pure[b]:
		err = t.operationValue(x, b, op, l, r)
	}
	if err != nil {
		return nil, true, err
	}
	if x.depth >= maxNestedArithmeticLevels || x.exceeds(maxArithmeticScopeNodes) {
		t.rebind(x)
	}
	return x, true, nil
}

// extendFold computes x, the operation op over l and r, in the fold over l
// (integerFold), starting one over l when l carries none. An operation whose
// float value is not the float lowering of its subtree, a `%` or one whose
// integer value can be read in a float context, and each operation over it,
// are one fold computing both the integer value and the float one, so that no
// operation's integer value is written again for its float value and the
// modulo emulation is written once for the run.
func (t *integerTree) extendFold(x *intValue, op chplan.BinaryOp, l, r *intValue) error {
	rv, err := t.valueOf(r)
	if err != nil {
		return err
	}
	if l.pending == nil {
		lv, err := t.valueOf(l)
		if err != nil {
			return err
		}
		l.pending = &pendingFold{integer: chplan.CloneExpr(l.integer), value: lv}
	}
	f := *l.pending
	f.steps = append(slices.Clip(f.steps), integerFoldStep{op: op, integer: chplan.CloneExpr(r.integer), value: rv})
	if !slices.Contains(f.ops, op) {
		f.ops = append(slices.Clip(f.ops), op)
	}
	x.pending = &f
	return nil
}

// operationValue computes x's float value, of the operation op over l and r,
// as a float operation over theirs, or its integer value where b's can be
// read in a float context (growth).
func (t *integerTree) operationValue(x *intValue, b *traceql.BinaryOperation, op chplan.BinaryOp, l, r *intValue) error {
	lv, err := t.valueOf(l)
	if err != nil {
		return err
	}
	rv, err := t.valueOf(r)
	if err != nil {
		return err
	}
	x.value = &chplan.Binary{Op: op, Left: lv, Right: rv}
	if op == chplan.OpMod {
		x.value = arithmeticFold(lv, []foldStep{{op: op, operand: rv}}, foldShape{value: t.value}, t.names)
	}
	switch {
	case !t.growth[b]:
	case len(x.attrs) == 0:
		x.value = t.checked(chplan.CloneExpr(x.integer), nil)
	default:
		x.value = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			conjunction(x.conj),
			&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{t.checked(chplan.CloneExpr(x.integer), x.conj)}},
			x.value,
		}}
	}
	return nil
}

// integerOperation is integerOperation's int∘int arithmetic, and the
// divisors whose raises it follows. A divisor other than a non-zero literal
// is made NULL where it is 0 when the expression defers the error (checked
// raises it), and raises it where the dividend is an integer otherwise.
// That raise reads the divisors under the dividend that raise, so ClickHouse
// evaluates it after theirs; the operation's own divisor stands for its
// raise, and for theirs, to the operation above.
func (t *integerTree) integerOperation(op chplan.BinaryOp, l, r *intValue) (integer chplan.Expr, raised []chplan.Expr) {
	raised = append(slices.Clip(l.raised), r.raised...)
	if op != chplan.OpDiv && op != chplan.OpMod {
		return integerOperation(op, l.integer, r.integer, nil), raised
	}
	if lit, ok := r.integer.(*chplan.LitInt); ok && lit.V != 0 {
		return integerOperation(op, l.integer, r.integer, nil), raised
	}
	if t.deferred == "" {
		// The dividend is an integer where every attribute under it is
		// one; reading the divisors that raised under it makes this raise
		// follow theirs.
		when := make([]chplan.Expr, 0, len(l.conj)+len(l.raised))
		for _, c := range l.conj {
			when = append(when, chplan.CloneExpr(c.expr))
		}

		integer = integerOperation(op, l.integer, r.integer, when)
		if call, ok := integer.(*chplan.FuncCall); ok {
			return integer, []chplan.Expr{call.Args[1]}
		}
		return integer, raised
	}
	fn := chplan.FnIntDiv
	if op == chplan.OpMod {
		fn = chplan.FnModulo
	}
	return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{l.integer, &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{r.integer, &chplan.LitInt{V: 0}}}}}, raised
}

// checked is the integer value integer, raising the expression's deferred
// error where it is NULL although conj holds (every attribute under it is an
// integer), which only a divisor made NULL can make it.
func (t *integerTree) checked(integer chplan.Expr, conj []conjunct) chplan.Expr {
	if t.deferred == "" {
		return integer
	}
	divided := &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
	}}
	cond := chplan.Expr(divided)
	if len(conj) > 0 {
		cond = &chplan.Binary{Op: chplan.OpAnd, Left: conjunction(conj), Right: divided}
	}
	return &chplan.Binary{Op: chplan.OpAdd, Left: integer, Right: raiseIf(cond, t.deferred)}
}

// valueOf is x's float value: its pending fold written out, or the float
// lowering of x's expression where x carries none, read in x's scope.
func (t *integerTree) valueOf(x *intValue) (chplan.Expr, error) {
	if x.pending != nil {
		x.value = t.integerFold(x.pending)
		x.pending = nil
	}
	if x.value != nil {
		return x.value, nil
	}
	f := &floatArithmetic{s: t.s, value: t.value, names: t.names, pure: true}
	v, err := f.lower(x.expr)
	if err != nil {
		return nil, err
	}
	if x.scope != nil {
		v = x.scope.bind("", v)
	}
	x.value = v
	return chplan.CloneExpr(v), nil
}

// mergeConjuncts is the union of two conjunctions, keyed by what each
// predicate tests.
func mergeConjuncts(a, b []conjunct) []conjunct {
	out := slices.Clone(a)
	for _, c := range b {
		if !slices.ContainsFunc(out, func(o conjunct) bool { return o.key == c.key }) {
			out = append(out, c)
		}
	}
	return out
}

// exceeds reports whether x's expressions hold more than limit plan nodes.
func (x *intValue) exceeds(limit int) bool {
	exprs := []chplan.Expr{x.integer, x.value}
	for _, c := range x.conj {
		exprs = append(exprs, c.expr)
	}

	count := 0
	for _, e := range exprs {
		if e == nil {
			continue
		}
		chplan.InspectExpr(e, func(chplan.Expr) bool {
			count++
			return count <= limit
		})
		if count > limit {
			return true
		}
	}
	return false
}

// unify brings l and r into one scope and returns it. A value written in
// place joins the other's scope; two values of different scopes are each
// bound in a new scope, side by side.
func (t *integerTree) unify(l, r *intValue) *arithmeticScope {
	switch {
	case l.scope == nil && r.scope == nil:
		return nil
	case r.scope == nil:
		t.join(r, l.scope)
		return l.scope
	case l.scope == nil:
		t.join(l, r.scope)
		return r.scope
	}
	scope := newArithmeticScope(t.names)
	t.bindIn(l, scope)
	t.bindIn(r, scope)
	return scope
}

// join brings x, written in place, into scope: an attribute or intrinsic
// read is bound under its key, and any other value reading a column is
// bound whole.
func (t *integerTree) join(x *intValue, scope *arithmeticScope) {
	if !x.columns {
		x.scope = scope
		return
	}
	if x.leaf == "" {
		t.bindIn(x, scope)
		return
	}
	x.integer = scope.bind("integer:"+x.leaf, x.integer)
	x.value = scope.bind("float:"+x.leaf, x.value)
	for i := range x.conj {
		x.conj[i].expr = &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(x.integer)}}
	}
	x.scope = scope
}

// rebind binds x's values in a scope of their own, so that what reads x
// reads parameters.
func (t *integerTree) rebind(x *intValue) {
	t.bindIn(x, newArithmeticScope(t.names))
}

// bindIn binds x in scope as one tuple of its integer value, its float
// value when it carries one, and its integer predicates' conjunction when it
// has any; x then reads the tuple's elements.
func (t *integerTree) bindIn(x *intValue, scope *arithmeticScope) {
	elems := []chplan.Expr{x.integer}
	valueAt, conjAt, foldAt := 0, 0, 0
	f := x.pending
	if f != nil {
		// The fold carries on in scope: its initial values and arrays so
		// far are bound with x's values.
		codes, integers, values := f.arrays()
		elems = append(elems, f.integer, f.value, codes, integers, values)
		foldAt = len(elems) - 4
	}
	if x.value != nil {
		elems = append(elems, x.value)
		valueAt = len(elems)
	}
	if len(x.conj) > 0 {
		elems = append(elems, conjunction(x.conj))
		conjAt = len(elems)
	}
	closed := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnTuple, Args: elems})
	if x.scope != nil {
		closed = x.scope.close(closed)
	}
	ref := scope.bind("", closed)
	element := func(i int) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{chplan.CloneExpr(ref), &chplan.LitInt{V: int64(i)}}}
	}
	x.integer = element(1)
	if valueAt > 0 {
		x.value = element(valueAt)
	}
	if conjAt > 0 {
		x.conj = []conjunct{{key: "binding:" + ref.(*chplan.BareIdent).Name, expr: element(conjAt)}}
	}
	if f != nil {
		x.pending = &pendingFold{
			integer: element(foldAt), value: element(foldAt + 1), ops: f.ops,
			codes: element(foldAt + 2), integers: element(foldAt + 3), values: element(foldAt + 4),
		}
	}
	x.scope, x.depth, x.leaf, x.raised = scope, 0, "", nil
}
