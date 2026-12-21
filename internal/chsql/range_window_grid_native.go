package chsql

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// nativeGridArrayAlias / nativeGridTSAlias / nativeGridValAlias name the
// inner-subquery columns the native timeSeriesRateToGrid emit threads
// through the ARRAY JOIN explosion; nativeGridStateAlias and
// nativeShapedKeyAliasPrefix name the two extra columns the deferred
// label-shaping (chplan.RangeWindowGridNative.Recollapse) shape adds beneath
// them. Lifting them to named constants keeps the producer (inner SELECT)
// and consumer (ARRAY JOIN + outer SELECT) referring to the exact same
// identifier — a typo in one would otherwise surface only as a CH
// `Unknown identifier` at execution time.
const (
	// nativeGridArrayAlias is the per-series Array(Nullable(Float64)) of
	// per-grid-point rate values produced by timeSeriesRateToGrid.
	nativeGridArrayAlias = "grid"
	// nativeGridTSAlias is the parallel Array(DateTime) anchor axis
	// produced by timeSeriesRange over the same (start, end, step) — its
	// i-th element is the anchor of the i-th grid value, so the two
	// arrays explode in lockstep in the ARRAY JOIN.
	nativeGridTSAlias = "grid_ts"
	// nativeGridValAlias is the per-row exploded rate value (one element
	// of `grid`) after the ARRAY JOIN. NULL cells (< 2 samples in the
	// window) are filtered to absent rows by the WHERE below.
	nativeGridValAlias = "grid_val"
	// nativeGridStateAlias is the per-RAW-series partial aggregation state
	// (AggregateFunction(timeSeries*ToGrid, …)) the inner level of the
	// deferred-shaping shape emits and the middle level merges. It exists
	// only in that shape — the two-level shape's inner level emits the
	// finished nativeGridArrayAlias grid directly.
	nativeGridStateAlias = "grid_state"
	// nativeShapedKeyAliasPrefix + <i> names the middle level's i-th SHAPED
	// series key. The alias is emitter-owned and synthetic: the plan carries
	// only the FINAL output name (Projection.Alias), which the outer level
	// renames the key to. It deliberately is NOT that output name — aliasing
	// the shaped map back to `Attributes` on the level that carries the GROUP
	// BY would rebind the GROUP BY key to the shaped column, so ClickHouse
	// would compute the pre-hoist thing at the pre-hoist cost while still
	// answering correctly: a rewrite that is silently inert.
	nativeShapedKeyAliasPrefix = "shaped_key_"
)

// nativeShapedKeyAlias names the middle level's i-th deferred-shaping key.
func nativeShapedKeyAlias(i int) string {
	return nativeShapedKeyAliasPrefix + strconv.Itoa(i)
}

// nativeTSGridAgg names one member of the timeSeries*ToGrid family: the plain
// aggregate the two-level shape emits, plus the -State / -Merge combinator
// pair the deferred-shaping shape needs. Fn is always set; the pair is set
// only for functions proven exact under a merge of partial states.
type nativeTSGridAgg struct {
	Fn      string
	StateFn string
	MergeFn string
	// IfFn is the aggregate's -If form, for the one member
	// (nativeDerivGridFrag) that feeds a second grid only some rows.
	IfFn string
}

