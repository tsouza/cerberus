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
// carry, and one whose stored text is an integer, another number, or neither
// a number nor a boolean.
const (
	staticTypeNilName    = "TypeNil"
	staticTypeIntName    = "TypeInt"
	staticTypeFloatName  = "TypeFloat"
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

// attributeBooleanReads lowers what the bare attribute a reads as a boolean:
// isTrue where it holds the boolean true, isFalse where it holds the boolean
// false, and isBoolean where it holds either.
func attributeBooleanReads(a traceql.Attribute, s schema.Traces) (isTrue, isFalse, isBoolean chplan.Expr, err error) {
	if isTrue, err = lowerAttributeIs(a, true, s); err != nil {
		return nil, nil, nil, err
	}
	if isFalse, err = lowerAttributeIs(a, false, s); err != nil {
		return nil, nil, nil, err
	}
	isBoolean = &chplan.Binary{Op: chplan.OpOr, Left: chplan.CloneExpr(isTrue), Right: chplan.CloneExpr(isFalse)}
	return isTrue, isFalse, isBoolean, nil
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
// only `||` needs the guard. That is the answer of the evaluations Tempo's
// branch predictor samples (newBranchPredictor in ast.go). Once sampling ends
// Tempo short-circuits on the left operand, after swapping the operands when
// the right one measured cheaper, so a true left operand beside an absent
// right one can match there: an answer that depends on how many spans were
// evaluated before and on their timing, not on the query and the span.
func orOperandGuards(b *traceql.BinaryOperation, s schema.Traces) ([]chplan.Expr, error) {
	var guards []chplan.Expr
	for _, e := range []traceql.FieldExpression{b.LHS, b.RHS} {
		a, ok := booleanReadAttribute(e)
		if !ok {
			continue
		}
		_, _, isBoolean, err := attributeBooleanReads(a, s)
		if err != nil {
			return nil, err
		}
		guards = append(guards, isBoolean)
	}
	return guards, nil
}

// negateAttributeValue lowers `!a` in a value position for a bare attribute
// a: true where a is the boolean false, false where it is the boolean true.
// UnaryOperation.execute fails the query for any other operand, with the
// operand's type in the message: TypeNil for a span without a, and for a
// stored text that is no boolean the type the by() envelope reads it as
// (groupValueKind) — TypeInt for an integer's text, TypeFloat for any other
// number's, TypeString otherwise.
//
// The value is the sum of the raises, 0 unless one fails the query, and
// isFalse, compared with 1, rather than a conjunction: ClickHouse folds a
// conjunction with a constant false operand, such as the isFalse of an
// attribute OTel-CH has no column for, without evaluating the raises.
func negateAttributeValue(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	_, isFalse, isBoolean, err := attributeBooleanReads(a, s)
	if err != nil {
		return nil, err
	}
	present, err := lowerNilComparison(traceql.OpExists, a, s)
	if err != nil {
		return nil, err
	}
	read, err := lowerAttributeValue(a, s)
	if err != nil {
		return nil, err
	}
	text := traceql.UnaryOperation{Op: traceql.OpNot, Expression: a}.String()
	raise := func(cond chplan.Expr, typeName string) chplan.Expr {
		return raiseIf(cond, fmt.Sprintf(notBooleanMessageFormat, text, typeName))
	}
	not := func(e chplan.Expr) chplan.Expr { return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{e}} }
	parses := func(parse chplan.Fn) chplan.Expr {
		parsed, ok := numericAttributeValue(chplan.CloneExpr(read), parse)
		if !ok {
			return &chplan.LitBool{V: false}
		}
		return &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{parsed}}
	}
	nonBoolean := func() chplan.Expr {
		return &chplan.Binary{Op: chplan.OpAnd, Left: chplan.CloneExpr(present), Right: not(chplan.CloneExpr(isBoolean))}
	}
	isInt, isNumber := parses(chplan.FnToInt64OrNull), parses(chplan.FnToFloat64OrNull)
	value := chplan.Expr(isFalse)
	for _, r := range []chplan.Expr{
		raise(not(chplan.CloneExpr(present)), staticTypeNilName),
		raise(&chplan.Binary{Op: chplan.OpAnd, Left: nonBoolean(), Right: chplan.CloneExpr(isInt)}, staticTypeIntName),
		raise(conjoinAll([]chplan.Expr{nonBoolean(), not(isInt), chplan.CloneExpr(isNumber)}), staticTypeFloatName),
		raise(&chplan.Binary{Op: chplan.OpAnd, Left: nonBoolean(), Right: not(isNumber)}, staticTypeStringName),
	} {
		value = &chplan.Binary{Op: chplan.OpAdd, Left: value, Right: r}
	}
	return &chplan.Binary{Op: chplan.OpEq, Left: value, Right: &chplan.LitInt{V: 1}}, nil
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
// An operation of more than maxInlineArithmeticOperators operators computes
// the same value through lowerIntegerTree, which lowers each operand once
// where this lowering repeats it at every operation above.
func lowerIntegerArithmetic(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces, value bool) (chplan.Expr, bool, error) {
	if !integerOperatorDiffers(op) || arithmeticKind(b) != GroupValueInt {
		return nil, false, nil
	}
	if arithmeticOperatorsExceed(b, maxInlineArithmeticOperators) {
		if expr, ok, err := lowerIntegerChain(b, s, value); err != nil || ok {
			return expr, true, err
		}
		expr, ok, err := lowerIntegerTree(b, s, value)
		if err != nil || !ok {
			return nil, err != nil, err
		}
		return expr, true, nil
	}
	l, lInt, ok, err := lowerIntegerOperand(b.LHS, s)
	if err != nil || !ok {
		return nil, err != nil || ok, err
	}
	r, rInt, ok, err := lowerIntegerOperand(b.RHS, s)
	if err != nil || !ok {
		return nil, err != nil || ok, err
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
		integer, ok := numericAttributeValue(read, chplan.FnToInt64OrNull)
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
		return negation(operand), isInt, true, nil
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
//
// The raise is added to r before the zero becomes NULL, never added to a NULL:
// over a literal zero divisor `nullIf(0, 0) + throwIf(...)` is a constant NULL
// sum, which ClickHouse resolves without evaluating the raise, so a spanset
// filter over it never failed.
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
	raised := &chplan.Binary{Op: chplan.OpAdd, Left: r, Right: raiseIf(conjoinAll(raiseWhen), message)}
	return &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{raised, &chplan.LitInt{V: 0}}}
}
