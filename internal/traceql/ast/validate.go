package ast

import (
	"fmt"
	"regexp"
)

// This file implements the reference backend's static-validation pass —
// the checks that run over the parsed tree BEFORE a query ever reaches
// lowering. cerberus's in-house parser reimplements the grammar and
// `impliedType` inference, but went without this pass entirely — a gap
// that surfaced as HTTP 502s (or silently wrong answers) rather than the
// 400 the reference gives.
//
// Without these rules a query like `{ name > 3 }` (a String-typed
// intrinsic against an integer literal) parses, lowers, is emitted as
// SQL, and is only rejected by ClickHouse at execution time with
// NO_COMMON_TYPE ("there is no supertype for types String, UInt8"). That
// reaches the client as a gateway error carrying ClickHouse's own error
// code and type names — the wrong status class for a malformed query, and
// storage-engine internals on a Tempo-shaped wire. Other rules below
// (an aggregate over a String, a span filter that never resolves to a
// boolean, an unparsable regex) are wrong-ACCEPTANCE divergences: the
// reference rejects with 400 and cerberus, absent the rule, answers 200
// with whatever the query happens to lower to.
//
// The checks run inside Parse, so a violation is a parse-stage failure
// and the Tempo head answers it with 400 and the reference backend's own
// wording, exactly as the reference does.
//
// One of the reference's rules is deliberately NOT adopted, because
// cerberus answers a query the reference declines rather than mirroring
// the rejection (see #2035): Attribute's parent-scope unsupported-error —
// `{ parent = "<hex>" }` lowers against ParentSpanId.
//
// UnaryOperation's `<x> = nil` rejection used to be listed beside it, on
// the grounds that `{ kind != nil }` is in cerberus's own corpus and
// lowers to a real predicate. That reasoning never supported the
// conclusion: the reference's guard is `o.Op == OpNotExists` alone, so
// `!= nil` (OpExists) was never within the rule's reach and adopting it
// costs `{ kind != nil }` nothing. The rule was in fact enforced all
// along, one stage too late — in the lowering, whose errors the Tempo
// head answers 422 (internal/api/tempo/errclass.go's ErrClassLower)
// where the reference answers 400. validateNilComparison below now
// applies it here, in the stage the reference applies it in (#3260).

// typeMismatchFormat reproduces the reference backend's own wording for a
// mismatched binary operation, verbatim. A client (or a compatibility
// harness) that reads the message sees the same sentence from cerberus and
// from the reference.
const typeMismatchFormat = "binary operations must operate on the same type: %s"

// illegalOperationTypesFormat reproduces the reference's wording for a
// binary operation whose two sides have a statically compatible type
// (typeMismatchFormat above already passed) but a type the OPERATOR itself
// does not accept — `.foo && 3`: TypeInt matches nothing else at play, but
// `&&` only accepts boolean operands.
const illegalOperationTypesFormat = "illegal operation for the given types: %s"

// illegalOperationTypeFormat is the unary-operation twin of
// illegalOperationTypesFormat (singular "type", matching the reference
// verbatim) — `-name`: unary `-` requires a numeric operand.
const illegalOperationTypeFormat = "illegal operation for the given type: %s"

// intrinsicNilFormat reproduces the reference's wording for
// `<intrinsic> = nil` — `{ span:status = nil }`. An intrinsic is a
// property every span has by construction, so it can never be absent and
// the comparison can only be a mistake in the query text. The `%s=nil`
// spacing (no spaces around the `=`) is the reference's own, verbatim.
const intrinsicNilFormat = "%s=nil is not valid because intrinsics cannot be nil"

// resourceServiceNameNilFormat reproduces the reference's wording for the
// second clause of the same rule — `{ resource.service.name = nil }`.
// service.name is the one resource attribute OTLP makes mandatory, so
// like an intrinsic it is never absent.
const resourceServiceNameNilFormat = "%s=nil is not valid because resource.service.name cannot be nil"

// aggregateNumericFormat reproduces the reference's wording for an
// aggregate (`max` / `min` / `sum` / `avg`) whose inner expression cannot
// resolve to a number — `max(name)`: `name` is always a String.
const aggregateNumericFormat = "aggregate field expressions must resolve to a number type: %s"

// spanFilterBooleanFormat reproduces the reference's wording for a span
// filter `{ ... }` whose expression cannot resolve to a boolean —
// `{ duration }`: a bare duration names a value, not a predicate.
const spanFilterBooleanFormat = "span filter field expressions must resolve to a boolean: %s"

