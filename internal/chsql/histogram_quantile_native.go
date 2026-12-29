// histogram_quantile_native.go emits the SQL for
// chplan.HistogramQuantileNative against the OTel-CH exponential
// (native) histogram table.
//
// Algorithm (full walk — negative + zero + positive):
//
//  1. base = pow(2, pow(2, -Scale)). Higher scale = finer buckets.
//  2. cum = arrayCumSum(arrayConcat(
//     arrayReverse(NegativeBucketCounts),
//     [ZeroCount],
//     PositiveBucketCounts)).
//     The NegativeBucketCounts array is reversed so that the cum-sum
//     walks from the most-negative bucket (largest |value|, last in
//     the original array) toward the least-negative, then through the
//     zero bucket, then through PositiveBucketCounts in natural
//     order. arrayReverse([]) = [], so distributions with no negative
//     observations collapse to the positive-only walk
//     (`arrayConcat([ZeroCount], PositiveBucketCounts)`).
//  3. revCum = arrayReverse(arrayCumSum(arrayReverse(buckets))) — the
//     same bucket array accumulated from the TOP instead of the bottom,
//     so revCum[i] is the count at or above position i. It is the
//     backward arm's running count (step 4). The RANK is taken against
//     the histogram's own stored Count column (rankBase), matching
//     reference Prometheus's `HistogramQuantile`, which ranks against
//     `h.Count` and never re-derives a total from the bucket array. The
//     two agree everywhere except when the histogram counted an
//     observation that landed in no bucket, which inflates stored Count
//     and leaves rankBase > revCum[1]. A NaN observation does that and
//     makes Sum NaN with it; a ±Inf one does it while leaving Sum
//     finite-or-infinite (step 6's exhausted-walk branch).
//     target = phi * rankBase.
//  4. idx = the 1-based position the rank walk stops on. Reference
//     Prometheus walks the buckets in one of TWO directions depending
//     on phi AND on whether Sum is NaN (quantile.go's
//     `if math.IsNaN(h.Sum) || q < 0.5` walk-direction split), so
//     cerberus does too:
//     - phi < reverseWalkPhi, OR Sum is NaN: forward, rank =
//     phi * rankBase, stopping at
//     idx = arrayFirstIndex(c -> c >= target, cum).
//     Reference forces the forward arm whenever Sum is NaN regardless
//     of phi, because a reverse walk cannot find a percentile whose
//     mass sits outside every bucket.
//     - phi >= reverseWalkPhi AND Sum is not NaN: backward from the
//     top, rank = (1 - phi) * rankBase. Reference accumulates the
//     bucket counts downward from the highest bucket and stops on the
//     first one whose running total reaches the rank; revCum IS that
//     running total, and since it is non-increasing in i the bucket it
//     stops on is the LAST position still reaching the rank:
//     idx = arrayLastIndex(c -> c >= rank, revCum).
//     The running count is accumulated rather than derived as
//     `total - cum[i-1]`: the two are equal in exact arithmetic, but
//     the subtraction cancels away low-order bits, and once a
//     rate()/increase() window fold has scaled every bucket by one
//     extrapolation factor the counts are Float64 rather than exact
//     integers. A few ULPs there move an EXACT rank tie one bucket, and
//     across the zero bucket that flips the answer's sign. Accumulating
//     in reference's own order and direction reproduces its running
//     count bit for bit, so the tie resolves the same way it does
//     upstream.
//     The two directions agree everywhere except at an exact rank tie
//     (target lands exactly on a cum boundary): forward stops on the
//     bucket whose cumulative count ENDS at the target and reports its
//     upper edge, backward stops on the next POPULATED bucket and
//     reports its lower edge. Those are the same number unless an empty
//     bucket — or a region boundary — separates the two, which is why a
//     histogram with equal negative and positive mass either side of an
//     empty zero bucket answered phi = 0.5 with the wrong SIGN before
//     the backward arm existed.
//     Both arms skip empty buckets for free, exactly as reference's own
//     `if bucket.Count == 0 { continue }` does. cum is non-decreasing, so
//     an empty bucket repeats its predecessor's value and can never be
//     the FIRST index to reach a strictly positive rank; revCum is
//     non-increasing, so an empty bucket repeats its SUCCESSOR's value
//     and can never be the LAST index still reaching one. Only rank = 0
//     could stop on an empty bucket, and that is exactly the phi = 0 /
//     phi = 1 pair the phiLow / phiHigh edges handle explicitly (step 6).
//     A rank ABOVE every bucket's reach — rankBase > the bucket-derived
//     total — leaves the index function with nothing to stop on; it
//     returns 0, and the outer chain (step 6) answers from the end of
//     the walk order the way reference does. Stored Count exceeds the
//     bucket-derived total whenever an observation was counted without
//     landing in a bucket: a NaN observation, which also makes Sum NaN
//     and forces the forward arm, or a ±Inf one, which leaves Sum
//     finite-or-infinite and so leaves the arm choice to phi.
//     Regions: idx ∈ [1, nlen] is the negative-side walk;
//     idx = nlen+1 is the zero bucket; idx > nlen+1 is the positive
//     walk. (nlen = length(NegativeBucketCounts).)
//  5. fraction = rebasedRank / bucketCount(idx), interpolated in the
//     rank-walk stop bucket's geometry, a NaN Sum included: reference
//     Prometheus's NaN-skew annotation scan counts the remaining buckets
//     without moving the selected one.
//     rebasedRank is reference's own per-direction rebasing of the
//     remaining rank, and each arm is written against the running count
//     THAT arm accumulated (step 4's cum / revCum), clamped to rankBase
//     the way reference clamps it:
//     - forward:  rank - (count - buckets[idx]), count = cum[idx].
//     - backward: count - (1 - phi) * rankBase,  count = revCum[idx].
//     The two are algebraically interchangeable — substituting
//     count = total - cum[idx-1] collapses both to
//     `(phi * rankBase - cum[idx-1])` — and cerberus emitted that single
//     collapsed form for both arms until issue #2403. It is NOT
//     interchangeable in floating point: reading the numerator off the
//     opposite direction's cumulative array cancels away low-order bits,
//     and once a rate()/increase() window fold has scaled every bucket by
//     one extrapolation factor those bits decide whether the fraction
//     lands just inside the stop bucket or just outside it. Reference's
//     own forms are also structurally bounded to [0, 1], since the walk
//     broke at this bucket and not at the one before it.
//  6. Edge cases (`bucketQuantile`'s domain guards in Prometheus
//     quantile.go), tested in THIS order —
//     out-of-domain phi is checked before the empty-histogram case, so a
//     `phi` outside [0, 1] answers ±Inf even for an empty histogram
//     (cerberus issue #2067; reference quantile.go's `HistogramQuantile`
//     checks `q < 0` / `q > 1` before `h.Count == 0`):
//     - phi < 0 → -Inf (out of domain).
//     - phi > 1 → +Inf (out of domain).
//     - rankBase (stored Count) = 0 → NaN (empty histogram).
//     - phi == 0 → lower edge of the lowest POPULATED bucket (in
//     domain), and phi == 1 → upper edge of the highest populated
//     one. Both saturate to a bucket some observation fell in,
//     because the reference rank walk skips zero-count buckets
//     (quantile.go: `if bucket.Count == 0 { continue }`) and a
//     bucket array may carry zeros anywhere — the offsets describe
//     only the leading gap. The stop index is then `arrayFirstIndex` /
//     `arrayLastIndex` of a non-zero count over the same concatenated
//     walk order, and step 5's fraction there is 0 / 1. phi == 1 under
//     a NaN Sum is not that edge: the reference walks forward for a rank
//     of Count, so it answers the walk's own bucket and fraction, or NaN
//     when the buckets hold fewer observations than Count.
//     - idx = 0 → the exhausted-walk fallback. Both index functions
//     return 0 when no element of the running-count array satisfies the
//     walk's comparison — the "walk exhausted every bucket without
//     reaching the rank" case from step 4. Reference answers NaN there
//     only when Sum is NaN; with a finite Sum it returns the upper bound
//     of the bucket its iterator was left sitting on
//     (quantile.go's exhausted-walk fallback to `bucket.Upper`,
//     prometheus/prometheus#16578), which is the
//     LAST position that iterator yielded: the top of the walk order on
//     the forward arm, the bottom of it on the backward one. Those are
//     the step-7 upper edges read at an array end rather than at the
//     populated end phi == 1 reads (cerberus issue #2405). An iterator
//     that yielded no bucket at all — both arrays empty and ZeroCount 0,
//     which a histogram observing only +Inf produces — leaves
//     reference's `bucket` at its zero value, whose Upper is 0.
//     Not reached at phi == 0, nor at phi == 1 with a Sum that is not NaN,
//     where only a histogram with no populated bucket has no stop index,
//     and its 0/0 fraction answers the reference's NaN.
//  7. Interpolation, by region:
//     - Negative bucket (idx ≤ nlen). Original-array 0-based index
//     within Negative is `nlen - idx`; absolute exp-bucket index is
//     `NegativeOffset + (nlen - idx)`. The bucket covers
//     `[-base^(idx+1), -base^idx)`; the cum-sum enters from the
//     more-negative edge and accumulates toward the less-negative
//     edge, so
//     `value = -pow(base, NegativeOffset + (nlen - idx) + 1 - fraction)`.
//     (fraction=0 → most-negative edge; fraction=1 → least-negative
//     edge.)
//     - Zero bucket (idx = nlen+1). Linear interpolation across the
//     zero band `[lower, upper]`:
//     `value = lower + (upper - lower) * fraction`.
//     The band is `[-ZeroThreshold, +ZeroThreshold]` only when the
//     distribution can hold observations on both sides of zero. A
//     one-sided distribution clamps the side that cannot
//     (quantile.go's one-sided zero-bucket clamp): with no negative
//     buckets the band starts
//     at 0, with no positive buckets it ends at 0. Without the clamp a
//     positive-only histogram answers any phi in the lower half of its
//     zero bucket with a NEGATIVE value — a number no observation in it
//     could have produced. See zeroBandLower / zeroBandUpper.
//     - Positive bucket (idx > nlen+1). Position 0-based in
//     PositiveBucketCounts is `idx - nlen - 2`; absolute bucket
//     index is `PositiveOffset + (idx - nlen - 2)`. The bucket
//     covers `(base^idx, base^(idx+1)]`:
//     `value = pow(base, PositiveOffset + (idx - nlen - 2) + fraction)`.
//     - A bucket of either sign whose bound nearer zero underflowed to 0
//     touches zero, and is interpolated linearly like the zero bucket.
//     - Where the schema stores the zero threshold, a bound nearer zero that
//     lies inside the zero bucket is moved out to the threshold first.
//
// Positive-only parity: distributions with empty NegativeBucketCounts
// and ZeroCount = 0 reduce to the positive-only result (idx = 1 only
// fires when target = 0, which the phi<=0 / total=0 short-circuits
// already cover). The `idx = 1 → ZeroThreshold` branch is subsumed by
// the zero-bucket
// linear interpolation: with ZeroCount > 0 and target landing inside
// the zero band, the interpolation returns a value in the clamped band
// — `[0, +ZeroThreshold]` for a positive-only distribution — rather
// than the fixed upper edge.
package chsql

