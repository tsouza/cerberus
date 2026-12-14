package promparse

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
)

// Request is the request a query's duration expressions are evaluated for:
// `step()` is Step and `range()` is Range, the request's end minus its
// start. An instant query's Step and Range are both zero.
//
// Offline marks a consumer that reads the tree for no request at all, the
// migration retention walk: `step()` and `range()` name no value there, so
// [Prepare] neither checks nor evaluates an expression naming either
// ([NamesRequest]) and leaves its field at zero. Such a consumer sets aside
// every query in which a field it reads holds one.
type Request struct {
	Step, Range time.Duration
	Offline     bool
}

// Prepare returns expr as every consumer that answers or measures a parsed
// PromQL query reads it, or the error that refuses it. It is the one
// admission those consumers run before they read a field: internal/promql's
// lowering runs it first in every entry point, and internal/migrate's
// retention walk runs it with an [Request.Offline] request.
//
// Every field of upstream's syntax tree is in one of four sets, and Prepare
// walks every node with a case per node type the grammar builds:
//
//   - fields the consumers read (a selector's name, matchers, offset and
//     `@` modifier, a range, a step, an operator and its operands) pass;
//   - a duration expression (MatrixSelector.RangeExpr, a selector's or a
//     subquery's OriginalOffsetExpr, SubqueryExpr.RangeExpr and StepExpr)
//     is evaluated with [EvalDuration] into the field the consumers read
//     (Range, OriginalOffset, Step), as Prometheus's engine evaluates it
//     before anything reads the field;
//   - a field that changes the answer and that no consumer reads (the
//     `anchored` and `smoothed` modifiers wherever they change it, and the
//     `fill` binary-operator modifiers), and every field only Prometheus's
//     engine sets (VectorSelector.Offset, SkipHistogramBuckets,
//     UnexpandedSeriesSet, Series and SubqueryExpr.Offset) when it is set,
//     refuses the query;
//   - the rest (positions, printer state, and the parser's own
//     BypassEmptyMatcherCheck) changes no answer.
//
// A node of any other type refuses the query, so a node a parser upgrade
// adds is refused until a consumer reads it.
//
// The refusals come in Prometheus's order: the first duration expression
// its engine refuses while it builds the query (a *[DurationError], 400 on
// the HTTP API), in the order its durationVisitor meets them, before any
// construct cerberus cannot answer, which Prometheus would only meet while
// it evaluates the query.
//
// expr itself is never modified: a node whose fields Prepare fills is a
// copy ([MapExpr]).
func Prepare(expr parser.Expr, req Request) (parser.Expr, error) {
	a := admission{req: req}
	a.walk(expr, nil, false)
	if a.duration != nil {
		return nil, a.duration
	}
	if a.refusal != nil {
		return nil, a.refusal
	}
	return MapExpr(expr, a.fold), nil
}

// admission accumulates the first error of each kind [Prepare] reports.
type admission struct {
	req               Request
	duration, refusal error
}

