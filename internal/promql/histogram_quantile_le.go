package promql

import (
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// bucketBoundInfLabel is the wire spelling of the trailing overflow
// rung's bound. Prometheus writes it exactly this way, and its reader —
// strconv.ParseFloat on the `le` label — turns it back into +Inf;
// ClickHouse's toFloat64OrNull agrees, which is what lets
// classicBucketLeValueExpr invert the synthesis without a special case.
const bucketBoundInfLabel = "+Inf"

// classicBucketLeStringExpr renders the wire `le` value of the 1-based
// bucket position `idx` on a classic-histogram row whose upper bounds are
// `bounds`: the formatted bound for a position inside the bounds array,
// and the +Inf spelling for the trailing overflow position (BucketCounts
// always runs one element longer than ExplicitBounds).
//
// This is the single definition of the array-position -> `le` mapping, and
// every producer of the label goes through it: wrapHistogramBucketFanout,
// which materialises `le` onto exploded Sample rows, and
// classicBucketLeRestriction, which matches `le` selectors against the
// same positions without exploding anything. Two copies of the rendering
// would let the array domain and the float domain disagree about which
// bucket a given `le` names, and no single query exercises both halves —
// the divergence would only surface once a query mixed them.
//
// The bound is spelled with [promFixedFloatStringExpr] rather than
// ClickHouse's own `toString`, because the reference for this synthesis
// is Prometheus's OTLP receiver — the code that explodes the SAME OTel
// explicit-bucket histogram into classic `le` series — and it stamps the
// bound with `strconv.FormatFloat(bound, 'f', -1, 64)`
// (`storage/remote/otlptranslator/prometheusremotewrite/helper.go`). CH's
// `toString` agrees with that over most of the range and parts company
// once the bound leaves roughly `[1e-7, 1e21)`, where it switches to
// scientific notation and `'f'` never does: a 1e-7 bound Prometheus
// spells `0.0000001` came out `1e-7`, so a dashboard selecting
// `{le="0.0000001"}` matched nothing.
func classicBucketLeStringExpr(idx, bounds chplan.Expr) chplan.Expr {
	return classicBucketLeText(idx, bounds, promFixedFloatStringExpr)
}

// classicBucketLeMatchSubjectExpr is [classicBucketLeStringExpr] as the
// subject an `le` matcher tests: the same text, with the bound formatted by
// [promFixedFloatBoundStringExpr] so chsql proves it ASCII and matches a
// regex against it with no invalid-UTF-8 guard. The label itself keeps the
// plain formatter, whose value needs no conversion.
func classicBucketLeMatchSubjectExpr(idx, bounds chplan.Expr) chplan.Expr {
	return classicBucketLeText(idx, bounds, promFixedFloatBoundStringExpr)
}

// classicBucketLeText is the `le` text of position idx with the bound
// rendered by format.
func classicBucketLeText(idx, bounds chplan.Expr, format func(chplan.Expr) chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.Binary{
				Op:    chplan.OpGt,
				Left:  idx,
				Right: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{bounds}},
			},
			&chplan.LitString{V: bucketBoundInfLabel},
			format(&chplan.Subscript{Container: bounds, Key: idx}),
		},
	}
}

// classicBucketLeValueExpr reads the `le` label back off a Sample row's
// label map as a Float64 — the inverse of classicBucketLeStringExpr, and
// the only place the float-domain evaluator interprets a bucket bound.
//
// NULL means "this sample carries no usable bucket bound". Both ways of
// getting there collapse into that one value: a Map lookup of an absent
// key yields the empty string, and neither the empty string nor an
// unparseable one converts. Reference Prometheus makes the same single
// decision — strconv.ParseFloat on the label, skip the sample on error —
// so a sample with no `le` and a sample with a nonsense `le` are treated
// identically on both sides.
func classicBucketLeValueExpr(attrs chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToFloat64OrNull, Args: []chplan.Expr{
		&chplan.MapAccess{Map: attrs, Key: &chplan.LitString{V: bucketBoundLabel}},
	}}
}

// leKeptIdxParam names the lambda parameter classicBucketLeRestriction binds
// the kept bucket positions to.
const leKeptIdxParam = "_cerb_le_kept"

