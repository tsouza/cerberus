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

// lowerIntegerTree lowers an integer arithmetic expression of more than
// maxInlineArithmeticOperators operators (lowerIntegerArithmetic) to the
// value lowerIntegerArithmetic's nested lowering computes, in plan and SQL
// linear in the expression.
//
// The nested lowering repeats each operation's operands: its integer value
// both in the integer result and in the float branch of every operation
// above it, and each operand's integer predicates at every operation. Here
// every operation is lowered once to its integer value, NULL where an
// attribute under it is not an integer, and its value (integerOperand); an
// operation's value carries lowerIntegerArithmetic's if() over its integer
// value only where that value can be read in a float context, below an
// operation that reads an attribute it does not. A chain over one attribute
// reads its integer value once, at the top. The integer predicates are one
// per attribute, written once for each operation that tests them.
//
// A `/` or `%` by zero fails the query with Tempo's error where both
// operands are integers. A literal zero is raised where it divides, as the
// nested lowering raises it. Any other divisor is made NULL where it is 0,
// and the error is raised where the integer value leaves the integers: an
// integer value that is NULL although every attribute under it is an
// integer was divided by zero on the way. An expression with both `/` and
// `%` raises each at its own operation instead, so that the error names the
// operator, binding a divisor it reads twice.
//
// ok is false when an operand is not one lowerIntegerOperand lowers, or an
// attribute with no carrier, which keeps the float lowering for the whole
// expression, as lowerIntegerArithmetic keeps it.
func lowerIntegerTree(b *traceql.BinaryOperation, s schema.Traces, value bool) (expr chplan.Expr, ok bool, err error) {
	t := &integerTree{
		s:       s,
		lets:    &letChain{},
		attrIDs: map[traceql.Attribute]int{},
		attrs:   map[*traceql.BinaryOperation][]int{},
		reads:   map[int]integerOperand{},

		intrinsics: map[traceql.Attribute]chplan.Expr{},
	}
	occurrences := map[int]int{}
	var divides, modulos bool
	if !t.analyze(b, occurrences, &divides, &modulos) {
		return nil, false, nil
	}
	t.repeated = map[int]bool{}
	for id, n := range occurrences {
		t.repeated[id] = n > maxInlineAttributeReads
	}
	switch {
	case divides && !modulos:
		t.deferred = DivisionByZeroMessage
	case modulos && !divides:
		t.deferred = ModuloByZeroMessage
	}
	attrs := t.attrs[b]
	root, ok, err := t.lower(b, len(attrs), value)
	if err != nil || !ok {
		return nil, ok, err
	}
	integer := t.lets.bindLarge(root.integer)
	if len(attrs) == 0 {
		return t.lets.wrap(t.checked(integer, nil)), true, nil
	}
	result := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		conjunction(root.conj),
		&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{t.checked(integer, root.conj)}},
		root.value,
	}}
	return t.lets.wrap(result), true, nil
}

// integerTree is the state of one lowerIntegerTree lowering.
type integerTree struct {
	s    schema.Traces
	lets *letChain
	// attrIDs numbers the attributes the expression reads; attrs is the set
	// of them under each operation, sorted.
	attrIDs map[traceql.Attribute]int
	attrs   map[*traceql.BinaryOperation][]int
	// repeated marks the attributes read more than maxInlineAttributeReads
	// times, which reads holds once bound.
	repeated map[int]bool
	reads    map[int]integerOperand
	// intrinsics holds each intrinsic column, bound once.
	intrinsics map[traceql.Attribute]chplan.Expr
	// deferred is the error a divisor other than a literal raises where the
	// integer value leaves the integers, or "" when each operation raises
	// its own.
	deferred string
}

