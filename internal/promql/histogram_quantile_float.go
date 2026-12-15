package promql

import (
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Aliases for the float-domain ladder assembly. The `_hq_` prefix keeps
// them out of the user-label namespace, matching the array-domain merge
// aliases in histogram_quantile.go.
const (
	// hqFloatBoundListAlias / hqFloatCountListAlias hold the group's
	// groupArray of each contributing sample's `le` bound and cumulative
	// count, in whatever order the group produced them.
	hqFloatBoundListAlias = "_hq_le_list"
	hqFloatCountListAlias = "_hq_cum_list"
	// hqFloatSortedBoundAlias / hqFloatSortedCountAlias hold the same two
	// arrays re-ordered by ascending bound. They get their own Project
	// layer because the guard and the ladder below read them several times
	// each, and inlining the sorts would multiply them.
	hqFloatSortedBoundAlias = "_hq_le_sorted"
	hqFloatSortedCountAlias = "_hq_cum_sorted"
	// hqFloatGroupKeyAlias / hqFloatTimeAlias name the two group keys:
	// the sample's label set minus `le`, and the instant it stands at —
	// its step anchor in range mode, the evaluation instant otherwise.
	hqFloatGroupKeyAlias = "gkey_0"
	hqFloatTimeAlias     = "_hq_ts"
)

// lowerHistogramQuantileClassicFloat lowers
// `histogram_quantile(phi, <shaping-aggregation>(...))` over classic
// buckets by evaluating the aggregation in the FLOAT domain — as
// Prometheus itself does — instead of folding a per-`le` rung.
//
// It is the route for the aggregations that have no entry in
// classicBucketLadderFold, and having no entry there is not an oversight:
// those operators do not reduce a group to one value per rung at all.
// `topk` / `bottomk` (and their experimental `limitk` / `limit_ratio`
// siblings) SELECT a subset of the input series and keep their full label
// sets, so a given series can survive at some bounds and not others and
// the surviving ladder is genuinely partial and per-series.
// `count_values` MINTS a label whose values are sample values, changing
// output series identity outright. A fold entry for any of them could only
// produce a plausible wrong number.
//
// So the argument is lowered through the ORDINARY pipeline. That pipeline
// already fans a `<base>_bucket` selector into one Sample row per bucket
// with a synthesised `le` label (wrapHistogramBucketFanout), which is
// exactly Prometheus's own representation, and every aggregation already
// has a float lowering over it. This function only has to put the ladder
// back together afterwards:
//
//	Project [Sample-row contract]
//	  HistogramQuantile phi=phi, cumulative, groupBy=[Attributes, TimeUnix]
//	    Project [Attributes, TimeUnix, finite bounds, guarded ladder]
//	      Project [gkey_0, _hq_ts, bounds sorted ascending, counts in that order]
//	        Aggregate groupBy=[Attributes minus `le`, evaluation instant]
//	                  funcs=[groupArray(le), groupArray(Value)]
//	          Filter <sample carries a parseable `le`>
//	            <the argument, lowered as an ordinary float expression>
//
// The fan-out is the reason this route is not the first choice. It
// multiplies a histogram row into one row per bucket, and the classic
// `sum by(le)` idiom — the hottest cost centre in the product — must keep
// reaching the array-domain fold that reads the bucket arrays in place.
// Only an argument the array-domain idioms cannot express gets here: an
// aggregation with no fold, and — through
// [lowerHistogramQuantileClassicFloatOverPlan] from lowerHistogramQuantile's
// unrecognised-shape fallback — every other float expression whose samples
// may carry `le` (range functions the idioms do not accept, instant
// functions and arithmetic over a bucket selector, …).
//
// Range mode needs no separate lowering. The argument's own lowering
// already fans across the step grid, stamping each row with its anchor, so
// grouping on TimeUnix alongside the label set yields one quantile per
// (series, anchor) — the same shape the array-domain range paths build
// explicitly. An instant argument has no such column to group on: an
// instant window exposes the label set and the value only, and an
// instant selector stamps each row with its own newest sample's time,
// which differs between series one output group can draw from. Every row
// of an instant vector stands at the evaluation instant, so the instant
// group key is that instant. [evalInstantExpr] owns that distinction —
// the timestamp column in range mode, the evaluation instant otherwise.
func lowerHistogramQuantileClassicFloat(
	arg parser.Expr,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	inner, err := lower(arg, s, ctx)
	if err != nil {
		return nil, err
	}
	return lowerHistogramQuantileClassicFloatOverPlan(inner, phi, floatLadderSigned, s, ctx), nil
}

// floatLadderSign says what a float-domain ladder's rungs can hold — see
// chplan.HistogramQuantile.BucketCountsSigned.
type floatLadderSign bool

const (
	// floatLadderSigned is the ladder of an arbitrary float expression,
	// whose rungs can be negative or NaN.
	floatLadderSigned floatLadderSign = true
	// floatLadderRates is the ladder of per-`le` folds of counter rates,
	// whose rungs are non-negative and finite.
	floatLadderRates floatLadderSign = false
)

// lowerHistogramQuantileClassicFloatOverPlan reassembles the ladder over an
// argument already lowered as an ordinary float expression; see
// [lowerHistogramQuantileClassicFloat].
func lowerHistogramQuantileClassicFloatOverPlan(inner chplan.Node, phi phiArg, sign floatLadderSign, s schema.Metrics, ctx lowerCtx) chplan.Node {
	attrs := chplan.Expr(&chplan.ColumnRef{Name: s.AttributesColumn})

	// Prometheus reads each float sample's `le` and skips the sample when
	// it does not parse — which is also how it skips samples that carry no
	// `le` at all, since the absent label reads as the empty string. One
	// NULL test covers both, so a non-bucket argument
	// (`histogram_quantile(phi, topk(2, rate(up[5m])))`) drops every row
	// here and the query answers with the reference's empty vector rather
	// than interpolating over labels that are not bounds.
	bucketed := &chplan.Filter{
		Input: inner,
		Predicate: &chplan.FuncCall{
			Fn:   chplan.FnIsNotNull,
			Args: []chplan.Expr{classicBucketLeValueExpr(attrs)},
		},
	}

	// The group is the output series: every label except `le`, at one
	// timestamp. `assumeNotNull` is sound because the Filter above is the
	// only way a row reaches this expression.
	group := &chplan.Aggregate{
		Roles: metricRoles(s),
		Input: bucketed,
		GroupBy: []chplan.Expr{
			&chplan.MapWithoutKeys{Map: attrs, Keys: []string{bucketBoundLabel}},
			evalInstantExpr(s, ctx),
		},
		GroupByAliases: []string{hqFloatGroupKeyAlias, hqFloatTimeAlias},
		AggFuncs: []chplan.AggFunc{
			{
				Fn: chplan.FnGroupArray,
				Args: []chplan.Expr{&chplan.FuncCall{
					Fn:   chplan.FnAssumeNotNull,
					Args: []chplan.Expr{classicBucketLeValueExpr(attrs)},
				}},
				Alias: hqFloatBoundListAlias,
			},
			{
				Fn:    chplan.FnGroupArray,
				Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}},
				Alias: hqFloatCountListAlias,
			},
		},
	}

	// Layer 1: order the ladder by ascending bound. Both arrays are sorted
	// on the SAME key, so rung k of one still pairs with rung k of the
	// other. The +Inf rung lands last because +Inf is the largest float,
	// which is what makes the overflow guard below a check on the tail.
	sorted := &chplan.Project{
		Roles: metricRoles(s),
		Input: group,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: hqFloatGroupKeyAlias}, Alias: hqFloatGroupKeyAlias},
			{Expr: &chplan.ColumnRef{Name: hqFloatTimeAlias}, Alias: hqFloatTimeAlias},
			{
				Expr: &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
					&chplan.ColumnRef{Name: hqFloatBoundListAlias},
				}},
				Alias: hqFloatSortedBoundAlias,
			},
			{
				Expr: &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
					&chplan.Lambda{
						Params: []string{paramBucketCount, paramBucketBound},
						Body:   &chplan.BareIdent{Name: paramBucketBound},
					},
					&chplan.ColumnRef{Name: hqFloatCountListAlias},
					&chplan.ColumnRef{Name: hqFloatBoundListAlias},
				}},
				Alias: hqFloatSortedCountAlias,
			},
		},
	}

	// Layer 2: the histogram-row contract HistogramQuantile consumes.
	reshaped := &chplan.Project{
		Roles: metricScanRoles(s, s.HistogramTable),
		Input: sorted,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: hqFloatGroupKeyAlias}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: hqFloatTimeAlias}, Alias: s.TimestampColumn},
			{Expr: hqFloatFiniteBoundsExpr(), Alias: s.ExplicitBoundsColumn},
			{Expr: hqFloatGuardedLadderExpr(), Alias: s.BucketCountsColumn},
		},
	}

	hq := &chplan.HistogramQuantile{
		Input:                  reshaped,
		Phi:                    phi.lit,
		PhiExpr:                phi.expr,
		Fraction:               phi.fraction,
		BucketCountsColumn:     s.BucketCountsColumn,
		ExplicitBoundsColumn:   s.ExplicitBoundsColumn,
		BucketCountsCumulative: true,
		BucketCountsSigned:     bool(sign),
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
			&chplan.ColumnRef{Name: s.TimestampColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn, s.TimestampColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}
	hq = ctx.lowerers.QuantileRankWalk.LowerQuantileRankWalk(hq)

	// Sample-row wrapping. The timestamp is the group's own time key
	// rather than a fresh evaluation anchor: the grouping above already
	// partitioned by it, so re-stamping would collapse a range query's
	// anchors onto a single instant.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// hqFloatOverflowRungExpr reports whether the group reported the +Inf
// overflow rung — the bound classicBucketLeStringExpr renders for the
// trailing bucket, read back through classicBucketLeValueExpr as a
// positive infinity. Written as an existence test rather than a lookup of
// the sorted array's last element so the empty group answers false instead
// of subscripting an empty array.
func hqFloatOverflowRungExpr() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArrayExists, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramBucketBound},
			Body:   hqFloatIsOverflowBound(paramBucketBound),
		},
		&chplan.ColumnRef{Name: hqFloatSortedBoundAlias},
	}}
}