// nativeTSGridFn maps a PromQL range function to its ClickHouse-native
// timeSeries*ToGrid aggregate. The map is the single extension point for the
// rest of the family (timeSeriesDeltaToGrid, …) once each is differentially
// proven equivalent to its PromQL counterpart.
//
// Every entry renders through the IDENTICAL emitRangeWindowGridNative shape — the
// `(start, end, step_s, Range_s[, predict_offset_s])(ts, value)` parametric
// aggregate paired with a lockstep timeSeriesRange axis — because the whole
// family shares one paren/arg signature. The per-func difference is the
// aggregate NAME, the ClickHouse version floor at which it first shipped, and
// (predict_linear only) one extra trailing parametric arg:
//
//   - rate           -> timeSeriesRateToGrid          (shipped v25.6, >= 2 samples/window)
//   - increase       -> timeSeriesRateToGrid          (same aggregate as rate, multiplied back by
//     the window seconds — see this map's own "increase" entry doc)
//   - changes        -> timeSeriesChangesToGrid       (v25.9 — PR #86010, >= 1 sample/window)
//   - resets         -> timeSeriesResetsToGrid        (v25.9 — PR #86010, >= 1 sample/window)
//   - deriv          -> timeSeriesDerivToGrid         (v25.8 — PR #84328, >= 2 samples/window)
//   - predict_linear -> timeSeriesPredictLinearToGrid (v25.8 — PR #84328, >= 2 samples/window, +predict_offset)
//   - delta          -> timeSeriesDeltaToGrid         (shipped v25.6, >= 2 samples/window, NO
//     counter-reset correction — see this map's own "delta" entry doc)
//   - irate          -> timeSeriesInstantRateToGrid   (shipped v25.6, >= 2 samples/window, trailing-pair
//     counter-reset correction — see this map's own "irate" entry doc)
//   - idelta         -> timeSeriesInstantDeltaToGrid  (shipped v25.6, >= 2 samples/window, NO
//     counter-reset correction — see this map's own "idelta" entry doc)
//
// changes/resets are COUNT functions (Array(Nullable(Float64)) one count per
// grid point, NULL where no in-window sample); rate/deriv/predict_linear return
// one Nullable(Float64) value per grid point (NULL where the window has < 2
// samples, mirroring PromQL's drop-series). Either way the same
// `WHERE grid_val IS NOT NULL` filter and `toFloat64` cast apply verbatim. The
// whole family is gated to a 25.9 floor by the chopt registry: changes/resets
// because the aggregates only ship at 25.9, rate because its membership window
// was CLOSED until 25.9 (PR #86588 made it left-open / right-closed to match
// PromQL — see internal/chopt FeatureTSGridRange), and deriv/predict_linear
// (which shipped a quarter earlier at 25.8) pinned to the same 25.9 floor for
// one uniform capability verdict. The emitter is version-agnostic and only
// needs the name (plus predict_linear's offset scalar).
//
// # The duplicate-timestamp survivor, and why the emitter does not repair it
//
// Every member collapses a duplicate (series, timestamp) inside the ClickHouse
// builtin, and which sample survives a NaN-bearing duplicate depends on the
// server build. Before ClickHouse #115920 the collapse is a scan-order fold:
// the whole-window members keep a first-visited NaN, irate / idelta keep a
// last-visited one, and merging partial states follows the same rule with the
// merge order standing in for row order. #115920 — first shipped in
// 26.8.1.2041, in no 26.7 release and never backported — makes every member
// keep the greatest value with NaN losing to any other value, whatever the
// order. Both contracts keep the greater of two unequal finite duplicates,
// keep NaN when every duplicate is NaN, and treat a stale-marker payload
// exactly like an ordinary NaN.
//
// The fan-out's dedupWindowPairsByTsFrag keeps the greatest FINITE sample,
// NaN only when every duplicate is NaN, independent of order — cerberus
// issue #3648 re-pinned it to that rule specifically so it would agree with
// #115920's. The two paths therefore now differ only against a PRE-#115920
// server: the native fold there is order-dependent on a NaN-versus-finite
// duplicate while the fan-out is not, so they can disagree there by
// construction (there was no single native answer to align with before
// #115920), and they agree deterministically from 26.8.1.2041 on. Reference
// Prometheus never holds such a pair — its TSDB refuses a second sample at
// an existing timestamp unless the bits match — so neither answer is the
// reference's, and the routing stays as it is: the shape is rare, the
// native answer is always one of the collision's own samples, and the only
// sound gate was measured and rejected below. The per-build survivors are
// pinned by range_window_grid_native_nan_duplicate_realch_integration_test.go.
//
// The obvious emitter-side repair is available mechanically and unsound
// numerically, and it is recorded here so it is not re-proposed as new. Its
// shape: compute the grid over NaN-free rows with the `-If` combinator and
// substitute NaN wherever a companion per-grid-point detector says the window
// held a NaN sample. All three moving parts exist on a real 25.9 server —
// `-If` applies to the parametric family (timeSeriesResetsToGridIf answers
// over a predicate), a `-StateIf` form exists for the Recollapse tower, and
// timeSeriesResetsToGrid's NULL-on-empty-window behaviour already serves as a
// per-grid-point presence detector elsewhere (see range_bucket_grid_native.go's
// bucketGridSeenFn).
//
// It is ruled out because its premise is false, measured rather than argued:
// "a window holding a NaN sample answers NaN" does not hold. rate() over a
// window whose NaN sits strictly between the first and last sample returns an
// ordinary finite rate (0.829… for the probe seed), because the extrapolation
// reads the window's endpoints and its sample count, and a NaN interior to
// that never enters the arithmetic. The substitution would therefore NaN out
// windows that today answer correctly on both paths — trading a rare
// nondeterminism for a common wrong answer. changes/resets (integer counts,
// which no NaN propagates into) and irate/idelta (trailing-pair folds, blind
// to an interior NaN) break the premise a second and third way.
//
// # Verdict on the scan-order gate (cerberus issue #2924): rejected, measured
//
// A second repair — sound this time — exists: a window aggregate
// (`max(isNaN(Value)) OVER (PARTITION BY <series keys>, <ts>)`) ahead of the
// scan drops a finite row iff some row shares its (series, timestamp) and
// carries a NaN, leaving the timeSeries*ToGrid fold nothing ambiguous to
// collapse. It was not shipped, because its cost was measured and it is not
// close to free even in the BEST case.
//
// Measured against a real ClickHouse 25.10.7.6 (above the family's 25.9
// floor), one MergeTree table (ORDER BY (SeriesId, TimeUnix), matching the
// production schema's (MetricName, Attributes, …, TimeUnix) shape for a
// single-metric query with no relabeling), 2000 series x 2880 samples/series
// (5.76M rows, 30s scrape interval over 24h), one representative
// `rate(<counter>[5m])` query_range shape at a 60s step over the full day —
// exactly emitRangeWindowGridNative's own two-level SQL, before and after
// inserting the gate ahead of the inner GROUP BY. Each variant run 8x
// end-to-end (clickhouse-client wall clock) plus once with query_id tagging
// for a system.query_log cross-check:
//
//   - baseline (today's shape): 618-1090ms wall clock (median ~700ms);
//     query_log query_duration_ms=775, memory_usage=453MiB.
//   - gated, PARTITION BY key IDENTICAL to the table's physical ORDER BY (the
//     best case the deployment can offer — no re-sort should be needed):
//     1568-1764ms wall clock (median ~1660ms, EVERY rep slower than the
//     baseline's slowest); query_log query_duration_ms=1769,
//     memory_usage=447MiB.
//   - gated, PARTITION BY key that does NOT match the physical order
//     (`SeriesId % 37`, forcing a genuine resort): 1712-2337ms wall clock —
//     close to, not dramatically worse than, the matching-order case.
//
// EXPLAIN PIPELINE confirms why the two gated cases are close: even the
// order-matching case gets a Sorting step and a WindowTransform (ClickHouse
// does not skip window-function bookkeeping just because the input already
// satisfies the partition order); the mismatched case additionally gets an
// 8-way PartialSortingTransform / MergeSortingTransform pair, and that extra
// real sort is a SMALLER increment than the WindowTransform bookkeeping
// itself. A control run — the identical two-level nesting with a plain
// boolean filter swapped in for the window aggregate — reproduced the
// baseline's own timing (median ~840ms), ruling out "one more subquery
// level" as the cause and isolating the cost to the window function.
//
// Net: the gate adds ~2.3x wall-clock latency (roughly +128% to +137% across
// the two ways of comparing the cited numbers: median 1660/700 and query_log
// 1769/775) to the flagship native rate() path, on EVERY query down that
// path, even under the most favourable ORDER BY alignment a deployment could
// have. Memory is a weaker data point: a single-sample check per condition
// (453MiB baseline vs 447MiB gated) showed no meaningful difference either
// way — it was not repeated across multiple trials the way the latency
// measurement was, so treat it as a rough check, not a settled finding; the
// latency cost alone is decisive regardless — to correctly resolve an edge
// case (two samples at one series' exact timestamp with one of them NaN)
// real telemetry rarely produces. This is this repo's own established
// pattern for a change that looks like an obvious win before it is actually
// measured (see classic_bucket_merge_summap.go's own "Verdict" section for
// the same shape of finding) — the number kills it. No chopt feature is
// added for this gate, opt-in or otherwise: a mandatory ~2x tax on the
// flagship native path is not something worth carrying, gated or not, for a
// rarity this narrow.
//
// StateFn / MergeFn name the aggregate's partial-state combinator pair, which
// the deferred label-shaping shape (chplan.RangeWindowGridNative.Recollapse)
// needs: the inner level emits <fn>ToGridState per RAW series and the middle
// level <fn>ToGridMerge's the states of every raw series that shapes onto the
// same output series. An EMPTY MergeFn declares the function NOT
// re-collapse-eligible, and a node that carries Recollapse anyway is REJECTED
// (ErrUnsupported) rather than emitted without the re-collapse: dropping it
// would group on the RAW attribute map and answer with the wrong series
// identity — two half-series where the query asks for one pooled series — a
// silent wrong answer rather than a perf regression. Only rate is populated in
// this first cut because only rate is wired at the lowering seam; the rest of
// the family gains its pair when its lowering does.
var nativeTSGridFn = map[string]nativeTSGridAgg{
	"rate": {
		Fn:      "timeSeriesRateToGrid",
		StateFn: "timeSeriesRateToGridState",
		MergeFn: "timeSeriesRateToGridMerge",
	},
	// increase reuses rate's own aggregate: there is no dedicated
	// timeSeriesIncreaseToGrid upstream. emitRangeWindowGridNative multiplies
	// the per-grid-point rate back by the window seconds — Prometheus's
	// increase() IS extrapolatedRate() without the final /range divide (see
	// FeatureTSGridIncrease's own doc). StateFn/MergeFn are deliberately left
	// empty: no Native*Lowerer sets RangeWindowGridNative.Recollapse for
	// increase (nativeTSGridMatrixNode is always called with noRecollapse for
	// it — see NativeIncreaseLowerer), so requireRecollapseEmittable rejects
	// any Recollapse a future caller might mistakenly attach rather than
	// silently re-collapsing a function this cut never validated the merge
	// for.
	"increase":       {Fn: "timeSeriesRateToGrid"},
	"changes":        {Fn: "timeSeriesChangesToGrid"},
	"resets":         {Fn: "timeSeriesResetsToGrid"},
	"deriv":          {Fn: "timeSeriesDerivToGrid", IfFn: "timeSeriesDerivToGridIf"},
	"predict_linear": {Fn: "timeSeriesPredictLinearToGrid"},
	// delta rides its own dedicated aggregate — unlike increase, there IS a
	// dedicated timeSeriesDeltaToGrid upstream. A chDB differential sweep
	// (cerberus issue #2745) proved it applies the SAME extrapolation
	// arithmetic as rate/increase (left-open window membership, the >= 2
	// samples rule, the Prometheus extrapolatedRate boundary-clamp formula)
	// but — decisively — NO counter-reset correction: a two-sample window
	// whose value strictly decreases within the (already window-filtered)
	// pair returns the raw negative extrapolated difference, never a
	// reset-repaired positive one, matching PromQL's
	// extrapolatedRate(isCounter=false, isRate=false) exactly (see
	// chopt.FeatureTSGridDelta's own doc for the full sweep). StateFn/MergeFn
	// are deliberately left empty for the same reason increase's are: no
	// Native*Lowerer sets Recollapse for delta (NativeDeltaLowerer always
	// calls nativeTSGridMatrixNode with noRecollapse), so
	// requireRecollapseEmittable rejects any Recollapse a future caller might
	// mistakenly attach rather than silently re-collapsing a function this
	// cut never validated the merge for.
	"delta": {Fn: "timeSeriesDeltaToGrid"},
	// irate/idelta reduce every window to its TRAILING PAIR only — unlike
	// the rest of the family they never fold the whole window. A chDB
	// differential sweep (cerberus issue #2746) against a real
	// 26.5.1.1 substrate settled the two open questions from the issue:
	//
	//   - irate DOES counter-reset-correct the trailing pair, exactly like
	//     the fan-out's CounterOrDeltaPairDelta CUMULATIVE branch
	//     (internal/promql's LagAdjacencyIrateLowerer /
	//     emitRangeWindowIRate): a strictly-decreasing pair (100 -> 10, 60s
	//     apart) returned 10/60 = 0.1(6), the REPAIRED rate, never the raw
	//     -1.5 — matching PromQL's funcIrate exactly.
	//   - idelta applies NO correction: the identical decreasing pair
	//     returned the raw -90, matching PromQL's funcIdelta (which never
	//     counter-repairs, same as delta above).
	//
	// Both aggregates additionally proved: only the last two (deduplicated)
	// in-window samples matter regardless of how many earlier samples the
	// window also holds (a 3-sample probe with a large outlier first sample
	// reproduced the last-pair-only answer exactly, matching the fan-out's
	// own window_pairs[length]/[length-1] selection); a window with fewer
	// than 2 samples returns NULL; and the family's left-open/right-closed
	// window-membership fix (the shared 25.9 floor) applies identically — a
	// sample sitting exactly on the window's trailing edge is excluded.
	//
	// Both carry the family's duplicate-timestamp dedup layer. On a server
	// before ClickHouse #115920 they INVERT the whole-window members' scan
	// order: on a NaN-bearing duplicate they keep the LAST-visited sample,
	// because a trailing-pair fold lands the same always-false IEEE754
	// comparison on the other side. From 26.8.1.2041 on they keep the finite
	// sample like every other member. The type doc's duplicate-timestamp
	// section states the per-build contract and its routing consequence.
	//
	// The pairs-shaped fan-out has no dedup layer of its own for a
	// duplicate-timestamp trailing pair, but arraySort imposes a total order
	// in which NaN ranks greatest, so the trailing pair it selects is a
	// function of the sample multiset alone. What keeps irate/idelta on the
	// same AutoSelect posture as their siblings is that the exposure is the
	// family's rather than theirs — see chopt.FeatureTSGridIrate.
	//
	// StateFn/MergeFn are empty for the same reason delta's are: neither
	// Native*Lowerer sets Recollapse for irate/idelta.
	"irate":  {Fn: "timeSeriesInstantRateToGrid"},
	"idelta": {Fn: "timeSeriesInstantDeltaToGrid"},
}

