package promql

import (
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// The classic-histogram aggregated idiom
// `histogram_quantile(phi, <agg> by(le) (<fn>(<bucket>[range])))` is TWO
// reductions, and reference Prometheus applies them in a fixed order:
//
//  1. PER SERIES, the range-vector function `<fn>` reduces that series'
//     in-window samples to one value per `le`.
//  2. ACROSS SERIES, `<agg>` folds those per-series values, rung by rung.
//
// Collapsing both into a single grouping — folding every in-window ROW of
// every series at once — is not the same computation. It conflates the
// TIME axis with the SERIES axis, and the two only agree when the fold is
// `sum` AND the window reduction is also a sum. Three defects followed
// from that one conflation:
//
//   - #1533: for a cumulative counter, `rate` / `increase` span a DELTA
//     between the window's endpoints; summing every sample in the window
//     instead inflates each rung by the number of scrapes. It survives
//     unnoticed while the bucket distribution holds its shape, because
//     `histogram_quantile` reads only the RATIOS between rungs — and a
//     constant-shape window scales every rung alike. A window whose shape
//     MOVES does not.
//   - #1535 / #1584: reference PromQL's `rate` / `increase` emit nothing
//     for a series with fewer than two samples in the window. That floor
//     is per SERIES, so there is nowhere to apply it while series are
//     folded together — and under `sum by(le)`, which drops `le` and
//     leaves no grouping key at all, there is not even a key to count
//     distinct timestamps within.
//
// This file builds the missing first stage: one row per series, carrying
// that series' window-reduced bucket layout. The existing merge then runs
// as stage 2 over those rows unchanged — its "rows" become series, which
// is exactly the input Prometheus's aggregation sees.
//
// Aliases for the per-series stage. `_hq_` prefixed like the merge
// aliases, so they cannot collide with user labels.
const (
	// hqWindowTsListAlias holds the group's groupArray of each row's
	// timestamp, parallel to the bounds / counts lists. The window fold
	// needs it to put the samples in TIME order — groupArray's own order
	// is unspecified, and a delta between endpoints is meaningless
	// without it.
	hqWindowTsListAlias = "_hq_ts_list"
	// hqWindowSampleCountAlias holds the number of DISTINCT sample
	// timestamps the series has in the window, which the min-samples
	// floor filters on. Distinct rather than raw row count: a series may
	// be stored more than once at one instant, and the rule is about how
	// many scrapes the window spans.
	hqWindowSampleCountAlias = "_hq_samples"
	// hqWindowLadderAlias holds the per-series layout and cumulative
	// ladder, as tuple(bounds, ladder), before the ladder is differenced
	// back into per-bucket counts. It gets its own Project layer because
	// one sort-and-split pass produces both and the differencing reads the
	// ladder twice.
	hqWindowLadderAlias = "_hq_window_ladder"
	// hqWindowTemporalityAlias holds the group's `any(AggregationTemporality)`
	// read — a single OTel time series has ONE temporality for its
	// lifetime, so any() over the window's rows is exact, not a lossy
	// pick. counterIncreaseFold branches on it the same way
	// chsql.CounterOrDeltaSum branches for the ordinary counter path.
	// See issue #1628.
	hqWindowTemporalityAlias = "_hq_temporality"
)

// Lambda parameter names for the per-series window fold. `p` / `c` are a
// consecutive (previous, current) pair of one bucket's cumulative counts;
// `t` is a row's timestamp.
const (
	paramPrevCum = "p"
	paramCurrCum = "c"
	paramRowTime = "t"
	// paramPairReset binds that same pair's entry of the per-series
	// counter-reset mask, for the folds that read one — see
	// counterIncreaseFold and hqWindowResetsAlias.
	paramPairReset = "r"
)

// Lambda parameter names hqLet binds the rate/increase fold's shared
// subexpressions to. Each is read several times by the terms below it, and
// a bound name is what keeps those reads from re-rendering the whole
// subexpression — see hqLet. Distinct from every other lambda parameter in
// this package because these bindings NEST inside those lambdas and a
// repeated name would shadow the outer one.
const (
	paramWindowValues   = "wv"
	paramWindowOrder    = "wo"
	paramWindowCounts   = "wcv"
	paramWindowSorted   = "wso"
	paramSampledSpan    = "wsi"
	paramAvgGap         = "wag"
	paramClampedStart   = "wtc"
	paramResultCount    = "wrc"
	paramIncreaseSorted = "wsr"
)

// hqLet binds `val` to a lambda parameter for the duration of `body`,
// rendering `arrayMap(<param> -> <body>, array(<val>))[1]` — ClickHouse's
// spelling of a let-binding, since a one-element array evaluates the body
// exactly once.
//
// It exists because a chplan.Expr tree is a DAG in Go but the emitter
// renders it as a TREE: every additional READ of a shared node is another
// full copy of that node's SQL text, and the copies MULTIPLY along the
// DAG's depth. The rate/increase fold is where that bites — one rung's
// `order` array feeds the sort, the sample count, the counter-increase
// numerator and the durationToZero clamp, and the sampled interval it
// derives feeds five further terms — so `order` rendered 24 times per rung
// before these bindings and once after. That is not a cosmetic saving:
// chDB's analysis cost is superlinear in expression size, so the corpus
// profiler (test/perf's TestCardinalityRatchet) spent minutes per
// histogram fixture on text that denotes one evaluation.
//
// The body may still read enclosing lambda parameters — CH lambdas capture
// their outer scope. A capture inside the binding's own lambda is cheap: the
// one-element array replicates the captured value once, not once per
// element, which is why classic_bucket_bound_runs.go binds every shared value
// this way rather than reading it from inside a lambda over a long array.
func hqLet(param string, val chplan.Expr, body func(ref chplan.Expr) chplan.Expr) chplan.Expr {
	return qlcommon.Let(param, val, body)
}

// histogramWindowTimeFold reduces ONE bucket's per-row counts down to
// that series' single value for the bucket. `values` holds the
// contributing rows' counts at that bucket; `order` holds the same
// rows' timestamps, positionally aligned, so a fold that cares about
// sample order can sort by it.
//
// Both histogram representations reduce along this axis with the same
// folds: for a classic histogram the bucket is one `le` rung of the
// cumulative ladder, for an exponential histogram it is one
// scale-aligned bucket index. "Sum the consecutive deltas of a counter"
// does not care which — only that `values` are one bucket's readings
// and `order` puts them in time order — so both paths share this type
// and the folds below rather than keeping parallel copies that drift.
//
// Distinct from classicBucketRungFold, which folds across SERIES for the
// user's aggregation operator: this one folds across TIME for the
// range-vector function. Different axis, different input, different
// resolution table — keeping them separate types is what stops a fold
// meant for one axis being reached from the other.
type histogramWindowTimeFold func(values, order chplan.Expr) chplan.Expr

// histogramWindowInputs carries the per-series signals histogramWindowFold
// threads into the folds it builds. They are grouped rather than passed
// positionally because they are six expressions of one type, and a
// transposed pair of them would still compile and still emit valid SQL —
// the reset mask read as a temporality signal, say, would answer every
// query with the CUMULATIVE branch and go unnoticed everywhere the two
// agree.
//
// Each field is documented at the place that consumes it:
//
//   - rangeStart / rangeEnd and countValues at
//     histogramExtrapolationFactorExpr, which reads the requested window's
//     edges against the series' own sample timestamps and clamps the
//     result against the series' total-observation count.
//   - temporality and resets at counterIncreaseFold, which decides how the
//     window's raw values sum into an increase.
//   - perSecond at histogramWindowFold itself, which is where `rate`'s
//     division by the range lands — on the extrapolation factor, before the
//     single multiplication that scales the whole histogram.
//
// The zero value is meaningful: a nil field is that signal's ABSENCE, and
// each consumer documents what it falls back to (a nil countValues folds
// the rung's own values, a nil temporality applies the CUMULATIVE reading,
// a nil resets leaves each component deciding its own reset, a nil
// perSecond leaves the window's increase undivided).
type histogramWindowInputs struct {
	// rangeStart / rangeEnd are the edges of the window the fold reads.
	rangeStart, rangeEnd chplan.Expr

	// startBeyond / endBeyond are how far the edges of the window
	// Prometheus reads lie beyond rangeStart / rangeEnd: non-zero only for
	// a window the instant-domain fit cut back to the stored range, whose
	// own edges no DateTime64(9) represents. The extrapolation adds them
	// to the distances from the window's first and last samples to its
	// edges.
	startBeyond, endBeyond time.Duration

	// factorOrder optionally carries the full window's timestamp array when
	// the histogram fields themselves have been narrowed to endpoint samples.
	// delta subtracts first from last but computes its extrapolation cadence
	// from every in-window sample, exactly like Prometheus's extrapolatedRate.
	factorOrder chplan.Expr

	// countValues is the series-wide total-observation count series the
	// durationToZero clamp reads, or nil to read the folded rung's own
	// values.
	countValues chplan.Expr

	// temporality is the per-series any(AggregationTemporality) reading,
	// or nil where the underlying table carries no such column.
	temporality chplan.Expr

	// closedFormEligible carries the ExpHistogramWindowFold lowerer's
	// answer down to the reshape: true permits the exponential-histogram
	// bucket ladders to fold in closed form
	// (histogram_native_window_closed_form.go), false keeps
	// counterIncreaseFold for them. It rides on this struct rather than
	// on expHistogramWindowReshape's parameter list because every call
	// site already threads this struct and none of them would notice a
	// transposed bool. The zero value is the conservative reading, so a
	// caller that never resolves the strategy gets the shared fold.
	closedFormEligible bool

	// densifiedResetMask carries the ExpHistogramResetMask lowerer's
	// answer down to the reshape, on this struct and for the identical
	// reason closedFormEligible rides here. The zero value is the
	// conservative reading, so a caller that never resolves the strategy
	// gets the per-target rendering.
	densifiedResetMask bool

	// resets is the per-series whole-histogram counter-reset mask
	// (hqWindowResetsAlias), or nil where each component decides its own
	// reset — see counterIncreaseFold.
	resets chplan.Expr

	// perSecond carries `rate`'s division by the range, and is nil on every
	// caller that does not need it — the quantile callers, whose ratios the
	// division cancels out of (see histogramWindowFold), and `increase`,
	// which is `rate` WITHOUT it. When non-nil it divides the extrapolation
	// FACTOR rather than the fold's product, because that is where reference
	// puts it, and in float64 that is not the same number. Only a
	// histogram-VALUED answer can see the difference: it reaches the wire as
	// bucket counts compared against reference exactly, where a scalar answer
	// is compared under an epsilon and a quantile reads ratios the factor
	// cancels out of.
	perSecond chplan.Expr

	// nonFinite makes a counter's increase hold where a value is infinite
	// or NaN ([nonFiniteCounterIncreaseFold]).
	nonFinite bool

	// hoistedFactor, when non-nil, is a reference to an
	// ALREADY-COMPUTED rate/increase extrapolation factor — a plain
	// column [expHistogramWindowFactorStage] materializes ONCE per
	// series row — and the "rate"/"increase" branch below renders it
	// as-is instead of calling histogramExtrapolationFactorExpr again.
	// Set only by [expHistogramWindowFactorStage], via
	// [histogramWindowInvariantFactorExpr]'s hoistability check: that
	// factor reads only countValues and the series-wide order (never the
	// per-target-bucket `values` [expHistogramWindowBucketsExpr]'s own
	// fold call receives for the two bucket-array columns), so every
	// downstream reader of `fold` — the ZeroCount projection, the
	// Count/Sum scalars, and both bucket arrays — would otherwise render
	// the IDENTICAL factor expression independently, once each.
	// ClickHouse has no reason to notice that identity across
	// independently-rendered SELECT-list entries, so left inline it
	// re-renders the whole arraySort/arrayFold pipeline once per reader
	// — a text/analysis-time cost distinct from, and in addition to, the
	// O(mergedLength) per-target-bucket RUNTIME blowup #2317 already
	// fixed for the across-series merge step (cerberus issue #2267).
	// nil everywhere else, which reproduces the pre-existing inline
	// computation unchanged.
	hoistedFactor chplan.Expr
}

// withLowerers stamps every lowering-table-derived strategy reading onto
// in and returns the result.
//
// The two readings it resolves — the closed-form bucket fold and the
// densified reset mask — are set together here rather than at each of the
// seven window-input build sites, because a site that resolved one and
// forgot the other would silently fall back to the slower rendering with
// nothing failing: both arms answer identically, which is exactly what
// makes a missed assignment invisible.
func (in histogramWindowInputs) withLowerers(l RangeLowerers) histogramWindowInputs {
	in.closedFormEligible = expHistogramClosedFormEligible(l)
	in.densifiedResetMask = expHistogramDensifiedResetMaskEligible(l)
	return in
}

// histogramWindowFold maps a matched range-vector function to the
// reduction it performs on one series' in-window samples.
//
// `rate` / `increase` read a COUNTER: the window's value is the total
// increase across it, which is the sum of consecutive sample-to-sample
// deltas with Prometheus's counter-reset rule applied (a drop means the
// counter restarted, so the current value IS the increase). This is the
// same rule the ordinary counter path applies — see chsql's CounterDelta,
// which this transcribes into the bucket-array domain. Prometheus divides
// that total by the range for `rate`, but `histogram_quantile` reads only
// the ratios between rungs and a per-series constant cancels out of every
// ratio, so THAT division is left out rather than emitted and undone.
//
// Prometheus's `extrapolatedRate` applies a SECOND correction first,
// though, and that one does NOT cancel: the boundary-extrapolation factor
// (sampledInterval + durationToStart + durationToEnd) / sampledInterval,
// which stretches the observed increase to cover the requested window
// when the series' own samples don't quite reach its edges. It reads
// EACH series' own in-window sample timestamps against the shared window
// bounds, so it is a per-series constant, not a per-query one — two
// series scraped on the same cadence and phase compute the identical
// factor (which is why omitting it entirely, as this fold did before
// #1958's investigation, went unnoticed: every classic-histogram family
// in the corpus shares one scrape cadence), but two series on different
// cadences do not, and reference Prometheus weighs each series' rate by
// its OWN factor before summing them together. rangeStart / rangeEnd
// carry the window bounds that correction needs — see
// histogramExtrapolationFactorExpr.
//
// `sum_over_time` reads the samples as VALUES and sums them, whatever
// they represent — the canonical shape for delta-temporality histograms,
// where each sample is already a per-window increment. It has no
// extrapolation counterpart in Prometheus (only rate/increase/delta
// extrapolate), so rangeStart / rangeEnd go unused on that branch.
//
// `rate` / `increase` apply the counter-reset rule ONLY when the series'
// own AggregationTemporality reading says CUMULATIVE (or carries no
// reading at all — the historical, pre-#1628 default); a DELTA-temporality
// series instead sums its window's raw values directly, exactly like
// `sum_over_time` — see counterIncreaseFold and issue #1628.
//
// temporality is the per-series `any(AggregationTemporality)` column
// expression (hqWindowTemporalityAlias) the caller's aggs list projects,
// or nil when the caller's underlying table carries no such column (or
// the caller chooses to keep its emitted SQL byte-identical to the
// pre-#1628 shape, e.g. the exponential/native-histogram callers, which
// stay out of #1628's scope). A nil temporality makes counterIncreaseFold
// apply the CUMULATIVE branch unconditionally.
//
// The empty string is the #1692 sentinel: `histogram_quantile(phi,
// sum by(le)(<bucket-selector>))` with no range-vector wrapper at all.
// There's no window to reduce — the shape means "ordinary instant-vector
// selector", which resolves to at most the single newest sample per
// series in the staleness lookback — so it gets its own fold rather than
// falling into the sum_over_time default. last_over_time shares that fold:
// it is the same newest sample, read over the call's own `[range]`.
//
// avg_over_time, max_over_time and min_over_time read a rung's samples as
// plain values, the way Prometheus reads each `le` series of a classic
// histogram: the rung's mean, largest and smallest in-window cumulative
// count.
//
// countValues is the series-wide "total observation count" time series
// histogramExtrapolationFactorExpr's durationToZero clamp reads (see that
// function's doc) — nil for the classic-histogram caller, which folds a
// SINGLE `le` rung and so reads durationToZero off that very rung's own
// (values, order), exactly as reference Prometheus's float-series
// extrapolatedRate does; non-nil for the exponential-histogram caller,
// which folds a DIFFERENT bucket array on every call but needs the SAME
// whole-histogram Count series regardless of which bucket is being
// folded, exactly as reference's histogram-typed extrapolatedRate reads
// resultHistogram.Count / samples.Histograms[0].H.Count rather than any
// one bucket's own values.
//
// temporality composes with that same extrapolation correction rather
// than replacing it: it decides HOW the window's raw values sum into an
// increase (counterIncreaseFold's reset-rule sum for a CUMULATIVE or nil
// reading, a plain sum of non-leading values for DELTA — see
// counterIncreaseFold), and histogramExtrapolationFactorExpr decides HOW
// MUCH to scale that sum for partial window coverage at the edges. Both
// the counter-increase numerator and the durationToZero clamp's own
// internal resultCount read the SAME temporality signal, so a
// DELTA-temporality series' extrapolation factor is computed from its
// own delta-sum reading rather than a reset-rule sum that reading
// doesn't apply to.
func histogramWindowFold(fn string, in histogramWindowInputs) histogramWindowTimeFold {
	switch fn {
	case "rate", "increase":
		increase := counterIncreaseFold
		if in.nonFinite {
			increase = nonFiniteCounterIncreaseFold
		}
		return func(values, order chplan.Expr) chplan.Expr {
			// values and order are this rung's own filtered arrays, and
			// both the numerator and the extrapolation factor read them
			// repeatedly. Bind them first so the two terms below share ONE
			// rendering of each rather than a copy apiece — see hqLet.
			return hqLet(paramWindowValues, values, func(vals chplan.Expr) chplan.Expr {
				return hqLet(paramWindowOrder, order, func(ord chplan.Expr) chplan.Expr {
					var factor chplan.Expr
					if in.hoistedFactor != nil {
						// Already computed once by the caller, outside
						// whatever per-target-bucket loop this fold call
						// sits inside — see hoistedFactor's doc. Render the
						// bound reference rather than re-deriving it.
						factor = in.hoistedFactor
					} else {
						cv := vals
						if in.countValues != nil {
							cv = in.countValues
						}
						factorOrder := ord
						if in.factorOrder != nil {
							factorOrder = in.factorOrder
						}
						factor = histogramExtrapolationFactorExpr(factorOrder, cv, in, true)
						if in.perSecond != nil {
							// Reference divides the FACTOR and then multiplies
							// once (`factor /= ms.Range.Seconds()`, then one
							// Mul over the whole histogram). Dividing the
							// product instead would be the same value in exact
							// arithmetic but not in float64: (a*b)/c and
							// a*(b/c) differ by an ulp on most inputs, and a
							// histogram-valued answer is compared against
							// reference WITHOUT an epsilon, so the order is
							// observable rather than cosmetic. See
							// expHistogramValuedWindowFold.
							factor = &chplan.Binary{Op: chplan.OpDiv, Left: factor, Right: in.perSecond}
						}
					}
					return &chplan.Binary{
						Op:    chplan.OpMul,
						Left:  increase(vals, ord, in.temporality, in.resets),
						Right: factor,
					}
				})
			})
		}
	case deltaWindowFn:
		return func(values, order chplan.Expr) chplan.Expr {
			return hqLet(paramWindowValues, values, func(vals chplan.Expr) chplan.Expr {
				return hqLet(paramWindowOrder, order, func(ord chplan.Expr) chplan.Expr {
					factorOrder := ord
					if in.factorOrder != nil {
						factorOrder = in.factorOrder
					}
					return &chplan.Binary{
						Op:    chplan.OpMul,
						Left:  gaugeEndpointDeltaFold(vals, ord),
						Right: histogramExtrapolationFactorExpr(factorOrder, vals, in, false),
					}
				})
			})
		}
	case irateWindowFn, ideltaWindowFn:
		return func(values, order chplan.Expr) chplan.Expr {
			return instantHistogramFold(fn, values, order, in.temporality, in.resets)
		}
	case "", lastOverTimeWindowFn:
		return latestSampleFold
	case avgOverTimeWindowFn:
		return plainWindowFold(chplan.FnArrayAvg)
	case maxOverTimeWindowFn:
		return plainWindowFold(chplan.FnArrayMax)
	case minOverTimeWindowFn:
		return plainWindowFold(chplan.FnArrayMin)
	default:
		return func(values, _ chplan.Expr) chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnArraySum, Args: []chplan.Expr{values}}
		}
	}
}

