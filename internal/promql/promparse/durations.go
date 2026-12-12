package promparse

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
)

// DurationError is a duration expression Prometheus's engine refuses while it
// builds the query, before any data is read: a range or step that is not
// positive, a NaN, infinite or out-of-range value, or a division or modulo by
// zero. Prometheus's HTTP API answers it 400 errorType=bad_data.
type DurationError struct {
	err error
}

func (e *DurationError) Error() string { return e.err.Error() }

// Unwrap returns the underlying error.
func (e *DurationError) Unwrap() error { return e.err }

// maxDurationSeconds is the largest duration, in seconds, that converts to
// int64 nanoseconds without overflow: the bound Prometheus's duration
// evaluation and its duration-literal grammar both apply.
const maxDurationSeconds = 1 << 63 / 1e9

// EvalDuration returns the value Prometheus gives the duration expression e
// (a MatrixSelector's RangeExpr, a selector's or subquery's
// OriginalOffsetExpr, a subquery's RangeExpr or StepExpr) for a query whose
// step is step and whose end minus start is queryRange: `step()` is step,
// `range()` is queryRange, and the arithmetic is float64 seconds,
// truncated to whole milliseconds. allowNegative is true for an offset and
// false for a range or a step, which must be positive.
//
// It is the parser package's grammar plus the engine's durationVisitor: the
// grammar leaves a duration expression's field (Range, OriginalOffset, Step)
// at zero and stores the expression, and the engine evaluates it once per
// query, with the request's step and range, before anything else reads the
// field. A *DurationError reports the values the engine refuses.
func EvalDuration(e parser.Expr, step, queryRange time.Duration, allowNegative bool) (time.Duration, error) {
	seconds, err := evalDurationSeconds(e, step, queryRange)
	if err != nil {
		return 0, &DurationError{err: err}
	}
	pos := e.PositionRange()
	switch {
	case math.IsNaN(seconds) || math.IsInf(seconds, 0):
		return 0, &DurationError{err: verbatimErrorf("%d:%d: duration is NaN or infinite", pos.Start, pos.End)}
	case seconds <= 0 && !allowNegative:
		return 0, &DurationError{err: verbatimErrorf("%d:%d: duration must be greater than 0", pos.Start, pos.End)}
	case seconds > maxDurationSeconds || seconds < -maxDurationSeconds:
		return 0, &DurationError{err: verbatimErrorf("%d:%d: duration is out of range", pos.Start, pos.End)}
	}
	return time.Duration(seconds*float64(time.Second/time.Millisecond)) * time.Millisecond, nil
}

// errUnexpectedDuration reports a node the grammar never puts in a duration
// expression.
var errUnexpectedDuration = errors.New("unexpected duration expression")

// evalDurationSeconds is the engine's evaluateDurationExpr: e's value in
// float64 seconds.
func evalDurationSeconds(e parser.Expr, step, queryRange time.Duration) (float64, error) {
	switch n := e.(type) {
	case *parser.NumberLiteral:
		return n.Val, nil
	case *parser.DurationExpr:
		var lhs, rhs float64
		var err error
		if n.LHS != nil {
			if lhs, err = evalDurationSeconds(n.LHS, step, queryRange); err != nil {
				return 0, err
			}
		}
		if n.RHS != nil {
			if rhs, err = evalDurationSeconds(n.RHS, step, queryRange); err != nil {
				return 0, err
			}
		}
		pos := e.PositionRange()
		switch n.Op {
		case parser.STEP:
			return step.Seconds(), nil
		case parser.RANGE:
			return queryRange.Seconds(), nil
		case parser.MIN_OF:
			return math.Min(lhs, rhs), nil
		case parser.MAX_OF:
			return math.Max(lhs, rhs), nil
		case parser.ADD:
			if n.LHS == nil {
				return rhs, nil
			}
			return lhs + rhs, nil
		case parser.SUB:
			if n.LHS == nil {
				return -rhs, nil
			}
			return lhs - rhs, nil
		case parser.MUL:
			return lhs * rhs, nil
		case parser.DIV:
			if rhs == 0 {
				return 0, verbatimErrorf("%d:%d: division by zero", pos.Start, pos.End)
			}
			return lhs / rhs, nil
		case parser.MOD:
			if rhs == 0 {
				return 0, verbatimErrorf("%d:%d: modulo by zero", pos.Start, pos.End)
			}
			return math.Mod(lhs, rhs), nil
		case parser.POW:
			return math.Pow(lhs, rhs), nil
		default:
			return 0, fmt.Errorf("%w operator %q", errUnexpectedDuration, n.Op)
		}
	default:
		return 0, fmt.Errorf("%w type %T", errUnexpectedDuration, n)
	}
}

// DurationOperand is one duration expression a node carries, nil when the
// node spells that duration as a literal or not at all.
type DurationOperand struct {
	Expr *parser.DurationExpr
	// AllowNegative is true for an offset, false for a range or a step.
	AllowNegative bool
}

// maxDurationOperands is the most duration expressions one node carries: a
// subquery's offset, step and range.
const maxDurationOperands = 3

// Durations returns the duration expressions node carries, in the order
// Prometheus's durationVisitor evaluates them: a selector's offset, a range
// selector's range, and a subquery's offset, then step, then range.
func Durations(node parser.Node) [maxDurationOperands]DurationOperand {
	switch n := node.(type) {
	case *parser.VectorSelector:
		return [maxDurationOperands]DurationOperand{{Expr: n.OriginalOffsetExpr, AllowNegative: true}}
	case *parser.MatrixSelector:
		return [maxDurationOperands]DurationOperand{{Expr: n.RangeExpr}}
	case *parser.SubqueryExpr:
		return [maxDurationOperands]DurationOperand{
			{Expr: n.OriginalOffsetExpr, AllowNegative: true},
			{Expr: n.StepExpr},
			{Expr: n.RangeExpr},
		}
	}
	return [maxDurationOperands]DurationOperand{}
}