// invalidRegexFormat reproduces the reference's wording for a `=~` / `!~`
// pattern that does not compile — `{ span.x =~ "[" }`.
const invalidRegexFormat = "invalid regex: %s"

// regexNonStaticFormat reproduces the reference's wording for a `=~` / `!~`
// whose pattern is not a literal — `{ span.a =~ span.b }`. Formatted with
// the two operator spellings and the offending right-hand side, exactly as
// pkg/traceql/ast_validate.go's `BinaryOperation.validate` does.
const regexNonStaticFormat = "invalid type for %s or %s: %s"

// aggregateReferencesSpanFormat reproduces the reference's wording for an
// aggregate whose inner expression names no span field — `| avg(1)`
// (pkg/traceql/ast_validate.go's `Aggregate.validate`).
const aggregateReferencesSpanFormat = "aggregate field expressions must reference the span: %s"

// groupReferencesSpanFormat is the `| by(...)` twin of the rule above —
// `| by(1)` (pkg/traceql/ast_validate.go's `GroupOperation.validate`).
const groupReferencesSpanFormat = "grouping field expressions must reference the span: %s"

// quantileRangeFormat reproduces the reference's wording for a
// quantile_over_time phi outside [0,1] — the `q < 0 || q > 1` check in
// pkg/traceql/ast_metrics.go's `MetricsAggregate.validate`.
const quantileRangeFormat = "quantile must be between 0 and 1: %v"

// unsupportedGroupBysFormat reproduces the reference's wording for a metrics
// aggregate with too many `by(...)` keys. The reference builds it from
// `newUnsupportedError`, whose `unsupportedError.Error` in
// pkg/traceql/ast_validate.go renders `<feature> not yet supported`, around
// `metrics group by %v values` in pkg/traceql/ast_metrics.go's
// `MetricsAggregate.validate`.
const unsupportedGroupBysFormat = "metrics group by %v values not yet supported"

// The two scalar-filter operand messages keep the reference's literal `(%v)`:
// the reference builds them with `newUnsupportedError`, which takes a fixed
// string and never formats it, so `(%v)` is what its clients read. They are
// never passed through a format function here either.
const (
	scalarFilterLHSUnsupported = "scalar filter lhs of type (%v) not yet supported"
	scalarFilterRHSUnsupported = "scalar filter rhs of type (%v) not yet supported"
)

// secondStageLimitNotPositive is the reference's wording for a `topk(N)` or
// `bottomk(N)` second stage whose N is not positive.
const secondStageLimitNotPositive = "limit must be greater than 0"

// The compare() rules, in the reference's wording: its top-N argument and
// its window (pkg/traceql/engine_metrics_compare.go's
// `MetricsCompare.validate`), and its exclusion of every second stage
// (pkg/traceql/ast_validate.go's `RootExpr.validate`).
const (
	compareTopNNotPositive       = "compare() top number of values must be integer greater than 0"
	compareTimestampsNotPositive = "compare() timestamps must be positive integer unix nanoseconds"
	compareEndNotAfterStart      = "compare() end timestamp must be greater than start timestamp"
	compareWithSecondStage       = "`compare()` cannot be used with second stage functions"
)

// maxGroupBys is the reference engine's hard ceiling on the number of
// `by(...)` keys a metrics aggregate may carry — pkg/traceql/engine_metrics.go's
// own `maxGroupBys`, where it sizes the fixed-length `SeriesMapKey` array that
// keys every output series. Two thresholds fall out of it, and the reference
// applies them to different aggregates:
//
//   - rate / count_over_time / min|max|sum_over_time stop at the trailing
//     `len(a.by) > maxGroupBys` check of ast_metrics.go's
//     `MetricsAggregate.validate`, so five keys are accepted.
//   - quantile_over_time / histogram_over_time stop at that same method's
//     per-op `len(a.by) >= maxGroupBys` checks because the synthetic
//     `__bucket` label occupies one of the five slots, and avg_over_time
//     does the same in engine_metrics_average.go's
//     `averageOverTimeAggregator.validate` for its own count-carrying
//     companion series.
const maxGroupBys = 5

// ValidationError is returned by Parse for a query that parses cleanly but
// breaks one of the language's static rules. It is distinct from
// ParseError because nothing about the TEXT was wrong — the grammar
// accepted it and the tree is well formed; the tree merely fails a rule
// the reference backend enforces over the shape or the types of that tree.
//
// See the package doc comment above for the rules enforced here and the
// two the reference enforces that cerberus deliberately does not adopt.
type ValidationError struct{ msg string }

// Error renders the message with the reference backend's `invalid TraceQL
// query: ` prefix, so the wire text a client sees matches.
func (e *ValidationError) Error() string { return "invalid TraceQL query: " + e.msg }

