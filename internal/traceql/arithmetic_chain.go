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
// the emitted SQL grow linearly with the expression, and so that the lambdas
// ClickHouse analyses nest no deeper, whatever its length, than a region's
// over a fold's.
//
// ClickHouse has no binding construct of its own: an alias is substituted
// where it is read, so a value read twice is written, and analysed, twice.
// The one construct that evaluates a value once and lets an expression read
// it any number of times is a lambda parameter: v is bound to p for body as
// `arrayMap(p -> body, [v])[1]`, which ClickHouse evaluates over
// one-element arrays. A long expression is computed in regions
// (arithmeticScope), each a lambda over the values it reads: the region
// beneath it, the attribute reads and the operands. Every value is written
// in the array arguments, and a region's body reads its parameters, the
// literals and the folds over them, so regions nest through their array
// arguments and never inside a body. A run of `%` is one arrayFold over its
// operands (arithmeticFold, integerFold), whose lambda the emitter's modulo
// emulation nests in, so the emulation is written once per run.
//
// A float chain (lowerFloatArithmeticChain, floatArithmetic) is computed in
// regions of maxNestedArithmeticLevels operations. A chain nests one region
// in the next through its array arguments, a few levels of ClickHouse's
// max_parser_depth and max_ast_depth each, and ClickHouse's parser
// backtracks over the parenthesised operations of each region, so past
// maxRegionedArithmeticOperations operations a chain is one region over the
// operands it reads instead, and each run of its operations in one direction
// is one arrayFold over the array of its operands (arithmeticFold), which
// ClickHouse parses in time linear in the chain. A tree that branches, both
// operands of an operation being arithmetic, nests the operand's own chain
// in an array argument as well. An integer expression (lowerIntegerTree)
// opens a region where a value would otherwise be written a second time once
// too often (integerTree).

// maxInlineArithmeticOperators is the most operators an integer arithmetic
// expression (lowerIntegerArithmetic) lowers with each operand's integer
// value and predicates repeated at each operation above it; a longer one is
// lowered by lowerIntegerTree.
const maxInlineArithmeticOperators = 3

// maxNestedArithmeticLevels is the most operations of a chain the lowering
// nests in one ClickHouse expression, and the longest chain
// lowerFloatArithmeticChain leaves to the nested lowering. ClickHouse refuses
// a statement nested deeper than max_parser_depth or max_ast_depth (1000 by
// default); a nested arithmetic operation costs about five levels of the
// first, and a region nested in the next one through its array arguments
// about six.
const maxNestedArithmeticLevels = 128

// maxRegionedArithmeticOperations is the longest chain lowerSpine computes
// in regions of nested operations; a longer one is computed in folds.
// ClickHouse's parser backtracks over the parentheses of a region's nested
// operations about 70 times per operation: measured on chDB 26.5, a filter
// statement over one regioned chain reaches max_parser_backtracks
// (1,000,000 by default) between 13,000 and 15,000 operations, and the
// /api/search statement between 7,000 and 9,000. A fold parses in time
// linear in the chain but computes each operation per row about ten times
// slower than a region's nested operations, so the regions keep every chain
// that parses with room to spare.
const maxRegionedArithmeticOperations = 4096

// maxNestedModuloOperations is the most float `%` of a chain
// lowerFloatArithmeticChain leaves to the nested lowering. The emitter
// writes `%` as an expression of about moduloASTElements AST elements, so a
// chain of
// them nested reaches ClickHouse's max_ast_elements (50,000 by default) long
// before its depth; past this many, the chain's `%` are folded
// (arithmeticFold).
const maxNestedModuloOperations = 16

// arithmeticParamPrefix prefixes the lambda parameters an arithmeticScope
// binds.
const arithmeticParamPrefix = "__ta"

// boundElement is the position of the one element arrayMap returns over the
// one-element arrays an arithmeticScope binds.
const boundElement = 1

// arithmeticNames numbers the lambda parameters of one lowering, so that no
// two of its lambdas share a parameter name.
type arithmeticNames struct{ next int }