// maxOverTimeWindowFn and minOverTimeWindowFn are the range-vector
// functions histogramWindowFold reduces to a rung's largest and smallest
// in-window value.
const (
	maxOverTimeWindowFn = "max_over_time"
	minOverTimeWindowFn = "min_over_time"
)

// plainWindowFold reduces one rung's in-window values with the array
// function fn, ignoring their order: the rung's mean, maximum or minimum.
func plainWindowFold(fn chplan.Fn) histogramWindowTimeFold {
	return func(values, _ chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{values}}
	}
}

// histogramWindowInvariantFactorExpr renders the rate/increase
// extrapolation factor exactly as histogramWindowFold's "rate"/"increase"
// branch would, and reports whether every one of a per-series window
// fold's several independent `fold(...)` call sites — the ZeroCount
// projection, the Count/Sum scalars, and both bucket arrays, see
// [expHistogramWindowFactorStage], this function's only caller — would
// render the IDENTICAL factor expression, making it safe to materialize
// once instead.
//
// It is safe exactly when BOTH of the following hold:
//
//   - in.countValues is non-nil, so the fold reads the series-wide
//     whole-histogram Count rather than the bucket-specific `values` each
//     fold call receives (see histogramWindowFold's own doc on
//     countValues) — a nil countValues (the classic-histogram ladder,
//     which folds a genuinely different rung's own values per call) makes
//     the factor call-dependent and this function must not be used.
//   - order is the SAME expression every one of those call sites passes
//     to fold — [expHistogramWindowFactorStage] always passes the
//     series-wide timestamp list, never a bucket-narrowed one, so this
//     holds for every one of its callers' call sites.
//
// windowFn gates on "rate"/"increase" specifically: histogramWindowFold's
// "delta" branch reads the CALLER's own `values` (not countValues) as its
// factor's second argument even when countValues is set, so it is never
// call-invariant and always returns false here.
func histogramWindowInvariantFactorExpr(windowFn string, in histogramWindowInputs, order chplan.Expr) (chplan.Expr, bool) {
	if (windowFn != rateWindowFn && windowFn != increaseWindowFn) || in.countValues == nil {
		return nil, false
	}
	factorOrder := order
	if in.factorOrder != nil {
		factorOrder = in.factorOrder
	}
	factor := histogramExtrapolationFactorExpr(factorOrder, in.countValues, in, true)
	if in.perSecond != nil {
		factor = &chplan.Binary{Op: chplan.OpDiv, Left: factor, Right: in.perSecond}
	}
	return factor, true
}