func newValidationError(format string, args ...any) *ValidationError {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// comparableWith reports whether operands of the statically-known types t
// and other may meet under a binary operator. It is deliberately
// permissive: the rule exists to reject the provably impossible, not to
// demand exact types.
//
//   - TypeAttribute is the "resolved at query time" type a scoped
//     attribute carries. Its real type varies span by span, so no static
//     verdict is possible and the pair always matches; a span whose value
//     turns out to be incomparable simply does not match the filter (see
//     coerceNumericFieldAccess in the lowering for how that per-span
//     "no match" is produced in SQL).
//   - nil compares against anything — `{ span.foo != nil }` is the
//     existence idiom.
//   - The numeric family (int / float / duration) is inter-comparable;
//     every other type meets only itself.
//   - An array meets what its elements meet. The grammar has no array
//     literal: the only producer is the array fold in rewrite.go, which
//     Parse applies after this rule, so it reaches only the lenient parse,
//     whose tree is validated rewritten, as the reference validates it
//     (ExtractConditionGroups). The fold merges literals of one family, so
//     a chain that folds into a mismatched array comparison holds a
//     mismatched scalar comparison as well.
func (t StaticType) comparableWith(other StaticType) bool {
	if t.meetsAnyOperand() || other.meetsAnyOperand() || t.comparisonFamily() == other.comparisonFamily() {
		return true
	}
	return t.comparableWithElementsOf(other) || other.comparableWithElementsOf(t)
}

// comparableWithElementsOf reports whether t is comparable with the
// elements of the array type array.
func (t StaticType) comparableWithElementsOf(array StaticType) bool {
	element, ok := arrayElementTypes[array]
	return ok && t.comparableWith(element)
}

// arrayElementTypes is the type of the elements of each array type.
var arrayElementTypes = map[StaticType]StaticType{
	TypeIntArray:     TypeInt,
	TypeFloatArray:   TypeFloat,
	TypeStringArray:  TypeString,
	TypeBooleanArray: TypeBoolean,
}

// meetsAnyOperand reports whether t is one of the two types that compare
// against every other: nil and the query-time-typed attribute.
func (t StaticType) meetsAnyOperand() bool { return t == TypeNil || t == TypeAttribute }

// comparisonFamily maps every numeric type onto one representative, so
// int, float and duration compare as one family; any other type is its
// own family.
func (t StaticType) comparisonFamily() StaticType {
	if t.isNumeric() {
		return TypeFloat
	}
	return t
}

// binaryTypesValid reports whether op accepts both lhsT and rhsT as
// operands — the reference's second static-typing rule, checked only
// after comparableWith has already confirmed the two sides are
// statically compatible with EACH OTHER. The two rules catch different
// mistakes: `{ name > 3 }` fails comparableWith (String vs Int, no
// sensible comparison exists at all); `{ .foo && 3 }` passes it (Int
// matches nothing else at play except itself, but TypeAttribute matches
// anything) and fails this rule instead, because `&&` never accepts an
// Int operand regardless of what it is compared against.
func (op Operator) binaryTypesValid(lhsT, rhsT StaticType) bool {
	return binaryTypeValid(op, lhsT) && binaryTypeValid(op, rhsT)
}

// binaryTypeValid reports whether op accepts a single operand of type t,
// independent of the other side. TypeAttribute is query-time typed, so it
// is always valid — a per-span mismatch is a per-span "no match", not a
// static error (see comparableWith).
func binaryTypeValid(op Operator, t StaticType) bool {
	if t == TypeAttribute {
		return true
	}
	switch t {
	case TypeBoolean, TypeBooleanArray:
		return operatorIn(op, booleanBinaryOperators)
	case TypeInt, TypeFloat, TypeDuration, TypeIntArray, TypeFloatArray:
		return operatorIn(op, numericBinaryOperators)
	case TypeString, TypeStringArray:
		return operatorIn(op, stringBinaryOperators)
	case TypeNil, TypeStatus, TypeKind:
		return operatorIn(op, equalityOnlyBinaryOperators)
	default:
		return false
	}
}

// The four operator sets binaryTypeValid dispatches on, one per operand
// family — pulled out to package level so the function itself is a plain
// switch over operatorIn calls rather than a wall of `||` chains, which is
// what drove its cyclomatic complexity over golangci-lint's cyclop budget.
var (
	booleanBinaryOperators = []Operator{
		OpAnd, OpOr, OpEqual, OpNotEqual, OpIn, OpNotIn,
	}
	numericBinaryOperators = []Operator{
		OpAdd, OpSub, OpMult, OpDiv, OpMod, OpPower,
		OpEqual, OpNotEqual, OpGreater, OpGreaterEqual, OpLess, OpLessEqual,
		OpIn, OpNotIn,
	}
	stringBinaryOperators = []Operator{
		OpEqual, OpNotEqual, OpRegex, OpNotRegex,
		OpGreater, OpGreaterEqual, OpLess, OpLessEqual,
		OpIn, OpNotIn, OpRegexMatchAny, OpRegexMatchNone,
	}
	equalityOnlyBinaryOperators = []Operator{OpEqual, OpNotEqual}
)

// acceptsUnaryOperand reports whether op accepts an operand of type t —
// `{ -name = "a" }`: unary `-` requires a numeric operand, and `name` is
// always a String. TypeAttribute is query-time typed, so any operator
// accepts it; an operator with no entry in unaryOperandRules accepts
// nothing else.
func (op Operator) acceptsUnaryOperand(t StaticType) bool {
	accepts, unary := unaryOperandRules[op]
	return t == TypeAttribute || (unary && accepts(t))
}

// unaryOperandRules holds, per unary operator, the operand types it
// accepts. The two existence operators are produced only by the
// nil-comparison fold in makeFieldBinary, never by surface syntax, and
// accept any operand, as the reference does.
var unaryOperandRules = map[Operator]func(StaticType) bool{
	OpSub:       StaticType.isNumeric,
	OpNot:       func(t StaticType) bool { return t == TypeBoolean },
	OpExists:    anyOperandType,
	OpNotExists: anyOperandType,
}

func anyOperandType(StaticType) bool { return true }

// validate reports the first static rule violation in r, or nil when the
// whole tree validates. It checks the spanset pipeline, then the metrics
// first stage, then the second stage, and last that a compare() first stage
// has no second stage, the order the reference reports in.
//
// The pipeline traversal walks every stage of the WHOLE query. The metrics
// second stage carries no expression; validate checks only the topk /
// bottomk limit there (validateSecondStage).
func (r *RootExpr) validate() error {
	if r == nil {
		return nil
	}
	if err := validatePipeline(r.Pipeline); err != nil {
		return err
	}
	if err := validateFirstStage(r.MetricsPipeline); err != nil {
		return err
	}
	if err := validateSecondStage(r.MetricsSecondStage); err != nil {
		return err
	}
	if _, compare := r.MetricsPipeline.(*MetricsCompare); compare && r.MetricsSecondStage != nil {
		return &ValidationError{msg: compareWithSecondStage}
	}
	return nil
}

// validateCompare applies the reference's compare() rules: its filter is a
// SpansetFilter like any other, under the same boolean-result rule; its
// top-N is positive; and its window, when given, is two positive
// timestamps, the end after the start.
func validateCompare(cmp *MetricsCompare) error {
	if err := validateSpansetFilterResult(cmp.Filter(), cmp.Filter().Expression); err != nil {
		return err
	}
	if cmp.TopN() <= 0 {
		return &ValidationError{msg: compareTopNNotPositive}
	}
	if cmp.Start() == 0 && cmp.End() == 0 {
		return nil
	}
	if cmp.Start() <= 0 || cmp.End() <= 0 {
		return &ValidationError{msg: compareTimestampsNotPositive}
	}
	if cmp.End() <= cmp.Start() {
		return &ValidationError{msg: compareEndNotAfterStart}
	}
	return nil
}

// validateSecondStage rejects a `topk(N)` or `bottomk(N)` second stage whose
// N is not positive, alone or anywhere in a chain of second stages. A zero
// limit would otherwise select no series at all.
func validateSecondStage(ss SecondStageElement) error {
	switch s := ss.(type) {
	case *TopKBottomK:
		if s.Limit() <= 0 {
			return &ValidationError{msg: secondStageLimitNotPositive}
		}
	case *ChainedSecondStage:
		for _, e := range s.Elements() {
			if err := validateSecondStage(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateFirstStage applies the reference's metrics first-stage rules:
// compare()'s (validateCompare), and the metrics-aggregate rules — the
// phi range and the `by(...)` ceiling. The aggregate rules live on the reference's own
// `MetricsAggregate.validate` / `averageOverTimeAggregator.validate`
// (in pkg/traceql/ast_metrics.go and engine_metrics_average.go) rather than
// in ast_validate.go, but they are static rules over the parsed tree exactly
// like the ones above, and the reference reaches them from the same
// query-time validate() walk.
//
// A standalone `| by(X)` stage before the aggregate is a GroupOperation the
// metrics validator never sees, in the reference as here, so its key does not
// count against the ceiling.
func validateFirstStage(fs FirstStageElement) error {
	switch a := fs.(type) {
	case *MetricsCompare:
		if a == nil {
			return nil
		}
		return validateCompare(a)
	case *MetricsAggregate:
		if a == nil {
			return nil
		}
		return validateMetricsAggregate(a)
	case *AverageOverTimeAggregator:
		if a == nil {
			return nil
		}
		// avg_over_time reserves a slot for the companion count series
		// it carries alongside each value series, so its ceiling is the
		// strict one.
		return validateGroupByCount(len(a.GroupBy()), maxGroupBys-1)
	}
	return nil
}

// validateMetricsAggregate applies the two rules the reference keeps on
// `MetricsAggregate.validate` in pkg/traceql/ast_metrics.go: the `by(...)`
// ceiling, whose threshold depends on whether the aggregate reserves a slot
// for the synthetic `__bucket` label, and the [0,1] range every
// quantile_over_time phi must sit in.
func validateMetricsAggregate(a *MetricsAggregate) error {
	// quantile_over_time and histogram_over_time both reserve a group-by
	// slot for the synthetic `__bucket` label, so they stop one key
	// earlier than the plain per-step reducers.
	limit := maxGroupBys
	switch a.Op() {
	case MetricsAggregateQuantileOverTime, MetricsAggregateHistogramOverTime:
		limit = maxGroupBys - 1
	}
	if err := validateGroupByCount(len(a.GroupBy()), limit); err != nil {
		return err
	}
	if a.Op() != MetricsAggregateQuantileOverTime {
		return nil
	}
	for _, q := range a.Quantiles() {
		if q < 0 || q > 1 {
			return newValidationError(quantileRangeFormat, q)
		}
	}
	return nil
}

// validateGroupByCount rejects a metrics aggregate carrying more than limit
// `by(...)` keys, naming the count the client wrote — the reference's own
// message shape.
func validateGroupByCount(n, limit int) error {
	if n > limit {
		return newValidationError(unsupportedGroupBysFormat, n)
	}
	return nil
}

func validatePipeline(p Pipeline) error {
	for _, elem := range p.Elements {
		if err := validatePipelineElement(elem); err != nil {
			return err
		}
	}
	return nil
}

func validatePipelineElement(elem PipelineElement) error {
	if expr, ok := spansetFilterExpression(elem); ok {
		return validateSpansetFilterResult(elem, expr)
	}
	switch e := elem.(type) {
	case SpansetOperation:
		return validateSpansetExpr(e)
	case ScalarFilter:
		return validateScalarFilterStage(e)
	case GroupOperation:
		if err := validateFieldExpr(e.Expression); err != nil {
			return err
		}
		// `| by(1)` groups every span into one bucket keyed by a constant.
		// The reference rejects it (pkg/traceql/ast_validate.go's
		// `GroupOperation.validate`) rather
		// than answering, and it is not a harmless no-op here: the grouping
		// key reaches the emitter as a projected constant, so cerberus
		// answered 200 with a single synthetic group.
		if !ReferencesSpan(e.Expression) {
			return newValidationError(groupReferencesSpanFormat, e.String())
		}
		return nil
	case Pipeline:
		return validatePipeline(e)
	}
	// SelectOperation and CoalesceOperation name attributes and nothing
	// else: an attribute is a leaf, so there is no binary node to check.
	return nil
}

func validateSpansetExpr(se SpansetExpression) error {
	if expr, ok := spansetFilterExpression(se); ok {
		return validateSpansetFilterResult(se, expr)
	}
	switch s := se.(type) {
	case SpansetOperation:
		if err := validateSpansetExpr(s.LHS); err != nil {
			return err
		}
		return validateSpansetExpr(s.RHS)
	case ScalarFilter:
		return validateScalarFilterStage(s)
	case Pipeline:
		return validatePipeline(s)
	}
	return nil
}

// validateSpansetFilterResult type-checks a SpansetFilter's expression and
// then applies the reference's span-filter result-type rule: the
// expression must resolve to a boolean (or stay query-time typed) —
// `{ duration }` and `{ 3 }` both name a value, not a predicate, and the
// reference rejects both. elem carries the original node so the message
// names the whole `{ ... }` filter, matching the reference's own wording.
func validateSpansetFilterResult(elem Element, expr FieldExpression) error {
	if err := validateFieldExpr(expr); err != nil {
		return err
	}
	t := expr.impliedType()
	if t != TypeAttribute && t != TypeBoolean {
		return newValidationError(spanFilterBooleanFormat, elem.String())
	}
	return nil
}

// validateAggregate type-checks an aggregate's inner expression and then
// applies the reference's number-type rule: `max` / `min` / `sum` / `avg`
// must resolve to a number (or stay query-time typed) — `max(name)`:
// `name` is always a String. `count()` carries no inner expression and is
// exempt, matching the reference.
func validateAggregate(a Aggregate) error {
	inner := a.InnerExpr()
	if inner == nil {
		return nil
	}
	if err := validateFieldExpr(inner); err != nil {
		return err
	}
	t := inner.impliedType()
	if t != TypeAttribute && !t.isNumeric() {
		return newValidationError(aggregateNumericFormat, a.String())
	}
	// `| avg(1)` aggregates a constant: every span contributes the same
	// literal, so the answer says nothing about the trace. The reference
	// rejects it (pkg/traceql/ast_validate.go's `Aggregate.validate`);
	// without the rule
	// cerberus emitted `avg(1)` and answered 200.
	if !ReferencesSpan(inner) {
		return newValidationError(aggregateReferencesSpanFormat, a.String())
	}
	return nil
}

// ReferencesSpan reports whether fe names any span field — an attribute or
// an intrinsic — anywhere in its tree. It is the reference's
// `FieldExpression.referencesSpan` in pkg/traceql/ast.go (with
// `Static.referencesSpan` false and `Attribute.referencesSpan` true),
// spelled as a walk here rather than a method per node. The reference
// evaluates a span-free expression at parse time, so lowering reads it to
// tell such an expression from one evaluated per span.
func ReferencesSpan(fe FieldExpression) bool {
	switch e := fe.(type) {
	case *BinaryOperation:
		if e == nil {
			return false
		}
		return ReferencesSpan(e.LHS) || ReferencesSpan(e.RHS)
	case UnaryOperation:
		return ReferencesSpan(e.Expression)
	case Attribute:
		return true
	}
	// Static is the only remaining leaf, and a literal names no span field.
	return false
}

// validateScalarFilterStage validates a scalar filter: each operand's own
// rules first, then the operand types, then the operand shapes a scalar
// filter admits — a single aggregate on the left and a literal on the right,
// either one possibly parenthesised. Arithmetic on either side, a literal on
// the left, a scalar pipeline on either side, or an aggregate on the right is
// rejected with the reference's message for that side. The order is the
// reference's (pkg/traceql/ast_validate.go's `ScalarFilter.validate`): a
// comparison between a scalar pipeline and a string reports the type
// mismatch, not the unsupported left side.
//
// The surface is exactly the reference's on purpose. Cerberus once lowered
// arithmetic between aggregates and an aggregate on the right (#1708,
// #1981) and withdrew both (#1984): as a drop-in Tempo replacement it gains
// nothing from answering a query no Tempo client can send, and each extra
// shape is a divergence to monitor.
func validateScalarFilterStage(f ScalarFilter) error {
	if err := validateScalarExpr(f.LHS); err != nil {
		return err
	}
	if err := validateScalarExpr(f.RHS); err != nil {
		return err
	}
	if err := matchOperands(f.Op, f.LHS, f.RHS, f); err != nil {
		return err
	}
	if !isAggregateOperand(f.LHS) {
		return &ValidationError{msg: scalarFilterLHSUnsupported}
	}
	if !isStaticOperand(f.RHS) {
		return &ValidationError{msg: scalarFilterRHSUnsupported}
	}
	return nil
}

// isAggregateOperand reports whether a scalar operand is a single aggregate.
func isAggregateOperand(e ScalarExpression) bool {
	_, ok := e.(Aggregate)
	return ok
}

// isStaticOperand reports whether a scalar operand is a single literal.
func isStaticOperand(e ScalarExpression) bool {
	_, ok := e.(Static)
	return ok
}

// validateScalarOperation validates arithmetic between scalar operands
// (`max(duration) + 1`): each operand's own rules, then the operand types.
func validateScalarOperation(o ScalarOperation) error {
	if err := validateScalarExpr(o.LHS); err != nil {
		return err
	}
	if err := validateScalarExpr(o.RHS); err != nil {
		return err
	}
	return matchOperands(o.Op, o.LHS, o.RHS, o)
}

func validateScalarExpr(se ScalarExpression) error {
	switch s := se.(type) {
	case ScalarOperation:
		return validateScalarOperation(s)
	case Aggregate:
		return validateAggregate(s)
	case ScalarPipeline:
		if err := validatePipeline(s.Stages); err != nil {
			return err
		}
		return validateAggregate(s.Aggregate)
	}
	return nil
}

// validateFieldExpr type-checks a field expression bottom-up: the deepest
// mismatch is the one reported, so the message names the sub-expression
// that is actually wrong rather than the whole filter.
func validateFieldExpr(fe FieldExpression) error {
	_, err := validateFieldExprType(fe)
	return err
}

// validateFieldExprType is validateFieldExpr, returning fe's implied type.
// Each operation's type is computed from the types its operands' walks
// returned, so the walk reads every node once however deep the expression.
func validateFieldExprType(fe FieldExpression) (StaticType, error) {
	switch e := fe.(type) {
	case *BinaryOperation:
		lhsT, err := validateFieldExprType(e.LHS)
		if err != nil {
			return TypeNil, err
		}
		rhsT, err := validateFieldExprType(e.RHS)
		if err != nil {
			return TypeNil, err
		}
		if err := matchOperandTypes(e.Op, lhsT, rhsT, e.LHS, e.RHS, e); err != nil {
			return TypeNil, err
		}
		if err := validateRegexPattern(e); err != nil {
			return TypeNil, err
		}
		return operationType(e.Op, knownType(lhsT), knownType(rhsT)), nil
	case UnaryOperation:
		t, err := validateFieldExprType(e.Expression)
		if err != nil {
			return TypeNil, err
		}
		if err := validateUnaryOperand(e, t); err != nil {
			return TypeNil, err
		}
		return unaryOperationType(e.Op, knownType(t)), nil
	}
	// Attribute and Static are leaves.
	return fe.impliedType(), nil
}

// knownType is a type already computed, for operationType and
// unaryOperationType.
func knownType(t StaticType) func() StaticType {
	return func() StaticType { return t }
}

// matchOperands applies the two operand-type rules to one binary node,
// naming node in the message so the client sees which sub-expression is
// ill-typed. comparableWith runs first — a mismatch there means no
// operator could ever relate the two operands, which is the more
// fundamental complaint; binaryTypesValid then asks whether THIS operator
// accepts operands of this (now mutually compatible) type.
func matchOperands(op Operator, lhs, rhs typedExpression, node Element) error {
	return matchOperandTypes(op, lhs.impliedType(), rhs.impliedType(), lhs, rhs, node)
}

// matchOperandTypes is matchOperands over the operands' types lhsT and rhsT.
func matchOperandTypes(op Operator, lhsT, rhsT StaticType, lhs, rhs typedExpression, node Element) error {
	if !lhsT.comparableWith(rhsT) {
		return newValidationError(typeMismatchFormat, node.String())
	}
	if isParentMarker(lhs) || isParentMarker(rhs) {
		// The bare `parent` intrinsic (issue #2035's exclusion list) is a
		// cerberus-only structural marker with no reference equivalent —
		// `{ parent && ... }` lowers to a ParentSpanId existence check
		// (edge_intr_parent_with_attrs.txtar). Its TypeNil implied type
		// exists only so it compares against anything (`parent = "<hex>"`
		// in comparableWith above); reference's Nil-restricted-to-
		// Equal/NotEqual operator rule was never designed with this
		// extension in mind and must not constrain which operators it
		// may compose under.
		return nil
	}
	if !op.binaryTypesValid(lhsT, rhsT) {
		return newValidationError(illegalOperationTypesFormat, node.String())
	}
	return nil
}

// isParentMarker reports whether e is the bare `parent` intrinsic
// (Attribute{Intrinsic: IntrinsicParent}), the cerberus-only structural
// marker matchOperands exempts from the operator-validity rule above.
func isParentMarker(e typedExpression) bool {
	a, ok := e.(Attribute)
	return ok && a.Intrinsic == IntrinsicParent
}

// validateUnaryOperand applies the reference's unary operand-type rule to
// o, whose operand's type is t —
// `{ -name = "a" }`: unary `-` requires a numeric operand — after the
// `= nil` rule, in the reference's own order (pkg/traceql/ast_validate.go's
// `UnaryOperation.validate` checks the nil clause before it reads
// impliedType).
func validateUnaryOperand(o UnaryOperation, t StaticType) error {
	if err := validateNilComparison(o); err != nil {
		return err
	}
	if !o.Op.acceptsUnaryOperand(t) {
		return newValidationError(illegalOperationTypeFormat, o.String())
	}
	return nil
}

// resourceServiceNameAttribute is the one NON-intrinsic attribute the
// reference singles out in its `= nil` rule, spelled the way the
// reference spells it (pkg/traceql/ast_validate.go compares against
// `NewScopedAttribute(AttributeScopeResource, false, "service.name")`).
var resourceServiceNameAttribute = NewScopedAttribute(AttributeScopeResource, false, "service.name")

// validateNilComparison applies the reference's `<x> = nil` rejection
// (pkg/traceql/ast_validate.go's `UnaryOperation.validate`, repeated at
// fetch time by tempodb/encoding/vparquet4's `checkConditions`, and
// listed as invalid in pkg/traceql/test_examples.yaml).
//
// The predicate is narrow on three axes, and widening any of them would
// take a working query off a dashboard:
//
//   - The OPERATOR. Only OpNotExists — the node both `{ x = nil }` and
//     `{ nil = x }` fold to — is covered. `!= nil` (OpExists) is legal on
//     every operand, and load-bearing: Grafana Traces Drilldown appends
//     `&& <groupBy> != nil` to every breakdown query it issues.
//   - The OPERAND SHAPE. Only a bare Attribute. A compound operand
//     (`{ (span.a + 1) = nil }`) always evaluates to a non-nil Static, so
//     the reference folds it to a constant rather than rejecting it.
//   - The ATTRIBUTE. Any intrinsic, plus resource.service.name and
//     nothing else. An ordinary user attribute may legitimately be absent
//     in any scope, `{ span.foo = nil }` included, and `service.name` is
//     special only under the resource scope — `{ span.service.name = nil }`
//     and `{ .service.name = nil }` both stay accepted.
//
// The parent qualifier is the one place this reads wider than the
// reference's literal expression, and it has to. The reference compares
// the whole Attribute struct, parent flag included, so
// `parent.resource.service.name` misses this clause there — but only
// because `Attribute.validate` a few lines further on rejects EVERY
// parent-scoped attribute as unsupported, so the reference rejects that
// query anyway. cerberus supports the parent scope (#2035), and the
// reason resource.service.name can never be nil — OTLP mandates it on
// every resource — holds for the parent span's resource identically.
// Matching on scope and name therefore rejects exactly the set the
// reference rejects, where struct equality would have let one member of
// it through.
func validateNilComparison(o UnaryOperation) error {
	if o.Op != OpNotExists {
		return nil
	}
	attr, ok := o.Expression.(Attribute)
	if !ok {
		return nil
	}
	switch {
	case attr.Intrinsic != IntrinsicNone:
		return newValidationError(intrinsicNilFormat, attr)
	case attr.Scope == resourceServiceNameAttribute.Scope &&
		attr.Name == resourceServiceNameAttribute.Name:
		return newValidationError(resourceServiceNameNilFormat, attr)
	}
	return nil
}

// validateRegexPattern applies the reference's compile-time regex check —
// `{ span.x =~ "[" }`: an unparsable pattern cannot match anything on any
// span, so the reference rejects it as a mistake in the query text rather
// than accepting it and matching nothing forever. Only a literal (Static)
// String pattern can be checked here; a dynamic attribute pattern
// (`x =~ y`) is resolved per span at query time and has no text to
// validate until then.
func validateRegexPattern(o *BinaryOperation) error {
	if o.Op != OpRegex && o.Op != OpNotRegex {
		return nil
	}
	static, ok := o.RHS.(Static)
	if !ok {
		// A per-span pattern (`{ span.a =~ span.b }`) is not a pattern the
		// engine can compile once and reuse, and the reference refuses it
		// outright — pkg/traceql/ast_validate.go's `BinaryOperation.validate`
		// requires a Static RHS. cerberus must too:
		// its lowering emits ClickHouse's `match(haystack, pattern)`, whose
		// pattern argument must be constant — a non-constant one aborts the
		// query at execution time, so the client saw a 502 carrying a
		// ClickHouse error where the reference answers 400.
		return newValidationError(regexNonStaticFormat, OpRegex, OpNotRegex, o.RHS.String())
	}
	if static.Type != TypeString {
		return nil
	}
	if _, err := regexp.Compile(static.EncodeToString(false)); err != nil {
		return newValidationError(invalidRegexFormat, o.RHS.String())
	}
	return nil
}

// spansetFilterExpression returns the filter expression behind either form
// of SpansetFilter. The parser builds the pointer form, but every method
// on SpansetFilter has a value receiver, so the value form satisfies
// PipelineElement and SpansetExpression too; accepting both keeps a
// hand-constructed AST from silently walking past a filter.
func spansetFilterExpression(e any) (FieldExpression, bool) {
	switch f := e.(type) {
	case *SpansetFilter:
		if f == nil {
			return nil, false
		}
		return f.Expression, true
	case SpansetFilter:
		return f.Expression, true
	}
	return nil, false
}