// walk visits node and its subtree in pre-order. call is the function call
// node is an argument of, looking through parentheses as Prometheus's
// PreprocessExpr unwraps them from a call's arguments; inMatrix reports
// whether node is a range selector's own selector.
func (a *admission) walk(node parser.Expr, call *parser.Call, inMatrix bool) {
	if a.duration != nil {
		return
	}
	for _, op := range Durations(node) {
		if a.duration == nil {
			a.duration = a.checkDuration(op)
		}
	}
	switch n := node.(type) {
	case *parser.VectorSelector:
		a.refuse(engineSelectorFieldError(n))
		if !inMatrix {
			a.refuse(instantModifierError(n))
		}
	case *parser.MatrixSelector:
		if vs, ok := n.VectorSelector.(*parser.VectorSelector); ok {
			a.refuse(rangeModifierError(vs, call))
		}
		a.walk(n.VectorSelector, nil, true)
	case *parser.SubqueryExpr:
		if n.Offset != 0 {
			a.refuse(fmt.Errorf("promql: cerberus cannot answer a subquery carrying an evaluation offset only Prometheus's engine sets (%s)", n))
		}
		a.walk(n.Expr, nil, false)
	case *parser.AggregateExpr:
		a.walk(n.Expr, nil, false)
		if n.Param != nil {
			a.walk(n.Param, nil, false)
		}
	case *parser.BinaryExpr:
		if m := n.VectorMatching; m != nil && (m.FillValues.LHS != nil || m.FillValues.RHS != nil) {
			a.refuse(fmt.Errorf("promql: cerberus cannot answer a binary operation carrying a fill modifier (%s)", n))
		}
		a.walk(n.LHS, nil, false)
		a.walk(n.RHS, nil, false)
	case *parser.Call:
		for _, arg := range n.Args {
			a.walk(arg, n, false)
		}
	case *parser.ParenExpr:
		a.walk(n.Expr, call, false)
	case *parser.UnaryExpr:
		a.walk(n.Expr, nil, false)
	case *parser.StepInvariantExpr:
		a.walk(n.Expr, nil, false)
	case *parser.NumberLiteral, *parser.StringLiteral:
	case *parser.DurationExpr:
		// Refused on purpose. The parser builds a duration expression only
		// inside a range, a subquery step or an offset, and stores it in
		// the RangeExpr, StepExpr or OriginalOffsetExpr field Durations
		// reads, never as a node of the expression tree: outside those
		// positions it reads duration literals as numbers and `+`, `(...)`,
		// `max_of(...)` or `step()` as a binary operation, parentheses or a
		// call. Prometheus's engine has no evaluation of a duration
		// expression node either; it fails on one as an unhandled
		// expression type.
		a.refuse(fmt.Errorf("promql: cerberus cannot answer a duration expression as a node of the expression tree (%s)", n))
	default:
		a.refuse(fmt.Errorf("promql: cerberus cannot answer a %T node (%s)", node, node))
	}
}

// refuse records err when it is the first refusal.
func (a *admission) refuse(err error) {
	if a.refusal == nil {
		a.refusal = err
	}
}

// checkDuration returns the error that refuses the duration expression op,
// or nil when op is absent or evaluates.
func (a *admission) checkDuration(op DurationOperand) error {
	if op.Expr == nil {
		return nil
	}
	if a.skip(op.Expr) {
		return nil
	}
	_, err := EvalDuration(op.Expr, a.req.Step, a.req.Range, op.AllowNegative)
	return err
}

// fold returns node with each of its duration expressions evaluated into
// the field consumers read, or node itself when it carries none. The
// expression stays in its own field, as Prometheus's durationVisitor leaves
// it, so the node still prints as the client wrote it. [Prepare] has
// already refused every expression that does not evaluate.
func (a *admission) fold(node parser.Expr) parser.Expr {
	foldInto := func(field *time.Duration, e *parser.DurationExpr, allowNegative bool) {
		if e != nil && !a.skip(e) {
			*field, _ = EvalDuration(e, a.req.Step, a.req.Range, allowNegative)
		}
	}
	switch n := node.(type) {
	case *parser.VectorSelector:
		if n.OriginalOffsetExpr != nil {
			cp := *n
			foldInto(&cp.OriginalOffset, n.OriginalOffsetExpr, true)
			return &cp
		}
	case *parser.MatrixSelector:
		if n.RangeExpr != nil {
			cp := *n
			foldInto(&cp.Range, n.RangeExpr, false)
			return &cp
		}
	case *parser.SubqueryExpr:
		if n.OriginalOffsetExpr == nil && n.StepExpr == nil && n.RangeExpr == nil {
			return n
		}
		cp := *n
		foldInto(&cp.OriginalOffset, n.OriginalOffsetExpr, true)
		foldInto(&cp.Step, n.StepExpr, false)
		foldInto(&cp.Range, n.RangeExpr, false)
		return &cp
	}
	return node
}

// skip reports whether e names a value the request does not have: `step()`
// or `range()` for an [Request.Offline] request.
func (a *admission) skip(e *parser.DurationExpr) bool {
	return a.req.Offline && NamesRequest(e)
}