func (n *arithmeticNames) name() string {
	p := arithmeticParamPrefix + strconv.Itoa(n.next)
	n.next++
	return p
}

// arithmeticScope is one region of a long arithmetic expression, computed in
// one lambda over the values it reads:
// `arrayMap((p0, p1, …) -> body, [v0], [v1], …)[1]`. A value read under the
// same key is bound once.
type arithmeticScope struct {
	names  *arithmeticNames
	params []string
	values []chplan.Expr
	keyed  map[string]chplan.Expr
}

func newArithmeticScope(names *arithmeticNames) *arithmeticScope {
	return &arithmeticScope{names: names}
}

// bind binds v and returns the parameter that reads it. A non-empty key
// names what v reads, and a second value under the same key reads the first
// one's parameter.
func (s *arithmeticScope) bind(key string, v chplan.Expr) chplan.Expr {
	if ref, ok := s.keyed[key]; ok && key != "" {
		return chplan.CloneExpr(ref)
	}
	ref := &chplan.BareIdent{Name: s.names.name()}
	s.params = append(s.params, ref.Name)
	s.values = append(s.values, v)
	if key != "" {
		if s.keyed == nil {
			s.keyed = map[string]chplan.Expr{}
		}
		s.keyed[key] = ref
	}
	return chplan.CloneExpr(ref)
}

// close is body computed over the scope's values: body itself when the scope
// binds none.
func (s *arithmeticScope) close(body chplan.Expr) chplan.Expr {
	if len(s.params) == 0 {
		return body
	}
	args := make([]chplan.Expr, 0, len(s.values)+1)
	args = append(args, &chplan.Lambda{Params: s.params, Body: body})
	for _, v := range s.values {
		args = append(args, &chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{v}})
	}
	mapped := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: args}
	return &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{mapped, &chplan.LitInt{V: boundElement}}}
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