func gaugeEndpointDeltaFold(values, order chplan.Expr) chplan.Expr {
	sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramCurrCum, paramRowTime},
			Body:   &chplan.BareIdent{Name: paramRowTime},
		},
		values,
		order,
	}}
	return hqLet(paramIncreaseSorted, sorted, func(inTimeOrder chplan.Expr) chplan.Expr {
		return &chplan.Binary{
			Op:   chplan.OpSub,
			Left: lastArrayValue(inTimeOrder),
			Right: &chplan.Subscript{
				Container: inTimeOrder,
				Key:       &chplan.LitInt{V: 1},
			},
		}
	})
}

func instantHistogramFold(windowFn string, values, order, temporality, resets chplan.Expr) chplan.Expr {
	sortedValues := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramCurrCum, paramRowTime},
			Body:   &chplan.BareIdent{Name: paramRowTime},
		},
		values,
		order,
	}}
	return hqLet(paramIncreaseSorted, sortedValues, func(inTimeOrder chplan.Expr) chplan.Expr {
		current := lastArrayValue(inTimeOrder)
		previous := &chplan.Subscript{
			Container: inTimeOrder,
			Key: &chplan.Binary{
				Op:    chplan.OpSub,
				Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{inTimeOrder}},
				Right: &chplan.LitInt{V: 1},
			},
		}
		value := chplan.Expr(&chplan.Binary{Op: chplan.OpSub, Left: current, Right: previous})
		if windowFn == irateWindowFn {
			reset := chplan.Expr(&chplan.Binary{Op: chplan.OpLt, Left: current, Right: previous})
			if resets != nil {
				reset = lastArrayValue(resets)
			}
			counterValue := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
				reset,
				current,
				value,
			}})
			if temporality != nil {
				counterValue = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
					&chplan.Binary{
						Op:    chplan.OpEq,
						Left:  temporality,
						Right: &chplan.LitInt{V: schema.AggregationTemporalityDelta},
					},
					current,
					counterValue,
				}}
			}
			value = &chplan.Binary{
				Op:   chplan.OpDiv,
				Left: counterValue,
				Right: secondsBetweenTsExpr(
					&chplan.Subscript{Container: order, Key: &chplan.LitInt{V: 1}},
					lastArrayValue(order),
				),
			}
		}
		return value
	})
}