// integerOperand is a lowered operand of integer arithmetic: its integer
// value, NULL where an attribute under it is not an integer; its value, as
// lowerFieldExprAt lowers it; the integer predicates of the attributes under
// it; those attributes, sorted; and the operations nested since its last
// binding.
type integerOperand struct {
	integer chplan.Expr
	value   chplan.Expr
	conj    []conjunct
	attrs   []int
	depth   int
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

// analyze records the attributes under each operation of e and how often
// each attribute occurs, and whether e divides or takes a modulo. It
// reports false for an operand lowerIntegerTree does not lower.
func (t *integerTree) analyze(e traceql.FieldExpression, occurrences map[int]int, divides, modulos *bool) bool {
	if b, ok := e.(*traceql.BinaryOperation); ok {
		if !isArithmeticTraceQLOp(b.Op) || !t.analyze(b.LHS, occurrences, divides, modulos) ||
			!t.analyze(b.RHS, occurrences, divides, modulos) {
			return false
		}
		*divides = *divides || b.Op == traceql.OpDiv
		*modulos = *modulos || b.Op == traceql.OpMod
		t.attrs[b] = mergeSorted(t.attrsOf(b.LHS), t.attrsOf(b.RHS))
		return true
	}
	if u, ok := asUnaryOperation(e); ok {
		return u.Op == traceql.OpSub && t.analyze(u.Expression, occurrences, divides, modulos)
	}
	if a, ok := fieldExprAttribute(e); ok {
		if a.Intrinsic == traceql.IntrinsicNone {
			id, known := t.attrIDs[a]
			if !known {
				id = len(t.attrIDs)
				t.attrIDs[a] = id
			}
			occurrences[id]++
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

// lower lowers e, read by an operation over consumer attributes: the
// nearest `/`, `%` or `^` above it. value is lowerFieldExprAt's value
// position.
func (t *integerTree) lower(e traceql.FieldExpression, consumer int, value bool) (integerOperand, bool, error) {
	if b, ok := e.(*traceql.BinaryOperation); ok {
		return t.lowerOperation(b, consumer, value)
	}
	if u, ok := asUnaryOperation(e); ok {
		// lowerUnaryMinus lowers its operand outside any value position.
		inner, negations := unaryMinusRun(u)
		x, ok, err := t.lower(inner, consumer, false)
		if err != nil || !ok {
			return integerOperand{}, ok, err
		}
		for range negations {
			x.integer, x.value = negation(x.integer), negation(x.value)
		}
		x.depth += negations
		return x, true, nil
	}
	if a, ok := fieldExprAttribute(e); ok {
		return t.lowerAttribute(a)
	}
	st, _ := fieldExprStatic(e)
	lit, err := lowerStatic(st)
	if err != nil {
		return integerOperand{}, false, err
	}
	return integerOperand{integer: lit, value: chplan.CloneExpr(lit)}, true, nil
}

// lowerAttribute lowers an attribute operand as lowerIntegerOperand and
// lowerFieldExprAt lower it: an intrinsic column is its own integer value;
// an attribute's integer value is its text parsed as an Int64, its value
// the text parsed as a Float64, and its predicate that the integer value is
// not NULL.
func (t *integerTree) lowerAttribute(a traceql.Attribute) (integerOperand, bool, error) {
	if a.Intrinsic != traceql.IntrinsicNone {
		read, err := lowerAttributeValue(a, t.s)
		if err != nil {
			return integerOperand{}, false, err
		}
		if _, column := read.(*chplan.ColumnRef); !column {
			return integerOperand{}, false, nil
		}
		// A lambda body cannot read an intrinsic: the nested-set positions
		// are aliases over a joined table, which ClickHouse does not resolve
		// inside a lambda. So the column is read once, outside every
		// binding.
		bound, ok := t.intrinsics[a]
		if !ok {
			bound = t.lets.bindRead(read)
			t.intrinsics[a] = bound
		}
		return integerOperand{integer: chplan.CloneExpr(bound), value: chplan.CloneExpr(bound)}, true, nil
	}
	if attributeHasNoBacking(a, t.s) {
		// The nested lowering answers an operation over an attribute with no
		// carrier as false (lowerAbsentFieldBinary), not as arithmetic.
		return integerOperand{}, false, nil
	}
	id := t.attrIDs[a]
	if bound, ok := t.reads[id]; ok {
		return bound.clone(), true, nil
	}
	read, err := lowerAttributeValue(a, t.s)
	if err != nil {
		return integerOperand{}, false, err
	}
	integer, ok := numericAttributeValue(read, chplan.FnToInt64OrNull)
	if !ok {
		return integerOperand{}, false, nil
	}
	v := coerceFieldAccess(chplan.CloneExpr(read))
	if t.repeated[id] {
		integer, v = t.lets.bindRead(integer), t.lets.bindRead(v)
	}
	x := integerOperand{
		integer: integer,
		value:   v,
		conj: []conjunct{{
			key:  "attribute:" + strconv.Itoa(id),
			expr: &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}},
		}},
		attrs: []int{id},
	}
	if t.repeated[id] {
		t.reads[id] = x
	}
	return x.clone(), true, nil
}

// clone is x with fresh copies of its expressions, for a second place in
// the plan.
func (x integerOperand) clone() integerOperand {
	conj := make([]conjunct, len(x.conj))
	for i, c := range x.conj {
		conj[i] = conjunct{key: c.key, expr: chplan.CloneExpr(c.expr)}
	}
	x.integer, x.value, x.conj = chplan.CloneExpr(x.integer), chplan.CloneExpr(x.value), conj
	return x
}

// lowerOperation lowers an arithmetic operation.
func (t *integerTree) lowerOperation(b *traceql.BinaryOperation, consumer int, value bool) (integerOperand, bool, error) {
	op, err := mapBinaryOp(b.Op)
	if err != nil {
		return integerOperand{}, false, err
	}
	attrs := t.attrs[b]
	childConsumer := consumer
	if integerOperatorDiffers(op) {
		childConsumer = len(attrs)
	}
	l, ok, err := t.lower(b.LHS, childConsumer, value)
	if err != nil || !ok {
		return integerOperand{}, ok, err
	}
	r, ok, err := t.lower(b.RHS, childConsumer, value)
	if err != nil || !ok {
		return integerOperand{}, ok, err
	}
	x := integerOperand{conj: t.mergeConjuncts(l.conj, r.conj), attrs: attrs, depth: max(l.depth, r.depth) + 1}
	if x.depth > maxNestedArithmeticLevels {
		l.integer, l.value = t.lets.bindLarge(l.integer), t.lets.bindLarge(l.value)
		r.integer, r.value = t.lets.bindLarge(r.integer), t.lets.bindLarge(r.value)
		x.depth = 1
	}
	if !integerOperatorDiffers(op) {
		x.integer = &chplan.Binary{Op: op, Left: l.integer, Right: r.integer}
		x.value = &chplan.Binary{Op: op, Left: l.value, Right: r.value}
		if interceptedOperand(b.LHS) || interceptedOperand(b.RHS) {
			// lowerBinaryOperation lowers an operation over a nested-set
			// position or an event or link attribute through its own
			// interception, which this lowering does not restate.
			// Its value is read once, outside every binding, as an
			// intrinsic is.
			v, err := lowerFieldExprAt(b, t.s, value)
			if err != nil {
				return integerOperand{}, false, err
			}
			x.value = t.lets.bindRead(coerceFieldAccess(v))
		}
		return x, true, nil
	}
	x.integer = t.operation(op, l.integer, r.integer, x.conj)
	if value && op == chplan.OpMod {
		// nullOperandModulo reads both operands a second time.
		l.value, r.value = t.lets.bindLarge(l.value), t.lets.bindLarge(r.value)
	}
	float := chplan.Expr(&chplan.Binary{Op: op, Left: l.value, Right: r.value})
	if value {
		float = nullOperandModulo(float)
	}
	switch {
	case len(attrs) == 0:
		// An operation over no attribute is always an integer, and
		// lowerIntegerArithmetic answers its bare integer value.
		x.integer = t.lets.bindLarge(x.integer)
		x.value = t.checked(chplan.CloneExpr(x.integer), nil)
	case len(attrs) < consumer:
		// The operation above reads an attribute this one does not, so it
		// can compute in float64 where this one is an integer.
		x.integer = t.lets.bindLarge(x.integer)
		x.value = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			conjunction(x.conj),
			&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{t.checked(chplan.CloneExpr(x.integer), x.conj)}},
			float,
		}}
	default:
		x.value = float
	}
	return x, true, nil
}

