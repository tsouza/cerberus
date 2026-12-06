// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// The value semantics in this file are reference Tempo's
// FieldExpression.execute (pkg/traceql/ast_execute.go), span by span: what a
// bare attribute reads as where a boolean is required, how two integers
// divide and raise, and which operands make the evaluation fail the query.

// Reference Tempo fails the whole query when evaluating a span returns an
// error. The lowering raises the same error text through ClickHouse's
// throwIf, and EvaluationErrorMessage recovers it from the guard exception.
const (
	// DivisionByZeroMessage is BinaryOperation.execute's error for an
	// integer `/` whose right operand is 0.
	DivisionByZeroMessage = "division by zero"
	// ModuloByZeroMessage is BinaryOperation.execute's error for an
	// integer `%` whose right operand is 0.
	ModuloByZeroMessage = "modulo by zero"
)

// notBooleanMessageFormat is UnaryOperation.execute's error for a `!` whose
// operand is not a boolean: the operation's text (UnaryOperation.String) and
// the operand's StaticType name.
const notBooleanMessageFormat = "expression (%s) expected a boolean, but got %s"

// The StaticType names (StaticType.String) of the operands a `!` over a bare
// attribute can read that are not booleans: an attribute the span does not
// carry, and one whose stored text is neither "true" nor "false".
const (
	staticTypeNilName    = "TypeNil"
	staticTypeStringName = "TypeString"
)

// notBooleanMessagePattern matches a message notBooleanMessageFormat
// renders, up to the type name, so the context ClickHouse appends after a
// guard message is left out.
var notBooleanMessagePattern = regexp.MustCompile(`^expression \(.*?\) expected a boolean, but got Type[A-Za-z]+`)

// EvaluationErrorMessage returns reference Tempo's error text when guard, the
// message of the ClickHouse guard exception that aborted a query, is one of
// the evaluation errors this package raises. ok is false for any other guard.
func EvaluationErrorMessage(guard string) (message string, ok bool) {
	for _, msg := range []string{DivisionByZeroMessage, ModuloByZeroMessage} {
		if strings.HasPrefix(guard, msg) {
			return msg, true
		}
	}
	if msg := notBooleanMessagePattern.FindString(guard); msg != "" {
		return msg, true
	}
	return "", false
}

// raiseIf is `throwIf(cond, message)`: 0 on a row where cond is false, and
// the query fails with message at a row where it is true.
func raiseIf(cond chplan.Expr, message string) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnThrowIf, Args: []chplan.Expr{cond, &chplan.InlineString{V: message}}}
}

// booleanReadAttribute returns e's attribute when e, in a position that
// requires a boolean (a spanset filter's whole predicate, an operand of `&&`,
// `||` or `!`), reads that attribute's boolean value: a bare span, resource,
// unscoped or instrumentation attribute. A bare event or link attribute keeps
// its per-element existence reading (lowerAttributeExpr), and an intrinsic
// has a type of its own.
func booleanReadAttribute(e traceql.FieldExpression) (traceql.Attribute, bool) {
	a, ok := fieldExprAttribute(e)
	if !ok || a.Intrinsic != traceql.IntrinsicNone {
		return traceql.Attribute{}, false
	}
	switch a.Scope {
	case traceql.AttributeScopeEvent, traceql.AttributeScopeLink:
		return traceql.Attribute{}, false
	}
	return a, true
}

// lowerAttributeIs lowers `a = want`, whether the span's attribute a holds
// the boolean want. Reference Tempo reads a bare attribute where a boolean is
// required as its value: the span matches `{ span.flag }` when flag is the
// boolean true, and an absent or non-boolean flag matches nothing
// (SpansetFilter.evaluate keeps a span only when the result is a true
// boolean). OTel-CH stores a boolean attribute as the text "true" or
// "false", which the comparison reads (coerceBoolFieldAccess).
func lowerAttributeIs(a traceql.Attribute, want bool, s schema.Traces) (chplan.Expr, error) {
	return lowerBinaryOperation(&traceql.BinaryOperation{Op: traceql.OpEqual, LHS: a, RHS: traceql.NewStaticBool(want)}, s, false)
}

// orOperandGuards returns, for each operand of the logical OR b that reads a
// bare attribute's boolean (booleanReadAttribute), the predicate that the
// attribute holds a boolean at all. The OR is true only where every guard
// holds.
//
// BinaryOperation.execute answers false for `&&` and `||` when an operand is
// not a boolean (isMatchingOperand / binaryTypesValid): `{ span.flag ||
// name = "b" }` does not match a span named "b" that carries no flag. Under
// `&&` the operand's own reading (lowerAttributeIs) is already false there, so
// only `||` needs the guard. Past its first evaluations Tempo's branch
// predictor can short-circuit on whichever operand it measured cheaper
// (newBranchPredictor in ast.go), an order that depends on timing rather than
// on the query; the lowering answers what the sampled evaluation answers.
func orOperandGuards(b *traceql.BinaryOperation, s schema.Traces) ([]chplan.Expr, error) {
	var guards []chplan.Expr
	for _, e := range []traceql.FieldExpression{b.LHS, b.RHS} {
		a, ok := booleanReadAttribute(e)
		if !ok {
			continue
		}
		isTrue, err := lowerAttributeIs(a, true, s)
		if err != nil {
			return nil, err
		}
		isFalse, err := lowerAttributeIs(a, false, s)
		if err != nil {
			return nil, err
		}
		guards = append(guards, &chplan.Binary{Op: chplan.OpOr, Left: isTrue, Right: isFalse})
	}
	return guards, nil
}