import (
	"math"
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
)

// The aliases of the per-row values a native quantile stages
// ([hqNativeStages]): the walk position the answer interpolates in; the tuple a row is reduced to, and each value it holds
// (output key i is hqNativeKeyAlias+i, a histogram field keeps its column's
// name after hqNativeFieldAlias); and the bucket bounds computed from them.
const (
	hqNativeIdxAlias     = "_cerb_hq_idx"
	hqNativeRowAlias     = "_cerb_hq_row"
	hqNativeKeyAlias     = "_cerb_hq_key_"
	hqNativeFieldAlias   = "_cerb_hq_field_"
	hqNativePhiAlias     = "_cerb_hq_phi"
	hqNativeNLenAlias    = "_cerb_hq_nlen"
	hqNativePLenAlias    = "_cerb_hq_plen"
	hqNativeFracAlias    = "_cerb_hq_frac"
	hqNativeIndicesAlias = "_cerb_hq_indices"
	hqNativeBoundsAlias  = "_cerb_hq_bounds"
)

// hqNativeScaleParam names the scale in the bounds' map
// ([hqNativeBindInterpolation]).
const hqNativeScaleParam = "_hq_scale"

// The positions in the interpolation bounds binding
// ([hqNativeBindInterpolation]) of the interpolated bucket's lower and
// upper bound and of the exhausted-walk fallback's upper edge, 1-based.
const (
	hqBoundLower = iota + 1
	hqBoundUpper
	hqBoundEdge
)

// hqNativeHelperColumns says where the writers read the quantile's inputs:
// the histogram fields, read off the input boundary's tuple at the positions
// fields holds or, for a field fields does not hold, as the input's column;
// the stop index and the two bucket-array lengths once they are staged (nil
// renders the rank walk itself, and the length of the array); and the
// interpolation's staged quantities.
type hqNativeHelperColumns struct {
	fields     map[string]int
	idx        *hqNativeStaged
	nLen, pLen *hqNativeStaged
	interp     hqNativeInterpColumns
}

// field reads the histogram field column name.
func (c hqNativeHelperColumns) field(name string) Frag {
	if at, ok := c.fields[name]; ok {
		return histogramInputField(at)
	}
	return Col(name)
}

// hqNativeInterpColumns are the staged per-row values the value reads its
// answer from ([hqNativeBindInterpolation]): the fraction into the bucket at
// the stop index, and the bounds of that bucket and of the exhausted-walk
// fallback's edge ([hqBoundLower], [hqBoundUpper], [hqBoundEdge]).
type hqNativeInterpColumns struct {
	frac, bounds hqNativeStaged
}

// emitHistogramQuantileNative renders a chplan.HistogramQuantileNative
// against the OTel-CH exp_histogram schema. The outer QueryBuilder
// projects the GroupBy columns aliased per GroupByAliases, then the
// interpolated quantile as the `Value` column, matching the Sample
// contract the lowering's wrapping Project consumes.
func (e *emitter) emitHistogramQuantileNative(h *chplan.HistogramQuantileNative) error {
	resolved := *h
	fields := []struct {
		field    chplan.HistogramField
		target   *string
		optional bool
	}{
		{chplan.HistogramFieldCount, &resolved.CountColumn, false},
		{chplan.HistogramFieldSum, &resolved.SumColumn, false},
		{chplan.HistogramFieldScale, &resolved.ScaleColumn, false},
		// ZeroThreshold is the one optional field: the upstream OTel-CH
		// exp-histogram DDL does not persist the OTLP zero_threshold field, so
		// the default schema leaves it empty and the value fragment renders a
		// constant 0 zero-bucket width instead (see w.zt in
		// newHQNativeWriters). Every other field resolves to a named child
		// column or rejects the plan here.
		{chplan.HistogramFieldZeroThreshold, &resolved.ZeroThresholdColumn, true},
		{chplan.HistogramFieldZeroCount, &resolved.ZeroCountColumn, false},
		{chplan.HistogramFieldPositiveOffset, &resolved.PositiveOffsetColumn, false},
		{chplan.HistogramFieldPositiveBucketCounts, &resolved.PositiveBucketCountsColumn, false},
		{chplan.HistogramFieldNegativeOffset, &resolved.NegativeOffsetColumn, false},
		{chplan.HistogramFieldNegativeBucketCounts, &resolved.NegativeBucketCountsColumn, false},
	}
	for _, requirement := range fields {
		if requirement.optional && *requirement.target == "" {
			continue
		}
		column, err := histogramFieldChildColumn("HistogramQuantileNative", h.Input, requirement.field, requirement.optional)
		if err != nil {
			return err
		}
		*requirement.target = column
	}
	h = &resolved
	sub, err := e.subqueryFrag(h.Input)
	if err != nil {
		return err
	}

	// Native quantile interpolation reuses the stop index and the quantities
	// read off it many times. Each is computed ONCE per row in a derived
	// query over the quantile's input ([hqNativeStages]), and every later
	// stage and the value read it as a column.
	row := h.Input.RowType()
	var constant Frag
	if h.PhiExpr == nil && hqOutsideDomain(h.Phi) {
		constant = hqNativeOutsideDomain(InlineLit(h.Phi))
	}
	// The quantile reads its input through the ARRAY JOIN materialization
	// boundary. When every output key is one of the input's own columns, the
	// fields are read straight off the boundary's tuple, rather than through
	// the derived query that would otherwise unpack the tuple back into
	// columns — one nesting level fewer over the whole folded-histogram
	// subtree.
	if keys, fields, ok := hqNativeInlineUnpack(h, row); ok {
		stages := &hqNativeStages{from: histogramInputBoundary(sub, row)}
		stages.stagePhi(h, row.Columns)
		published := make([]hqNativeKey, len(keys))
		for i, key := range keys {
			published[i] = hqNativeKey{value: histogramInputField(key.index), alias: key.alias}
		}
		return e.emitSelect(hqNativeQuantileRows(stages, h, constant, fields, published))
	}

	stages := &hqNativeStages{from: materializeHistogramInput(sub, row)}
	stages.stagePhi(h, nil)
	published := make([]hqNativeKey, len(h.GroupBy))
	for i, g := range h.GroupBy {
		published[i] = hqNativeKey{
			value: func(b *Builder) { _ = b.Expr(g) },
			alias: hqNativeKeyName(g, hqNativeGroupAlias(h, i)),
		}
	}
	return e.emitSelect(hqNativeQuantileRows(stages, h, constant, nil, published))
}

