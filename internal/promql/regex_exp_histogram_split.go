package promql

import (
	"errors"
	"slices"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// regex_exp_histogram_split.go reads the native histograms an UNPINNED
// selector — a regex or negated `__name__` matcher, or none — selects.
//
// Prometheus keeps a native histogram as one series under its own name,
// whose samples are histograms: `{__name__=~"fq_.*"}` answers
// `fq_depth_exp_hist` with its histogram beside every float series the
// regex selects, `rate()` over it answers the histogram rate, and a
// native-histogram function over that answers what it answers over the
// pinned name. Cerberus stores those histograms in the exponential
// histogram table and the float series in the gauge, sum and classic
// histogram tables, so such a selector is the union of two relations over
// disjoint tables: its float series and its native histograms. The float
// half is the ordinary unpinned selector lowering
// ([lowerRegexHistogramSelector]), which reads no exponential histogram row
// as a value. The histogram half is a copy of the selector the
// native-histogram lowerings read as they read a pinned `<name>_exp_hist`
// selector ([lowerCtx.isExpHistogramPart]).
//
// [splitRegexExpHistogramSelectors] spells that union in the query itself,
// for the query roots it covers ([expHistogramSplitter.root]):
//
//   - a bare unpinned selector `v` becomes `(v or on(__name__) v′)`, v′ its
//     native-histogram half, through the mixed float/histogram `or`;
//   - `rate`, `increase`, `delta`, `irate` or `idelta` over an unpinned
//     range selector, `f(v[r])`, becomes `(f(v[r]) or f(v′[r]))`. Each
//     drops `__name__`, so a float series and a native histogram that share
//     their other labels are two series on one label set, which Prometheus
//     refuses to answer: that `or` aborts on such a collision
//     ([lowerCtx.abortsOnCollision]) rather than keeping one side;
//   - `sum`, `avg`, `count` or `group` over either of those splits its
//     operand the same way, through the mixed aggregations, which reduce
//     both halves whole: they read disjoint tables, so neither shadows the
//     other;
//   - a native-histogram function (histogram_count() and its siblings)
//     over one of those range functions reads its native-histogram half
//     alone, `histogram_count(f(v′[r]))`, as the function skips float
//     samples.
//
// Under those two consumers a float series and a native histogram that
// collide once the range function drops `__name__` are not refused, as
// Prometheus refuses them; #4767 tracks it.
//
// Every other unpinned selector reads its float series alone. For the
// consumers that skip native-histogram samples — the float-only functions,
// `min`, `max`, `topk` and their siblings, the float-only range functions —
// that is Prometheus's answer; for the others it leaves the native
// histograms out, which #4764 tracks. absent() / absent_over_time() and info()'s
// second argument read a presence arm over the exponential histogram table
// of their own, and a native-histogram function's direct selector argument
// scans that table itself.
//
// A split query no lowering carries is lowered unsplit
// ([lowerSplitOrUnsplit]).

// expHistogramSplitRangeFns are the range functions whose argument's native
// histograms the split reads, through [rangeFnOverExpHistogram].
var expHistogramSplitRangeFns = []string{rateWindowFn, increaseWindowFn, deltaWindowFn, irateWindowFn, ideltaWindowFn}

// errExpHistogramPartUnconsumed is the lowering error of a split selector's
// native-histogram half that reached the float selector lowering.
var errExpHistogramPartUnconsumed = errors.New("promql: a native-histogram selector half reached the float selector lowering")

// expHistogramParts records the selector copies
// [splitRegexExpHistogramSelectors] built, which the lowering reads as
// native histogram selectors. A copy is keyed by its position, which no
// node of the query text holds ([expHistogramPartPosition]), so a copy the
// fit or the lowering makes of it is still one.
type expHistogramParts struct {
	selectors map[posrange.PositionRange]struct{}
}

// expHistogramPartPosition is the position the native-histogram half of the
// selector at pos carries: pos mirrored below zero, where no node of the
// query text lies, so the half's own read span, which the instant-domain
// fit records by position, never merges with the float half's.
func expHistogramPartPosition(pos posrange.PositionRange) posrange.PositionRange {
	return posrange.PositionRange{Start: -1 - pos.Start, End: -1 - pos.End}
}

// isExpHistogramPart reports whether vs is the native-histogram half of a
// split unpinned selector.
func (c lowerCtx) isExpHistogramPart(vs *parser.VectorSelector) bool {
	if c.expHistogramParts == nil {
		return false
	}
	_, ok := c.expHistogramParts.selectors[vs.PosRange]
	return ok
}

// splitUnion reports whether b is the `or` [splitRegexExpHistogramSelectors]
// built to join an unpinned selector's two halves, and whether it joins
// them under a range function. The halves read disjoint tables, so no
// series of one shadows a series of the other: a mixed aggregation over
// the `or` reduces both whole ([shadowResolveMixedExpHistogramOperands]).
func (c lowerCtx) splitUnion(b *parser.BinaryExpr) (underRangeFn, ok bool) {
	if b.Op != parser.LOR {
		return false, false
	}
	if vs, isSelector := unwrapParens(b.RHS).(*parser.VectorSelector); isSelector {
		return false, c.isExpHistogramPart(vs)
	}
	if _, vs, isRangeFn := splitRangeFnShape(b.RHS); isRangeFn {
		return true, c.isExpHistogramPart(vs)
	}
	return false, false
}

// abortsOnCollision reports whether b is a split range function's `or`,
// whose two halves meeting on one label set are two series Prometheus
// refuses to answer once the function drops `__name__`.
func (c lowerCtx) abortsOnCollision(b *parser.BinaryExpr) bool {
	underRangeFn, ok := c.splitUnion(b)
	return ok && underRangeFn
}

// isExpHistogramSelector reports whether the native-histogram lowerings read
// vs: a selector pinned to an exponential histogram's name, or the
// native-histogram half of a split unpinned selector.
func isExpHistogramSelector(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) bool {
	return s.IsExpHistogramMetric(metricNameFromMatchers(vs.LabelMatchers)) || ctx.isExpHistogramPart(vs)
}

// splitRegexExpHistogramSelectors returns expr with each unpinned selector
// split into its float series and its native histograms, and the selector
// copies the split built; nil parts when nothing was split — no unpinned
// selector in a position the split covers, no exponential histogram table,
// one known not to exist, or a query split already.
func splitRegexExpHistogramSelectors(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (parser.Expr, *expHistogramParts) {
	if ctx.expHistogramParts != nil || ctx.isolatedEval != nil || !expHistogramLoweringAvailable(s, ctx) ||
		slices.Contains(ctx.absentTables, s.ExpHistogramTable) {
		return expr, nil
	}
	var sp expHistogramSplitter
	out := sp.root(expr)
	if sp.parts == nil {
		return expr, nil
	}
	return out, sp.parts
}

// expHistogramSplitter rewrites one query for
// [splitRegexExpHistogramSelectors]. A rewritten node is a copy; expr itself
// is never modified.
type expHistogramSplitter struct {
	// parts is nil until the first split.
	parts *expHistogramParts
}

// root rewrites the query root e when it is one of the shapes
// [splitRegexExpHistogramSelectors] covers, and returns it unchanged
// otherwise.
func (sp *expHistogramSplitter) root(e parser.Expr) parser.Expr {
	switch n := unwrapParens(e).(type) {
	case *parser.AggregateExpr:
		switch n.Op {
		case parser.SUM, parser.AVG, parser.COUNT, parser.GROUP:
			if inner := sp.operand(n.Expr); inner != n.Expr {
				cp := *n
				cp.Expr = inner
				return &cp
			}
		}
		return e
	case *parser.Call:
		if isHistogramValueFn(n.Func.Name) && len(n.Args) > 0 {
			last := len(n.Args) - 1
			if call, vs, ok := splitRangeFnCall(n.Args[last]); ok {
				args := slices.Clone(n.Args)
				args[last] = sp.rangeFnHalf(call, vs)
				cp := *n
				cp.Args = args
				return &cp
			}
			return e
		}
	}
	return sp.operand(e)
}

// operand rewrites e when it is an unpinned selector or a split range
// function over one, and returns it unchanged otherwise.
func (sp *expHistogramSplitter) operand(e parser.Expr) parser.Expr {
	if vs, ok := unwrapParens(e).(*parser.VectorSelector); ok && hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
		return sp.union(vs, sp.part(vs), &parser.VectorMatching{
			Card: parser.CardManyToMany, On: true, MatchingLabels: []string{model.MetricNameLabel},
		})
	}
	if call, vs, ok := splitRangeFnCall(e); ok {
		return sp.union(call, sp.rangeFnHalf(call, vs), &parser.VectorMatching{Card: parser.CardManyToMany})
	}
	return e
}

// splitRangeFnCall returns e as a split range function over an unpinned
// range selector, and that selector.
func splitRangeFnCall(e parser.Expr) (*parser.Call, *parser.VectorSelector, bool) {
	call, vs, ok := splitRangeFnShape(e)
	if !ok || !hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
		return nil, nil, false
	}
	return call, vs, true
}