func lastArrayValue(values chplan.Expr) chplan.Expr {
	return &chplan.Subscript{
		Container: values,
		Key:       &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{values}},
	}
}

// histogramExtrapolationThresholdFactor is Prom's `extrapolationThreshold
// = averageDurationBetweenSamples * 1.1` cutoff (promql/functions.go): a
// gap to a window edge past this multiple of the average inter-sample gap
// is deemed "the series starts or ends inside the window" rather than
// "the series just didn't happen to land a sample on the edge", and gets
// clamped to half the average gap instead of extrapolated the full
// distance. Named apart from chsql's identical `extrapolationThresholdFactor`
// (internal/chsql/range_window.go) because that one is unexported and this
// fold builds chplan IR rather than chsql Frags — see that constant's doc
// for the shared derivation.
const histogramExtrapolationThresholdFactor = 1.1

// histogramExtrapolationFactorExpr renders Prometheus's rate/increase
// boundary-extrapolation correction (functions.go's `extrapolatedRate`;
// internal/chsql's ordinary-counter twin lives at
// range_window.go's durationToStartFrag / durationToEndFrag /
// extrapolatedValueFrag) as a single scalar factor over one fold call's
// own `order` argument — the in-window sample timestamps that same call
// is about to fold `values` over:
//
//	factor = (sampledInterval + durationToStart + durationToEnd) / sampledInterval
//
// sampledInterval is the gap between the EARLIEST and LATEST timestamp in
// `order`; durationToStart / durationToEnd are the gaps from `order`'s
// own first/last timestamp out to the shared window edges rangeStart /
// rangeEnd, each clamped to half the average inter-sample gap once the
// raw gap grows past histogramExtrapolationThresholdFactor times that
// average (see that constant's doc), and durationToStart is clamped a
// SECOND time by durationToZero below.
//
// Reusing whatever `order` the caller already folds over — rather than a
// single series-wide timestamp list computed once — matters for the
// classic-histogram ladder: reference Prometheus treats every `le` rung
// as its OWN float time series, so `rate(hist_bucket{le="1"}[5m])` and
// `rate(hist_bucket{le="2"}[5m])` extrapolate independently. In the
// common case (a series' bucket layout is stable across the window) every
// rung sees the same sample set and the factor is the same for all of
// them; classicBucketWindowRunsExpr's per-rung `order` (the timestamps of
// the rows that actually reported that bound) only diverges from the
// series-wide list on the rarer layout-change case, and diverging THERE
// is exactly what matches reference rather than what would flatten it.
// The exponential-histogram fold passes the full per-series timestamp
// list for every bucket instead, matching reference's own native-
// histogram `histogramRate`, which computes ONE factor for the whole
// histogram (every bucket scaled alike) rather than per bucket.
//
// durationToZero is Prom's counter zero-crossing clamp (functions.go's
// `extrapolatedRate`, the `if isCounter` block): a counter cannot have
// been negative, so if `countValues` rose at all across the window, the
// duration back to where the counter would have crossed zero —
// `sampledInterval * (firstCount / resultCount)` — caps how far
// durationToStart may extrapolate, on top of the threshold clamp above.
// It is NOT a reset-only correction: it engages for a counter that
// genuinely started recently relative to the window, which
// demo_shifting_latency_exp_hist's compat corpus exercises directly —
// every series in that fixture starts at the seed's own time anchor, so
// the corpus's EARLIEST evaluated timestamps see a `firstCount` still
// small next to the window's `resultCount`, exactly the shape that
// clamps durationToStart. An earlier revision of this function judged the
// omission safe because it believed the clamp only bound near a genuine
// mid-window reset; the corpus proved that judgment wrong at a bucket-
// ratio-visible margin (a prior version of this comment cited a #1628
// follow-up for this — that citation was itself part of the mistake).
//
// temporality is forwarded to the resultCount / firstCount reads below
// unchanged from the caller's own histogramWindowFold — the durationToZero
// clamp's "how far back would this counter have crossed zero" question
// needs the SAME cumulative-vs-delta reading of countValues that the
// caller's own counter-increase numerator uses, or the clamp would judge
// the zero-crossing distance against a total the main computation never
// produces.
// Every term below is read more than once by the terms after it — the
// sorted timestamps feed both window edges, the sampled interval feeds
// five separate places, the threshold-clamped start feeds four — so each
// is bound with hqLet before use. The nesting order is the dependency
// order, and the bindings are the ONLY reason this function's rendered
// size stays proportional to the arithmetic it denotes; unbinding any one
// of them re-multiplies every read below it (see hqLet).
func histogramExtrapolationFactorExpr(order, countValues chplan.Expr, in histogramWindowInputs, isCounter bool) chplan.Expr {
	return hqLet(paramWindowCounts, countValues, func(counts chplan.Expr) chplan.Expr {
		sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{order}}
		return hqLet(paramWindowSorted, sorted, func(sortedOrder chplan.Expr) chplan.Expr {
			firstTs := &chplan.Subscript{Container: sortedOrder, Key: &chplan.LitInt{V: 1}}
			lastTs := &chplan.Subscript{
				Container: sortedOrder,
				Key:       &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{sortedOrder}},
			}
			nMinusOne := &chplan.Binary{
				Op:    chplan.OpSub,
				Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{order}},
				Right: &chplan.LitInt{V: 1},
			}

			return hqLet(paramSampledSpan, secondsBetweenTsExpr(firstTs, lastTs), func(sampledInterval chplan.Expr) chplan.Expr {
				gap := &chplan.Binary{Op: chplan.OpDiv, Left: sampledInterval, Right: nMinusOne}
				return hqLet(paramAvgGap, gap, func(avgGap chplan.Expr) chplan.Expr {
					threshold := &chplan.Binary{
						Op: chplan.OpMul, Left: &chplan.LitFloat{V: histogramExtrapolationThresholdFactor}, Right: avgGap,
					}
					halfAvgGap := &chplan.Binary{Op: chplan.OpDiv, Left: avgGap, Right: &chplan.LitFloat{V: 2}}

					clamp := func(raw chplan.Expr) chplan.Expr {
						return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
							&chplan.Binary{Op: chplan.OpGe, Left: raw, Right: threshold},
							halfAvgGap, raw,
						}}
					}
					return hqLet(paramClampedStart, clamp(secondsBetweenTsBeyondExpr(in.rangeStart, firstTs, in.startBeyond)), func(thresholdClampedStart chplan.Expr) chplan.Expr {
						durationToEnd := clamp(secondsBetweenTsBeyondExpr(lastTs, in.rangeEnd, in.endBeyond))
						if !isCounter {
							return histogramExtrapolationFactorFromDurations(sampledInterval, thresholdClampedStart, durationToEnd)
						}

						// durationToZero: a counter that rose across the window
						// (resultCount > 0) could not have been negative firstCount seconds
						// ago at its own average rate, so the zero-crossing distance caps
						// durationToStart on top of the threshold clamp. `resultCount <= 0`
						// (flat or reset-dominated window) leaves durationToStart at its
						// threshold-clamped value — reference's own fallback
						// (`durationToZero := durationToStart`) — via the `if` below never
						// finding a SMALLER value than thresholdClampedStart itself.
						// firstCount is never negative here (a stored UInt64 total-observation
						// count), so reference's extra `Floats[0].F >= 0` / `H.Count >= 0`
						// guard is always true and is not encoded separately.
						return hqLet(paramResultCount, counterIncreaseFold(counts, order, in.temporality, in.resets), func(resultCount chplan.Expr) chplan.Expr {
							firstCount := firstInTimeExpr(counts, order)
							durationToZero := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
								&chplan.Binary{Op: chplan.OpGt, Left: resultCount, Right: &chplan.LitInt{V: 0}},
								&chplan.Binary{
									Op:    chplan.OpMul,
									Left:  sampledInterval,
									Right: &chplan.Binary{Op: chplan.OpDiv, Left: firstCount, Right: resultCount},
								},
								thresholdClampedStart,
							}}
							durationToStart := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
								&chplan.Binary{Op: chplan.OpLt, Left: durationToZero, Right: thresholdClampedStart},
								durationToZero,
								thresholdClampedStart,
							}}

							return histogramExtrapolationFactorFromDurations(sampledInterval, durationToStart, durationToEnd)
						})
					})
				})
			})
		})
	})
}