// hqOutsideDomain reports whether phi is a level the quantile of any
// histogram, an empty one included, answers alike.
func hqOutsideDomain(phi float64) bool { return phi < 0 || phi > 1 || math.IsNaN(phi) }

// hqNativeOutsideDomain is the quantile at the level phi outside [0, 1]: an
// infinity, or NaN at NaN.
func hqNativeOutsideDomain(phi Frag) Frag {
	return Call("multiIf", Lt(phi, InlineLit(0)), verbatim("-inf"), Gt(phi, InlineLit(1)), verbatim("inf"), verbatim("nan"))
}

// hqUnreadPhi is the level a native quantile whose value nobody reads answers:
// one outside [0, 1], where the value is a constant.
const hqUnreadPhi = -1

// withoutUnreadValue is n for a reader that never reads the value of its rows:
// a copy of n in which the native quantile or histogram_fraction under n's
// projections and aggregations computes no value, and n itself where there is
// none, or where they read its value for something else. The rows and their
// keys are the same.
//
// ClickHouse drops a projected value nobody reads, but analyses it first, and
// a count reads the value for its nulls. Of a tuple one of whose elements is
// read it drops nothing, and a quantile carries its quantities past a sort in
// one ([hqNativeStages.reduce]). So the statement leaves them out.
//
// A level or bound that reads another query ([readsSubquery]) stays, and the
// value with it: that query can fail, on a many-to-many match or two series
// under one label set, and then the whole query fails, read or not.
func withoutUnreadValue(n chplan.Node) chplan.Node {
	switch v := n.(type) {
	case *chplan.Project:
		var others []chplan.Expr
		for _, p := range v.Projections {
			if p.Alias != hqValueColumn {
				others = append(others, p.Expr)
			}
		}
		if len(v.Projections) == 0 || readsValue(others) {
			return n
		}
		c := *v
		if at := slices.IndexFunc(v.Projections, func(p chplan.Projection) bool {
			return p.Alias == hqValueColumn && walksBuckets(p.Expr)
		}); at >= 0 {
			// The bounds a step computes are projected under the fraction.
			input, _ := v.Input.(*chplan.Project)
			if readsSubquery(v) || input != nil && readsSubquery(input) {
				return n
			}
			c.Projections = slices.Clone(v.Projections)
			c.Projections[at].Expr = &chplan.LitFloat{}
			return &c
		}
		if c.Input = withoutUnreadValue(v.Input); c.Input != v.Input {
			return &c
		}
	case *chplan.Aggregate:
		if others := aggregateReads(v, func(f chplan.AggFunc) bool { return f.Alias != hqValueColumn }); readsValue(others) {
			return n
		}
		c := *v
		if c.Input = withoutUnreadValue(v.Input); c.Input != v.Input {
			return &c
		}
	case *chplan.RangeBucketFanout:
		others := slices.Clone(v.GroupBy)
		for _, f := range v.AggFuncs {
			if f.Alias != hqValueColumn {
				others = append(others, f.Args...)
			}
		}
		if readsValue(others) {
			return n
		}
		c := *v
		if c.Input = withoutUnreadValue(v.Input); c.Input != v.Input {
			return &c
		}
	case *chplan.Filter:
		if readsValue([]chplan.Expr{v.Predicate}) {
			return n
		}
		c := *v
		if c.Input = withoutUnreadValue(v.Input); c.Input != v.Input {
			return &c
		}
	case *chplan.HistogramQuantileNative:
		if readsSubquery(v) {
			return n
		}
		c := *v
		c.Phi, c.PhiExpr = hqUnreadPhi, nil
		return &c
	case *chplan.HistogramQuantilesNative:
		c := *v
		c.Levels = slices.Clone(v.Levels)
		for i := range c.Levels {
			c.Levels[i].Phi = hqUnreadPhi
		}
		return &c
	}
	return n
}

// walksBuckets reports whether e reads a running count of a histogram's
// buckets, as a histogram_fraction does.
func walksBuckets(e chplan.Expr) bool {
	found := false
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		call, ok := sub.(*chplan.FuncCall)
		found = found || ok && call.Fn == chplan.FnArrayCumSum
		return !found
	})
	return found
}

// readsSubquery reports whether an expression of n itself reads another query.
func readsSubquery(n chplan.Node) bool {
	found := false
	chplan.InspectNodeExprs(n, func(e chplan.Expr) {
		chplan.InspectExprNodes(e, func(chplan.Expr) bool { return !found }, func(chplan.Node) { found = true })
	})
	return found
}

// readsValue reports whether one of exprs reads the value of the rows.
func readsValue(exprs []chplan.Expr) bool {
	value := map[string]struct{}{hqValueColumn: {}}
	return slices.ContainsFunc(exprs, func(e chplan.Expr) bool { return chplan.ReadsAnyColumn(e, value) })
}

// aggregateReads is what a reads of its input for the functions reads admits:
// the group keys, the HAVING condition and those functions' arguments. A count
// reads its argument for its nulls alone, and a column of samples has none.
func aggregateReads(a *chplan.Aggregate, reads func(chplan.AggFunc) bool) []chplan.Expr {
	out := slices.Clone(a.GroupBy)
	if a.Having != nil {
		out = append(out, a.Having)
	}
	for _, f := range a.AggFuncs {
		if reads(f) && (f.Fn != chplan.FnCount || len(f.Combinators) > 0) {
			out = append(out, f.Args...)
		}
	}
	return out
}

// hqNativeKey is one output key of a native quantile: its value over the
// quantile's input rows, and the alias it is published under ("" leaves it
// unaliased).
type hqNativeKey struct {
	value Frag
	alias string
}

// hqValueColumn is the column a native quantile publishes its value under.
const hqValueColumn = "Value"

// hqNativeQuantileRows is the quantile's SELECT over the staged rows: each key
// under its alias, then the quantile as `Value`. constant is the value where
// the level settles it without the histogram, nil otherwise.
func hqNativeQuantileRows(stages *hqNativeStages, h *chplan.HistogramQuantileNative, constant Frag, fields map[string]int, keys []hqNativeKey) *QueryBuilder {
	if constant != nil {
		sb := NewQuery()
		for _, key := range keys {
			sb.SelectAs(key.value, key.alias)
		}
		return sb.SelectAs(constant, hqValueColumn).From(stages.from)
	}
	keyValues := make([]Frag, len(keys))
	for i, key := range keys {
		keyValues[i] = key.value
	}
	value, published := hqNativeBoundValue(stages, h, fields, keyValues)
	sb := NewQuery()
	for i, key := range keys {
		sb.SelectAs(published[i].frag(), key.alias)
	}
	return sb.SelectAs(value, hqValueColumn).From(stages.from)
}

// hqNativeGroupAlias is the output alias of GroupBy entry i, or "" when the
// node carries fewer aliases than keys and the entry renders bare.
func hqNativeGroupAlias(h *chplan.HistogramQuantileNative, i int) string {
	if i < len(h.GroupByAliases) {
		return h.GroupByAliases[i]
	}
	return ""
}