// nativeGridTsAxisFrag renders the timestamp axis fed as the FIRST aggregate
// argument to the timeSeries*ToGrid family, selecting the unit the aggregate
// must see per function.
//
// The regression pair (deriv / predict_linear) reads the samples at
// millisecond resolution; everything else keeps the schema's native column.
//
// The one timestamp argument is both the least-squares x-axis and the key the
// aggregate decides window membership on. At millisecond resolution both are
// Prometheus's own: a sample at a sub-second offset belongs to the windows its
// timestamp falls in, and enters the fit at its own instant, so the window
// that straddles it answers what Prometheus answers. The grid bounds stay
// whole seconds (nativeGridTimeBoundFrag), which every window edge of an
// eligible window is (nativeTSGridMatrixNode admits whole-second start, step,
// range and offset only).
//
// predict_linear's forecast is the fitted value at the anchor plus the slope
// per second times the horizon on every supported server. deriv reads this
// axis through nativeDerivGridFrag, which also handles the servers that
// report its slope per timestamp unit.
func nativeGridTsAxisFrag(fn, tsColumn string) Frag {
	if fn == "deriv" || fn == "predict_linear" {
		return ToDateTime64Millis(Col(tsColumn))
	}
	return timestampDateTime64(Col(tsColumn))
}

// nativeGridArrayFrag renders the per-series grid aggregate of a native
// node: the registered aggregate over (nativeGridTsAxisFrag, value), and for
// deriv the per-second grid nativeDerivGridFrag assembles.
func nativeGridArrayFrag(fn, aggFn string, gridParams []Frag, tsColumn, valueColumn string) Frag {
	if fn == "deriv" {
		return nativeDerivGridFrag(gridParams, tsColumn, valueColumn)
	}
	return Parametric(aggFn, gridParams, nativeGridTsAxisFrag(fn, tsColumn), Col(valueColumn))
}

