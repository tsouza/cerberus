package promql

import (
	"errors"
	"slices"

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
// disjoint tables: its float series and its native histograms. The
// float half is the ordinary unpinned selector lowering
// ([lowerRegexHistogramSelector]), which reads no exponential histogram row
// as a value. The histogram half is the same selector read by the
// native-histogram lowerings a pinned `<name>_exp_hist` selector takes.
//
// [splitRegexExpHistogramSelectors] spells that union in the query itself,
// where the mixed float/histogram `or` lowerings already compose:
//
//   - an unpinned selector in an instant-vector position becomes
//     `(v or v′)`, where v′ is a copy of v the lowering reads as a native
//     histogram selector ([lowerCtx.isExpHistogramPart]);
//   - `rate`, `increase`, `delta`, `irate` and `idelta` over an unpinned
//     range selector become `(f(v[r]) or f(v′[r]))`. Each drops `__name__`,
//     so a float series and a native histogram that share their other
//     labels are two series on one label set, which Prometheus refuses to
//     answer; that `or` aborts on such a collision
//     ([expHistogramParts.rangeFnOrs]) rather than keeping one side.
//
// A range selector under any other function keeps its float series alone,
// and so do the selectors whose consumer reads an exponential histogram on
// its own terms: info()'s second argument and absent() / absent_over_time()
// (a presence arm over the exponential histogram table), a native-histogram
// function's direct selector argument (which scans that table itself), and
// histogram_quantile()'s arguments (which pick the classic or native
// lowering from the selector).
//
// A query whose split form a mixed lowering cannot carry — a composition no
// mixed recognizer accepts — is lowered unsplit ([lowerRootSplitting]): its
// unpinned selectors then read their float series alone.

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

// abortsOnCollision reports whether b is a split range function's `or` —
// a split range function over a selector's float series, or over its
// native-histogram half — whose two halves meeting on one label set are
// two series Prometheus refuses to answer once the function drops
// `__name__`.
func (c lowerCtx) abortsOnCollision(b *parser.BinaryExpr) bool {
	call, ok := unwrapParens(b.RHS).(*parser.Call)
	if !ok || !slices.Contains(expHistogramSplitRangeFns, call.Func.Name) || len(call.Args) != 1 {
		return false
	}
	ms, ok := call.Args[0].(*parser.MatrixSelector)
	if !ok {
		return false
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	return ok && c.isExpHistogramPart(vs)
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
	if ctx.expHistogramParts != nil || !expHistogramLoweringAvailable(s, ctx) || slices.Contains(ctx.absentTables, s.ExpHistogramTable) {
		return expr, nil
	}
	sp := &expHistogramSplitter{}
	out := sp.split(expr)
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

// split rewrites e, an expression whose own value is the position's: a
// selector reached here is an instant vector.
func (sp *expHistogramSplitter) split(e parser.Expr) parser.Expr {
	switch n := e.(type) {
	case *parser.VectorSelector:
		if !hasUnpinnedMetricNameMatcher(n.LabelMatchers) {
			return n
		}
		return sp.union(n, sp.part(n))
	case *parser.SubqueryExpr:
		if inner := sp.split(n.Expr); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			return &cp
		}
	case *parser.Call:
		return sp.call(n)
	case *parser.AggregateExpr:
		inner, param := sp.split(n.Expr), n.Param
		if param != nil {
			param = sp.split(param)
		}
		if inner != n.Expr || param != n.Param {
			cp := *n
			cp.Expr, cp.Param = inner, param
			return &cp
		}
	case *parser.BinaryExpr:
		if lhs, rhs := sp.split(n.LHS), sp.split(n.RHS); lhs != n.LHS || rhs != n.RHS {
			cp := *n
			cp.LHS, cp.RHS = lhs, rhs
			return &cp
		}
	case *parser.ParenExpr:
		if inner := sp.split(n.Expr); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			return &cp
		}
	case *parser.UnaryExpr:
		if inner := sp.split(n.Expr); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			return &cp
		}
	case *parser.StepInvariantExpr:
		if inner := sp.split(n.Expr); inner != n.Expr {
			cp := *n
			cp.Expr = inner
			return &cp
		}
	}
	return e
}

// call rewrites a function call: a split range function over an unpinned
// range selector, or the arguments the split covers.
func (sp *expHistogramSplitter) call(c *parser.Call) parser.Expr {
	name := c.Func.Name
	switch {
	case name == fnAbsent || name == fnAbsentOverTime || name == fnHistogramQuantile:
		return c
	case slices.Contains(expHistogramSplitRangeFns, name) && len(c.Args) == 1:
		if ms, ok := c.Args[0].(*parser.MatrixSelector); ok {
			if vs, ok := ms.VectorSelector.(*parser.VectorSelector); ok && hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
				part := *ms
				part.VectorSelector = sp.part(vs)
				hist := *c
				hist.Args = parser.Expressions{&part}
				return sp.union(c, &hist)
			}
		}
		return c
	}
	args := slices.Clone(c.Args)
	changed := false
	for i, arg := range args {
		if !sp.splitsArg(c, i) {
			continue
		}
		if out := sp.split(arg); out != arg {
			args[i], changed = out, true
		}
	}
	if !changed {
		return c
	}
	cp := *c
	cp.Args = args
	return &cp
}

// splitsArg reports whether the split covers argument i of c: every
// argument but info()'s info-metric selector and a native-histogram
// function's direct selector argument.
func (sp *expHistogramSplitter) splitsArg(c *parser.Call, i int) bool {
	name := c.Func.Name
	if name == fnInfo {
		return i != infoSelectorArg
	}
	if isHistogramValueFn(name) {
		_, direct := unwrapParens(c.Args[i]).(*parser.VectorSelector)
		return !direct
	}
	return true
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

// union returns `(floats or hists)`.
func (*expHistogramSplitter) union(floats, hists parser.Expr) parser.Expr {
	return &parser.ParenExpr{
		Expr: &parser.BinaryExpr{
			Op:             parser.LOR,
			LHS:            floats,
			RHS:            hists,
			VectorMatching: &parser.VectorMatching{Card: parser.CardManyToMany},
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