// hqNativeKeyName is the name the group key g is published under: alias, or
// for a key that carries none, the name of the column it is, which the staged
// key no longer has.
func hqNativeKeyName(g chplan.Expr, alias string) string {
	if ref, ok := g.(*chplan.ColumnRef); ok && alias == "" {
		return ref.Name
	}
	return alias
}

// hqNativeInputKey is one output key of the inlined quantile SELECT: the
// input column at index, re-published as alias.
type hqNativeInputKey struct {
	index int
	alias string
}

// hqNativeInlineUnpack decides whether [emitHistogramQuantileNative] can read
// its input fields straight off the materialization boundary's tuple. It can
// when every GroupBy entry is a bare reference to an input column (so the key
// is that tuple field under its alias) and every histogram field the value
// reads is an input column. It returns the keys to publish and each field's
// position in the tuple.
func hqNativeInlineUnpack(h *chplan.HistogramQuantileNative, row chplan.Schema) ([]hqNativeInputKey, map[string]int, bool) {
	position := make(map[string]int, len(row.Columns))
	for i, column := range row.Columns {
		position[column.Name] = i
	}
	keys := make([]hqNativeInputKey, 0, len(h.GroupBy))
	for i, g := range h.GroupBy {
		ref, ok := g.(*chplan.ColumnRef)
		if !ok {
			return nil, nil, false
		}
		index, ok := position[ref.Name]
		if !ok {
			return nil, nil, false
		}
		keys = append(keys, hqNativeInputKey{index: index, alias: hqNativeKeyName(g, hqNativeGroupAlias(h, i))})
	}
	names := []string{
		h.CountColumn, h.SumColumn, h.ScaleColumn, h.ZeroCountColumn,
		h.PositiveOffsetColumn, h.PositiveBucketCountsColumn,
		h.NegativeOffsetColumn, h.NegativeBucketCountsColumn,
	}
	if h.ZeroThresholdColumn != "" {
		names = append(names, h.ZeroThresholdColumn)
	}
	fields := make(map[string]int, len(names))
	for _, name := range names {
		index, ok := position[name]
		if !ok {
			return nil, nil, false
		}
		fields[name] = index
	}
	return keys, fields, true
}

// hqNativeStages stages the native quantile's per-row values in derived
// queries over its input: from is the rows the next stage reads.
type hqNativeStages struct {
	from Frag
}

// hqNativeStaged is one staged value, read by its alias as a Frag or as a plan
// expression.
type hqNativeStaged struct{ alias string }

func (v hqNativeStaged) frag() Frag { return Col(v.alias) }

func (v hqNativeStaged) expr() chplan.Expr { return &chplan.ColumnRef{Name: v.alias} }

// stage computes value once per row in a derived query of its own over the
// rows staged so far, `SELECT *, <value> AS <alias> FROM (…)`, and answers
// its reader. Every later stage and the quantile's SELECT read
// a staged value as a column of the derived query, which ClickHouse resolves
// as a leaf of the query tree.
//
// Two other spellings are equivalent in answer but not in cost or reach:
//
//   - A SELECT-scope alias, `tupleElement(tuple(<value> AS <name>, …, <body>), n)`.
//     ClickHouse's analysis substitutes an alias's whole expression for every
//     reference to it, and every later binding that reads it carries that
//     expression again, so each reference to a late binding repeated the
//     whole chain beneath it. The query tree of a native quantile grew
//     several times over the expressions it computes, and its analysis —
//     every pass over that tree, the comparison-chain pass first — took most
//     of the request's ClickHouse time.
//   - One ARRAY JOIN clause of a one-element array per stage. The legacy
//     analyzer, which the engine selects for native-histogram plans on some
//     ClickHouse builds, refuses a second ARRAY JOIN clause (code 48).
//
// A stage is not free: ClickHouse's analysis walks each derived query's
// subtree again, so a value is staged only where its readers would
// otherwise repeat a long expression.
func (s *hqNativeStages) stage(alias string, value Frag) hqNativeStaged {
	s.from = Subquery(NewQuery().Select(Star(), As(value, alias)).From(s.from))
	return hqNativeStaged{alias: alias}
}

// stagePhi stages h's computed phi, if it has one, and points h at the staged
// value. A phi computed per evaluation step reads its step off a column of the
// quantile's input. packed is the input's columns where the rows staged so far
// carry them only as the fields of [histogramInputBoundary]'s tuple: the stage
// then publishes each of them phi reads under its own name beside it, so phi
// resolves in the derived query that computes it.
func (s *hqNativeStages) stagePhi(h *chplan.HistogramQuantileNative, packed []chplan.Column) {
	if h.PhiExpr == nil {
		return
	}
	q := NewQuery().Select(Star())
	for i, column := range packed {
		if chplan.ReadsAnyColumn(h.PhiExpr, map[string]struct{}{column.Name: {}}) {
			q.Select(As(histogramInputField(i), column.Name))
		}
	}
	phi := h.PhiExpr
	q.Select(As(func(b *Builder) { _ = b.Expr(phi) }, hqNativePhiAlias))
	s.from = Subquery(q.From(s.from))
	h.PhiExpr = hqNativeStaged{alias: hqNativePhiAlias}.expr()
}

// hqNativeReduction is what [hqNativeStages.reduce] leaves of each row: values
// under their aliases, and derived, computed over them alone.
type hqNativeReduction struct {
	aliases []string
	values  []Frag
	// sortBy is the alias of the numeric value the rows are ordered by.
	sortBy       string
	derivedAlias string
	derived      func(value func(alias string) Frag) Frag
}

// keep adds value under alias and answers its reader over the reduced rows.
func (r *hqNativeReduction) keep(alias string, value Frag) hqNativeStaged {
	r.aliases, r.values = append(r.aliases, alias), append(r.values, value)
	return hqNativeStaged{alias: alias}
}

// reduce computes r's values once per row and drops every column staged so
// far: the rows it leaves carry the values and the derived value, each read as
// a column of its own.
//
// The values cross an ARRAY JOIN of the one-element array holding them all as
// a single tuple, the boundary [histogramInputBoundary] puts under the
// quantile's input. ClickHouse moves the part of a projection a sort does not
// need above that sort, and carries that part's inputs through it instead. A
// derived query is no obstacle to it: without the boundary a range query's
// final ORDER BY held the whole input row, bucket arrays included, once per
// derived query the stages nest, for every series and step at once. With it
// the sort's own keys come out of the tuple, so the tuple is computed below
// the sort and nothing above it can read the input row.
//
// The rows are then sorted, for their blocks and not for their order. The
// grouping under a native histogram answers in up to 256 blocks (the engine
// stamps group_by_two_level_threshold_bytes), and the interpolation is a few
// hundred functions whose cost is one execution per block, not the rows in it.
// A sort answers in whole blocks, and that same lift computes the
// interpolation above it. It holds no more than the rows' few scalars: where
// the query sorts or aggregates the result again ClickHouse drops it from some
// plans and runs it in others.
func (s *hqNativeStages) reduce(r hqNativeReduction) {
	rows := NewQuery().Select(As(Call("arrayJoin", Array(Tuple(r.values...))), hqNativeRowAlias)).From(s.from)
	q := NewQuery().From(Subquery(rows))
	value := func(alias string) Frag {
		return TupleIndex(Col(hqNativeRowAlias), slices.Index(r.aliases, alias)+1)
	}
	for _, alias := range r.aliases {
		q.Select(As(value(alias), alias))
	}
	q.Select(As(r.derived(value), r.derivedAlias))
	s.from = Subquery(q.OrderBy(Col(r.sortBy), false))
}

// hqNativeBoundValue renders h's quantile over the input fields at the tuple
// positions fields holds (nil reads them as the input's columns), and answers
// it with the staged keys. The phi-dependent stop index is staged once
// ([hqNativeStages.stage]); the walk arrays and the running count are short
// expressions written out where they are read; and the interpolation's
// quantities follow the stop index ([hqNativeBindInterpolation]). Without the
// stop index's stage, every reader of it would carry its rank-walk lambda, and
// the running count and value index each the stop index again.
func hqNativeBoundValue(stages *hqNativeStages, h *chplan.HistogramQuantileNative, fields map[string]int, keys []Frag) (Frag, []hqNativeStaged) {
	helpers := hqNativeHelperColumns{fields: fields}
	idx := stages.stage(hqNativeIdxAlias, newHQNativeWriters(h, helpers).idx())
	helpers.idx = &idx
	reduced, helpers, published := hqNativeBindInterpolation(stages, h, helpers, keys)
	return histogramQuantileNativeValueFrag(reduced, helpers), published
}