// negateAttributeValue lowers `!a` in a value position for a bare attribute
// a: true where a is the boolean false, false where it is the boolean true.
// UnaryOperation.execute fails the query for any other operand, with the
// operand's type in the message: TypeNil for a span without a, TypeString for
// one whose stored text is neither boolean.
func negateAttributeValue(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	isTrue, err := lowerAttributeIs(a, true, s)
	if err != nil {
		return nil, err
	}
	isFalse, err := lowerAttributeIs(a, false, s)
	if err != nil {
		return nil, err
	}
	present, err := lowerNilComparison(traceql.OpExists, a, s)
	if err != nil {
		return nil, err
	}
	text := traceql.UnaryOperation{Op: traceql.OpNot, Expression: a}.String()
	notBoolean := &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
		&chplan.Binary{Op: chplan.OpOr, Left: chplan.CloneExpr(isTrue), Right: chplan.CloneExpr(isFalse)},
	}}
	raise := &chplan.Binary{
		Op: chplan.OpAdd,
		Left: raiseIf(&chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{chplan.CloneExpr(present)}},
			fmt.Sprintf(notBooleanMessageFormat, text, staticTypeNilName)),
		Right: raiseIf(&chplan.Binary{Op: chplan.OpAnd, Left: present, Right: notBoolean},
			fmt.Sprintf(notBooleanMessageFormat, text, staticTypeStringName)),
	}
	return &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.Binary{Op: chplan.OpEq, Left: raise, Right: &chplan.LitInt{V: 0}},
		Right: isFalse,
	}, nil
}

// integerOperatorDiffers reports whether op computes a different value over
// two integers than over the same two numbers as floats: BinaryOperation.execute
// truncates an integer `/`, raises the right operand to the left one for an
// integer `^`, and fails an integer `/` or `%` by zero. `+`, `-` and `*`
// compute the same number either way.
func integerOperatorDiffers(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpDiv, chplan.OpMod, chplan.OpPow:
		return true
	}
	return false
}

// lowerIntegerArithmetic lowers a `/`, `%` or `^` both of whose operands are
// integer-typed (arithmeticKind: integer literals, the integer intrinsics,
// and attributes) with BinaryOperation.execute's int∘int semantics. handled
// is false for any other operation, which the generic float lowering keeps.
//
// An attribute is an integer on a span whose stored text is an integer's
// decimal text; on any other span the operation is computed in float64, as
// Tempo computes it for a float operand. So the lowering is
// `if(<every attribute operand is an integer>, <integer result>, <float
// result>)`, and the bare integer result when no operand is an attribute.
func lowerIntegerArithmetic(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces, value bool) (chplan.Expr, bool, error) {
	if !integerOperatorDiffers(op) || arithmeticKind(b) != GroupValueInt {
		return nil, false, nil
	}
	l, lInt, ok, err := lowerIntegerOperand(b.LHS, s)
	if err != nil || !ok {
		return nil, ok, err
	}
	r, rInt, ok, err := lowerIntegerOperand(b.RHS, s)
	if err != nil || !ok {
		return nil, ok, err
	}
	isInt := slices.Concat(lInt, rInt)
	integer := integerOperation(op, l, r, isInt)
	if len(isInt) == 0 {
		return integer, true, nil
	}
	lhs, err := lowerFieldExprAt(b.LHS, s, value)
	if err != nil {
		return nil, true, err
	}
	rhs, err := lowerFieldExprAt(b.RHS, s, value)
	if err != nil {
		return nil, true, err
	}
	float := chplan.Expr(&chplan.Binary{Op: op, Left: coerceFieldAccess(lhs), Right: coerceFieldAccess(rhs)})
	if value {
		float = nullOperandModulo(float)
	}
	// The integer branch is read as a Float64, the float branch's type:
	// ClickHouse gives an if() over an Int64 and a Float64 branch a Variant
	// type rather than a number. Every integer an attribute's text holds
	// below 2^53 reads back exactly.
	integer = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{integer}}
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{conjoinAll(isInt), integer, float}}, true, nil
}

