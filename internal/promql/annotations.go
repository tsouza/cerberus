package promql

import (
	"math"
	"strconv"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// annotations.go finds the warnings and infos reference Prometheus attaches
// to a successful answer (util/annotations), each in the reference's own
// type and wording and carrying the position of the expression that raised
// it.
//
// Those the query's text and parameters raise on their own are found here,
// by walking the query in the order the reference evaluates it: a quantile
// or limit_ratio parameter out of its domain, and a sort function evaluated
// over more than one instant. Those that depend on the data are named
// conditions ClickHouse answers, all of a query's in one statement
// ([Annotations.Statement]).

// Annotation is one warning or info reference Prometheus attaches to the
// query's answer.
type Annotation struct {
	// Err is the annotation, an util/annotations value: its text, its kind
	// (warning or info) and the position of the expression that raised it.
	Err error
	// Condition, when set, names the condition the annotation holds on:
	// the reference raises Err only when its evaluation meets certain
	// samples, and [Annotations.Statement] answers a row named Condition
	// exactly when the data holds them. Empty for an annotation the
	// query's text and parameters raise on their own.
	Condition string
}

// Annotations is the lowering's annotation sink: the annotations it found,
// in the order the reference raises them, and the plans that answer their
// conditions.
type Annotations struct {
	List []Annotation
	// conditions are plans whose rows each carry, as their metric name,
	// the Condition of an annotation in List the row's samples raise.
	conditions []chplan.Node
}

// annotationsMark is a point in an [Annotations] sink's recording, which
// [Annotations.restore] rolls the sink back to.
type annotationsMark struct{ list, conditions int }

// mark returns the sink's current point.
func (a *Annotations) mark() annotationsMark {
	return annotationsMark{list: len(a.List), conditions: len(a.conditions)}
}

// restore drops everything recorded after m.
func (a *Annotations) restore(m annotationsMark) {
	a.List = a.List[:m.list]
	a.conditions = a.conditions[:m.conditions]
}

// Statement returns the plan answering every condition of the sink's
// annotations in one statement: one row per condition the data holds,
// named by it, as a canonical Sample whose other columns mean nothing. Nil
// when no annotation depends on the data.
func (a *Annotations) Statement(s schema.Metrics) chplan.Node {
	if len(a.conditions) == 0 {
		return nil
	}
	input := a.conditions[0]
	if len(a.conditions) > 1 {
		input = &chplan.UnionAll{Inputs: append([]chplan.Node(nil), a.conditions...)}
	}
	carry := func(column string) chplan.AggFunc {
		return chplan.AggFunc{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}, Alias: column}
	}
	return &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          input,
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}},
		GroupByAliases: []string{s.MetricNameColumn},
		AggFuncs:       []chplan.AggFunc{carry(s.AttributesColumn), carry(s.TimestampColumn), carry(s.ValueColumn)},
	}
}

// recordAnnotation appends a to the lowering's annotation sink, when the
// caller asked for annotations ([LowerOpts.Annotations]).
func (c lowerCtx) recordAnnotation(a Annotation) {
	if c.annotations != nil {
		c.annotations.List = append(c.annotations.List, a)
	}
}

// recordConditionalAnnotation appends err to the lowering's annotation
// sink under a condition of its own, and returns the condition's name.
// The caller records, with [lowerCtx.recordCondition], a plan reading a
// row of that name exactly when the data raises err.
func (c lowerCtx) recordConditionalAnnotation(err error) string {
	name := strconv.Itoa(len(c.annotations.List))
	c.recordAnnotation(Annotation{Err: err, Condition: name})
	return name
}

// recordCondition appends plan, whose rows carry the names of the
// conditions they meet as their metric names, to the lowering's annotation
// sink.
func (c lowerCtx) recordCondition(plan chplan.Node) {
	c.annotations.conditions = append(c.annotations.conditions, plan)
}

// sortFunctions are the functions the reference warns about in a range
// evaluation: their order is lost once the result is grouped by series.
var sortFunctions = map[string]bool{
	"sort": true, "sort_desc": true, "sort_by_label": true, "sort_by_label_desc": true,
}