// hqFloatIsOverflowBound reports whether the lambda parameter param, a
// bound, is +Inf, the overflow rung's bound.
func hqFloatIsOverflowBound(param string) chplan.Expr {
	return andExpr(
		&chplan.FuncCall{Fn: chplan.FnIsInfinite, Args: []chplan.Expr{&chplan.BareIdent{Name: param}}},
		&chplan.Binary{Op: chplan.OpGt, Left: &chplan.BareIdent{Name: param}, Right: &chplan.LitInt{V: 0}},
	)
}

// hqFloatBoundsButLastExpr / hqFloatCountsButLastExpr render the sorted
// bound/count arrays with their trailing element dropped — the position
// [hqFloatOverflowRungExpr] identifies as the group's own +Inf overflow
// rung (sorting places it last: +Inf is the largest representable float,
// so ANY reported +Inf sample sorts to the tail alongside it). Both are
// length N-1 for a length-N sorted pair, and — critically — index i of
// one still pairs with index i of the other, the same invariant the full
// sorted arrays hold.
//
// [hqFloatFiniteBoundsExpr] and [hqFloatGuardedLadderExpr] both start
// from these rather than the raw sorted arrays so that whichever INTERIOR
// positions the finite filter drops, both arrays drop the SAME positions
// — see hqFloatGuardedLadderExpr's own doc for why a real OTLP row can
// carry more than one non-finite `le` and why filtering the bounds alone
// desyncs the pairing (cerberus pre-release audit finding, the
// histogram_quantile_le.go / #2495-fix sibling of this file).
func hqFloatBoundsButLastExpr() chplan.Expr {
	return arraySliceButLast(&chplan.ColumnRef{Name: hqFloatSortedBoundAlias})
}