// millisPerSecond is the number of milliseconds in a second.
const millisPerSecond = 1000

// nativeDerivGridFrag renders deriv's grid as slopes per second.
//
// timeSeriesDerivToGrid reports its slope per timestamp unit before
// ClickHouse 26.8 and per second from 26.8 on (nativeDerivSlopeUnitFrag reads
// which). On a per-second server the millisecond axis (nativeGridTsAxisFrag)
// is the whole answer: each sample enters the windows and the fit at its own
// millisecond.
//
// On a per-millisecond server the fit on that axis runs over x values a
// thousand times Prometheus's, a different floating-point computation, and at
// large sample values the slope's cancellation carries the difference far
// past the parity oracle's bound. There the grid is decided window by window:
// a window that holds a sample inside a second answers the millisecond grid,
// which places that sample where Prometheus places it, and every other window
// answers a grid over the whole-second samples alone on the whole-second axis
// (toDateTime), on which the aggregate's fit is Prometheus's own computation.
// A window holds a sub-second sample exactly when a resample grid fed only
// the sub-second samples has a value there (timeSeriesResampleToGridWithStaleness
// with the window as its staleness, the same left-open window; a sub-second
// sample can never sit on a whole-second window edge):
//
//	if(<per millisecond>,
//	   arrayMap((window_sub_second, whole_slope, milli_slope) ->
//	              if(isNull(window_sub_second), whole_slope, milli_slope * <unit factor>),
//	            timeSeriesResampleToGridWithStalenessIf(<grid>)(toDateTime64(ts, 3), value, <per millisecond> AND <sub-second>),
//	            timeSeriesDerivToGridIf(<grid>)(toDateTime(ts), value, <per millisecond> AND NOT <sub-second>),
//	            timeSeriesDerivToGrid(<grid>)(toDateTime64(ts, 3), value)),
//	   timeSeriesDerivToGrid(<grid>)(toDateTime64(ts, 3), value))
//
// Each -If grid takes only the rows it answers from, and none on a
// per-second server.
func nativeDerivGridFrag(gridParams []Frag, tsColumn, valueColumn string) Frag {
	const (
		windowSubSecond = "window_sub_second"
		wholeSlope      = "whole_slope"
		milliSlope      = "milli_slope"
	)
	perMillisecond := func() Frag { return Gt(nativeDerivSlopeUnitFrag(), InlineLit(float64(1))) }
	subSecond := func() Frag {
		return Neq(Mod(ToUnixMillis(Col(tsColumn)), InlineLit(int64(millisPerSecond))), InlineLit(int64(0)))
	}
	milliAxis := func() Frag { return nativeGridTsAxisFrag("deriv", tsColumn) }
	milli := func() Frag {
		return Parametric(nativeTSGridFn["deriv"].Fn, gridParams, milliAxis(), Col(valueColumn))
	}
	subSecondWindows := Parametric(nativeResampleFn+string(chplan.CombIf), gridParams,
		milliAxis(), Col(valueColumn), allOf(perMillisecond(), subSecond()))
	whole := Parametric(nativeTSGridFn["deriv"].IfFn, gridParams,
		Call("toDateTime", Col(tsColumn)), Col(valueColumn), allOf(perMillisecond(), Not(subSecond())))
	pick := Call("if", IsNull(BareIdent(windowSubSecond)), BareIdent(wholeSlope),
		Mul(BareIdent(milliSlope), nativeDerivSlopeUnitFrag()))
	perWindow := Call("arrayMap",
		func(b *Builder) { b.Lambda([]string{windowSubSecond, wholeSlope, milliSlope}, pick) },
		subSecondWindows, whole, milli())
	return Call("if", perMillisecond(), perWindow, milli())
}

// nativeDerivProbeWindowSeconds is the window of the unit probe's one grid
// point: wide enough to hold both of its samples, one second apart.
const nativeDerivProbeWindowSeconds = 2

// nativeDerivSlopeUnits are the factors nativeDerivSlopeUnitFrag accepts:
// a slope reported per second, and one reported per millisecond.
var nativeDerivSlopeUnits = []int64{1, millisPerSecond}

// nativeDerivSlopeUnitError is the error a statement fails with when the
// server's timeSeriesDerivToGrid reports a slope in neither known unit.
const nativeDerivSlopeUnitError = "cerberus: timeSeriesDerivToGrid reports its slope in an unknown unit; " +
	"the native deriv lowering cannot scale it to per second"

// nativeDerivSlopeUnitFrag renders the factor that turns timeSeriesDerivToGrid's
// slope on the millisecond axis into a slope per second, as the server that
// runs the statement computes it: a scalar subquery fitting the line through
// (0 s, 0) and (1 s, 1), whose slope is one per second. The aggregate answers 1
// where it reports per second and 0.001 where it reports per millisecond, so the
// rounded reciprocal is exactly 1 or exactly 1000. Any other answer — a server
// that reports in a third unit, or answers 0 or NaN — fails the statement
// through throwIf rather than scaling every slope by a wrong factor. Asking the
// executing server rather than the version a fleet probe resolved keeps the
// factor right on every node of a fleet that mixes the two conventions.
//
//	(SELECT f + throwIf(f NOT IN (1, 1000), '<error>')
//	 FROM (SELECT round(1 / arrayElement(timeSeriesDerivToGrid(toDateTime(1, 'UTC'),
//	         toDateTime(1, 'UTC'), 1, 2)(tupleElement(p, 1), tupleElement(p, 2)), 1)) AS f
//	       FROM (SELECT arrayJoin([(toDateTime64(0, 3), 0), (toDateTime64(1, 3), 1)]) AS p)))
func nativeDerivSlopeUnitFrag() Frag {
	const (
		probeAt   = int64(1)
		probeStep = int64(1)
	)
	point := func(sec int64) Frag {
		return Tuple(ToDateTime64Millis(InlineLit(sec)), Call("toFloat64", InlineLit(sec)))
	}
	sample := NewQuery().Select(As(Call("arrayJoin", Call("array", point(probeAt-probeStep), point(probeAt))), "p"))
	bound := nativeGridTimeBoundFrag(time.Unix(probeAt, 0), 0)
	slope := Call("arrayElement",
		Parametric(nativeTSGridFn["deriv"].Fn,
			[]Frag{bound, bound, InlineLit(probeStep), InlineLit(int64(nativeDerivProbeWindowSeconds))},
			Call("tupleElement", BareIdent("p"), InlineLit(int64(1))),
			Call("tupleElement", BareIdent("p"), InlineLit(int64(2)))),
		InlineLit(int64(1)))
	factor := NewQuery().From(sample.Frag()).Select(As(Call("round", Div(InlineLit(float64(1)), slope)), nativeDerivSlopeUnitAlias))
	return checkedNativeDerivSlopeUnitFrag(factor.Frag())
}