// splitRangeFnShape returns e as one of [expHistogramSplitRangeFns] over a
// range selector, and that range selector's own vector selector.
func splitRangeFnShape(e parser.Expr) (*parser.Call, *parser.VectorSelector, bool) {
	call, ok := unwrapParens(e).(*parser.Call)
	if !ok || !slices.Contains(expHistogramSplitRangeFns, call.Func.Name) || len(call.Args) != 1 {
		return nil, nil, false
	}
	ms, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return nil, nil, false
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	return call, vs, ok
}

// rangeFnHalf returns call over the native-histogram half of vs, its range
// selector's own.
func (sp *expHistogramSplitter) rangeFnHalf(call *parser.Call, vs *parser.VectorSelector) *parser.Call {
	ms := *call.Args[0].(*parser.MatrixSelector)
	ms.VectorSelector = sp.part(vs)
	hist := *call
	hist.Args = parser.Expressions{&ms}
	return &hist
}

// part returns the native-histogram half of vs: a copy of it, at its own
// position, the lowering reads as a native histogram selector.
func (sp *expHistogramSplitter) part(vs *parser.VectorSelector) *parser.VectorSelector {
	cp := *vs
	cp.LabelMatchers = slices.Clone(vs.LabelMatchers)
	cp.PosRange = expHistogramPartPosition(vs.PosRange)
	if sp.parts == nil {
		sp.parts = &expHistogramParts{selectors: map[posrange.PositionRange]struct{}{}}
	}
	sp.parts.selectors[cp.PosRange] = struct{}{}
	return &cp
}