func hqFloatCountsButLastExpr() chplan.Expr {
	return arraySliceButLast(&chplan.ColumnRef{Name: hqFloatSortedCountAlias})
}

// arraySliceButLast renders `arraySlice(arr, 1, -1)` — every element of
// arr except the last. ClickHouse's arraySlice treats a negative length
// as "trim that many elements off the end" and answers an empty array
// for an already-empty or single-element input, so this needs no
// separate zero-length guard.
func arraySliceButLast(arr chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
		arr, &chplan.LitInt{V: 1}, &chplan.LitInt{V: -1},
	}}
}

// hqFloatFiniteBoundsExpr renders the group's ExplicitBounds: every
// reported bound OTHER than the trailing +Inf overflow rung
// ([hqFloatBoundsButLastExpr]) that is not itself a non-finite value.
// The overflow rung has no entry in ExplicitBounds by the schema's own
// invariant — BucketCounts runs one longer — so dropping it is what
// restores that invariant from a wire ladder where it is just another
// `le`; the additional isInfinite filter over the REMAINING interior
// positions guards a malformed row that reports more than one
// non-finite `le` (a duplicate "+Inf", or a nonsensical "-Inf") — see
// [hqFloatGuardedLadderExpr]'s doc for why the paired count must be
// dropped in lockstep rather than left for BucketCounts to carry alone.
func hqFloatFiniteBoundsExpr() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramBucketBound},
			Body: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn:   chplan.FnIsInfinite,
					Args: []chplan.Expr{&chplan.BareIdent{Name: paramBucketBound}},
				},
			}},
		},
		hqFloatBoundsButLastExpr(),
	}}
}