// lowerIntegerOperand lowers an integer-typed arithmetic operand to its
// Int64 value, with the predicates under which that value is an integer at
// all (isInt; none for a literal or an intrinsic). An attribute reads its
// stored text as an Int64, NULL where the text is not an integer; its
// predicate is that the read is not NULL. ok is false for an operand whose
// lowering is not an attribute read, a literal, an intrinsic column or
// arithmetic over those, which keeps the float lowering.
func lowerIntegerOperand(e traceql.FieldExpression, s schema.Traces) (expr chplan.Expr, isInt []chplan.Expr, ok bool, err error) {
	if st, isStatic := fieldExprStatic(e); isStatic {
		lit, err := lowerStatic(st)
		return lit, nil, err == nil, err
	}
	if a, isAttr := fieldExprAttribute(e); isAttr {
		read, err := lowerAttributeValue(a, s)
		if err != nil {
			return nil, nil, false, err
		}
		if a.Intrinsic != traceql.IntrinsicNone {
			_, column := read.(*chplan.ColumnRef)
			return read, nil, column, nil
		}
		integer, ok := integerFieldAccess(read)
		if !ok {
			return nil, nil, false, nil
		}
		return integer, []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(integer)}}}, true, nil
	}
	if u, isUnary := asUnaryOperation(e); isUnary && u.Op == traceql.OpSub {
		operand, isInt, ok, err := lowerIntegerOperand(u.Expression, s)
		if err != nil || !ok {
			return nil, nil, ok, err
		}
		return &chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: 0}, Right: operand}, isInt, true, nil
	}
	if b, isBinary := e.(*traceql.BinaryOperation); isBinary && isArithmeticTraceQLOp(b.Op) {
		op, err := mapBinaryOp(b.Op)
		if err != nil {
			return nil, nil, false, err
		}
		l, lInt, ok, err := lowerIntegerOperand(b.LHS, s)
		if err != nil || !ok {
			return nil, nil, ok, err
		}
		r, rInt, ok, err := lowerIntegerOperand(b.RHS, s)
		if err != nil || !ok {
			return nil, nil, ok, err
		}
		isInt := slices.Concat(lInt, rInt)
		return integerOperation(op, l, r, isInt), isInt, true, nil
	}
	return nil, nil, false, nil
}

// integerFieldAccess reads an attribute read's stored text as an Int64
// (toInt64OrNull), arm by arm for the unscoped coalesce. A numeric
// materialized column already holds the integer, NULL where the text was
// not one. ok is false for anything that is not an attribute read.
func integerFieldAccess(read chplan.Expr) (chplan.Expr, bool) {
	arms, rebuild, ok := attributeReadArms(read)
	if !ok {
		return nil, false
	}
	if readsNumericColumn(arms) {
		return read, true
	}
	parsed := make([]chplan.Expr, len(arms))
	for i, arm := range arms {
		parsed[i] = &chplan.FuncCall{Fn: chplan.FnToInt64OrNull, Args: []chplan.Expr{arm}}
	}
	return rebuild(parsed), true
}

// integerOperation is BinaryOperation.execute's int∘int arithmetic over the
// Int64 operands l and r, which are both integers where every isInt
// predicate holds: `/` truncates toward zero (intDiv), `%` takes the
// dividend's sign (modulo), `^` is intPow(r, l), the right operand raised to
// the left one and truncated toward zero, and `/` or `%` by zero fails the
// query. Go leaves the integer conversion of a power beyond the int range
// implementation-defined, so intPow has no single answer there, and the
// truncated float stands for it.
func integerOperation(op chplan.BinaryOp, l, r chplan.Expr, isInt []chplan.Expr) chplan.Expr {
	switch op {
	case chplan.OpDiv:
		return &chplan.FuncCall{Fn: chplan.FnIntDiv, Args: []chplan.Expr{l, nonZeroDivisor(r, isInt, DivisionByZeroMessage)}}
	case chplan.OpMod:
		return &chplan.FuncCall{Fn: chplan.FnModulo, Args: []chplan.Expr{l, nonZeroDivisor(r, isInt, ModuloByZeroMessage)}}
	case chplan.OpPow:
		return &chplan.FuncCall{Fn: chplan.FnTrunc, Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnPow, Args: []chplan.Expr{r, l}}}}
	}
	return &chplan.Binary{Op: op, Left: l, Right: r}
}

// nonZeroDivisor is the divisor r of an integer `/` or `%`, failing the
// query with message on a row where r is 0 and both operands are integers
// (every isInt predicate holds). r is NULL rather than 0 elsewhere, so
// ClickHouse's own division never raises its error in Tempo's place. A
// non-zero literal divisor is returned as is.
func nonZeroDivisor(r chplan.Expr, isInt []chplan.Expr, message string) chplan.Expr {
	if lit, ok := r.(*chplan.LitInt); ok && lit.V != 0 {
		return r
	}
	zero := &chplan.Binary{Op: chplan.OpEq, Left: chplan.CloneExpr(r), Right: &chplan.LitInt{V: 0}}
	raiseWhen := make([]chplan.Expr, 0, len(isInt)+1)
	for _, c := range isInt {
		raiseWhen = append(raiseWhen, chplan.CloneExpr(c))
	}
	raiseWhen = append(raiseWhen, zero)
	return &chplan.Binary{
		Op:    chplan.OpAdd,
		Left:  &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{r, &chplan.LitInt{V: 0}}},
		Right: raiseIf(conjoinAll(raiseWhen), message),
	}
}