// negated is x under n negations.
func negated(x chplan.Expr, n int) chplan.Expr {
	for range n {
		x = negation(x)
	}
	return x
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

// spineStep is one step of an arithmeticSpine: the value so far, acc, is
// negated negations times when op is zero, and is otherwise combined with
// operand: `acc op operand`, or `operand op acc` when flipped.
type spineStep struct {
	op        chplan.BinaryOp
	negations int
	operand   traceql.FieldExpression
	flipped   bool
}

// arithmeticSpine is an arithmetic expression read as a chain: the value
// starts from first and each step, in evaluation order, applies one
// operation of the expression to the value so far. The chain follows the
// left operand of each operation where that is itself a step of the chain,
// otherwise the right one; the operand it does not follow is the step's
// operand.
type arithmeticSpine struct {
	first traceql.FieldExpression
	steps []spineStep
}

// spineOf reads e as a chain of the operations step admits, and of the
// unary minuses over them.
func spineOf(e traceql.FieldExpression, step func(*traceql.BinaryOperation) bool) (arithmeticSpine, error) {
	follows := func(e traceql.FieldExpression) bool {
		if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpSub {
			e, _ = unaryMinusRun(u)
		}
		b, ok := e.(*traceql.BinaryOperation)
		return ok && step(b)
	}
	var top []spineStep
	cur := e
	for {
		if u, ok := asUnaryOperation(cur); ok && u.Op == traceql.OpSub {
			inner, negations := unaryMinusRun(u)
			if !follows(inner) {
				break
			}
			top = append(top, spineStep{negations: negations})
			cur = inner
			continue
		}
		b, ok := cur.(*traceql.BinaryOperation)
		if !ok || !step(b) {
			break
		}
		op, err := mapBinaryOp(b.Op)
		if err != nil {
			return arithmeticSpine{}, err
		}
		if follows(b.RHS) && !follows(b.LHS) {
			top = append(top, spineStep{op: op, operand: b.LHS, flipped: true})
			cur = b.RHS
			continue
		}
		top = append(top, spineStep{op: op, operand: b.RHS})
		cur = b.LHS
		if !follows(cur) {
			break
		}
	}
	slices.Reverse(top)
	return arithmeticSpine{first: cur, steps: top}, nil
}

// floatArithmetic lowers arithmetic as float operations: each operation one
// ClickHouse arithmetic operator over the float values of its operands, as
// lowerBinaryOperation lowers an operation it does not intercept.
type floatArithmetic struct {
	s     schema.Traces
	value bool
	names *arithmeticNames
	// pure lowers every arithmetic operation as a float operation: the float
	// branch of integer arithmetic (integerTree). Otherwise an operation
	// lowerBinaryOperation lowers another way, integer arithmetic or an
	// interception, is an operand, lowered by lowerFieldExprAt.
	pure bool
	// kinds remembers numberKind for the operations it was asked of.
	kinds map[*traceql.BinaryOperation]GroupValueKind
}

// step reports whether b is an operation the lowering computes as a float
// operation.
func (f *floatArithmetic) step(b *traceql.BinaryOperation) bool {
	if !isArithmeticTraceQLOp(b.Op) {
		return false
	}
	if f.pure {
		return true
	}
	if !floatChainOperand(b.LHS) || !floatChainOperand(b.RHS) {
		return false
	}
	op, err := mapBinaryOp(b.Op)
	return err == nil && (!integerOperatorDiffers(op) || f.kind(b) != GroupValueInt)
}

// kind is arithmeticKind(b), remembered for each operation of a chain.
func (f *floatArithmetic) kind(b *traceql.BinaryOperation) GroupValueKind {
	if k, ok := f.kinds[b]; ok {
		return k
	}
	numberOf := func(e traceql.FieldExpression) GroupValueKind {
		if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpSub {
			e, _ = unaryMinusRun(u)
		}
		if o, ok := e.(*traceql.BinaryOperation); ok && isArithmeticTraceQLOp(o.Op) {
			return f.kind(o)
		}
		return numberKind(e)
	}
	k := GroupValueFloat
	if numberOf(b.LHS) == GroupValueInt && numberOf(b.RHS) == GroupValueInt {
		k = GroupValueInt
	}
	if f.kinds == nil {
		f.kinds = map[*traceql.BinaryOperation]GroupValueKind{}
	}
	f.kinds[b] = k
	return k
}

// lowerFloatArithmeticChain lowers an arithmetic operation that heads a
// chain of more than maxNestedArithmeticLevels operations lowerBinaryOperation
// computes as float operations (floatArithmetic.step), or of more than
// maxNestedModuloOperations such `%` (lowerSpine). handled is false for any
// other operation, which the nested lowering keeps.
func lowerFloatArithmeticChain(b *traceql.BinaryOperation, s schema.Traces, value bool) (chplan.Expr, bool, error) {
	if !isArithmeticTraceQLOp(b.Op) {
		return nil, false, nil
	}
	f := &floatArithmetic{s: s, value: value, names: &arithmeticNames{}}
	if !f.step(b) {
		return nil, false, nil
	}
	spine, err := spineOf(b, f.step)
	if err != nil {
		return nil, true, err
	}
	modulos := 0
	for _, st := range spine.steps {
		if st.op == chplan.OpMod {
			modulos++
		}
	}
	if len(spine.steps) <= maxNestedArithmeticLevels && modulos <= maxNestedModuloOperations {
		return nil, false, nil
	}
	expr, err := f.lowerSpine(spine)
	return expr, true, err
}

// lower lowers e: a leaf, or an operation's chain.
func (f *floatArithmetic) lower(e traceql.FieldExpression) (chplan.Expr, error) {
	if b, ok := e.(*traceql.BinaryOperation); ok && f.step(b) {
		spine, err := spineOf(b, f.step)
		if err != nil {
			return nil, err
		}
		return f.lowerSpine(spine)
	}
	if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpSub && f.pure {
		inner, negations := unaryMinusRun(u)
		x, err := f.lower(inner)
		if err != nil {
			return nil, err
		}
		return negated(x, negations), nil
	}
	if f.pure {
		if a, ok := fieldExprAttribute(e); ok {
			read, err := lowerAttributeValue(a, f.s)
			if err != nil {
				return nil, err
			}
			return coerceFieldAccess(read), nil
		}
		if st, ok := fieldExprStatic(e); ok {
			return lowerStatic(st)
		}
	}
	x, err := lowerFieldExprAt(e, f.s, f.value)
	if err != nil {
		return nil, err
	}
	return coerceFieldAccess(x), nil
}

// operandKey is the key a region binds e's lowered value under: an
// attribute's name, so that a region reads each attribute once, or "" for
// any other operand.
func operandKey(e traceql.FieldExpression) string {
	if a, ok := fieldExprAttribute(e); ok {
		return "float:" + a.String()
	}
	return ""
}

// lowerSpine lowers a chain: nested ClickHouse operations when it holds at
// most maxNestedArithmeticLevels steps; otherwise regions of that many
// levels, each a lambda over the region before it and the operands it reads;
// and past maxRegionedArithmeticOperations steps, one lambda over the
// operands it reads (arithmeticScope), each attribute read once, in which
// each run of operations in one direction is one fold over its operands
// (arithmeticFold). In nested operations and regions, the run from a `%` to
// the last `%` its direction reaches is one level, one fold.
func (f *floatArithmetic) lowerSpine(spine arithmeticSpine) (chplan.Expr, error) {
	nested := len(spine.steps) <= maxNestedArithmeticLevels
	folded := len(spine.steps) > maxRegionedArithmeticOperations
	var scope *arithmeticScope
	if !nested {
		scope = newArithmeticScope(f.names)
	}
	operand := func(e traceql.FieldExpression) (chplan.Expr, error) {
		x, err := f.lower(e)
		if err != nil || nested {
			return x, err
		}
		if _, literal := fieldExprStatic(e); literal {
			return x, nil
		}
		return scope.bind(operandKey(e), x), nil
	}
	// A chain of integer literals alone computes in integers, as nested
	// ClickHouse operations over them do; any other operand makes the
	// operations float ones.
	integer := folded && !f.pure && integerLiteralSpine(spine)
	acc, err := operand(spine.first)
	if err != nil {
		return nil, err
	}
	levels := 0
	for i := 0; i < len(spine.steps); levels++ {
		if !nested && !folded && levels == maxNestedArithmeticLevels {
			closed := scope.close(acc)
			scope = newArithmeticScope(f.names)
			acc = scope.bind("", closed)
			levels = 0
		}
		st := spine.steps[i]
		if st.op == "" {
			acc = negated(acc, st.negations)
			i++
			continue
		}
		if !folded && st.op != chplan.OpMod {
			x, err := operand(st.operand)
			if err != nil {
				return nil, err
			}
			if st.flipped {
				acc = &chplan.Binary{Op: st.op, Left: x, Right: acc}
			} else {
				acc = &chplan.Binary{Op: st.op, Left: acc, Right: x}
			}
			i++
			continue
		}
		end := i
		for k := i; k < len(spine.steps) && spine.steps[k].op != "" && spine.steps[k].flipped == st.flipped; k++ {
			if folded || spine.steps[k].op == chplan.OpMod {
				end = k
			}
		}
		var run []foldStep
		for ; i <= end; i++ {
			x, err := operand(spine.steps[i].operand)
			if err != nil {
				return nil, err
			}
			run = append(run, foldStep{op: spine.steps[i].op, operand: x})
		}
		acc = arithmeticFold(acc, run, foldShape{flipped: st.flipped, value: f.value, integer: integer, compact: folded}, f.names)
	}
	if nested {
		return acc, nil
	}
	return scope.close(acc), nil
}

// integerLiteralSpine reports whether every operand of spine is an integer
// literal.
func integerLiteralSpine(spine arithmeticSpine) bool {
	integerLiteral := func(e traceql.FieldExpression) bool {
		st, ok := fieldExprStatic(e)
		return ok && st.Type == traceql.TypeInt
	}
	if !integerLiteral(spine.first) {
		return false
	}
	for _, st := range spine.steps {
		if st.op != "" && !integerLiteral(st.operand) {
			return false
		}
	}
	return true
}

// foldStep is one operation of an arithmeticFold: the value so far, acc,
// becomes `acc op operand`, or `operand op acc` when the fold is flipped.
type foldStep struct {
	op      chplan.BinaryOp
	operand chplan.Expr
}

// foldShape is how an arithmeticFold computes: flipped puts the value so
// far on the right of each operation; value marks a value position; integer
// computes in Int64, for operands that are all integers, rather than in
// Nullable(Float64); and compact writes each run of one operand repeated
// once (compactArray).
type foldShape struct {
	flipped, value, integer, compact bool
}

// arithmeticFold is the value acc takes under a run of steps: one arrayFold
// whose lambda writes each operator once, the modulo emulation the emitter
// writes for `%` among them, whatever the run's length. A run of more than
// one operator folds over each step's operator too, as its index in the
// run's operators.
//
// In a value position an operation over a NULL operand (an absent attribute)
// is NULL, Tempo's false: the emulation reads a NULL operand as NaN, so `%`
// there is NULL where an operand is (nullOperandModulo).
func arithmeticFold(acc chplan.Expr, steps []foldStep, shape foldShape, names *arithmeticNames) chplan.Expr {
	accParam, opParam, xParam := names.name(), names.name(), names.name()
	ops := make([]chplan.BinaryOp, len(steps))
	operands := make([]chplan.Expr, len(steps))
	for i, st := range steps {
		ops[i], operands[i] = st.op, st.operand
	}
	body, codes := foldOperators(ops, opParam, func(op chplan.BinaryOp) chplan.Expr {
		l, r := chplan.Expr(&chplan.BareIdent{Name: accParam}), chplan.Expr(&chplan.BareIdent{Name: xParam})
		if shape.flipped {
			l, r = r, l
		}
		if shape.integer {
			return &chplan.Binary{Op: op, Left: l, Right: r}
		}
		return floatStep(op, l, r, shape.value)
	})
	typed := nullableFloat
	if shape.integer {
		typed = int64Value
	}
	params, arrays := []string{accParam}, []chplan.Expr(nil)
	if codes != nil {
		params, arrays = append(params, opParam), append(arrays, codes)
	}
	operandsArray := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnArray, Args: operands})
	if shape.compact {
		operandsArray = compactArray(operands)
	}
	params, arrays = append(params, xParam), append(arrays, operandsArray)
	args := append([]chplan.Expr{&chplan.Lambda{Params: params, Body: typed(body)}}, arrays...)
	return &chplan.FuncCall{Fn: chplan.FnArrayFold, Args: append(args, typed(acc))}
}