// hqFloatGuardedLadderExpr renders the group's cumulative ladder with the
// guard BucketQuantile and BucketFraction (promql/quantile.go) apply before
// they read a ladder at all: its highest rung must be the +Inf overflow.
// A ladder without one fails the same way the array-domain `le`
// restriction fails it — by collapsing BucketCounts to an empty array,
// whose ladder holds no observations. The emitter's empty-ladder guard
// (hqClassicWriters.emptyLadderNaN) turns that into Prometheus's NaN: this
// ladder is cumulative (BucketCountsCumulative), so the guard is the
// factor `value * if(observations = 0, nan, 1)`. That keeps the guard in
// the shape of the plan and out of the emitter.
//
// Everything else BucketQuantile does to the ladder is the kernel's:
// coalescing equal bounds, the ensureMonotonicAndIgnoreSmallDeltas repair,
// and the fewer-than-two-buckets guard (chplan.HistogramQuantile). Here
// the repair is not theoretical: each rung is an independently evaluated
// float — a separate series through a separate `rate` — so a higher bound
// can carry a smaller count than a lower one.
func hqFloatGuardedLadderExpr() chplan.Expr {
	// Called once per use site rather than bound to a shared local: the
	// chplan IR stays a tree, never a DAG (see lowerCtx.scalarAnchorColumn's
	// doc comment for the same discipline elsewhere), so each reference
	// below builds its OWN independent expression tree of identical shape
	// rather than two branches of the plan pointing at one shared node.
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		hqFloatOverflowRungExpr(),
		hqFloatPairedLadderExpr(),
		// arraySlice(_, 1, 0) empties the array while keeping its element
		// type, so the branches need no type reconciliation — the same
		// device classicBucketLeRestriction uses for the same guard.
		&chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
			hqFloatPairedLadderExpr(), &chplan.LitInt{V: 1}, &chplan.LitInt{V: 0},
		}},
	}}
}