// atModifierUnsafeFunctions are the functions whose value depends on the
// evaluation instant even over step-invariant arguments, so a call to one
// is never step-invariant (promql.AtModifierUnsafeFunctions).
var atModifierUnsafeFunctions = map[string]bool{
	"days_in_month": true, "day_of_month": true, "day_of_week": true, "day_of_year": true,
	"end": true, "hour": true, "minute": true, "month": true, "year": true,
	"predict_linear": true, "range": true, "start": true, "step": true, "time": true,
	"timestamp": true,
}

// infoFunction is the function whose second argument is selector syntax the
// reference never evaluates.
const infoFunction = "info"

// Quantile and ratio domains the reference checks a parameter against.
const (
	minQuantile = 0
	maxQuantile = 1
	maxRatio    = 1
	minRatio    = -1
)

// staticAnnotations returns the annotations reference Prometheus raises for
// expr, a query preprocessed for a request over [start, end] at step
// ([preprocessQuery]), from its text and parameters alone, in the order the
// reference raises them.
func staticAnnotations(expr parser.Expr, start, end time.Time, step time.Duration) []Annotation {
	w := annotationWalk{
		queryStart:    start.UnixMilli(),
		queryEnd:      end.UnixMilli(),
		stepInvariant: map[parser.Expr]bool{},
	}
	if _, wrap := w.markStepInvariant(expr); wrap {
		w.stepInvariant[expr] = true
	}
	w.walk(expr, evalWindow{start: start.UnixMilli(), end: end.UnixMilli(), interval: step.Milliseconds()})
	return w.out
}

// evalWindow is the span of instants, in Unix milliseconds, one reference
// evaluator evaluates an expression at: from start to end by interval. An
// instant evaluation starts and ends at the same instant.
type evalWindow struct {
	start, end, interval int64
}

// annotationWalk walks a query as the reference evaluates it, collecting
// the annotations its text and parameters raise.
type annotationWalk struct {
	queryStart, queryEnd int64
	// stepInvariant holds the expressions the reference evaluates once, at
	// its evaluator's first instant (PreprocessExpr's StepInvariantExpr
	// wrappers).
	stepInvariant map[parser.Expr]bool
	out           []Annotation
}

func (w *annotationWalk) add(err error) {
	w.out = append(w.out, Annotation{Err: err})
}

// walk visits e evaluated over win, children first, in the reference's
// evaluation order, and records the annotations each node raises.
func (w *annotationWalk) walk(e parser.Expr, win evalWindow) {
	if w.stepInvariant[e] {
		win.end = win.start
	}
	if win.end < win.start {
		// The reference's evaluator answers the empty matrix without
		// evaluating anything below.
		return
	}
	switch n := e.(type) {
	case *parser.ParenExpr:
		w.walk(n.Expr, win)
	case *parser.UnaryExpr:
		w.walk(n.Expr, win)
	case *parser.StepInvariantExpr:
		win.end = win.start
		w.walk(n.Expr, win)
	case *parser.BinaryExpr:
		w.walk(n.LHS, win)
		w.walk(n.RHS, win)
	case *parser.AggregateExpr:
		if n.Param != nil {
			w.walk(unwrapParens(n.Param), win)
		}
		w.walk(n.Expr, win)
		w.aggregateAnnotations(n)
	case *parser.Call:
		w.walkCall(n, win)
	case *parser.SubqueryExpr:
		w.walk(n.Expr, w.subqueryWindow(n, win))
	}
}

// walkCall visits a function call's arguments in the reference's order —
// a subquery argument first, then the others — and records the
// annotations the call raises.
func (w *annotationWalk) walkCall(n *parser.Call, win evalWindow) {
	args := make([]parser.Expr, len(n.Args))
	for i, a := range n.Args {
		args[i] = unwrapParens(a)
	}
	switch n.Func.Name {
	case "label_replace", "label_join", infoFunction:
		// Only the first argument is evaluated as an expression.
		if len(args) > 0 {
			w.walk(args[0], win)
		}
		return
	}
	first := -1
	for i, a := range args {
		if sq, ok := a.(*parser.SubqueryExpr); ok {
			w.walk(sq, win)
			first = i
			break
		}
		if _, ok := a.(*parser.MatrixSelector); ok {
			break
		}
	}
	for i, a := range args {
		if i != first {
			w.walk(a, win)
		}
	}
	// The reference merges a call's own annotations over its arguments',
	// so of two with the same text the call's position wins.
	if sortFunctions[n.Func.Name] && win.start != win.end {
		w.add(annotations.NewSortInRangeQueryWarning(n.PositionRange()))
	}
	switch n.Func.Name {
	case "histogram_quantile":
		w.quantileParam(args[0])
	case "histogram_quantiles":
		const firstQuantileArg = 2
		for _, q := range args[firstQuantileArg:] {
			w.quantileParam(q)
		}
	}
}