// hqNativeBindInterpolation computes where the quantile is read: the fraction
// into the bucket at the stop index, and the bounds of that bucket and of the
// exhausted-walk fallback's edge. These are
// the last readers of the bucket arrays, so the rows are then reduced to keys
// and the scalars the value reads ([hqNativeStages.reduce]). It answers h and
// the helper columns over the reduced rows, and the staged keys.
//
// A negative bucket at walk position p is OTel bucket nlen - p of the
// negative ladder, absolute index k = NegativeOffset + nlen - p, spanning
// [-bound(k+1), -bound(k)); a positive one is OTel bucket p - nlen - 2 of
// the positive ladder, k = PositiveOffset + p - nlen - 2, spanning
// (bound(k), bound(k+1)] ([chplan.ExponentialBoundExpr]). Reference reads a
// positive bucket's quantile at its fraction f and a negative one's,
// mirrored, at 1 - f.
func hqNativeBindInterpolation(stages *hqNativeStages, h *chplan.HistogramQuantileNative, helpers hqNativeHelperColumns, keys []Frag) (*chplan.HistogramQuantileNative, hqNativeHelperColumns, []hqNativeStaged) {
	w := newHQNativeWriters(h, helpers)
	int64Of := func(f Frag) Frag { return Call("toInt64", f) }
	// bucketIndex is the absolute index k of the bucket at walk position p,
	// plus upperShift for the index of its upper bound's magnitude on the
	// positive side (a negative bucket's upper bound is its smaller
	// magnitude, bound(k)).
	bucketIndex := func(pos func() Frag, upperShift int64) Frag {
		negative := Add(int64Of(helpers.field(h.NegativeOffsetColumn)), Paren(Sub(int64Of(w.nLen()), int64Of(pos()))))
		positive := Add(int64Of(helpers.field(h.PositiveOffsetColumn)), Paren(Sub(int64Of(pos()), Paren(Add(int64Of(w.nLen()), InlineLit(int64(2)-upperShift))))))
		return If(Lte(pos(), w.nLen()), negative, positive)
	}
	var row hqNativeReduction
	published := make([]hqNativeStaged, len(keys))
	for i, key := range keys {
		published[i] = row.keep(hqNativeKeyAlias+strconv.Itoa(i), key)
	}
	reduced := *h
	keepField := func(column string) string {
		return row.keep(hqNativeFieldAlias+column, helpers.field(column)).alias
	}
	reduced.CountColumn = keepField(h.CountColumn)
	reduced.SumColumn = keepField(h.SumColumn)
	reduced.ZeroCountColumn = keepField(h.ZeroCountColumn)
	reduced.ScaleColumn = keepField(h.ScaleColumn)
	if h.ZeroThresholdColumn != "" {
		reduced.ZeroThresholdColumn = keepField(h.ZeroThresholdColumn)
	}
	if h.PhiExpr != nil {
		reduced.PhiExpr = row.keep(hqNativePhiAlias, w.phi()).expr()
	}
	nLen, pLen := row.keep(hqNativeNLenAlias, w.nLen()), row.keep(hqNativePLenAlias, w.pLen())
	idx := row.keep(hqNativeIdxAlias, w.idx())
	bound := hqNativeHelperColumns{idx: &idx, nLen: &nLen, pLen: &pLen}
	bound.interp.frac = row.keep(hqNativeFracAlias, w.fraction())
	indices := row.keep(hqNativeIndicesAlias, Array(
		bucketIndex(w.idx, 0), Add(bucketIndex(w.idx, 0), InlineLit(1)), bucketIndex(w.edgePos, 1),
	))
	row.sortBy = hqNativeIdxAlias
	// The three bounds come out of one map, which reads each index once
	// ([chplan.ExponentialBoundLambda]) and takes the scale as a mapped
	// parameter too: a lambda that read it off the tuple would capture the
	// whole tuple, which ClickHouse copies once per mapped element.
	lambda := chplan.ExponentialBoundLambda(func() chplan.Expr { return &chplan.BareIdent{Name: hqNativeScaleParam} })
	lambda.Params = append(lambda.Params, hqNativeScaleParam)
	row.derivedAlias = hqNativeBoundsAlias
	row.derived = func(value func(string) Frag) Frag {
		scale := value(reduced.ScaleColumn)
		return Call("arrayMap",
			func(b *Builder) { _ = b.Expr(lambda) },
			value(indices.alias), Array(scale, scale, scale))
	}
	stages.reduce(row)
	bound.interp.bounds = hqNativeStaged{alias: hqNativeBoundsAlias}
	return &reduced, bound, published
}

