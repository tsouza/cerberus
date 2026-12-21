package chsql

import (
	"github.com/tsouza/cerberus/internal/chplan"
)

// emitHistogramQuantileRankWalkNative applies the ClickHouse aggregate to one
// prepared bucket array per input row. arrayReduce keeps histogram identity
// intact without a second ARRAY JOIN / GROUP BY, and lets the native function
// perform its own rank search instead of searching once before calling it.
//
// A phi expression is rendered inline rather than bound
// (hqClassicPrepared.bind): it names the aggregate arrayReduce applies, an
// argument ClickHouse requires to be a constant string, and a lambda
// parameter is not a constant even when the value bound to it is. The
// lowering selects this kernel only for a literal phi (LowerQuantileRankWalk),
// so a phi expression reaches it only as a constant from a plan built
// directly.
func (e *emitter) emitHistogramQuantileRankWalkNative(h *chplan.HistogramQuantile, outputs []hqOutput) error {
	prepared, resolved, helpers, err := e.classicLadderStages("HistogramQuantile", h)
	if err != nil {
		return err
	}
	value := histogramQuantileRankWalkNativeValueFrag(resolved, helpers)
	return e.emitSelect(hqSelectOutputs(NewQuery().From(Subquery(prepared.query)), resolved, value, outputs))
}

// Duplicate finite bounds and cumulative monotonicity are handled by the same
// preparation as the interpolating kernel (classicLadderStages), so the
// aggregate reads a coalesced ladder already repaired (hqMonotonicRepair).
// ClickHouse additionally requires exactly one terminal +Inf
// rung, a finite phi parameter in [0,1], and as many counts as bounds.
// Prometheus's phi-domain and empty/zero-total answers stay outside the
// aggregate, in BucketQuantile's order (hqPhiDomain).
//
// The kernel appends the +Inf rung to the bounds, and to the ladder only when
// the ladder holds no rung past the finite bounds: whether it does is read off
// the coalesced ladder's own length against the coalesced bounds', not off the
// raw BucketCounts against ExplicitBounds. A ladder the float le pipeline
// collapsed (no +Inf rung) carries empty BucketCounts beside its finite
// bounds; the coalesced ladder pads it to the bounds' length, so it takes the
// observations rung like any ladder without an overflow and keeps the two
// arrays aligned. The empty-ladder guard's factor form evaluates the aggregate
// on that row too, which then answers NaN (#4537).
func histogramQuantileRankWalkNativeValueFrag(h *chplan.HistogramQuantile, helpers hqClassicHelperColumns) Frag {
	w := newHQClassicWriters(h, helpers)
	nan, posInf := verbatim("nan"), verbatim("inf")
	zero, one := InlineLit(0.0), InlineLit(1.0)
	phi := Call("greatest", zero, Call("least", one, If(Call("isNaN", w.phi()), zero, w.phi())))
	aggregate := Call("concat", InlineLit("quantilePrometheusHistogram("), Call("toString", phi), InlineLit(")"))
	bounds := Call("arrayPushBack", w.bounds(), posInf)
	counts := If(Gt(Call("length", w.cum()), Call("length", w.bounds())), w.cum(), Call("arrayPushBack", w.cum(), w.observations()))
	value := Call("arrayReduce", aggregate, bounds, counts)
	return hqPhiDomain(h, w, w.emptyLadderNaN(nan, value))
}