// quantileParam records the reference's warning for a quantile parameter
// outside [0, 1], when the parameter's value is the query's own.
func (w *annotationWalk) quantileParam(q parser.Expr) {
	v, ok := TryFoldScalar(q)
	if ok && (math.IsNaN(v) || v < minQuantile || v > maxQuantile) {
		w.add(annotations.NewInvalidQuantileWarning(v, q.PositionRange()))
	}
}

// aggregateAnnotations records the warnings an aggregation's parameter
// raises (rangeEvalAgg): a quantile outside [0, 1], and a limit_ratio
// ratio outside [-1, 1], which the reference caps. A ratio of 0 selects
// nothing and is checked no further.
func (w *annotationWalk) aggregateAnnotations(n *parser.AggregateExpr) {
	if n.Param == nil {
		return
	}
	param := unwrapParens(n.Param)
	v, ok := TryFoldScalar(param)
	if !ok {
		return
	}
	pos := param.PositionRange()
	switch n.Op {
	case parser.QUANTILE:
		switch {
		case math.IsNaN(v):
			w.add(annotations.NewInvalidQuantileWarning(math.NaN(), pos))
		case v > maxQuantile, v < minQuantile:
			w.add(annotations.NewInvalidQuantileWarning(v, pos))
		}
	case parser.LIMIT_RATIO:
		switch {
		case v > maxRatio:
			w.add(annotations.NewInvalidRatioWarning(v, maxRatio, pos))
		case v < minRatio:
			w.add(annotations.NewInvalidRatioWarning(v, minRatio, pos))
		}
	}
}

// subqueryWindow is the window the reference's evaluator for subquery n
// runs over, from the window win of the evaluator n sits in
// (subqueryEvaluationTimes): the multiples of the subquery's step after the
// start of its range, which the range excludes, up to its end, moved back
// by its offset. A pinned subquery's range ends at its pin, less its
// offset.
func (w *annotationWalk) subqueryWindow(n *parser.SubqueryExpr, win evalWindow) evalWindow {
	interval := n.Step.Milliseconds()
	if interval == 0 {
		interval = defaultSubqueryStep.Milliseconds()
	}
	rangeMillis := n.Range.Milliseconds()
	offset := n.OriginalOffset.Milliseconds()
	var lower, end int64
	if pin, ok := w.pin(n.Timestamp, n.StartOrEnd); ok {
		end = pin - offset
		lower = end - rangeMillis
	} else {
		end = win.end
		if win.interval > 0 {
			end = win.start + ((win.end-win.start)/win.interval)*win.interval
		}
		end -= offset
		lower = win.start - offset - rangeMillis
	}
	start := interval * (lower / interval)
	if start <= lower {
		start += interval
	}
	return evalWindow{start: start, end: end, interval: interval}
}

// pin returns the instant an `@` modifier pins its expression at.
func (w *annotationWalk) pin(ts *int64, startOrEnd parser.ItemType) (int64, bool) {
	switch {
	case ts != nil:
		return *ts, true
	case startOrEnd == parser.START:
		return w.queryStart, true
	case startOrEnd == parser.END:
		return w.queryEnd, true
	}
	return 0, false
}

// markStepInvariant reports whether e is step-invariant and whether the
// reference wraps it in a StepInvariantExpr when its parent is not,
// recording in w.stepInvariant every child it wraps (preprocessExprHelper).
func (w *annotationWalk) markStepInvariant(e parser.Expr) (invariant, wrap bool) {
	switch n := e.(type) {
	case *parser.VectorSelector:
		_, pinned := w.pin(n.Timestamp, n.StartOrEnd)
		return pinned, pinned
	case *parser.AggregateExpr:
		return w.markStepInvariant(unwrapParens(n.Expr))
	case *parser.BinaryExpr:
		lhsInvariant, lhsWrap := w.markStepInvariant(n.LHS)
		rhsInvariant, rhsWrap := w.markStepInvariant(n.RHS)
		if lhsInvariant && rhsInvariant {
			return true, true
		}
		if lhsWrap {
			w.stepInvariant[n.LHS] = true
		}
		if rhsWrap {
			w.stepInvariant[n.RHS] = true
		}
		return false, false
	case *parser.Call:
		return w.markCallStepInvariant(n)
	case *parser.MatrixSelector:
		invariant, _ := w.markStepInvariant(n.VectorSelector)
		return invariant, false
	case *parser.SubqueryExpr:
		if invariant, _ := w.markStepInvariant(n.Expr); invariant {
			w.stepInvariant[n.Expr] = true
		}
		_, pinned := w.pin(n.Timestamp, n.StartOrEnd)
		return pinned, false
	case *parser.ParenExpr:
		return w.markStepInvariant(n.Expr)
	case *parser.UnaryExpr:
		return w.markStepInvariant(n.Expr)
	case *parser.StringLiteral, *parser.NumberLiteral:
		return true, false
	}
	return false, false
}