func histogramExtrapolationFactorFromDurations(sampledInterval, durationToStart, durationToEnd chplan.Expr) chplan.Expr {
	factor := &chplan.Binary{
		Op: chplan.OpDiv,
		Left: &chplan.Binary{
			Op: chplan.OpAdd,
			Left: &chplan.Binary{
				Op:    chplan.OpAdd,
				Left:  sampledInterval,
				Right: durationToStart,
			},
			Right: durationToEnd,
		},
		Right: sampledInterval,
	}
	// A degenerate timestamp array collapses sampledInterval to zero. The
	// paired difference already answers zero for that shape, so multiplying
	// by one preserves the fallback instead of poisoning it with NaN.
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		&chplan.Binary{Op: chplan.OpGt, Left: sampledInterval, Right: &chplan.LitInt{V: 0}},
		factor,
		&chplan.LitFloat{V: 1},
	}}
}

// secondsBetweenTsExpr renders the signed gap `to - from` between two
// DateTime64(9) expressions as a Float64 number of seconds:
// `toFloat64(dateDiff('nanosecond', from, to)) / 1e9`. Mirrors chsql's
// `secondsBetweenFrag` (range_window.go) at nanosecond precision, kept as
// a chplan-IR twin because this fold builds plan expressions rather than
// chsql Frags directly.
func secondsBetweenTsExpr(from, to chplan.Expr) chplan.Expr {
	return secondsBetweenTsBeyondExpr(from, to, 0)
}