// histogramQuantileNativeValueFrag returns the Frag rendering the
// per-row quantile-interpolation expression for the exp-histogram path,
// over the walk arrays and the interpolation bindings helpers names
// ([hqNativeBindInterpolation]). Structure parallels classic-histogram
// emission (nested if() chain so each edge case stays a flat branch with no
// CTE / CASE WHEN); a literal phi is rendered as an inline float literal —
// query-shape parameter, not user data — while a computed phi
// (h.PhiExpr != nil) renders the expression at every phi position with a
// leading `isNaN(phi) → nan` guard. Mirrors classic emission style.
func histogramQuantileNativeValueFrag(h *chplan.HistogramQuantileNative, helpers hqNativeHelperColumns) Frag {
	w := newHQNativeWriters(h, helpers)
	names := helpers.interp

	// `nan` / `-inf` / `inf` are CH-portable shape tokens, not data —
	// InlineLit would quote them, so they ride verbatim (the IfNonZero
	// precedent in builder.go).
	nan := verbatim("nan")
	negInf := verbatim("-inf")
	posInf := verbatim("inf")

	expr := func(e chplan.Expr) Frag { return func(b *Builder) { _ = b.Expr(e) } }
	negative := func(p func() Frag) Frag { return Lte(p(), w.nLen()) }
	zero := func(p func() Frag) Frag { return Eq(p(), Add(w.nLen(), InlineLit(1))) }

	// Exponential bucket (reference quantile.go): with the bucket's absolute
	// bounds read as the reference reads them, and each log2 and the exp2
	// computed as Go computes them,
	//
	//	positive: Exp2(log2(lower) + (log2(upper) - log2(lower)) * f)
	//	negative: -Exp2(log2(|upper|) + (log2(|lower|) - log2(|upper|)) * (1 - f))
	//
	// — one interpolation over the bounds the bindings hold,
	// negated on the negative side.
	bound := func(at int64) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{names.bounds.expr(), &chplan.LitInt{V: at}}}
	}
	share := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		&chplan.Binary{Op: chplan.OpLe, Left: helpers.idx.expr(), Right: helpers.nLen.expr()},
		&chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: 1}, Right: names.frac.expr()},
		names.frac.expr(),
	}}
	// clamped is the magnitude of a bucket's bound nearer zero. Reference
	// moves such a bound inside the zero bucket out to the threshold
	// (histogram.allFloatBucketIterator.Next), unless it is 0.
	clamped := func(at int64) chplan.Expr {
		if h.ZeroThresholdColumn == "" {
			return bound(at)
		}
		zt := func() chplan.Expr { return &chplan.ColumnRef{Name: h.ZeroThresholdColumn} }
		return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{
				Op:    chplan.OpAnd,
				Left:  &chplan.Binary{Op: chplan.OpGt, Left: bound(at), Right: &chplan.LitInt{V: 0}},
				Right: &chplan.Binary{Op: chplan.OpLt, Left: bound(at), Right: zt()},
			},
			zt(), bound(at),
		}}
	}
	exponential := expr(chplan.ExponentialInterpolationExpr(
		clamped(hqBoundLower), bound(hqBoundUpper), share,
	))
	sign := If(negative(w.idx), InlineLit(float64(-1)), InlineLit(float64(1)))
	// Zero bucket: linear interpolation across the clamped band, reference's
	// `bucket.Lower + (bucket.Upper-bucket.Lower)*fraction`. The band is the
	// clamped one, so a one-sided distribution never interpolates across
	// the half of `[-zt, +zt]` it cannot have observed — see zeroBandLower /
	// zeroBandUpper. Without a stored threshold the band is the point 0.
	zeroInterp := zeroBandOrigin()
	if h.ZeroThresholdColumn != "" {
		zeroInterp = Add(
			w.zeroBandLower(),
			Mul(Paren(Sub(w.zeroBandUpper(), w.zeroBandLower())), names.frac.frag()),
		)
	}
	// A bucket whose bound nearer zero underflowed to 0 touches zero, and
	// reference interpolates any bucket with Lower <= 0 <= Upper linearly:
	//
	//	positive [0, u]:  0 + (u - 0) * f
	//	negative [-u, 0]: -u + (0 - -u) * f
	touchesZero := Eq(expr(bound(hqBoundLower)), InlineLit(0))
	linear := Sub(
		Mul(expr(bound(hqBoundUpper)), names.frac.frag()),
		If(negative(w.idx), expr(bound(hqBoundUpper)), zeroBandOrigin()),
	)
	interpolated := Call("multiIf",
		zero(w.idx), zeroInterp,
		touchesZero, linear,
		Mul(sign, exponential))

	// Exhausted walk: no running count ever reached the rank, which the
	// index functions report with their "not found" sentinel 0. Reference
	// answers NaN there only when Sum is NaN (quantile.go's exhausted-walk
	// fallback to `bucket.Upper`, added for prometheus/prometheus#16578);
	// with a finite Sum it falls back to the upper bound of the bucket its
	// iterator was left sitting on, which is the LAST position that iterator
	// yielded — the top of the walk order going forward, the bottom of it
	// going backward (the edge position binding). An iterator that yielded
	// nothing at all leaves reference's `bucket` at its zero value, whose
	// Upper is 0.
	//
	// The rank the walk failed to reach is phi * rankBase either way, so the
	// arm is picked by phi alone here: the Sum-is-NaN override that also
	// forces the forward arm has already been answered above.
	edgePos := w.edgePos
	edgeBound := expr(bound(hqBoundEdge))
	upperEdge := If(negative(edgePos), Neg(expr(clamped(hqBoundEdge))), If(zero(edgePos), w.zeroBandUpper(), edgeBound))
	exhausted := If(w.sumIsNaN(), nan, If(w.emptyWalk(), zeroBandOrigin(), upperEdge))

	// Outer chain (`HistogramQuantile` and `bucketQuantile`'s domain guards
	// in Prometheus quantile.go). Out-of-domain
	// phi is checked OUTERMOST, above the empty-histogram case, matching
	// reference's own `q < 0` / `q > 1` / `h.Count == 0` order — cerberus
	// issue #2067. rankBase = 0 ranks against the histogram's STORED
	// Count rather than the bucket-derived total, so an empty histogram
	// answers NaN even when Sum is itself NaN (0 == 0). idx = 0 is the
	// index functions' "not found" sentinel: the walk exhausted every
	// bucket without reaching the rank, which happens whenever the stored
	// Count exceeds the buckets' combined reach — cerberus issues #2072
	// and #2405. phi == 0 and phi == 1 are IN domain and read the lowest /
	// highest populated bucket (w.idx), so they take the exhausted branch only
	// where phi == 1 walks forward, under a NaN Sum: the reference's rank is
	// then Count itself, which NaN observations put past every bucket.
	//
	//   if(phi < 0, -inf,
	//     if(phi > 1, inf,
	//       if(rankBase = 0 OR (isNaN(Sum) AND rankBase < 0 AND phi != 1), nan,
	//         if(phi != 0 AND (phi != 1 OR isNaN(Sum)) AND idx = 0, exhausted,   (allOf)
	//           interpolated))))
	//
	// ClickHouse parses the bare `inf` / `-inf` tokens as Float64.
	walked := allOf(Neq(w.phi(), InlineLit(0)), Or(Neq(w.phi(), InlineLit(1)), w.sumIsNaN()), Eq(w.idx(), InlineLit(0)))
	// A negative Count, as `h * -1` holds, is below every rank but that of
	// phi 1, and the reference caps the walk's count at it.
	belowRank := allOf(w.sumIsNaN(), Lt(w.rankBase(), InlineLit(0)), Neq(w.phi(), InlineLit(1)))
	core := If(Lt(w.phi(), InlineLit(0)), negInf,
		If(Gt(w.phi(), InlineLit(1)), posInf,
			If(Or(Eq(w.rankBase(), InlineLit(0)), belowRank), nan,
				If(walked, exhausted, interpolated))))

	if h.PhiExpr == nil {
		return core
	}
	// Computed phi can be NaN at runtime (PromQL `scalar()` over zero /
	// many series); every comparison branch evaluates false on NaN and
	// the interpolation would walk cum[0] — guard with a leading isNaN →
	// nan branch (Prom's bucketQuantile NaN-phi contract). The literal
	// path skips the wrapper so existing fixtures stay byte-stable.
	return If(Call("isNaN", w.phi()), nan, core)
}

// hqNativeWriters bundles the per-row sub-expression Frag builders the
// native quantile value fragment composes. Each field is a closure
// returning a fresh Frag so a sub-expression re-rendered at multiple
// positions (base / total / idx / fraction — all CSE-folded by CH)
// re-emits its own `?` placeholders, matching the legacy emitter's
// per-position re-emission.
type hqNativeWriters struct {
	phi           func() Frag
	buckets       func() Frag
	cum           func() Frag
	revCum        func() Frag
	rankBase      func() Frag
	sumIsNaN      func() Frag
	idx           func() Frag
	runningCount  func() Frag
	rebasedRank   func() Frag
	nLen          func() Frag
	pLen          func() Frag
	zt            func() Frag
	zeroBandLower func() Frag
	zeroBandUpper func() Frag
	fraction      func() Frag
	// armSelectFiniteSum picks between a forward-arm and a backward-arm
	// rendering for a row whose Sum is already known not to be NaN.
	armSelectFiniteSum func(fwd, rev Frag) Frag
	firstPopulated     func() Frag
	lastPopulated      func() Frag
	firstIterated      func() Frag
	lastIterated       func() Frag
	edgePos            func() Frag
	emptyWalk          func() Frag
}

// zeroBandOrigin is the float-zero the one-sided zero-band clamp
// collapses an edge onto. `0.` rides verbatim rather than through
// InlineLit for the same reason w.zt() does when the schema persists no
// zero_threshold: InlineLit canonicalises the value to the integer `0`,
// and mixing it into the band arithmetic makes ClickHouse reconcile
// Int64 against Float64 inside a single if() branch pair. It is a
// CH-portable shape token, not data.
func zeroBandOrigin() Frag { return verbatim("0.") }

// reverseWalkPhi is the phi at which reference Prometheus's rank walk
// flips from the forward bucket iterator to the reverse one
// (promql/quantile.go's `if math.IsNaN(h.Sum) || q < 0.5`).
// Walking in from the nearer end keeps the accumulated rank small, so
// the subtraction that rebases it into the stop bucket loses fewer
// significant digits.
//
// Reference also takes the forward arm whenever the histogram's Sum is
// NaN, because NaN observations inflate h.Count without landing in any
// bucket — a reverse walk cannot find a percentile whose mass sits
// outside every bucket. See w.rankBase / w.sumIsNaN below: the rank
// walk ranks against the histogram's own stored Count (chplan's
// CountColumn) rather than a bucket-derived total, and w.idx()'s
// direction choice carries the same Sum-is-NaN override reference
// applies (cerberus issue #2072).
const reverseWalkPhi = 0.5