// union returns `(floats or <matching> hists)`. Prometheus matches `or`
// on every label but `__name__`, so over a selector's two halves, whose
// series carry the names of disjoint tables, `or on(__name__)` keeps every
// series of both: a float series and a native histogram that share their
// other labels are two series. Under a range function `__name__` is
// dropped and the plain `or` matches on the label set, where a collision
// aborts ([lowerCtx.abortsOnCollision]).
func (*expHistogramSplitter) union(floats, hists parser.Expr, matching *parser.VectorMatching) parser.Expr {
	return &parser.ParenExpr{
		Expr: &parser.BinaryExpr{
			Op:             parser.LOR,
			LHS:            floats,
			RHS:            hists,
			VectorMatching: matching,
		},
		PosRange: floats.PositionRange(),
	}
}

// lowerSplitOrUnsplit lowers split, the split form of expr
// ([splitRegexExpHistogramSelectors]) whose halves parts records, and, when
// a mixed lowering cannot carry it, expr unsplit, with the scalar guards the
// attempt recorded dropped.
func lowerSplitOrUnsplit(split, expr parser.Expr, parts *expHistogramParts, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	guards := 0
	if ctx.guards != nil {
		guards = len(*ctx.guards)
	}
	splitCtx := ctx
	splitCtx.expHistogramParts = parts
	plan, err := lowerFittedOnce(split, s, splitCtx)
	if err == nil {
		return plan, nil
	}
	if ctx.guards != nil {
		*ctx.guards = (*ctx.guards)[:guards]
	}
	return lowerFittedOnce(expr, s, ctx)
}
