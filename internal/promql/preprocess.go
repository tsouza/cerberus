package promql

import (
	"fmt"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// preprocessQuery returns expr as Prometheus's engine evaluates it for a
// request over [start, end] at step, before the lowering sees it:
//
//   - `start()`, `end()`, `range()` and `step()` are folded to the
//     request's start, end, span and step, in seconds, wherever they sit,
//     as foldQueryContextFunctions folds them once per query. A subquery
//     grid, a frame shift or a run of a split range never changes what
//     they name. Without a request range ([Lower]) `start()` and `end()`
//     name no instant and are left for the lowering to reject.
//   - Every duration expression — a range selector's range, a selector's
//     or subquery's offset, a subquery's range and step, spelled as
//     arithmetic, `step()`, `range()`, `min()` or `max()` — is evaluated
//     into the field the lowering reads (Range, OriginalOffset, Step), as
//     Prometheus's durationVisitor evaluates it once per query, with the
//     request's step and its end minus start ([promparse.EvalDuration]).
//     The grammar leaves those fields at zero for an expression, so no
//     lowering ever reads a range, offset or step from the expression's
//     zero field. A value the engine refuses (a range or step that is not
//     positive, a division by zero) is a *promparse.DurationError, the
//     first in the order Prometheus walks the query.
//   - A subquery's range, offset and step are truncated to whole
//     milliseconds, as Prometheus's subqueryTimeRange reads them
//     (durationMilliseconds): the step is the interval the inner
//     expression is evaluated at, the range and offset place the grid.
//
// A query carrying an `anchored` or `smoothed` modifier whose answer the
// modifier changes is rejected ([rangeModifierError]), after every
// duration expression is evaluated, as Prometheus evaluates them while it
// builds the query and refuses the modifier only while it evaluates it.
//
// A subquery whose step truncates to zero milliseconds is rejected:
// Prometheus aligns the inner evaluation's start by dividing by that
// interval and fails the query on the division by zero.
//
// Every run of nested parentheses is collapsed to one pair first
// ([CollapseParenChains]), so neither this pass nor any the lowering runs
// after it recurses once per parenthesis.
//
// A `__name__` equality on a value holding U+FFFD becomes the regex
// matcher accepting that value ([matchReplacementCharNames]).
//
// A grouping or vector-matching list names each label in the spelling a
// selector's answer gives it ([spellLabelListsAsProjected]).
//
// expr itself is never modified: a rewritten node is a copy ([mapExpr]).
func preprocessQuery(expr parser.Expr, start, end time.Time, step time.Duration) (parser.Expr, error) {
	expr = CollapseParenChains(expr)
	durations := durationContext{step: step, queryRange: end.Sub(start)}
	if err := checkQuery(expr, durations); err != nil {
		return nil, err
	}
	var err error
	out := mapExpr(expr, func(node parser.Expr) parser.Expr {
		switch n := node.(type) {
		case *parser.Call:
			if v, ok := queryContextValue(n.Func.Name, start, end, step); ok {
				return &parser.NumberLiteral{Val: v, PosRange: n.PosRange}
			}
		case *parser.VectorSelector:
			if n.OriginalOffsetExpr != nil {
				cp := *n
				cp.OriginalOffset = durations.value(n.OriginalOffsetExpr, true)
				return &cp
			}
		case *parser.MatrixSelector:
			if n.RangeExpr != nil {
				cp := *n
				cp.Range = durations.value(n.RangeExpr, false)
				return &cp
			}
		case *parser.SubqueryExpr:
			sq := durations.subquery(n)
			if err == nil {
				err = checkSubqueryStep(sq.Step)
			}
			cp := *sq
			cp.Range = sq.Range.Truncate(time.Millisecond)
			cp.OriginalOffset = sq.OriginalOffset.Truncate(time.Millisecond)
			cp.Offset = sq.Offset.Truncate(time.Millisecond)
			cp.Step = sq.Step.Truncate(time.Millisecond)
			if cp != *n {
				return &cp
			}
		}
		return node
	})
	if err != nil {
		return nil, err
	}
	return spellLabelListsAsProjected(matchReplacementCharNames(out)), nil
}

// durationContext evaluates a query's duration expressions for one request:
// its step and its end minus start.
type durationContext struct {
	step, queryRange time.Duration
}

// checkQuery returns the first duration expression in expr the engine
// refuses, in the order Prometheus's durationVisitor meets them (parser.Walk's
// pre-order, and within a subquery its offset, then its step, then its
// range), or else the first modifier [rangeModifierError] rejects.
func checkQuery(expr parser.Expr, d durationContext) error {
	var c queryCheck
	c.walk(expr, d, nil, false)
	if c.duration != nil {
		return c.duration
	}
	return c.modifier
}

// queryCheck accumulates the first error of each kind [checkQuery] reports.
type queryCheck struct {
	duration, modifier error
}

// walk visits node and its subtree in pre-order. call is the function call
// node is an argument of, looking through parentheses as Prometheus's
// PreprocessExpr unwraps them from a call's arguments; inMatrix reports
// whether node is a range selector's own selector.
func (c *queryCheck) walk(node parser.Node, d durationContext, call *parser.Call, inMatrix bool) {
	if c.duration != nil {
		return
	}
	for _, op := range promparse.Durations(node) {
		if c.duration == nil {
			c.duration = d.checkOne(op.Expr, op.AllowNegative)
		}
	}
	if c.modifier == nil {
		switch n := node.(type) {
		case *parser.VectorSelector:
			if !inMatrix {
				c.modifier = instantModifierError(n)
			}
		case *parser.MatrixSelector:
			if vs, ok := n.VectorSelector.(*parser.VectorSelector); ok {
				c.modifier = rangeModifierError(vs, call)
			}
		}
	}
	childCall, childInMatrix := (*parser.Call)(nil), false
	switch n := node.(type) {
	case *parser.Call:
		childCall = n
	case *parser.ParenExpr:
		childCall = call
	case *parser.MatrixSelector:
		childInMatrix = true
	}
	for child := range parser.ChildrenIter(node) {
		c.walk(child, d, childCall, childInMatrix)
	}
}

// checkOne returns the error the engine gives the duration expression e, or
// nil when e is absent or evaluates.
func (d durationContext) checkOne(e *parser.DurationExpr, allowNegative bool) error {
	if e == nil {
		return nil
	}
	_, err := promparse.EvalDuration(e, d.step, d.queryRange, allowNegative)
	return err
}

// value returns e's evaluated duration. [checkQuery] has already refused
// every query holding an expression it cannot evaluate.
func (d durationContext) value(e parser.Expr, allowNegative bool) time.Duration {
	v, _ := promparse.EvalDuration(e, d.step, d.queryRange, allowNegative)
	return v
}

// subquery returns n with its offset, step and range expressions evaluated
// into OriginalOffset, Step and Range, or n itself when it has none.
func (d durationContext) subquery(n *parser.SubqueryExpr) *parser.SubqueryExpr {
	if n.OriginalOffsetExpr == nil && n.StepExpr == nil && n.RangeExpr == nil {
		return n
	}
	cp := *n
	if n.OriginalOffsetExpr != nil {
		cp.OriginalOffset = d.value(n.OriginalOffsetExpr, true)
	}
	if n.StepExpr != nil {
		cp.Step = d.value(n.StepExpr, false)
	}
	if n.RangeExpr != nil {
		cp.Range = d.value(n.RangeExpr, false)
	}
	return &cp
}

// queryContextValue returns the value Prometheus folds the query-context
// function name to for a request over [start, end] at step, and whether
// name is one preprocessQuery folds. `start()` and `end()` are the
// request's start and end in Unix seconds, truncated to whole
// milliseconds as the engine reads them (timestamp.FromTime); an instant
// query's start and end are both its evaluation time. `range()` is the
// span in seconds; `step()` is the step in seconds, or 0 for an instant
// query, whose start and end coincide.
func queryContextValue(name string, start, end time.Time, step time.Duration) (float64, bool) {
	switch name {
	case "start":
		return unixSeconds(start)
	case "end":
		return unixSeconds(end)
	case "range":
		return end.Sub(start).Seconds(), true
	case "step":
		if start.Equal(end) {
			return 0, true
		}
		return step.Seconds(), true
	}
	return 0, false
}

// unixSeconds returns t in Unix seconds at millisecond resolution, and
// false for the zero time, which names no request instant.
func unixSeconds(t time.Time) (float64, bool) {
	if t.IsZero() {
		return 0, false
	}
	return float64(t.UnixMilli()) / millisPerSecond, true
}

// checkSubqueryStep rejects a subquery step that is positive but under a
// millisecond, which truncates to an evaluation interval of zero
// milliseconds. A step of zero is a subquery that names none, which
// evaluates at the default step.
func checkSubqueryStep(step time.Duration) error {
	if step > 0 && step < time.Millisecond {
		return fmt.Errorf("promql: subquery step %s is under a millisecond, the resolution Prometheus evaluates a subquery at, so its interval is zero", step)
	}
	return nil
}

// mapExpr returns e with fn applied to every node, children first: fn
// receives a node whose children are already mapped and returns the node
// to put in its place, a copy of any node it changes. A node whose
// subtree fn leaves as it is is returned as it is, and e itself is never
// modified.
func mapExpr(e parser.Expr, fn func(parser.Expr) parser.Expr) parser.Expr {
	switch n := e.(type) {
	case *parser.MatrixSelector:
		if vs := mapExpr(n.VectorSelector, fn); vs != n.VectorSelector {
			cp := *n
			cp.VectorSelector = vs
			e = &cp
		}
	case *parser.SubqueryExpr:
		if inner := mapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.Call:
		if args := mapExprs(n.Args, fn); args != nil {
			cp := *n
			cp.Args = args
			e = &cp
		}
	case *parser.AggregateExpr:
		inner, param := mapExpr(n.Expr, fn), n.Param
		if n.Param != nil {
			param = mapExpr(n.Param, fn)
		}
		if inner != n.Expr || param != n.Param {
			cp := *n
			cp.Expr, cp.Param = inner, param
			e = &cp
		}
	case *parser.BinaryExpr:
		if lhs, rhs := mapExpr(n.LHS, fn), mapExpr(n.RHS, fn); lhs != n.LHS || rhs != n.RHS {
			cp := *n
			cp.LHS, cp.RHS = lhs, rhs
			e = &cp
		}
	case *parser.ParenExpr:
		if inner := mapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.UnaryExpr:
		if inner := mapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	case *parser.StepInvariantExpr:
		if inner := mapExpr(n.Expr, fn); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			e = &cp
		}
	}
	return fn(e)
}

// mapExprs returns args with [mapExpr] applied to each, or nil when no
// argument changes.
func mapExprs(args parser.Expressions, fn func(parser.Expr) parser.Expr) parser.Expressions {
	var out parser.Expressions
	for i, a := range args {
		mapped := mapExpr(a, fn)
		if mapped == a {
			continue
		}
		if out == nil {
			out = append(parser.Expressions(nil), args...)
		}
		out[i] = mapped
	}
	return out
}