// hqFloatPairedLadderExpr renders the group's cumulative BucketCounts
// ladder, paired index-for-index with [hqFloatFiniteBoundsExpr]'s
// ExplicitBounds output: the same interior non-finite positions
// [hqFloatFiniteBoundsExpr] drops from the bounds are dropped here from
// the counts too, so the two arrays stay paired — a real OTLP row can
// report more than one non-finite `le` (a duplicate "+Inf", or a
// nonsensical "-Inf"), and dropping only the bounds side would desync
// BucketCounts from ExplicitBounds by more than the schema's one-longer
// invariant expects, silently misaligning every downstream interpolated
// rung against the wrong bound (cerberus pre-release audit finding, the
// float-domain sibling of #2495's array-domain fix in histogram_quantile.go's
// classicBucketRowEntriesExpr).
//
// The trailing overflow rung is the SUM of every +Inf-bound sample's count,
// as Prometheus's coalesceBuckets adds the counts of buckets sharing an
// upper bound: `le="+Inf"` and `le="Inf"` are two series of the one +Inf
// bucket. It is always one element, so ExplicitBounds runs exactly one
// shorter than BucketCounts by construction; over a group with no +Inf
// sample it is 0, and the guard above discards the ladder anyway.
func hqFloatPairedLadderExpr() chplan.Expr {
	pairedInterior := &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramBucketCount, paramBucketBound},
			Body: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn:   chplan.FnIsInfinite,
					Args: []chplan.Expr{&chplan.BareIdent{Name: paramBucketBound}},
				},
			}},
		},
		hqFloatCountsButLastExpr(),
		hqFloatBoundsButLastExpr(),
	}}
	overflowCounts := &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramBucketCount, paramBucketBound},
			Body:   hqFloatIsOverflowBound(paramBucketBound),
		},
		&chplan.ColumnRef{Name: hqFloatSortedCountAlias},
		&chplan.ColumnRef{Name: hqFloatSortedBoundAlias},
	}}
	trailingCount := &chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArraySum, Args: []chplan.Expr{overflowCounts}},
	}}
	return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{pairedInterior, trailingCount}}
}

// mayCarryBucketBound reports whether e's output samples can carry an `le`
// label, deciding it from the expression's label algebra alone. A false
// answer folds histogram_quantile over e to the empty vector without
// evaluating it. Every shape the algebra below does not settle answers
// true, which costs the reassembly reading the whole argument from
// ClickHouse only to drop every row it reads.
//
// The selector rule rests on a naming assumption rather than on the
// data: a series whose name lacks the `_bucket` suffix is taken to store
// no `le` label. A plain-named series that does store one is found by
// [storedBucketBoundGate] where the stored-`le` index serves its tables.
//
//   - A scalar or string expression outputs no labels.
//   - A selector carries `le` only from a classic-histogram bucket fan-out
//     (a pinned `__name__` with the `_bucket` suffix) or from a series an
//     `le` matcher names. A selector that pins a name without the suffix
//     and has no `le` matcher answers false; one whose name is unpinned
//     (regex, or omitted) answers true.
//   - A range selector, a subquery, a unary minus, parentheses and `@` read
//     their operand's label sets unchanged.
//   - A function call carries `le` as [bucketBoundAlgebra.call] decides.
//   - A reducing aggregation outputs exactly its grouping labels: `le`
//     survives `by` only when listed, and `without` only when not listed
//     and the operand may carry it. No grouping at all outputs no labels.
//   - `topk` / `bottomk` / `limitk` / `limit_ratio` select samples and keep
//     their label sets, so they carry `le` exactly when their operand does.
//   - `count_values` outputs its grouping labels plus the label it mints,
//     whose values are sample values: minting `le` makes them bounds.
//   - A binary operation's output labels come from its vector operands
//     (`group_left` / `group_right` copy them from the other operand), so
//     it carries `le` only when one of them may.
func mayCarryBucketBound(e parser.Expr) bool {
	return bucketBoundAlgebra{plainNamed: func(string) bool { return false }}.may(e)
}

// bucketBoundAlgebra is [mayCarryBucketBound]'s label algebra with the
// selector rule's naming assumption left to plainNamed: it decides a
// selector that pins a name without the `_bucket` suffix and has no `le`
// matcher, given that name. It evaluates every operand of a binary
// operation and every argument of a call, so plainNamed sees each such
// selector whose `le` could reach the output.
type bucketBoundAlgebra struct {
	plainNamed func(name string) bool
}

// may applies the algebra to e.
func (a bucketBoundAlgebra) may(e parser.Expr) bool {
	if t := e.Type(); t == parser.ValueTypeScalar || t == parser.ValueTypeString {
		return false
	}
	switch n := e.(type) {
	case *parser.ParenExpr:
		return a.may(n.Expr)
	case *parser.StepInvariantExpr:
		return a.may(n.Expr)
	case *parser.UnaryExpr:
		return a.may(n.Expr)
	case *parser.SubqueryExpr:
		return a.may(n.Expr)
	case *parser.MatrixSelector:
		return a.may(n.VectorSelector)
	case *parser.VectorSelector:
		return a.selector(n.LabelMatchers)
	case *parser.Call:
		return a.call(n)
	case *parser.BinaryExpr:
		return a.any(n.LHS, n.RHS)
	case *parser.AggregateExpr:
		switch n.Op {
		case parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
			return a.may(n.Expr)
		case parser.COUNT_VALUES:
			if mintsBucketBound(n.Param) {
				return true
			}
			return a.grouping(n)
		case parser.SUM, parser.AVG, parser.MIN, parser.MAX, parser.COUNT, parser.GROUP,
			parser.STDDEV, parser.STDVAR, parser.QUANTILE:
			return a.grouping(n)
		}
	}
	return true
}