// nativeDerivSlopeUnitAlias names the probe's one column, the rounded factor.
const nativeDerivSlopeUnitAlias = "f"

// checkedNativeDerivSlopeUnitFrag renders a scalar subquery answering the
// factor that source's nativeDerivSlopeUnitAlias column holds when it is one of
// nativeDerivSlopeUnits, and failing the statement with
// nativeDerivSlopeUnitError otherwise (NaN and the infinities included: none is
// IN the list). The grid reads the factor at three places; as a scalar
// subquery it is bound once on the outermost statement and read by name
// ([sharedSubplans.scalarRef]).
func checkedNativeDerivSlopeUnitFrag(source Frag) Frag {
	units := make([]Frag, len(nativeDerivSlopeUnits))
	for i, u := range nativeDerivSlopeUnits {
		units[i] = InlineLit(float64(u))
	}
	factor := BareIdent(nativeDerivSlopeUnitAlias)
	checked := Add(factor, Call("throwIf", NotIn(factor, units...), InlineLit(nativeDerivSlopeUnitError)))
	return ScalarSubquery(NewQuery().From(source).Select(checked))
}

// emitRangeWindowGridNative renders a chplan.RangeWindowGridNative — the
// experimental ClickHouse-native lowering of an eligible matrix range
// function (`rate` / `increase` / `changes` / `resets`) over a query_range
// expression. The aggregate NAME is selected per r.Func via nativeTSGridFn;
// the SQL SHAPE is identical across the family. It produces EXACTLY the
// per-(series, anchor) row shape the matching fan-out matrix path produces
// (emitWindowedArrayExtrapolatedMatrix for rate / increase;
// emitRangeWindowChanges / emitRangeWindowResets for changes / resets), so
// the wrapping outer Aggregate is byte-for-byte unaffected by the
// substitution. Shown for rate; changes / resets swap only the aggregate
// name (and emit a per-window COUNT rather than an extrapolated rate);
// increase swaps only the outer Value expression, multiplying the grid cell
// back by the window seconds (see nativeGridValueExpr):
//
//	SELECT <group cols>, anchor_ts, anchor_ts AS <TimestampColumn>,
//	       toFloat64(assumeNotNull(grid_val)) AS <ValueColumn>
//	FROM (
//	  SELECT <group cols>,
//	         timeSeriesRateToGrid(<start>, <end>, <step_s>, <window_s>)(<ts>, <val>) AS grid,
//	         timeSeriesRange(<start>, <end>, <step_s>) AS grid_ts
//	  FROM (<inner Scan/Filter>)
//	  GROUP BY <group cols>
//	)
//	ARRAY JOIN grid AS grid_val, grid_ts AS anchor_ts
//	WHERE grid_val IS NOT NULL
//
// Load-bearing details, each matching a fan-out invariant:
//
//   - The `ARRAY JOIN grid AS grid_val, grid_ts AS anchor_ts` explodes
//     the two parallel arrays IN LOCKSTEP, so each rate value lands on
//     the same row as its timeSeriesRange anchor — guaranteeing the
//     anchor_ts column is the same grid the fan-out walks.
//   - `WHERE grid_val IS NOT NULL` converts the native NULL cells into
//     ABSENT rows, exactly what the fan-out's `WHERE length(window_vals)`
//     guard does. The per-func NULL threshold matches the fan-out: rate's
//     timeSeriesRateToGrid NULLs a window with < 2 samples (mirroring the
//     fan-out's `>= 2`); changes/resets' timeSeriesChangesToGrid /
//     timeSeriesResetsToGrid require only >= 1 sample (mirroring the
//     fan-out's `>= 1`), so a single-sample window emits a 0 count rather
//     than NULL. Without this filter, NULLs would flow into the outer
//     aggregate and diverge from Prom's drop-series semantics.
//   - `toFloat64(assumeNotNull(grid_val))` strips the Nullable so the Value
//     column is a non-nullable Float64 — load-bearing for prod clickhouse-go
//     strictness (chDB tolerates Nullable; prod 502s, including when a wrapper
//     like count_values lifts Value into a Map(String, Nullable(String)) label).
//     `toFloat64` ALONE does NOT strip Nullable — toFloat64(Nullable(Float64))
//     is still Nullable(Float64) — so assumeNotNull is required; the IS NOT NULL
//     filter has already removed every NULL, so it never drops a real value.
//   - anchor_ts is surfaced BOTH bare (RangeWindowAnchorAlias) and under
//     the schema TimestampColumn name, mirroring
//     emitWindowedArrayExtrapolatedMatrix so the wrapping Aggregate's
//     per-step GROUP BY (ColumnRef{TimestampColumn}) resolves.
//
// A node carrying r.Recollapse renders the SAME outer level over a THREE-level
// body — the deferred label shaping. The OTel → Prometheus shaping tower moves
// ABOVE the aggregate, so it evaluates once per raw SERIES instead of once per
// raw ROW (the dominant cost of the pre-hoist shape):
//
//	SELECT <pass-through keys>, shaped_key_0 AS <Recollapse[0].Alias>, anchor_ts, …
//	FROM (
//	  SELECT <pass-through keys>,
//	         <shaping tower> AS shaped_key_0,
//	         timeSeriesRateToGridMerge(<start>, <end>, <step_s>, <window_s>)(grid_state) AS grid,
//	         timeSeriesRange(<start>, <end>, <step_s>) AS grid_ts
//	  FROM (
//	    SELECT <group cols>,
//	           timeSeriesRateToGridState(<start>, <end>, <step_s>, <window_s>)(<ts>, <val>) AS grid_state
//	    FROM (<inner Scan/Filter>)
//	    GROUP BY <group cols>
//	  )
//	  GROUP BY <pass-through keys>, shaped_key_0
//	)
//	ARRAY JOIN … WHERE … (verbatim the two-level tail)
//
// Three details there are load-bearing, and each one is a SILENT wrong answer
// rather than an error when it is dropped:
//
//   - The shaped key carries the synthetic shaped_key_<i> alias on the level
//     that groups by it and is renamed to its output name only at the outer
//     level. Aliasing it back to `Attributes` on the middle level rebinds that
//     level's GROUP BY to the shaped column, so ClickHouse computes the
//     pre-hoist thing at the pre-hoist cost and still answers correctly.
//   - The re-collapse merges partial aggregation STATES, never finished grids.
//     The shaping is non-injective (distinct raw series shape onto one output
//     series) and the collapsing raw series are time-disjoint, so a grid point
//     whose window straddles the splice depends on the POOLED sample set;
//     element-wise arithmetic over two finished grids answers a different
//     number there. Merging states IS pooling samples, which is why
//     eligibility is per aggregate function (nativeTSGridAgg.MergeFn) rather
//     than per plan shape.
//   - GroupBy keys that no shaping expression reads (MetricName and friends)
//     are projected VERBATIM at every level. Projecting only the shaped keys
//     drops MetricName from the output series identity, pooling two different
//     metrics into one series.
//
// The experimental setting `allow_experimental_time_series_aggregate_functions=1`
// is NOT emitted here (it is not SQL the plan carries) — the engine
// detects the RangeWindowGridNative node in the plan and stamps the setting
// onto the per-query ClickHouse context (see internal/engine +
// internal/chclient).
func (e *emitter) emitRangeWindowGridNative(r *chplan.RangeWindowGridNative) error {
	if r.SeriesKey != nil {
		frame, err := e.gridNativeFrame(r)
		if err != nil {
			return err
		}
		return e.emitKeyedFrame(frame, r.SeriesKey, unkeyedColumns(r.RowType()))
	}
	arrayLevel, outerKeyFrags, _, _, err := e.nativeGridArrayLevel(r)
	if err != nil {
		return err
	}

	// Outer SELECT — explode the parallel arrays in lockstep, drop NULL
	// cells, cast to a non-nullable Float64, and surface anchor_ts under
	// both the bare alias and the schema timestamp column name.
	outer := NewQuery().From(arrayLevel.Frag())
	outer.Select(outerKeyFrags...)
	outer.Select(As(nativeAnchorTimestampFrag(), RangeWindowAnchorAlias))
	if r.TimestampColumn != RangeWindowAnchorAlias {
		outer.Select(As(nativeAnchorTimestampFrag(), r.TimestampColumn))
	}
	outer.Select(As(nativeGridValueExpr(r), r.ValueColumn))
	outer.ArrayJoin(
		As(Col(nativeGridArrayAlias), nativeGridValAlias),
		As(Col(nativeGridTSAlias), RangeWindowAnchorAlias),
	)
	outer.Where(IsNotNull(Col(nativeGridValAlias)))

	return e.emitSelect(outer)
}