// secondsBetweenTsBeyondExpr is [secondsBetweenTsExpr] widened by beyond,
// the part of the distance that lies outside the instants a DateTime64(9)
// holds: `toFloat64(dateDiff('nanosecond', from, to) + <beyond ns>) / 1e9`.
// The sum is Int64 nanoseconds, so the Float64 conversion rounds once, as
// for an unwidened distance; a zero beyond renders [secondsBetweenTsExpr].
// It is the chplan-IR twin of chsql's `secondsBetweenBeyondFrag`.
func secondsBetweenTsBeyondExpr(from, to chplan.Expr, beyond time.Duration) chplan.Expr {
	var nanos chplan.Expr = &chplan.FuncCall{Fn: chplan.FnDateDiff, Args: []chplan.Expr{
		&chplan.LitString{V: "nanosecond"}, from, to,
	}}
	if beyond != 0 {
		nanos = &chplan.Binary{Op: chplan.OpAdd, Left: nanos, Right: &chplan.LitInt{V: beyond.Nanoseconds()}}
	}
	return &chplan.Binary{
		Op:    chplan.OpDiv,
		Left:  &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{nanos}},
		Right: &chplan.LitFloat{V: 1e9},
	}
}

// latestSampleFold reduces one `le` rung's per-row cumulative counts to
// the value from the row with the LATEST timestamp — the per-rung
// analogue of an ordinary instant-vector selector's "most recent sample
// in the staleness lookback" rule (#1692). A classic-histogram row's
// BucketCounts / ExplicitBounds are captured together at one TimeUnix, so
// every rung of the row with the latest timestamp shares that same
// timestamp: this fold therefore recovers exactly that one row's ladder,
// not a cross-time blend, whenever a series' bucket layout is stable
// across the window — the only realistic case for OTel-CH classic
// histograms (a series' ExplicitBounds essentially never changes between
// scrapes). The rarer case of a genuine mid-window layout change is
// handled the same best-effort way sum_over_time / rate already handle
// it: classicBucketWindowRunsExpr's union-of-bounds construction, not
// this fold.
func latestSampleFold(values, order chplan.Expr) chplan.Expr {
	sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramCurrCum, paramRowTime},
			Body:   &chplan.BareIdent{Name: paramRowTime},
		},
		values,
		order,
	}}
	return &chplan.Subscript{
		Container: sorted,
		Key:       &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{sorted}},
	}
}

// firstInTimeExpr is latestSampleFold's mirror image: the value from the
// row with the EARLIEST timestamp rather than the latest. Prometheus's
// `extrapolatedRate` reads exactly this — `samples.Floats[0].F` /
// `samples.Histograms[0].H.Count`, the first-in-window sample's own
// value — as the durationToZero clamp's numerator (see
// histogramExtrapolationFactorExpr); it is not itself a fold over the
// whole window (unlike counterIncreaseFold), so it is a plain helper
// rather than a histogramWindowTimeFold.
func firstInTimeExpr(values, order chplan.Expr) chplan.Expr {
	sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramCurrCum, paramRowTime},
			Body:   &chplan.BareIdent{Name: paramRowTime},
		},
		values,
		order,
	}}
	return &chplan.Subscript{Container: sorted, Key: &chplan.LitInt{V: 1}}
}

// counterIncreaseFold sums consecutive deltas of a counter's in-window
// values under Prometheus's reset rule: over each (previous, current)
// pair, a pair the reset rule condemns contributes the current value
// rather than a negative delta.
//
// With no reset this telescopes to `last - first`, which is exactly the
// numerator reference PromQL computes for `rate` / `increase`. With a
// reset at sample k it reaches `last - first + v_{k-1}`, summed over
// every reset — which is reference's own `h.Sub(first)` followed by one
// `h.Add(prev)` per reset.
//
// WHICH pairs are condemned is `resets`' question when the caller passes
// a mask and the pair's own values' question when it does not:
//
//   - resets non-nil is the exponential-histogram reading. The mask holds
//     ONE verdict per pair for the whole distribution — reference's
//     `FloatHistogram.DetectReset` — so every component of that histogram
//     (each bucket, the zero bucket, Count and Sum) folds under the same
//     verdict, which is the whole of issue #2017. It is positionally
//     aligned with the pairs formed below, which is only true because the
//     mask is ordered by the same timestamp list this fold sorts by; see
//     expHistogramResetMaskExpr.
//   - resets nil is the classic-histogram reading, where `c < p` on the
//     folded values IS the whole rule. Reference models a classic
//     histogram as a set of independent float series — `<name>_bucket{le=…}`
//     is an ordinary counter — so each `le` rung detects its own reset,
//     and one rung regressing says nothing about its neighbours.
//
// That reset rule is the CUMULATIVE reading of a counter. temporality
// (when non-nil) is the caller's per-series `any(AggregationTemporality)`
// read: when it equals schema.AggregationTemporalityDelta, each stored
// value is already the increase since the PREVIOUS sample only, so the
// window's total increase is the sum of `values` EXCLUDING the
// earliest-in-time one (`sorted[1]`) — that leading value already covers
// the interval ENDING at (and so starting before) the window's first
// timestamp, the same coverage the caller's own extrapolation
// independently reconstructs from the window edge to that first
// timestamp. Summing it too would double-count that leading interval.
// Dropping it makes this the exact analogue of the reset-rule sum's
// `last - first` telescoping (a running total built by prefix-summing
// these same DELTA values satisfies `running(last) - running(first) ==
// sum(values) - sorted[1]`, an identity independent of how uniform the
// deltas are) — this is the SAME branch chsql.CounterOrDeltaSum applies
// for the ordinary counter path, transcribed into the bucket-array domain
// because this function builds a chplan.Expr tree rather than a
// chsql.Frag and so cannot call it directly. Any other temporality
// reading (CUMULATIVE, or the legacy zero/UNSPECIFIED default, or a nil
// temporality) keeps the reset-rule sum. See issue #1628.
//
// The DELTA branch adds the values in TIME order, not in the order `values`
// holds them: that is a groupArray's, the order ClickHouse read the rows
// in, and float addition answers a different last digit for a different
// order (issue #5088). In time order the branch is `running(last) -
// running(first)` to the bit: what reference Prometheus computes over the
// same series stored as the running total.
//
// The time-ordered values are read several times below — the two ends of
// the consecutive-pair map and, on the DELTA branch, the sum and the
// leading sample — so they are bound once with hqLet rather than
// re-rendered per read.
func counterIncreaseFold(values, order, temporality, resets chplan.Expr) chplan.Expr {
	inTimeOrder := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramCurrCum, paramRowTime},
			Body:   &chplan.BareIdent{Name: paramRowTime},
		},
		values,
		order,
	}}
	return hqLet(paramIncreaseSorted, inTimeOrder, func(sorted chplan.Expr) chplan.Expr {
		// The pair's verdict, and the arrays the pairs are drawn from.
		// A mask contributes a third array to the same arrayMap, which is
		// what keeps its element j paired with the same two samples the
		// values do — CH requires every array of one arrayMap to be the
		// same length, so a mask of the wrong length fails loudly rather
		// than silently shifting the verdicts by one.
		verdict := chplan.Expr(&chplan.Binary{
			Op:    chplan.OpLt,
			Left:  &chplan.BareIdent{Name: paramCurrCum},
			Right: &chplan.BareIdent{Name: paramPrevCum},
		})
		params := []string{paramPrevCum, paramCurrCum}
		pairs := []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayPopBack, Args: []chplan.Expr{sorted}},
			&chplan.FuncCall{Fn: chplan.FnArrayPopFront, Args: []chplan.Expr{sorted}},
		}
		if resets != nil {
			verdict = &chplan.BareIdent{Name: paramPairReset}
			params = append(params, paramPairReset)
			pairs = append(pairs, resets)
		}

		cumulative := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnArraySum, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayMap, Args: append([]chplan.Expr{
				&chplan.Lambda{
					Params: params,
					Body: &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
						verdict,
						&chplan.BareIdent{Name: paramCurrCum},
						&chplan.Binary{
							Op:    chplan.OpSub,
							Left:  &chplan.BareIdent{Name: paramCurrCum},
							Right: &chplan.BareIdent{Name: paramPrevCum},
						},
					}},
				},
			}, pairs...)},
		}})
		if temporality == nil {
			return cumulative
		}
		earliest := &chplan.Subscript{Container: sorted, Key: &chplan.LitInt{V: 1}}
		delta := &chplan.Binary{
			Op:    chplan.OpSub,
			Left:  &chplan.FuncCall{Fn: chplan.FnArraySum, Args: []chplan.Expr{sorted}},
			Right: earliest,
		}
		return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{
				Op:    chplan.OpEq,
				Left:  temporality,
				Right: &chplan.LitInt{V: schema.AggregationTemporalityDelta},
			},
			delta,
			cumulative,
		}}
	})
}