// compactArrayRun is the shortest run of one repeated element compactArray
// writes once: the arrayWithConstant and the arrayConcat around it take
// about as many bytes as this many elements written out.
const compactArrayRun = 8

// compactArrayPeriod is the longest period of elements compactArray writes
// once.
const compactArrayPeriod = 256

// compactArray is the array of elems, written compactly. Elements that
// repeat one period of between two and compactArrayPeriod elements are the
// period written once, repeated (arrayFlatten of arrayWithConstant), and
// followed by the elements past its last whole repetition; otherwise each
// run of at least compactArrayRun equal elements is written once,
// `arrayWithConstant(<n>, <element>)`, and concatenated (arrayConcat) with
// the elements between the runs. So a fold over a repeated operand, or a
// repeated sequence of operands, writes it once however long the chain.
func compactArray(elems []chplan.Expr) chplan.Expr {
	array := func(elems []chplan.Expr) chplan.Expr { return &chplan.FuncCall{Fn: chplan.FnArray, Args: elems} }
	if period := arrayPeriod(elems); period > 0 {
		reps := len(elems) / period
		repeated := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnArrayFlatten, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayWithConstant, Args: []chplan.Expr{&chplan.LitInt{V: int64(reps)}, array(elems[:period])}},
		}})
		if rest := elems[reps*period:]; len(rest) > 0 {
			return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{repeated, array(rest)}}
		}
		return repeated
	}
	var parts, loose []chplan.Expr
	flush := func() {
		if len(loose) > 0 {
			parts = append(parts, array(loose))
			loose = nil
		}
	}
	for i := 0; i < len(elems); {
		j := i + 1
		for j < len(elems) && elems[j].Equal(elems[i]) {
			j++
		}
		if j-i < compactArrayRun {
			loose = append(loose, elems[i:j]...)
		} else {
			flush()
			parts = append(parts, &chplan.FuncCall{Fn: chplan.FnArrayWithConstant, Args: []chplan.Expr{&chplan.LitInt{V: int64(j - i)}, elems[i]}})
		}
		i = j
	}
	flush()
	if len(parts) == 1 {
		return parts[0]
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: parts}
}