// nativeGridArrayLevel renders every level of a RangeWindowGridNative BELOW
// its own final explode: the validation guards, the (two-level or
// three-level, per Recollapse) per-series grid assembly, and the
// (outerKeyFrags, grid, grid_ts) triple the explode level consumes. It is
// the shared core [emitRangeWindowGridNative] and
// [emitRangeWindowGridNativeVectorAgg] both build on — the ONLY difference
// between the two emitters is what sits directly above this level: an
// immediate ARRAY JOIN explode for the former, one extra GROUP BY /
// `-ForEach` combine level (folding an eligible outer PromQL vector
// aggregation in BEFORE any explode happens) for the latter.
//
// The returned agg is nativeTSGridFn[r.Func] (already validated), handed
// back so a caller does not have to re-look it up; the returned gridTS is
// the SAME pure timeSeriesRange(...) expression arrayLevel's own grid_ts
// column carries, so a caller that needs the anchor axis one level up can
// recompute it directly (a closed-form function of r's fixed Start/End/Step,
// not of any row) instead of reading it back out of a combined row.
func (e *emitter) nativeGridArrayLevel(r *chplan.RangeWindowGridNative) (arrayLevel *QueryBuilder, outerKeyFrags []Frag, agg nativeTSGridAgg, gridTS Frag, err error) {
	if r.TimestampColumn == "" {
		return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative.TimestampColumn unset", ErrUnsupported)
	}
	if r.ValueColumn == "" {
		return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative.ValueColumn unset", ErrUnsupported)
	}
	inputColumns, err := resolveNativeMatrixInputColumns(r)
	if err != nil {
		return nil, nil, nativeTSGridAgg{}, nil, err
	}
	if r.Step <= 0 {
		return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative requires Step > 0 (range mode)", ErrUnsupported)
	}
	var ok bool
	agg, ok = nativeTSGridFn[r.Func]
	if !ok {
		return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative func %q (supported: rate, increase, changes, resets, deriv, predict_linear, delta, irate, idelta)", ErrUnsupported, r.Func)
	}
	// predict_linear threads its future-offset horizon t (whole seconds) as the
	// 5th parametric arg of timeSeriesPredictLinearToGrid. The PromQL lowering
	// only wires the native path for a single whole-second literal t (computed /
	// fractional horizons stay on the fan-out), so a predict_linear node must
	// carry exactly one Scalar; any other func must carry none.
	if r.Func == "predict_linear" {
		if len(r.Scalars) != 1 {
			return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative predict_linear requires exactly 1 scalar (t), got %d", ErrUnsupported, len(r.Scalars))
		}
	} else if len(r.Scalars) != 0 {
		return nil, nil, nativeTSGridAgg{}, nil, fmt.Errorf("%w: RangeWindowGridNative func %q takes no scalar, got %d", ErrUnsupported, r.Func, len(r.Scalars))
	}

	// Every deferred-shaping guard runs BEFORE anything is rendered: a node
	// the emitter cannot re-collapse must fail loudly, never fall back to the
	// two-level shape, which would group on the RAW attribute map and answer
	// with a split, unshaped series identity.
	var (
		passIdx         []int
		shapedInputIdx  []int
		groupFrags      []Frag
		recollapseFrags []Frag
	)
	if len(r.Recollapse) == 0 {
		if groupFrags, err = e.collectGroupByFrags(r.GroupBy); err != nil {
			return nil, nil, nativeTSGridAgg{}, nil, err
		}
	} else {
		var groupCols []string
		if groupCols, err = requireRecollapseEmittable(r, agg); err != nil {
			return nil, nil, nativeTSGridAgg{}, nil, err
		}
		passIdx, shapedInputIdx = r.PartitionRecollapseGroupBy(groupCols)
		if groupFrags, recollapseFrags, err = e.collectRecollapseFrags(r, passIdx, shapedInputIdx); err != nil {
			return nil, nil, nativeTSGridAgg{}, nil, err
		}
	}

	// The grid bounds fold the Offset modifier the same way the fan-out
	// does: both Start and End shift left by Offset so the window becomes
	// [End - Offset - Range, End - Offset]. nativeGridTimeBoundFrag renders
	// the whole-second DateTime literal this timeSeries*ToGrid aggregate's
	// start_timestamp/end_timestamp parameters are documented as accepting
	// (see its doc comment) — NOT the DateTime64(9) offsetShiftedTimeFrag
	// produces, which this family's argument coercion cannot always digest.
	offsetNS := r.Offset.Nanoseconds()
	startFrag := nativeGridTimeBoundFrag(r.Start, offsetNS)
	endFrag := nativeGridTimeBoundFrag(r.End, offsetNS)
	stepSeconds := int64(r.Step.Seconds())
	windowSeconds := int64(r.Range.Seconds())

	// timeSeriesRateToGrid(start, end, step_s, window_s)(ts, value) — the
	// compiled C++ aggregate that returns the per-grid-point value as
	// Array(Nullable(Float64)). Note the TWO paren groups (params then args),
	// rendered by Parametric. predict_linear appends its whole-second horizon t
	// as a 5th param: timeSeriesPredictLinearToGrid(start, end, step_s,
	// window_s, predict_offset_s)(ts, value).
	gridParams := []Frag{startFrag, endFrag, InlineLit(stepSeconds), InlineLit(windowSeconds)}
	if r.Func == "predict_linear" {
		gridParams = append(gridParams, InlineLit(int64(r.Scalars[0])))
	}
	// timeSeriesRange(start, end, step_s) — the parallel anchor-timestamp
	// axis. Its i-th element is the anchor of gridAgg's i-th value, so the
	// ARRAY JOIN below pairs them 1:1. It MUST render the UNSHIFTED query grid
	// [Start, End]: the anchor axis becomes the emitted Timestamp column, and
	// Offset must NOT move the reported timestamps — it shifts only the
	// aggregate's membership window (gridAgg's start/end), mirroring the
	// fan-out, which reports the query-grid anchor while selecting from the
	// (anchor-Offset-Range, anchor-Offset] span. nativeGridTimeBoundFrag(_, 0)
	// renders the same whole-second literal shape as startFrag/endFrag above
	// (offset 0), keeping this axis and gridAgg's in lockstep.
	gridStartFrag := nativeGridTimeBoundFrag(r.Start, 0)
	gridEndFrag := nativeGridTimeBoundFrag(r.End, 0)
	gridTS = Call("timeSeriesRange", gridStartFrag, gridEndFrag, InlineLit(stepSeconds))

	innerSub, err := e.subqueryFrag(r.Input)
	if err != nil {
		return nil, nil, nativeTSGridAgg{}, nil, err
	}

	if len(r.Recollapse) == 0 {
		// Inner SELECT — one row per series carrying the (grid, grid_ts) pair.
		inner := NewQuery().From(innerSub)
		inner.Select(groupFrags...)
		inner.Select(As(nativeGridArrayFrag(r.Func, agg.Fn, gridParams, inputColumns.timestamp, inputColumns.value), nativeGridArrayAlias))
		inner.Select(As(gridTS, nativeGridTSAlias))
		// Prune the inner scan to the offset-shifted half-open grid span
		// `(Start - Offset - Range, End - Offset]` BEFORE the per-series GROUP
		// BY so ClickHouse skips granules outside the eval window — the
		// timeSeries*ToGrid aggregate otherwise consumes every retained sample
		// of every matching series. Gated on Start/End (always pinned on this
		// node, but kept for a single uniform contract with the fan-out shapes).
		maybePushRangeScanTimeBound(inner, inputColumns.timestamp, r.Start, r.End, offsetNS, r.Range.Nanoseconds())
		// GroupBy is a no-op on an empty slice, so no length guard is needed.
		inner.GroupBy(groupFrags...)

		return inner, groupFrags, agg, gridTS, nil
	}

	// Inner (state) SELECT — one PARTIAL AGGREGATION STATE per RAW series,
	// grouped on the raw keys. Identical to the two-level inner level but
	// for the -State combinator and the state alias; the scan bound is the
	// same one, on the same level, so the hoist changes no granule pruning.
	state := NewQuery().From(innerSub)
	state.Select(groupFrags...)
	state.Select(As(Parametric(agg.StateFn, gridParams, nativeGridTsAxisFrag(r.Func, inputColumns.timestamp), Col(inputColumns.value)), nativeGridStateAlias))
	maybePushRangeScanTimeBound(state, inputColumns.timestamp, r.Start, r.End, offsetNS, r.Range.Nanoseconds())
	state.GroupBy(groupFrags...)

	// Middle (merge) SELECT — evaluate the shaping tower once per raw
	// series and merge the states of every raw series that shapes onto the
	// same output key. The pass-through identity keys are projected and
	// grouped VERBATIM; only the shaped keys change identity here.
	merge := NewQuery().From(state.Frag())
	mergeKeys := make([]Frag, 0, len(passIdx)+len(r.Recollapse))
	for _, i := range passIdx {
		merge.Select(groupFrags[i])
		mergeKeys = append(mergeKeys, groupFrags[i])
	}
	for i := range r.Recollapse {
		merge.SelectAs(recollapseFrags[i], nativeShapedKeyAlias(i))
		mergeKeys = append(mergeKeys, Col(nativeShapedKeyAlias(i)))
	}
	// The -Merge form takes ONE argument, the state column — the (ts,
	// value) pair was already consumed by the -State level. Its parametric
	// tuple is the SAME (start, end, step, window) the state carries: the
	// two must describe the same grid or the merged states land on
	// mismatched anchors.
	merge.Select(As(Parametric(agg.MergeFn, gridParams, Col(nativeGridStateAlias)), nativeGridArrayAlias))
	merge.Select(As(gridTS, nativeGridTSAlias))
	merge.GroupBy(mergeKeys...)

	outerKeyFrags = make([]Frag, 0, len(passIdx)+len(r.Recollapse))
	for _, i := range passIdx {
		outerKeyFrags = append(outerKeyFrags, groupFrags[i])
	}
	for i := range r.Recollapse {
		outerKeyFrags = append(outerKeyFrags, As(Col(nativeShapedKeyAlias(i)), r.Recollapse[i].Alias))
	}
	return merge, outerKeyFrags, agg, gridTS, nil
}