// attachHQNativeRankWalk fills in the rank-walk half of a
// [hqNativeWriters]: the two directional stop-index searches, the running
// count each of them accumulates, and the rebased rank that becomes the
// interpolation fraction's numerator. It is a separate function from
// [newHQNativeWriters] only because the two halves together outgrow one
// readable body; every closure here reads the bucket-geometry writers the
// caller has already set, and the caller reads w.fraction back out.
func attachHQNativeRankWalk(w *hqNativeWriters, h *chplan.HistogramQuantileNative, helpers hqNativeHelperColumns) {
	// rankWalk renders `<fn>(c -> <cmp>, <running>)`, the shape both walk
	// arms share — they differ only in which running-count array they
	// scan, from which end, and with which per-element comparison.
	// Computed phi: wrap the lambda predicate as `(if(<cmp>, 1, 0) = 1)` —
	// CH 24.8 rejects a scalar subquery anywhere in the index function's
	// argument tree with ILLEGAL_COLUMN (see the classic emitter for the
	// full rationale). The literal path keeps the bare comparison
	// (byte-stable fixtures).
	rankWalk := func(fn string, running, cmp Frag) Frag {
		pred := cmp
		if h.PhiExpr != nil {
			pred = Paren(Eq(If(cmp, InlineLit(1), InlineLit(0)), InlineLit(1)))
		}
		return Call(fn, Lambda1("c", pred), running)
	}
	// Forward arm: stop on the first bucket whose cumulative count from
	// the BOTTOM reaches rank = phi * rankBase. Ranking against rankBase
	// (the stored Count) rather than the bucket-derived total is what lets
	// this arm answer "not found" (arrayFirstIndex returns 0) when a
	// NaN-observation histogram's rank exceeds every bucket's reach — see
	// the outer chain's idx = 0 branch.
	fwdIdx := func() Frag {
		return rankWalk("arrayFirstIndex", w.cum(),
			Gte(BareIdent("c"), Paren(Mul(w.phi(), w.rankBase()))))
	}
	// Backward arm: reference accumulates from the TOP and stops on the
	// first bucket at which that running count reaches
	// rank = (1 - phi) * rankBase. revCum[i] IS that running count once
	// the walk has descended to position i, so — revCum being
	// non-increasing in i — the bucket reference stops on is the LAST
	// position whose running count still reaches the rank.
	//
	// The running count is accumulated top-down rather than derived as
	// `total - cum[i-1]`. Those are equal in exact arithmetic, and while
	// the bucket counts are the table's own integers they are equal in
	// floating point too. They are NOT equal once a rate()/increase()
	// window fold has multiplied every bucket by an extrapolation factor:
	// the subtraction then cancels away low-order bits and lands a few
	// ULPs off reference's accumulated value, which moves an EXACT rank
	// tie one bucket down. Across the zero bucket that is a sign flip in
	// the answer, so this arm accumulates in reference's own direction
	// and order and reproduces its running count bit for bit.
	//
	// Keeping the result in the same walk coordinates as the forward arm
	// means every downstream region / interpolation branch reads one
	// index with no remapping.
	revIdx := func() Frag {
		return rankWalk("arrayLastIndex", w.revCum(),
			Gte(BareIdent("c"), Paren(Mul(Paren(Sub(InlineLit(1), w.phi())), w.rankBase()))))
	}
	// armSelect picks between the forward arm's and the backward arm's
	// rendering of one quantity, under exactly the condition reference
	// Prometheus branches on (`math.IsNaN(h.Sum) || q < 0.5`). Every
	// per-arm quantity — the stop index, the running count, the rebased
	// rank — routes through it, so the three can never disagree about
	// which arm this row is on. Reference forces the forward arm whenever
	// Sum is NaN regardless of phi, so that override is checked before
	// the phi-based choice on both the literal and computed paths: a
	// literal phi >= reverseWalkPhi still needs a runtime branch because
	// Sum-is-NaN is per-ROW data, not query shape.
	armSelect := func(fwd, rev Frag) Frag {
		if h.PhiExpr == nil {
			if h.Phi < reverseWalkPhi {
				return fwd
			}
			return If(w.sumIsNaN(), fwd, rev)
		}
		return If(
			Or(w.sumIsNaN(), Lt(w.phi(), InlineLit(reverseWalkPhi))),
			fwd,
			rev,
		)
	}
	// armSelectFiniteSum makes the same choice for a row whose Sum is
	// already known NOT to be NaN, so the Sum-is-NaN half of reference's
	// condition is settled and only phi decides. Its one caller is the
	// exhausted-walk fallback, which sits below reference's own
	// `if count < rank { if math.IsNaN(h.Sum) { return NaN } }` guard.
	w.armSelectFiniteSum = func(fwd, rev Frag) Frag {
		if h.PhiExpr == nil {
			if h.Phi < reverseWalkPhi {
				return fwd
			}
			return rev
		}
		return If(Lt(w.phi(), InlineLit(reverseWalkPhi)), fwd, rev)
	}
	// idx: the direction-selected stop index (see the file header,
	// step 4).
	w.idx = func() Frag {
		if helpers.idx != nil {
			return helpers.idx.frag()
		}
		if h.PhiExpr != nil {
			return Call("multiIf",
				Eq(w.phi(), InlineLit(0)), w.firstPopulated(),
				allOf(Eq(w.phi(), InlineLit(1)), Not(w.sumIsNaN())), w.lastPopulated(),
				armSelect(fwdIdx(), revIdx()))
		}
		switch h.Phi {
		case 0:
			return w.firstPopulated()
		case 1:
			return If(w.sumIsNaN(), fwdIdx(), w.lastPopulated())
		default:
			return armSelect(fwdIdx(), revIdx())
		}
	}
	// runningCount is reference Prometheus's `count` accumulator AT the
	// bucket its rank walk broke on: the running total the walk had
	// reached, in the walk's own direction, INCLUDING the stop bucket.
	// That is cum[idx] on the forward arm and revCum[idx] on the backward
	// one, each accumulated in reference's own order (see w.revCum).
	//
	// `least(..., rankBase)` is reference's own clamp
	// (quantile.go, "Due to numerical inaccuracies, we could end
	// up with a higher count than h.Count"): the accumulated total can
	// drift a few ULPs above the stored Count once a rate()/increase()
	// window fold has scaled every bucket, and reference caps it before
	// rebasing the rank. Skipping the clamp would push the fraction past
	// 1 for a phi that lands in the topmost bucket.
	//
	// The walk's "not found" sentinel idx = 0 indexes element 0 of the
	// array, which ClickHouse answers with the element type's default,
	// so this evaluates to 0 there. That row's answer comes from the outer
	// chain's exhausted-walk branch, which reads a bucket EDGE and never
	// reads the fraction.
	//
	// The cast holds the whole rebasing in the Float64 reference does it
	// in. A bare-selector plan reads the bucket arrays straight off the
	// table as Array(UInt64), so `count - buckets[idx]` below would be
	// UInt64 arithmetic — and while the walk's own construction puts
	// cum[idx] at or above buckets[idx], the clamp above can pull it below
	// for a row whose stored Count is smaller than one of its own buckets.
	// UInt64 wraps there; Float64 gives reference's negative.
	w.runningCount = func() Frag {
		return Call("toFloat64", Call("least",
			armSelect(Subscript(w.cum(), w.idx()), Subscript(w.revCum(), w.idx())),
			w.rankBase()))
	}
	// rebasedRank is reference's `rank` after it has been rebased into
	// the stop bucket — the fraction's NUMERATOR (quantile.go's `rank`
	// rebase):
	//
	//	forward:  rank -= count - bucket.Count
	//	backward: rank  = count - rank
	//
	// Both are written against the running count the walk itself
	// accumulated, never against the OTHER direction's array. The two
	// forms are algebraically interchangeable — substituting
	// count = total - cum[idx-1] turns the backward one into
	// `phi*total - cum[idx-1]`, which is what cerberus emitted for both
	// arms until cerberus issue #2403 — but they are NOT interchangeable
	// in floating point. Deriving the numerator from the opposite
	// direction's cumulative array cancels away low-order bits, and once
	// a rate()/increase() window fold has multiplied every bucket by one
	// extrapolation factor those bits are the difference between a
	// fraction of 0.9999999999999991 and one of 1.0000000000000004 — a
	// stop bucket's own edge crossed from the inside or from the outside.
	// Reference's own two forms also make the fraction structurally
	// bounded: the walk broke because count >= rank, so the backward
	// numerator cannot go negative, and it did not break one bucket
	// earlier, so neither numerator can exceed the stop bucket's count.
	w.rebasedRank = func() Frag {
		stopCount := Subscript(w.buckets(), w.idx())
		return armSelect(
			Sub(Paren(Mul(w.phi(), w.rankBase())), Paren(Sub(w.runningCount(), stopCount))),
			Sub(w.runningCount(), Paren(Mul(Paren(Sub(InlineLit(1), w.phi())), w.rankBase()))),
		)
	}
}