// classicBucketLeRestriction narrows a classic-histogram row's
// BucketCounts x ExplicitBounds arrays down to just the buckets an `le`
// matcher set selects (#1478), re-deriving per-bucket counts from the
// retained cumulative ladder so every downstream stage — latestSampleAgg,
// classicBucketWindowStage, classicBucketMergeShaping — keeps operating
// on an ordinary per-bucket histogram row, just a narrower one. No other
// lowering stage needs to know `le` was ever a matcher: the restriction
// rides the same BucketCountsColumn / ExplicitBoundsColumn aliases via
// chplan.Project.Replacements (`SELECT * REPLACE (...)`), so every other
// column — Attributes, TimeUnix, MetricName — passes through untouched.
//
// Returns input unchanged when no `le` matcher is present (the common
// case), so unaffected fixtures don't churn.
//
// The `le` string synthesised at each bucket position mirrors
// wrapHistogramBucketFanout's convention exactly: ExplicitBounds[i]
// formatted with toString for i within ExplicitBounds' range, "+Inf" for
// the trailing overflow position (BucketCounts always runs one longer
// than ExplicitBounds — the schema invariant both this and
// wrapHistogramBucketFanout rely on). Multiple `le` matchers AND
// together, matching PromQL's own selector semantics for repeated
// matchers on one label name.
//
// Prometheus's BucketQuantile and BucketFraction (promql/quantile.go) both
// answer NaN for a ladder whose top (highest-index) bucket is not the +Inf
// overflow bucket. This mirrors that guard: when the matchers drop the
// +Inf position, BucketCounts AND ExplicitBounds both collapse to empty
// arrays, a ladder that holds no observations, so the chsql emitter's
// empty-ladder guard (hqClassicWriters.emptyLadderNaN) answers NaN. Both
// arrays collapse because every downstream stage reads them as a pair:
// the window and merge stages filter one by a mask derived from the
// other, which ClickHouse refuses outright when their lengths differ. A
// ladder left with the +Inf rung alone stays as it is — BucketFraction
// reads it, and BucketQuantile's own fewer-than-two-buckets guard answers
// NaN for it in the kernel.
func classicBucketLeRestriction(input chplan.Node, leMatchers []*labels.Matcher, s schema.Metrics) chplan.Node {
	if len(leMatchers) == 0 {
		return input
	}

	bc := &chplan.ColumnRef{Name: s.BucketCountsColumn}
	eb := &chplan.ColumnRef{Name: s.ExplicitBoundsColumn}

	n := &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{bc}}

	// cumFloat[i] = running total through bucket i, 1-based, length n.
	// BucketCounts is Array(UInt64) in the OTel-CH schema; cast to
	// Float64 before summing so it composes with the Float64
	// ExplicitBounds arithmetic downstream (mirrors histogramQuantileValueFrag's
	// own bcFloat cast).
	cumFloat := &chplan.FuncCall{
		Fn: chplan.FnArrayCumSum,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{
						Params: []string{"x"},
						Body:   &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.BareIdent{Name: "x"}}},
					},
					bc,
				},
			},
		},
	}

	// lePred(i) ANDs every `le` matcher against the position-`i` bucket's
	// synthesised le string ([leMatchersPredicate]).
	lePred := leMatchersPredicate(leMatchers, classicBucketLeMatchSubjectExpr(&chplan.BareIdent{Name: "i"}, eb))

	// keptIdxExpr = the 1-based bucket positions the `le` matcher set
	// selects, in ascending order (arrayFilter preserves source order).
	// Every use below reads it through the lambda parameter keptIdx, bound
	// once per projected column by rebindKeptIdx.
	keptIdxExpr := &chplan.FuncCall{
		Fn: chplan.FnArrayFilter,
		Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{"i"}, Body: lePred},
			&chplan.FuncCall{
				Fn:   chplan.FnRange,
				Args: []chplan.Expr{&chplan.LitInt{V: 1}, addExpr(n, &chplan.LitInt{V: 1})},
			},
		},
	}
	keptIdx := &chplan.BareIdent{Name: leKeptIdxParam}
	lenKept := &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{keptIdx}}

	// keptIdxAllButLast() = keptIdx with its last element dropped —
	// shared by both the previous-cumulative lookup (every retained rung
	// except the last contributes a "previous" point to the NEXT rung)
	// and the retained ExplicitBounds (the top retained rung has no
	// bound of its own: it is either the +Inf overflow position or,
	// under the NaN guard below, discarded along with BucketCounts).
	// Re-invoked at each use site rather than shared by pointer, so each
	// use is its own expression node.
	keptIdxAllButLast := func() chplan.Expr {
		return &chplan.FuncCall{
			Fn: chplan.FnArraySlice,
			Args: []chplan.Expr{
				keptIdx,
				&chplan.LitInt{V: 1},
				&chplan.FuncCall{Fn: chplan.FnGreatest, Args: []chplan.Expr{subExpr(lenKept, &chplan.LitInt{V: 1}), &chplan.LitInt{V: 0}}},
			},
		}
	}

	// keptCumArr[k] = cum[keptIdx[k]] — the cumulative count AT each
	// retained rung.
	keptCumArr := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{"i"}, Body: &chplan.Subscript{Container: cumFloat, Key: &chplan.BareIdent{Name: "i"}}},
			keptIdx,
		},
	}

	// prevCumArr[k] = cum[keptIdx[k-1]] for k>1, else 0.0 — the
	// cumulative count just BEFORE each retained rung, so the element-wise
	// difference against keptCumArr below reconstructs a per-bucket
	// (non-cumulative) delta for the retained rung alone. Telescoping
	// means re-summing those deltas downstream (every consumer of
	// BucketCounts assumes a per-bucket array and re-cumsums it) recovers
	// keptCumArr exactly — the restriction is a pure re-indexing, not an
	// approximation.
	prevCumArr := &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpEq, Left: lenKept, Right: &chplan.LitInt{V: 0}},
			&chplan.FuncCall{Fn: chplan.FnEmptyArrayFloat64},
			&chplan.FuncCall{
				Fn: chplan.FnArrayConcat,
				Args: []chplan.Expr{
					&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{&chplan.LitFloat{V: 0}}},
					&chplan.FuncCall{
						Fn: chplan.FnArrayMap,
						Args: []chplan.Expr{
							&chplan.Lambda{Params: []string{"i"}, Body: &chplan.Subscript{Container: cumFloat, Key: &chplan.BareIdent{Name: "i"}}},
							keptIdxAllButLast(),
						},
					},
				},
			},
		},
	}

	restrictedBC := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{"cur", "prev"},
				Body:   subExpr(&chplan.BareIdent{Name: "cur"}, &chplan.BareIdent{Name: "prev"}),
			},
			keptCumArr,
			prevCumArr,
		},
	}

	// The retained ladder's top rung must be the +Inf overflow bucket,
	// checked via array membership of position n, the only position
	// classicBucketLeStringExpr ever renders as the +Inf bound.
	overflowRetained := &chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{keptIdx, n}}

	restrictedEB := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{"i"}, Body: &chplan.Subscript{Container: eb, Key: &chplan.BareIdent{Name: "i"}}},
			keptIdxAllButLast(),
		},
	}

	// Collapse both arrays to length 0 when the overflow rung is dropped —
	// arraySlice(_, 1, 0) keeps each array's exact element type rather than
	// introducing a second array-literal branch `if` would have to
	// reconcile types with.
	collapsed := func(restricted chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{
			Fn: chplan.FnIf,
			Args: []chplan.Expr{
				overflowRetained,
				restricted,
				&chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{restricted, &chplan.LitInt{V: 1}, &chplan.LitInt{V: 0}}},
			},
		}
	}
	// rebindKeptIdx evaluates body with keptIdx bound to keptIdxExpr:
	// arrayMap(keptIdx -> body, [keptIdxExpr])[1]. keptIdxExpr renders
	// every bound's le string, and body reads keptIdx about ten times, so
	// spelling keptIdxExpr out at each read multiplies the SQL ClickHouse
	// has to analyse, and plan, by as much at every query level above
	// this one.
	rebindKeptIdx := func(body chplan.Expr) chplan.Expr {
		return &chplan.Subscript{
			Container: &chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{Params: []string{leKeptIdxParam}, Body: body},
					&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{keptIdxExpr}},
				},
			},
			Key: &chplan.LitInt{V: 1},
		}
	}
	finalBC := rebindKeptIdx(collapsed(restrictedBC))
	finalEB := rebindKeptIdx(collapsed(restrictedEB))

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Replacements: []chplan.Projection{
			{Expr: finalBC, Alias: s.BucketCountsColumn},
			{Expr: finalEB, Alias: s.ExplicitBoundsColumn},
		},
	}
}