// nativeGridValueExpr renders the outer level's Value column: the exploded
// grid cell stripped of Nullable, and — for r.Func == "increase" only —
// multiplied back by the window's Range in seconds.
//
// timeSeriesRateToGrid answers PromQL's `rate` — the extrapolated increase
// DIVIDED by the range. increase() is that same extrapolated increase
// UNDIVIDED (Prometheus's `increase()` IS `extrapolatedRate()` with the final
// `/range` divide left out — see FeatureTSGridIncrease's own doc), so
// re-multiplying by the range restores the quantity the fan-out's
// emitWindowedArrayExtrapolatedMatrix publishes for increase(). The multiply
// happens AFTER assumeNotNull strips the Nullable wrapper, matching the
// bucket-ladder's identical "multiply after ifNull" ordering
// (bucketGridRungValAlias in range_bucket_grid_native.go) — NULL cells are
// already filtered to absent rows by the caller's own `WHERE grid_val IS NOT
// NULL`, so nativeGridValueExpr never multiplies a NULL.
func nativeGridValueExpr(r *chplan.RangeWindowGridNative) Frag {
	return nativeGridValueExprFor(r.Func, r.Range.Seconds())
}

// nativeGridValueExprFor is nativeGridValueExpr's func/range-only core,
// factored out so [emitRangeWindowGridNativeInstant] (the instant-mode
// sibling emitter) can render the IDENTICAL exploded-cell expression without
// depending on the matrix-only chplan.RangeWindowGridNative type. increase()
// is the only func that reaches the multiply branch on either emitter today,
// but the instant emitter never builds an "increase" node (see
// chplan.RangeWindowGridNativeInstant's own doc for the scope exclusion) —
// the shared core is nonetheless func-agnostic so a future instant "increase"
// arm would not have to duplicate this rule.
func nativeGridValueExprFor(fn string, rangeSeconds float64) Frag {
	return nativeGridCellValue(fn, rangeSeconds, Col(nativeGridValAlias))
}