// NamesRequest reports whether the duration expression e names the
// request's `step()` or `range()`.
func NamesRequest(e *parser.DurationExpr) bool {
	if e == nil {
		return false
	}
	if e.Op == parser.STEP || e.Op == parser.RANGE {
		return true
	}
	lhs, _ := e.LHS.(*parser.DurationExpr)
	rhs, _ := e.RHS.(*parser.DurationExpr)
	return NamesRequest(lhs) || NamesRequest(rhs)
}

// engineSelectorFieldError refuses a selector carrying a field only
// Prometheus's engine sets, which the parser leaves at its zero value.
func engineSelectorFieldError(vs *parser.VectorSelector) error {
	if vs.Offset == 0 && !vs.SkipHistogramBuckets && vs.UnexpandedSeriesSet == nil && vs.Series == nil {
		return nil
	}
	return fmt.Errorf("promql: cerberus cannot answer a selector carrying evaluation state only Prometheus's engine sets (%s)", vs)
}

// anchoredSafeFunctions and smoothedSafeFunctions are Prometheus's
// AnchoredSafeFunctions and SmoothedSafeFunctions: the range functions the
// engine evaluates over an `anchored` or `smoothed` range selector. Over any
// other function it fails the query with the error
// [rangeModifierFunctionError] spells.
var (
	anchoredSafeFunctions = map[string]struct{}{
		"changes": {}, "delta": {}, "increase": {}, "rate": {}, "resets": {},
	}
	smoothedSafeFunctions = map[string]struct{}{
		"delta": {}, "increase": {}, "rate": {},
	}
)

// rangeModifierError returns the refusal of a range selector whose selector
// vs carries the `anchored` or `smoothed` modifier, call being the function
// it is an argument of (nil outside a call), or nil when vs carries
// neither. No consumer reads either modifier: the lowering reads a
// selector's range and lookback the way it reads an unmodified selector's,
// so answering such a query would answer it as though the modifier were
// absent.
//
// The refusal is the 422 errorType=execution Prometheus gives a query it
// cannot evaluate. Over a function outside the modifier's safe set it is
// Prometheus's own error, word for word; over a safe function or outside a
// function call it names cerberus as the side that cannot answer.
func rangeModifierError(vs *parser.VectorSelector, call *parser.Call) error {
	if !vs.Anchored && !vs.Smoothed {
		return nil
	}
	modifier, safe := "anchored", anchoredSafeFunctions
	if vs.Smoothed {
		modifier, safe = "smoothed", smoothedSafeFunctions
	}
	if call == nil {
		return fmt.Errorf("promql: cerberus cannot answer the %s modifier on a range selector outside a function call (%s)", modifier, vs)
	}
	if _, ok := safe[call.Func.Name]; !ok {
		return rangeModifierFunctionError(modifier, safe, call.Func.Name)
	}
	return fmt.Errorf("promql: cerberus cannot answer %s() over a range selector carrying the %s modifier (%s): the lowering reads the range the way it reads an unmodified one", call.Func.Name, modifier, vs)
}

// instantModifierError returns the refusal of the instant selector vs when
// it carries `smoothed`, which Prometheus answers by interpolating each
// sample at the evaluation time, or nil. `anchored` on an instant selector is
// admitted: Prometheus reads it only on a range selector, so `m anchored`
// answers exactly as `m` does.
func instantModifierError(vs *parser.VectorSelector) error {
	if !vs.Smoothed {
		return nil
	}
	return fmt.Errorf("promql: cerberus cannot answer the smoothed modifier on an instant selector (%s): Prometheus interpolates each sample at the evaluation time, and the lowering has no arm for that", vs)
}

// rangeModifierFunctionError is Prometheus's evaluation error for the
// modifier over a function outside its safe set.
func rangeModifierFunctionError(modifier string, safe map[string]struct{}, fn string) error {
	return verbatimErrorf("%s modifier can only be used with: %s - not with %s", modifier, strings.Join(slices.Sorted(maps.Keys(safe)), ", "), fn)
}

// verbatimErrorf builds an error whose message is reference Prometheus's
// own wording, which carries no "promql: " prefix. test/rejection-parity
// catalogues every call to it as it catalogues a prefixed error.
func verbatimErrorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}