// markCallStepInvariant is [annotationWalk.markStepInvariant] for a
// function call: step-invariant when the function is not one whose value
// depends on the evaluation instant and every evaluated argument is, or
// for `timestamp()` over pinned selectors alone.
func (w *annotationWalk) markCallStepInvariant(n *parser.Call) (invariant, wrap bool) {
	invariant = !atModifierUnsafeFunctions[n.Func.Name]
	timestampOfPinned := n.Func.Name == "timestamp"
	wraps := make([]bool, len(n.Args))
	for i, a := range n.Args {
		arg := unwrapParens(a)
		argInvariant, argWrap := w.markStepInvariant(arg)
		if n.Func.Name == infoFunction && i == 1 {
			continue
		}
		wraps[i] = argWrap
		invariant = invariant && argInvariant
		if _, selector := arg.(*parser.VectorSelector); !argInvariant || !selector {
			timestampOfPinned = false
		}
	}
	if n.Func.Name == infoFunction && len(n.Args) > 0 {
		invariant = invariant && w.uniformReference(unwrapParens(n.Args[0]))
	}
	if invariant || timestampOfPinned {
		return true, true
	}
	for i, wrapArg := range wraps {
		if wrapArg {
			w.stepInvariant[unwrapParens(n.Args[i])] = true
		}
	}
	return false, false
}

// selectorReference is the instant a selector reads relative to, as
// info() compares them: its pin, or the evaluation instant when it has
// none, less its offset.
type selectorReference struct {
	pinned bool
	at     int64
}

// uniformReference reports whether every vector-producing path of e, the
// first argument of info(), reads through a selector with the same
// reference instant (infoSelectTimestampAndOffset): only then does info()
// select its info series at an instant independent of the evaluation step.
func (w *annotationWalk) uniformReference(e parser.Expr) bool {
	var (
		first         selectorReference
		found         bool
		uniform       = true
		referenceFree bool
	)
	var inspect func(parser.Expr, []*parser.SubqueryExpr) bool
	inspect = func(e parser.Expr, subqueries []*parser.SubqueryExpr) bool {
		if e.Type() != parser.ValueTypeVector && e.Type() != parser.ValueTypeMatrix {
			return false
		}
		if vs, ok := e.(*parser.VectorSelector); ok {
			offset := vs.OriginalOffset.Milliseconds()
			at, pinned := w.pin(vs.Timestamp, vs.StartOrEnd)
			for i := len(subqueries) - 1; !pinned && i >= 0; i-- {
				offset += subqueries[i].OriginalOffset.Milliseconds()
				at, pinned = w.pin(subqueries[i].Timestamp, subqueries[i].StartOrEnd)
			}
			ref := selectorReference{pinned: pinned, at: at - offset}
			if !pinned {
				ref.at = -offset
			}
			if !found {
				first, found = ref, true
			} else if first != ref {
				uniform = false
			}
			return true
		}
		if sq, ok := e.(*parser.SubqueryExpr); ok {
			subqueries = append(subqueries, sq)
		}
		if call, ok := e.(*parser.Call); ok && call.Func.Name == infoFunction {
			return inspect(call.Args[0], subqueries)
		}
		hasSelector := false
		for child := range parser.ChildrenIter(e) {
			if childExpr, ok := child.(parser.Expr); ok && inspect(childExpr, subqueries) {
				hasSelector = true
			}
		}
		if !hasSelector {
			referenceFree = true
		}
		return hasSelector
	}
	inspect(e, nil)
	return found && uniform && !referenceFree
}