// nativeGridCellValue is [nativeGridValueExprFor] over an arbitrary grid
// cell rather than the exploded grid_val column: a series frame
// (series_frame.go) explodes the grid under its own element alias.
func nativeGridCellValue(fn string, rangeSeconds float64, cell Frag) Frag {
	v := Call("toFloat64", Call("assumeNotNull", cell))
	if fn == "increase" {
		return Mul(v, InlineLit(rangeSeconds))
	}
	return v
}

// requireRecollapseEmittable rejects every deferred-shaping node the emitter
// cannot render into a sound three-level shape, and returns the validated
// GroupBy key names the partition is taken over. Each rejection is a wrong
// ANSWER the shape would otherwise produce silently, so all of them are hard
// errors rather than a fallback to the two-level shape:
//
//   - no -State / -Merge pair registered for the function: the re-collapse
//     would have to be dropped, leaving the query grouped on the raw attribute
//     map — two half-series where the caller asked for one pooled series;
//   - an empty alias: the shaped key would reach the outer level unnamed, so
//     the output carries the emitter's synthetic shaped_key_<i> name;
//   - a duplicate alias: two shaped keys would collapse onto one output
//     column, silently discarding one of them;
//   - a computed GroupBy key: the levels above the state one reference every
//     key BY NAME, and a computed key has no name to reference.
func requireRecollapseEmittable(r *chplan.RangeWindowGridNative, agg nativeTSGridAgg) ([]string, error) {
	if agg.StateFn == "" || agg.MergeFn == "" {
		return nil, fmt.Errorf("%w: RangeWindowGridNative func %q has no -State/-Merge pair, so Recollapse cannot be deferred past the aggregate",
			ErrUnsupported, r.Func)
	}
	seen := make(map[string]struct{}, len(r.Recollapse))
	for i, p := range r.Recollapse {
		if p.Alias == "" {
			return nil, fmt.Errorf("%w: RangeWindowGridNative.Recollapse[%d] has an empty Alias", ErrUnsupported, i)
		}
		if _, dup := seen[p.Alias]; dup {
			return nil, fmt.Errorf("%w: RangeWindowGridNative.Recollapse alias %q is not unique", ErrUnsupported, p.Alias)
		}
		seen[p.Alias] = struct{}{}
	}
	groupCols, computed := r.GroupByColumns()
	if computed != nil {
		return nil, fmt.Errorf("%w: RangeWindowGridNative.Recollapse requires plain column GroupBy keys, got %T", ErrUnsupported, computed)
	}
	if err := requireRecollapseColumnsGrouped(r, groupCols); err != nil {
		return nil, err
	}
	return groupCols, nil
}

// requireRecollapseColumnsGrouped enforces the containment invariant of the
// three-level shape: every column a deferred shaping expression reads is
// projected by the inner (state) level, which projects exactly the GroupBy
// keys. A shaping expression reading a column the inner GROUP BY does not
// carry renders SQL ClickHouse rejects with UNKNOWN_IDENTIFIER (a 502 in
// production). It is also what makes ProjectionPushdown's column enumeration
// sufficient — nativeRangeWindowColumns can reach every read through GroupBy
// alone.
//
// The read set comes from chplan.RangeWindowGridNative.RecollapseReadColumns, the
// same walk chplan.RangeWindowGridNative.PartitionRecollapseGroupBy answers from, so
// this guard and the partition cannot disagree about which GroupBy key is a
// shaping input. Its first-read ordering is what keeps the message deterministic
// when several reads are ungrouped.
func requireRecollapseColumnsGrouped(r *chplan.RangeWindowGridNative, groupCols []string) error {
	for _, name := range r.RecollapseReadColumns() {
		if !slices.Contains(groupCols, name) {
			return fmt.Errorf("%w: RangeWindowGridNative.Recollapse reads column %q which is not a GroupBy key", ErrUnsupported, name)
		}
	}
	return nil
}

// collectRecollapseFrags renders the three-level shape's GroupBy keys and
// deferred shaping expressions in the order the emitted SQL first references
// each of them: the pass-through keys are written first by the OUTER SELECT
// list, the shaping expressions next by the MIDDLE (merge) SELECT list, and
// the remaining raw keys last by the INNER (state) SELECT list.
//
// The order matters because collectGroupByFrags appends the args it captures
// to e.args AT CALL TIME (see its doc), so a call sequence that does not match
// the rendered-SQL sequence binds those args at the wrong `?` positions. Every
// expression the lowering puts in either slot is arg-free today (bare
// ColumnRefs, InlineStrings), which makes the ordering unobservable — it is
// honoured anyway so a future parameterised shaping expression is a correct
// query rather than a production 502.
//
// The returned groupFrags stay positionally aligned with r.GroupBy (the merge
// and outer levels index it by GroupBy position); only the order in which they
// were rendered differs.
func (e *emitter) collectRecollapseFrags(r *chplan.RangeWindowGridNative, passIdx, shapingInputIdx []int) (groupFrags, recollapseFrags []Frag, err error) {
	groupFrags = make([]Frag, len(r.GroupBy))
	collectInto := func(idx []int) error {
		exprs := make([]chplan.Expr, 0, len(idx))
		for _, i := range idx {
			exprs = append(exprs, r.GroupBy[i])
		}
		frags, err := e.collectGroupByFrags(exprs)
		if err != nil {
			return err
		}
		for n, i := range idx {
			groupFrags[i] = frags[n]
		}
		return nil
	}
	if err = collectInto(passIdx); err != nil {
		return nil, nil, err
	}
	shaped := make([]chplan.Expr, len(r.Recollapse))
	for i := range r.Recollapse {
		shaped[i] = r.Recollapse[i].Expr
	}
	if recollapseFrags, err = e.collectGroupByFrags(shaped); err != nil {
		return nil, nil, err
	}
	if err = collectInto(shapingInputIdx); err != nil {
		return nil, nil, err
	}
	return groupFrags, recollapseFrags, nil
}