// nonFiniteCounterIncreaseFold is [counterIncreaseFold] in the order the
// reference computes it: the last value less the first, or the last alone
// where the first pair resets, then each value before a later reset added in
// time order. The two agree on finite values up to their last digits. Where a
// value is infinite, a difference of two consecutive ones is NaN though the
// ends of the window are not, so the pairwise sum does not hold.
//
// resets is the exponential histogram's mask, which this fold requires.
func nonFiniteCounterIncreaseFold(values, order, temporality, resets chplan.Expr) chplan.Expr {
	inTimeOrder := hvCall(
		chplan.FnArraySort,
		&chplan.Lambda{Params: []string{paramCurrCum, paramRowTime}, Body: hvBare(paramRowTime)},
		values, order,
	)
	return hqLet(paramIncreaseSorted, inTimeOrder, func(sorted chplan.Expr) chplan.Expr {
		first, last := &chplan.Subscript{Container: sorted, Key: &chplan.LitInt{V: 1}}, lastArrayValue(sorted)
		firstReset := &chplan.Subscript{Container: resets, Key: &chplan.LitInt{V: 1}}
		// The pairs after the first; a pair that does not reset adds 0.
		beforeResets := hvCall(
			chplan.FnArrayMap,
			&chplan.Lambda{
				Params: []string{paramPrevCum, paramPairReset},
				Body:   hvCall(chplan.FnIf, hvBare(paramPairReset), hvBare(paramPrevCum), hvLit(0)),
			},
			hvCall(chplan.FnArrayPopFront, hvCall(chplan.FnArrayPopBack, sorted)),
			hvCall(chplan.FnArrayPopFront, resets),
		)
		cumulative := hvCall(chplan.FnArraySum, hvCall(
			chplan.FnArrayConcat,
			hvCall(chplan.FnArray, hvCall(chplan.FnIf, firstReset, last, hvSub(last, first))),
			beforeResets,
		))
		if temporality == nil {
			return cumulative
		}
		return hvCall(
			chplan.FnIf,
			hvBin(chplan.OpEq, temporality, &chplan.LitInt{V: schema.AggregationTemporalityDelta}),
			hvSub(hvCall(chplan.FnArraySum, sorted), first),
			cumulative,
		)
	})
}

// counterWindowFn reports whether windowFn reduces its window as a
// COUNTER — the range-vector functions whose fold applies
// Prometheus's counter-reset rule, through counterIncreaseFold. Every
// other windowFn (sum_over_time, avg_over_time, max_over_time,
// min_over_time, last_over_time and the #1692 bare-selector "" sentinel)
// reads its samples as plain values, so neither the
// temporality signal nor the counter-reset mask has anything to say
// about it.
func counterWindowFn(windowFn string) bool {
	return windowFn == rateWindowFn || windowFn == increaseWindowFn || windowFn == irateWindowFn
}

// needsTemporalityAgg reports whether windowFn's histogramWindowFold
// reads the per-series temporality signal. Gating the
// any(AggregationTemporality) agg on this keeps it out of the SELECT list
// — and out of the emitted SQL — for every histogram_quantile shape that
// doesn't need it, rather than adding a dead column to every
// classic-histogram query.
func needsTemporalityAgg(windowFn string) bool {
	return counterWindowFn(windowFn)
}

// classicBucketWindowAggs are the per-series stage's aggregates: every
// in-window row's layout, counts and timestamp — plus, for a rate /
// increase window over a schema that declares an AggregationTemporality
// column, the series' single temporality reading (see
// hqWindowTemporalityAlias and needsTemporalityAgg). The classic
// histogram table always carries the column when the schema names one
// (schema.Metrics.AggregationTemporalityColumn's doc: "Int32; sum,
// histogram, exp_histogram"), so unlike the ordinary counter path's
// chplan.RoleTemporality range-window input — which is additionally gated on
// the scan resolving to an unambiguous Sum/Histogram table — this needs
// no such gate: every caller of classicBucketWindowAggs scans the
// histogram table directly.
func classicBucketWindowAggs(s schema.Metrics, windowFn string) []chplan.AggFunc {
	aggs := []chplan.AggFunc{
		{
			Fn:    chplan.FnGroupArray,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.ExplicitBoundsColumn}},
			Alias: hqAggBoundsListAlias,
		},
		{
			Fn:    chplan.FnGroupArray,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.BucketCountsColumn}},
			Alias: hqAggCountsListAlias,
		},
		{
			Fn:    chplan.FnGroupArray,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
			Alias: hqWindowTsListAlias,
		},
	}
	if needsTemporalityAgg(windowFn) && s.AggregationTemporalityColumn != "" {
		aggs = append(aggs, chplan.AggFunc{
			Fn:    chplan.FnAny,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.AggregationTemporalityColumn}},
			Alias: hqWindowTemporalityAlias,
		})
	}
	return aggs
}

// classicBucketWindowTemporalityExpr returns the chplan.Expr
// counterIncreaseFold should branch on for a classic-histogram window
// whose aggs came from classicBucketWindowAggs(s, windowFn) — the
// hqWindowTemporalityAlias column when windowFn needed (and got) the agg,
// nil otherwise (nil makes counterIncreaseFold apply the CUMULATIVE
// branch unconditionally, byte-identical to every query emitted before
// #1628). windowFn MUST be the same value passed to the paired
// classicBucketWindowAggs call, or this can reference a column that was
// never aggregated.
func classicBucketWindowTemporalityExpr(s schema.Metrics, windowFn string) chplan.Expr {
	if !needsTemporalityAgg(windowFn) || s.AggregationTemporalityColumn == "" {
		return nil
	}
	return &chplan.ColumnRef{Name: hqWindowTemporalityAlias}
}

// windowSampleCountAgg counts the DISTINCT sample timestamps a series has
// in the window, which minSamplesFilter then filters on. Only the instant
// path needs it as a column: the range path's fan-out node owns the same
// rule natively through chplan.RangeBucketFanout.MinSamples, which emits
// it as a HAVING rather than a wrapping Filter.
func windowSampleCountAgg(s schema.Metrics) chplan.AggFunc {
	return chplan.AggFunc{
		Fn:    chplan.FnUniqExact,
		Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
		Alias: hqWindowSampleCountAlias,
	}
}