func newHQNativeWriters(h *chplan.HistogramQuantileNative, helpers hqNativeHelperColumns) hqNativeWriters {
	pbc := h.PositiveBucketCountsColumn
	nbc := h.NegativeBucketCountsColumn
	zc := h.ZeroCountColumn
	zt := h.ZeroThresholdColumn
	countCol := h.CountColumn
	sumCol := h.SumColumn
	var w hqNativeWriters

	// phi: the computed expression when PhiExpr is set (typically a
	// scalar subquery — CH folds it as a constant), the inline literal
	// (InlineLit float == formatFloat) otherwise.
	w.phi = func() Frag {
		if h.PhiExpr != nil {
			return func(b *Builder) { _ = b.Expr(h.PhiExpr) }
		}
		return InlineLit(h.Phi)
	}
	// buckets = arrayConcat(
	//             arrayReverse(NegativeBucketCounts),
	//             [ZeroCount],
	//             PositiveBucketCounts).
	// The single walk order every index in this file is expressed in.
	// arrayReverse on an empty array yields [], so the walk collapses to
	// the positive-only shape when NegativeBucketCounts is empty.
	w.buckets = func() Frag {
		return Call("arrayConcat", Call("arrayReverse", helpers.field(nbc)), Array(helpers.field(zc)), helpers.field(pbc))
	}
	w.cum = func() Frag {
		return Call("arrayCumSum", w.buckets())
	}
	// revCum is the bucket array accumulated from the TOP:
	// revCum[i] = sum(buckets[i..n]), the count at or above position i.
	// It is the backward arm's running count, and it is ACCUMULATED
	// rather than derived from cum by subtraction so that its rounding
	// matches reference Prometheus's own reverse iterator bit for bit —
	// see revIdx below.
	w.revCum = func() Frag {
		return Call("arrayReverse", Call("arrayCumSum", Call("arrayReverse", w.buckets())))
	}
	// rankBase is the histogram's own stored Count — what reference
	// Prometheus's rank walk ranks against (quantile.go), as opposed to
	// a total re-derived from the bucket arrays. The two agree whenever
	// Sum is finite; they diverge only for a histogram that counted NaN
	// observations, which inflate Count without landing in any bucket
	// (cerberus issue #2072).
	w.rankBase = func() Frag { return helpers.field(countCol) }
	// sumIsNaN reports whether this row's stored Sum is NaN — reference's
	// marker for "counted an observation that fell in no bucket" and the
	// condition that forces the forward rank walk regardless of phi.
	w.sumIsNaN = func() Frag { return Call("isNaN", helpers.field(sumCol)) }
	attachHQNativeRankWalk(&w, h, helpers)
	length := func(staged *hqNativeStaged, column string) func() Frag {
		return func() Frag {
			if staged != nil {
				return staged.frag()
			}
			return Call("length", helpers.field(column))
		}
	}
	w.nLen = length(helpers.nLen, nbc)
	w.pLen = length(helpers.pLen, pbc)
	// first / last position the reference all-bucket iterator YIELDS, in the
	// same concatenated walk order every index in this file is expressed in.
	// These are the ARRAY ends, not the populated ones w.firstPopulated /
	// w.lastPopulated find: reference's iterator yields an explicitly stored
	// zero-count exponential bucket like any other, and the rank loop's
	// `if bucket.Count == 0 { continue }` skips it only AFTER assigning it to
	// `bucket`. The one bucket the iterator can withhold is the zero bucket,
	// which it emits only when ZeroCount > 0
	// (histogram.allFloatBucketIterator.Next).
	w.lastIterated = func() Frag {
		return If(
			Gt(w.pLen(), InlineLit(0)),
			Add(Add(w.nLen(), InlineLit(1)), w.pLen()),
			If(Gt(helpers.field(zc), InlineLit(0)), Add(w.nLen(), InlineLit(1)), w.nLen()),
		)
	}
	// Position 1 is the most-negative bucket when the histogram has one and
	// the zero bucket otherwise; with neither, the walk starts at the first
	// positive bucket, which sits at position 2 since nlen is 0 there.
	w.firstIterated = func() Frag {
		return If(
			Or(Gt(w.nLen(), InlineLit(0)), Gt(helpers.field(zc), InlineLit(0))),
			InlineLit(1),
			InlineLit(2),
		)
	}
	// edgePos is the position reference's iterator is left on by a walk that
	// exhausts every bucket with a finite Sum.
	w.edgePos = func() Frag { return w.armSelectFiniteSum(w.lastIterated(), w.firstIterated()) }
	// emptyWalk: the iterator yields no bucket at all — both bucket arrays
	// empty and the zero bucket unpopulated. Reference's `bucket` variable is
	// then still its zero value, whose Upper is 0. Reachable with a non-zero
	// Count: a histogram that observed only +Inf counts the observation
	// without landing it in any bucket.
	w.emptyWalk = func() Frag {
		return allOf(
			Eq(w.nLen(), InlineLit(0)),
			Eq(w.pLen(), InlineLit(0)),
			Eq(helpers.field(zc), InlineLit(0)),
		)
	}
	// first / last POPULATED position in the same concatenated walk order
	// `cum` uses, so they index into the identical bucket geometry the
	// interpolation branches read. Reference Prometheus's rank walk skips
	// empty buckets, so a saturating phi (0 / 1) must land on a bucket an
	// observation actually fell in — not on an array end that may be a
	// trailing or leading zero.
	populated := func(fn string) func() Frag {
		return func() Frag {
			return Call(fn, Lambda1("c", Gt(BareIdent("c"), InlineLit(0))), w.buckets())
		}
	}
	w.firstPopulated = populated("arrayFirstIndex")
	w.lastPopulated = populated("arrayLastIndex")
	// Zero-bucket upper edge. With a configured ZeroThreshold column the
	// edge is the stored per-row value; an empty column name means the
	// physical schema doesn't persist the OTLP zero_threshold (the
	// upstream OTel-CH DDL doesn't) and the zero bucket collapses to a
	// point at 0 — emitted as the CH-portable shape token `0.`.
	w.zt = func() Frag {
		if zt == "" {
			return zeroBandOrigin()
		}
		return helpers.field(zt)
	}
	// The zero bucket's band edges, with reference Prometheus's
	// one-sided clamp applied (promql/quantile.go):
	//
	//	if !h.UsesCustomBuckets() && bucket.Lower < 0 && bucket.Upper > 0 {
	//	    case len(NegativeBuckets) == 0 && len(PositiveBuckets) > 0:
	//	        bucket.Lower = 0
	//	    case len(PositiveBuckets) == 0 && len(NegativeBuckets) > 0:
	//	        bucket.Upper = 0
	//	}
	//
	// The zero bucket nominally spans `[-ZeroThreshold, +ZeroThreshold]`,
	// but a distribution with no negative buckets recorded nothing below
	// zero, so its zero bucket starts AT zero; the mirror holds for a
	// distribution with no positive buckets. Without the clamp every phi
	// in the lower half of a positive-only histogram's zero bucket
	// answers negative.
	//
	// The predicates read the ARRAY LENGTHS, not "has a non-zero count",
	// because that is what the reference switch tests: an explicitly
	// stored run of zero counts is a bucket span the distribution
	// declares, and it keeps the band two-sided upstream too.
	//
	// When the schema persists no zero_threshold, w.zt() is already the
	// constant 0 and both clamps collapse to it — the band is a point at
	// zero either way, which is why this divergence is invisible on the
	// default OTel-CH exp-histogram DDL.
	w.zeroBandLower = func() Frag {
		return If(
			allOf(Eq(w.nLen(), InlineLit(0)), Gt(w.pLen(), InlineLit(0))),
			zeroBandOrigin(),
			Neg(w.zt()),
		)
	}
	w.zeroBandUpper = func() Frag {
		return If(
			allOf(Eq(w.pLen(), InlineLit(0)), Gt(w.nLen(), InlineLit(0))),
			zeroBandOrigin(),
			w.zt(),
		)
	}
	// fraction = rebasedRank / bucketCount(idx), both in the rank-walk stop
	// bucket.
	w.fraction = func() Frag {
		return Div(
			Paren(w.rebasedRank()),
			Subscript(w.buckets(), w.idx()),
		)
	}

	return w
}