// any reports whether one of exprs may carry `le`, applying the algebra to
// every one of them.
func (a bucketBoundAlgebra) any(exprs ...parser.Expr) bool {
	carries := false
	for _, e := range exprs {
		carries = a.may(e) || carries
	}
	return carries
}

// selector applies [mayCarryBucketBound]'s selector rule to a selector's
// matchers.
func (a bucketBoundAlgebra) selector(matchers []*labels.Matcher) bool {
	name := metricNameFromMatchers(matchers)
	if name == "" || strings.HasSuffix(name, bucketSuffix) || hasBucketBoundMatcher(matchers) {
		return true
	}
	return a.plainNamed(name)
}

// hasBucketBoundMatcher reports whether matchers include one on `le`.
func hasBucketBoundMatcher(matchers []*labels.Matcher) bool {
	return slices.ContainsFunc(matchers, func(m *labels.Matcher) bool {
		return m.Name == bucketBoundLabel
	})
}

// labelKeepingFunctions names the functions whose output labels are a
// subset of their arguments' labels, so they carry `le` only when an
// argument may. A function missing from this set and from
// [bucketBoundAlgebra.call]'s own cases answers true.
var labelKeepingFunctions = map[string]struct{}{
	"abs": {}, "acos": {}, "acosh": {}, "asin": {}, "asinh": {}, "atan": {},
	"atanh": {}, "avg_over_time": {}, "ceil": {}, "changes": {}, "clamp": {},
	fnClampMax: {}, fnClampMin: {}, "cos": {}, "cosh": {},
	"count_over_time": {}, "days_in_month": {}, "day_of_month": {},
	"day_of_week": {}, "day_of_year": {}, "deg": {}, "delta": {}, "deriv": {},
	"double_exponential_smoothing": {}, "exp": {}, "first_over_time": {},
	"floor": {}, "histogram_avg": {}, "histogram_count": {},
	"histogram_fraction": {}, "histogram_quantile": {},
	"histogram_stddev": {}, "histogram_stdvar": {}, "histogram_sum": {},
	"hour": {}, "idelta": {}, "increase": {}, fnIntegral: {}, "irate": {},
	lastOverTimeWindowFn: {}, "ln": {}, "log10": {}, "log2": {},
	"mad_over_time": {}, "max_over_time": {}, "min_over_time": {},
	"minute": {}, "month": {}, "predict_linear": {}, "present_over_time": {},
	"quantile_over_time": {}, "rad": {}, "rate": {}, "resets": {},
	"round": {}, "sgn": {}, "sin": {}, "sinh": {}, "sort": {},
	fnSortByLabel: {}, fnSortByLabelDesc: {}, "sort_desc": {},
	"sqrt": {}, fnStartTimestamp: {}, "stddev_over_time": {},
	"stdvar_over_time": {}, "sum_over_time": {}, "tan": {}, "tanh": {},
	timestampFunctionName: {}, "ts_of_first_over_time": {},
	"ts_of_last_over_time": {}, "ts_of_max_over_time": {},
	"ts_of_min_over_time": {}, "vector": {}, "year": {},
}