// mergeConjuncts is the union of two conjunctions, keyed by what each
// predicate tests, bound to one predicate when it grows past
// maxIntegerConjuncts.
func (t *integerTree) mergeConjuncts(a, b []conjunct) []conjunct {
	out := slices.Clone(a)
	for _, c := range b {
		if !slices.ContainsFunc(out, func(o conjunct) bool { return o.key == c.key }) {
			out = append(out, c)
		}
	}
	if len(out) <= maxIntegerConjuncts {
		return out
	}
	ref := t.lets.bind(conjunction(out))
	return []conjunct{{key: "binding:" + ref.(*chplan.BareIdent).Name, expr: ref}}
}

// operation is integerOperation, with a divisor other than a literal made
// NULL where it is 0 rather than raising there when the expression defers
// the error (checked raises it), and bound first where integerOperation
// reads it twice.
func (t *integerTree) operation(op chplan.BinaryOp, l, r chplan.Expr, conj []conjunct) chplan.Expr {
	if op == chplan.OpPow {
		return integerOperation(op, l, r, nil)
	}
	_, literal := r.(*chplan.LitInt)
	if t.deferred == "" || literal {
		exprs := make([]chplan.Expr, len(conj))
		for i, c := range conj {
			exprs[i] = chplan.CloneExpr(c.expr)
		}
		return integerOperation(op, l, t.lets.bindLarge(r), exprs)
	}
	divisor := &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{r, &chplan.LitInt{V: 0}}}
	fn := chplan.FnIntDiv
	if op == chplan.OpMod {
		fn = chplan.FnModulo
	}
	return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{l, divisor}}
}

// checked is the integer value integer, raising the expression's deferred
// error where it is NULL although conj holds (every attribute under it is an
// integer), which only a divisor made NULL can make it. integer is read
// twice and must be small.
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

// interceptedOperand reports whether lowerBinaryOperation lowers an
// arithmetic operation over e through an interception of its own: a
// nested-set position, negated or not (lowerNestedSetBinary), or an
// attribute of an event, a link, the instrumentation scope or the parent
// span.
func interceptedOperand(e traceql.FieldExpression) bool {
	if _, _, ok := nestedSetIntrinsicOperand(e); ok {
		return true
	}
	a, ok := fieldExprAttribute(e)
	return ok && a.Intrinsic == traceql.IntrinsicNone && !plainAttribute(a)
}