// arrayPeriod is the shortest period, of two to compactArrayPeriod
// elements, that elems repeat at least compactArrayRun times (the last
// repetition possibly cut short), or 0 when they repeat none.
func arrayPeriod(elems []chplan.Expr) int {
	if len(elems) == 0 || !slices.ContainsFunc(elems, func(e chplan.Expr) bool { return !e.Equal(elems[0]) }) {
		// One element repeated is a run.
		return 0
	}
	for period := 2; period <= compactArrayPeriod && compactArrayRun*period <= len(elems); period++ {
		repeats := true
		for i := period; i < len(elems) && repeats; i++ {
			repeats = elems[i].Equal(elems[i-period])
		}
		if repeats {
			return period
		}
	}
	return 0
}

// floatStep is the float operation op over l and r, NULL in a value
// position where an operand of `%` is (arithmeticFold).
func floatStep(op chplan.BinaryOp, l, r chplan.Expr, value bool) chplan.Expr {
	e := chplan.Expr(&chplan.Binary{Op: op, Left: l, Right: r})
	if value {
		e = nullOperandModulo(e)
	}
	return e
}

// foldOperators is the lambda body of a fold over ops: step of the one
// operator, or a multiIf over each operator, chosen by the operator's index
// in the fold's distinct operators read from opParam. codes is the array of
// those indexes, one per step, or nil for one operator.
func foldOperators(ops []chplan.BinaryOp, opParam string, step func(chplan.BinaryOp) chplan.Expr) (body, codes chplan.Expr) {
	var distinct []chplan.BinaryOp
	indexes := make([]chplan.Expr, len(ops))
	for i, op := range ops {
		code := slices.Index(distinct, op)
		if code < 0 {
			code = len(distinct)
			distinct = append(distinct, op)
		}
		indexes[i] = &chplan.LitInt{V: int64(code)}
	}
	if len(distinct) == 1 {
		return step(distinct[0]), nil
	}
	branches := make([]chplan.Expr, 0, 2*len(distinct)-1)
	for code, op := range distinct[:len(distinct)-1] {
		branches = append(branches,
			&chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: opParam}, Right: &chplan.LitInt{V: int64(code)}},
			step(op))
	}
	body = &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: append(branches, step(distinct[len(distinct)-1]))}
	return body, &chplan.FuncCall{Fn: chplan.FnArray, Args: indexes}
}

// nullableFloat is e as a Nullable(Float64), the type of a float
// arithmeticFold's value so far.
func nullableFloat(e chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToNullable, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{e}},
	}}
}

// int64Value is e as an Int64, the type of an integer arithmeticFold's value
// so far.
func int64Value(e chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToInt64, Args: []chplan.Expr{e}}
}

// floatChainOperand reports whether e is an operand lowerBinaryOperation
// lowers no other way in an arithmetic operation: a span, resource or
// unscoped attribute, a number literal, or arithmetic.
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