// call applies the algebra to a function call. A label-keeping function
// ([labelKeepingFunctions]) carries `le` when one of its arguments may; its
// scalar and string arguments carry none, so `vector(s)` and an
// argument-less `hour()` answer false.
//
//   - `label_replace` / `label_join` / `histogram_quantiles` keep their
//     vector argument's labels and write the label their second argument
//     names: writing `le` mints it.
//   - `absent` / `absent_over_time` output the labels their argument's
//     equality matchers pin, so they carry `le` when a selector in the
//     argument matches on it.
//   - `info` keeps its vector argument's labels and copies data labels
//     from the info series its second argument selects: see
//     [bucketBoundAlgebra.infoSeries].
func (a bucketBoundAlgebra) call(c *parser.Call) bool {
	switch c.Func.Name {
	case fnLabelReplace, fnLabelJoin, "histogram_quantiles":
		return mintsBucketBound(c.Args[1]) || a.may(c.Args[0])
	case "absent", "absent_over_time":
		return mentionsBucketBound(c.Args[0])
	case "info":
		infoCarries := a.infoSeries(c)
		return a.may(c.Args[0]) || infoCarries
	}
	if _, keeps := labelKeepingFunctions[c.Func.Name]; !keeps {
		return true
	}
	return a.any(c.Args...)
}

// infoSeries reports whether the info series an `info` call selects can
// contribute an `le` label. info copies only the data labels its selector
// has matchers for, so with any data-label matcher the series contribute
// `le` only when one of those matchers names it. With none, info copies
// every label of the info metric it reads (Prometheus's
// combineWithInfoVector), and that metric — [effectiveInfoNameMatchers],
// [targetInfoMetric] by default — is judged by the selector rule.
func (a bucketBoundAlgebra) infoSeries(c *parser.Call) bool {
	nameMatchers, dataMatchers, err := infoSecondArgMatchers(c)
	if err != nil {
		return true
	}
	if len(dataMatchers) > 0 {
		return hasBucketBoundMatcher(dataMatchers)
	}
	return a.selector(effectiveInfoNameMatchers(nameMatchers))
}

// mintsBucketBound reports whether a label-name argument may name `le`:
// any argument other than a string literal naming another label may.
func mintsBucketBound(arg parser.Expr) bool {
	minted, ok := tryStringLiteral(arg)
	return !ok || minted == bucketBoundLabel
}

// mentionsBucketBound reports whether any selector in e has an `le`
// matcher.
func mentionsBucketBound(e parser.Expr) bool {
	found := false
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			found = found || hasBucketBoundMatcher(vs.LabelMatchers)
		}
		return nil
	})
	return found
}

// grouping applies a reducing aggregation's grouping to its operand's `le`:
// see [mayCarryBucketBound].
func (a bucketBoundAlgebra) grouping(agg *parser.AggregateExpr) bool {
	listed := slices.Contains(agg.Grouping, bucketBoundLabel)
	if agg.Without == listed {
		return false
	}
	return a.may(agg.Expr)
}

// emptyVectorFold is the plan of a function whose argument provably carries
// none of the samples it reads, which therefore answers the empty vector. The
// caller still lowers the argument, so the argument's own lowering errors
// surface, and then drops that plan: a constant-false Filter over it would
// still have ClickHouse build the argument's whole pipeline for a statement
// that reads nothing (https://github.com/tsouza/cerberus/issues/4536). The
// fold is a constant-false Filter over `vector(0)` lowered in the same
// context, so it has the argument's row shape and [planProvablyEmpty] still
// recognises it.
func emptyVectorFold(s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	zero, err := lower(&parser.Call{
		Func: parser.Functions["vector"],
		Args: parser.Expressions{&parser.NumberLiteral{Val: 0}},
	}, s, ctx)
	if err != nil {
		return nil, err
	}
	return &chplan.Filter{Input: zero, Predicate: &chplan.LitBool{V: false}}, nil
}

// planProvablyEmpty reports whether inner's lowering already folded it to
// zero rows: a constant-false Filter reached through nodes that can only
// map or drop rows (a native-histogram argument under a function that
// drops histogram samples, `max_over_time(h_exp_hist[5m])`, lowers so).
// An Aggregate stops the walk, since one without grouping keys answers a
// row over an empty input.
func planProvablyEmpty(inner chplan.Node) bool {
	for {
		switch n := inner.(type) {
		case *chplan.Filter:
			if lit, ok := n.Predicate.(*chplan.LitBool); ok && !lit.V {
				return true
			}
			inner = n.Input
		case *chplan.Project:
			inner = n.Input
		case *chplan.OrderBy:
			inner = n.Input
		default:
			return false
		}
	}
}