// classicBucketWindowStage builds the instant-mode per-series stage: one
// row per series carrying that series' window-reduced bucket layout, with
// series holding too few samples dropped.
//
// The grouping key is the full series identity, which is also a
// series-identity BINDING site — it reads the raw table columns, so it
// goes through the same canonicalisation every other histogram grouping
// uses (see latestSampleAgg). The Attributes column it aliases out is
// already canonical, which is why the aggregation stage above binds its
// keys from that column rather than re-deriving them from the table.
//
// rangeStart / rangeEnd are the window's own edges — the same ones the
// caller already used to build the Filter this stage's `input` reads
// through (timeBoundExpr / stalenessLowerBoundExpr) — threaded down so
// the `rate` / `increase` fold can apply Prometheus's boundary-
// extrapolation correction (see histogramWindowFold).
//
// bounds carries the stage's per-series memory ceiling
// (classic_bucket_window_bound.go): each series' collected entries are
// checked before that series is folded.
func classicBucketWindowStage(input chplan.Node, shape histogramAggShape, rangeStart, rangeEnd chplan.Expr, s schema.Metrics, bounds ResourceBounds) chplan.Node {
	group := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          input,
		GroupBy:        []chplan.Expr{histogramIdentityExpr(s)},
		GroupByAliases: []string{s.AttributesColumn},
		AggFuncs: append(classicBucketWindowAggs(s, shape.windowFn),
			windowSampleCountAgg(s), classicBucketWindowSeriesEntriesAgg(s)),
		DropEmptyOnNoGroup: true,
	}
	return classicBucketWindowReshape(
		minSamplesFilter(classicBucketWindowSeriesGuard(group, bounds.ClassicBucketWindowSeriesMaxEntries), shape.minSamples()),
		// countValues=nil: classicBucketWindowRunsExpr folds one `le`
		// rung's own cumulative values per call, so histogramWindowFold's
		// durationToZero clamp reads THAT rung's own (values, order) —
		// matching reference Prometheus's per-rung float-series
		// extrapolatedRate exactly (see histogramWindowFold's doc).
		// resets=nil for the same per-rung reason: reference treats each
		// `le` rung as its own counter, so each detects its own reset —
		// see counterIncreaseFold.
		histogramWindowFold(shape.windowFn, histogramWindowInputs{
			rangeStart:  rangeStart,
			rangeEnd:    rangeEnd,
			startBeyond: shape.startBeyond,
			endBeyond:   shape.endBeyond,
			temporality: classicBucketWindowTemporalityExpr(s, shape.windowFn),
			perSecond:   shape.ratePerSecond(),
		}),
		[]chplan.Projection{{
			Expr:  &chplan.ColumnRef{Name: s.AttributesColumn},
			Alias: s.AttributesColumn,
		}},
		s,
	)
}

// classicBucketWindowCountsExpr differences the per-series ladder back
// into the per-bucket counts every downstream consumer of a classic
// histogram row expects: `counts[i] = ladder[i] - ladder[i-1]`, with the
// first rung passing through unchanged. arrayDifference computes the same
// subtraction per adjacent pair without reading the ladder through a
// capture.
//
// The round trip through the cumulative domain is exact — the stage that
// consumes these counts re-accumulates them, and a sum of differences
// telescopes back to the ladder it came from. That also makes a rung
// that dips below its predecessor harmless here: it differences to a
// negative count, re-accumulates to the same dipped ladder, and is
// repaired once, at the end, by the kernel's
// ensureMonotonicAndIgnoreSmallDeltas repair (chplan.HistogramQuantile).
func classicBucketWindowCountsExpr() chplan.Expr {
	ladder := tupleAt(&chplan.ColumnRef{Name: hqWindowLadderAlias}, runsTupleValues)
	return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
			ladder, &chplan.LitInt{V: firstPosition}, &chplan.LitInt{V: 1},
		}},
		&chplan.FuncCall{Fn: chplan.FnArrayPopFront, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayDifference, Args: []chplan.Expr{ladder}},
		}},
	}}
}

// classicBucketWindowReshape wraps the per-series grouping in the two
// Projects that turn it back into the classic-histogram row contract
// (Attributes + ExplicitBounds + BucketCounts), so the aggregation stage
// above consumes it exactly as it consumes raw table rows.
func classicBucketWindowReshape(
	group chplan.Node,
	fold histogramWindowTimeFold,
	passthrough []chplan.Projection,
	s schema.Metrics,
) chplan.Node {
	return classicBucketWindowLadderReshape(group, classicBucketWindowRunsExpr(fold), passthrough, s)
}

// classicBucketWindowLadderReshape is classicBucketWindowReshape over a
// ladder already built: windowLadder renders the per-series
// tuple(bounds, cumulative ladder) the two Projects publish as the
// classic-histogram row.
func classicBucketWindowLadderReshape(
	group chplan.Node,
	windowLadder chplan.Expr,
	passthrough []chplan.Projection,
	s schema.Metrics,
) chplan.Node {
	ladder := make([]chplan.Projection, 0, len(passthrough)+1)
	ladder = append(ladder, passthrough...)
	ladder = append(ladder, chplan.Projection{Expr: windowLadder, Alias: hqWindowLadderAlias})

	counts := make([]chplan.Projection, 0, len(passthrough)+2)
	for _, p := range passthrough {
		counts = append(counts, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: p.Alias},
			Alias: p.Alias,
		})
	}
	counts = append(
		counts,
		chplan.Projection{Expr: classicBucketWindowCountsExpr(), Alias: s.BucketCountsColumn},
		chplan.Projection{
			Expr:  tupleAt(&chplan.ColumnRef{Name: hqWindowLadderAlias}, runsTupleBounds),
			Alias: s.ExplicitBoundsColumn,
		},
	)

	return &chplan.Project{
		Roles:       metricRoles(s),
		Input:       &chplan.Project{Roles: metricRoles(s), Input: group, Projections: ladder},
		Projections: counts,
	}
}

// minSamplesFilter applies the range-vector function's "no sample
// emitted" floor to the per-series stage. A series whose window holds
// fewer than `minSamples` distinct sample timestamps must contribute
// NOTHING — reference PromQL's rate / increase need two points to span a
// delta — so it is dropped before the aggregation stage ever sees it,
// which is the only place the rule can be applied per series.
//
// A floor of one needs no filter: a series with no samples in the window
// forms no group, so "at least one" holds by construction. This mirrors
// chsql's fanoutNoMinSampleFilter on the range-mode node.
func minSamplesFilter(input chplan.Node, minSamples int) chplan.Node {
	if minSamples <= noMinSampleFilter {
		return input
	}
	return &chplan.Filter{
		Input: input,
		Predicate: &chplan.Binary{
			Op:    chplan.OpGe,
			Left:  &chplan.ColumnRef{Name: hqWindowSampleCountAlias},
			Right: &chplan.LitInt{V: int64(minSamples)},
		},
	}
}

// noMinSampleFilter is the largest sample floor that needs no filter at
// all — see minSamplesFilter.
const noMinSampleFilter = 1
