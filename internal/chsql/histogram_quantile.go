package chsql

import (
	"fmt"
	"math"

	"github.com/tsouza/cerberus/internal/chplan"
)

// Helper columns the classic-bucket emission materialises, one per
// derived-query stage, so ClickHouse evaluates each array walk once per
// row instead of once per use site.
//
// The interpolation reads the Float64-cast bucket array, the coalesced
// bound array, the prepared cumulative ladder, the observation total
// and the rank-walk stop index between four and eight times each. Left
// inline, every one of those references re-renders the whole underlying
// expression tree and the query only stays affordable because
// ClickHouse's query analyzer folds the repeats into a single
// evaluation. That fold is not a guarantee the emitter is entitled to:
// the analyzer can be switched off per query (see
// internal/engine/query_settings_rules.go), and with it off the
// repeated `arrayMap` / `arrayCumSum` / `arrayFirstIndex` walks are
// evaluated for real — the exact shape that exhausted the server's
// memory limit on the native (exponential) quantile path. Materialising
// each quantity into its own stage makes the single evaluation a
// property of the emitted SQL rather than of an optimiser setting.
const (
	hqClassicKeptMaskColumn     = "_cerb_hqc_kept_mask"
	hqClassicBucketsColumn      = "_cerb_hqc_buckets"
	hqClassicBoundsColumn       = "_cerb_hqc_bounds"
	hqClassicLadderColumn       = "_cerb_hqc_ladder"
	hqClassicCumColumn          = "_cerb_hqc_cum"
	hqClassicObservationsColumn = "_cerb_hqc_observations"
	hqClassicIdxColumn          = "_cerb_hqc_idx"
	hqClassicLowerIdxColumn     = "_cerb_hqc_lower_idx"
	hqClassicUpperIdxColumn     = "_cerb_hqc_upper_idx"
	hqClassicLowerRankColumn    = "_cerb_hqc_lower_rank"
	hqClassicUpperRankColumn    = "_cerb_hqc_upper_rank"
	hqClassicStageColumn        = "_cerb_hqc_stage"
)

// hqClassicHelperColumns names the already-materialised helper columns a
// writer set may read instead of re-deriving. An empty field means the
// quantity has not been staged yet and the writer renders it inline —
// which is what each materialising stage itself needs, since a stage can
// only read the columns the stages beneath it produced.
type hqClassicHelperColumns struct {
	keptMask     string
	buckets      string
	bounds       string
	ladder       string
	cum          string
	observations string
	idx          string
	lowerRank    string
	upperRank    string
}

// emitHistogramQuantile renders a chplan.HistogramQuantile against the
// OTel-CH classic histogram schema (parallel BucketCounts × ExplicitBounds
// arrays per row): Prometheus's BucketQuantile, or its BucketFraction when
// the node carries Fraction.
//
// The ladder is prepared once, in BucketQuantile's own order
// (promql/quantile.go): the bounds are coalesced, then the cumulative
// ladder is repaired by ensureMonotonicAndIgnoreSmallDeltas, and the
// observation total is read off its top rung. classicLadderStages builds
// that preparation; the rank walk and interpolation read it as plain
// columns:
//
//  1. target = phi * observations — the desired cumulative-count cutoff.
//  2. idx — the 1-based bucket index whose cumulative first reaches
//     target, as BucketQuantile's sort.Search finds it (rankSearch: a
//     first-index scan on a non-negative ladder, the bisection itself on
//     a signed one). When no rung below the last does, idx is
//     length(cum), the trailing +Inf rung.
//  3. Linear interpolation between the bucket's lower and upper bounds
//     using the cumulative counts at each edge. The lower edge of bucket
//     1 is (bound=0, cum=0); subsequent buckets read from ExplicitBounds
//     and cum at idx-1. The trailing +Inf bucket (idx == length(cum))
//     returns the highest explicit bound — matching upstream Prometheus.
//
// BucketQuantile's guards come in its order: a phi outside [0, 1] (or
// NaN) answers before the ladder is read at all, then a histogram with no
// observations answers NaN, and only then does the rank walk run.
//
// The outer QueryBuilder projects the GroupBy columns aliased per
// GroupByAliases, then the answer as the `Value` column, matching the
// Sample contract the lowering's wrapping Project consumes.
func (e *emitter) emitHistogramQuantile(h *chplan.HistogramQuantile) error {
	if h.UseNativeQuantileAggregate {
		if h.Fraction != nil {
			return fmt.Errorf("%w: HistogramQuantile.Fraction with UseNativeQuantileAggregate", ErrUnsupported)
		}
		return e.emitHistogramQuantileRankWalkNative(h)
	}
	prepared, resolved, helpers, err := e.classicLadderStages("HistogramQuantile", h)
	if err != nil {
		return err
	}
	h = resolved

	var sb *QueryBuilder
	var value Frag
	if h.Fraction != nil {
		// Each bound's rank-walk stop index, then its interpolated rank,
		// which reads the index several times.
		w := newHQClassicWriters(h, helpers)
		indexed := NewQuery().
			Select(
				Star(),
				As(w.fractionIdx(h.Fraction.Lower), hqClassicLowerIdxColumn),
				As(w.fractionIdx(h.Fraction.Upper), hqClassicUpperIdxColumn),
			).
			From(Subquery(prepared.query))
		lower, _, _ := hqScalar(h.Fraction.Lower)
		upper, _, _ := hqScalar(h.Fraction.Upper)
		ranked := NewQuery().
			Select(
				Star(),
				As(w.fractionRank(lower, Col(hqClassicLowerIdxColumn)), hqClassicLowerRankColumn),
				As(w.fractionRank(upper, Col(hqClassicUpperIdxColumn)), hqClassicUpperRankColumn),
			).
			From(prepared.materialize(indexed, hqClassicLowerIdxColumn, hqClassicUpperIdxColumn))
		helpers.lowerRank, helpers.upperRank = hqClassicLowerRankColumn, hqClassicUpperRankColumn
		sb, value = NewQuery().From(Subquery(ranked)), histogramFractionValueFrag(h, helpers)
	} else {
		// The rank-walk stop index, which needs both the ladder and the
		// total (target = phi * observations).
		indexed := NewQuery().
			Select(Star(), As(newHQClassicWriters(h, helpers).idx(), hqClassicIdxColumn)).
			From(Subquery(prepared.query))
		helpers.idx = hqClassicIdxColumn
		sb, value = NewQuery().From(prepared.materialize(indexed, hqClassicIdxColumn)), histogramQuantileValueFrag(h, helpers)
	}
	for i, g := range h.GroupBy {
		expr := g
		alias := ""
		if i < len(h.GroupByAliases) {
			alias = h.GroupByAliases[i]
		}
		sb.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, alias)
	}
	sb.SelectAs(value, "Value")
	return e.emitSelect(sb)
}

// hqClassicPrepared is the ladder preparation classicLadderStages stages:
// the query whose rows carry it, and the columns each row carries — the
// input row's own, then every helper column, in stage order.
type hqClassicPrepared struct {
	query *QueryBuilder
	row   chplan.Schema
}

// materialize makes stage — a query over the prepared rows that adds the
// named columns — an execution boundary (hqClassicBoundary) joined on the
// added columns, so its consumers read every prepared and added column as a
// value computed once. With no added column, stage is the prepared query
// itself, and the boundary joins on the observation total every kernel's
// guards read, which is computed off the repaired ladder.
//
// Without the boundary ClickHouse folds the stages into the consumer's
// expression, and its short-circuit evaluation then computes each array walk
// separately inside every if() branch that reads it: the repair fold and the
// rank search run once per branch rather than once per row.
func (p hqClassicPrepared) materialize(stage *QueryBuilder, added ...string) Frag {
	joinOn := added
	if len(joinOn) == 0 {
		joinOn = []string{hqClassicObservationsColumn}
	}
	return hqClassicBoundary(stage, p.rowWith(added), joinOn)
}

// hqClassicBoundary makes stage, whose rows carry row, an execution boundary:
// an ARRAY JOIN of a singleton tuple of the joinOn columns. Every other column
// of row rides through the join as one of its replicated columns, and the
// joined ones are read back off the tuple, so the derived query answers row's
// columns, each computed once beneath the join. A consumer of a joined column
// stays above the join.
//
// Only the joined columns are packed into the tuple. A column read back off
// an ARRAY JOIN tuple leaves a range result's series-order sort holding far
// more memory per row than the same column replicated through the join, so
// the label map and the bucket arrays ride through as replicated columns.
func hqClassicBoundary(stage *QueryBuilder, row chplan.Schema, joinOn []string) Frag {
	joinedAt := make(map[string]int, len(joinOn))
	values := make([]Frag, len(joinOn))
	for i, name := range joinOn {
		joinedAt[name] = i + 1
		values[i] = Col(name)
	}
	joined := NewQuery()
	unpacked := NewQuery()
	for _, column := range row.Columns {
		if at, ok := joinedAt[column.Name]; ok {
			unpacked.Select(As(TupleIndex(Col(hqClassicStageColumn), at), column.Name))
			continue
		}
		joined.Select(Col(column.Name))
		unpacked.Select(Col(column.Name))
	}
	joined.Select(As(Call("arrayJoin", Array(Call("tuple", values...))), hqClassicStageColumn)).From(Subquery(stage))
	return Subquery(unpacked.From(Subquery(joined)))
}

// rowWith returns p's row followed by one column per added name.
func (p hqClassicPrepared) rowWith(added []string) chplan.Schema {
	row := chplan.Schema{Columns: append([]chplan.Column(nil), p.row.Columns...)}
	for _, name := range added {
		row.Columns = append(row.Columns, chplan.Column{Name: name})
	}
	return row
}

// classicLadderStages resolves h's bucket columns off its input and stages
// the ladder preparation every classic-bucket kernel reads — the
// interpolating quantile, the native rank-walk aggregate, the plural
// quantiles and the fraction — so each reads one preparation rather than
// a copy of it. owner names the plan node in error messages. It returns
// the prepared rows, h with its bucket columns resolved, and the helper set
// naming the prepared columns.
//
// The stages follow BucketQuantile (promql/quantile.go) in order:
//
//  1. the coalescing keep mask over ExplicitBounds and the Float64 cast
//     of BucketCounts, which read only base columns;
//  2. the coalesced bounds and the coalesced cumulative ladder;
//  3. ensureMonotonicAndIgnoreSmallDeltas over that ladder, for a quantile
//     only: BucketFraction reads the coalesced ladder unrepaired;
//  4. the observation total, the top rung of the ladder stage 3 left.
//
// Each kernel puts its own execution boundary (hqClassicPrepared.materialize)
// above these stages, beneath the if() branches that read them.
func (e *emitter) classicLadderStages(owner string, h *chplan.HistogramQuantile) (hqClassicPrepared, *chplan.HistogramQuantile, hqClassicHelperColumns, error) {
	if h.Input == nil {
		return hqClassicPrepared{}, nil, hqClassicHelperColumns{}, fmt.Errorf("%w: %s.Input is nil", ErrUnsupported, owner)
	}
	counts, err := histogramFieldChildColumn(owner, h.Input, chplan.HistogramFieldBucketCounts, false)
	if err != nil {
		return hqClassicPrepared{}, nil, hqClassicHelperColumns{}, err
	}
	bounds, err := histogramFieldChildColumn(owner, h.Input, chplan.HistogramFieldExplicitBounds, false)
	if err != nil {
		return hqClassicPrepared{}, nil, hqClassicHelperColumns{}, err
	}
	resolved := *h
	resolved.BucketCountsColumn = counts
	resolved.ExplicitBoundsColumn = bounds
	h = &resolved
	sub, err := e.subqueryFrag(h.Input)
	if err != nil {
		return hqClassicPrepared{}, nil, hqClassicHelperColumns{}, err
	}

	// The input is itself a boundary, joined on the two bucket columns every
	// stage reads. Without it ClickHouse merges the input's own projection
	// into the first stage's expressions, and a producer that builds the
	// bucket arrays in a row-dependent if() (the bare selector's per-rung
	// ladder) has them computed again for each reading.
	//
	// The first stage reads only the input's own columns; its boundary,
	// joined on the two columns it adds, computes them once beneath it.
	raw := newHQClassicWriters(h, hqClassicHelperColumns{})
	input := hqClassicPrepared{row: h.Input.RowType()}
	scannedAdded := []string{hqClassicKeptMaskColumn, hqClassicBucketsColumn}
	scanned := NewQuery().
		Select(
			Star(),
			As(raw.keptBoundMask(), hqClassicKeptMaskColumn),
			As(raw.buckets(), hqClassicBucketsColumn),
		).
		From(hqClassicBoundary(NewQuery().Select(Star()).From(sub), input.row, []string{counts, bounds}))

	helpers := hqClassicHelperColumns{keptMask: hqClassicKeptMaskColumn, buckets: hqClassicBucketsColumn}
	coalescing := newHQClassicWriters(h, helpers)
	coalesced := NewQuery().
		Select(
			Star(),
			As(coalescing.bounds(), hqClassicBoundsColumn),
			As(coalescing.ladder(), hqClassicLadderColumn),
		).
		From(hqClassicBoundary(scanned, input.rowWith(scannedAdded), scannedAdded))
	helpers.bounds, helpers.ladder = hqClassicBoundsColumn, hqClassicLadderColumn

	ladder := coalesced
	if h.Fraction == nil {
		ladder = NewQuery().
			Select(Star(), As(newHQClassicWriters(h, helpers).cum(), hqClassicCumColumn)).
			From(Subquery(coalesced))
		helpers.cum = hqClassicCumColumn
	} else {
		helpers.cum = hqClassicLadderColumn
	}

	counted := NewQuery().
		Select(Star(), As(newHQClassicWriters(h, helpers).observations(), hqClassicObservationsColumn)).
		From(Subquery(ladder))
	helpers.observations = hqClassicObservationsColumn

	// The row a boundary carries: the input's own columns and the helpers
	// the kernels read past the boundary. The keep mask and, once repaired,
	// the unrepaired ladder are spent by then; carrying them would only copy
	// their arrays.
	carried := []string{hqClassicBucketsColumn, hqClassicBoundsColumn, helpers.cum, hqClassicObservationsColumn}
	return hqClassicPrepared{query: counted, row: input.rowWith(carried)}, h, helpers, nil
}

// histogramQuantileValueFrag returns the Frag that renders the per-row
// quantile-interpolation expression. A literal phi is rendered as an
// inline float literal (query-shape parameter, mirrors
// holtWintersValueFrag's sf / tf treatment); a computed phi
// (h.PhiExpr != nil) renders the expression — typically a scalar
// subquery, which CH evaluates once and folds as a constant — at every
// phi position. hqPhiDomain answers a phi outside [0, 1] ahead of the
// rest. Bound user data lives on the wrapping Filter / Project, not on
// the per-row arithmetic.
//
// helpers names the derived-query columns the caller already
// materialised; an empty set renders every quantity inline, which is the
// shape the materialising stages and the unit tests ask for.
//
// The expression is structured as nested if(...) clauses so the
// edge-case branches stay inlined (no CASE WHEN, no CTEs) — keeps the
// query shape stable for CH's planner.
func histogramQuantileValueFrag(h *chplan.HistogramQuantile, helpers hqClassicHelperColumns) Frag {
	w := newHQClassicWriters(h, helpers)

	// `nan` / `0.0` are CH-portable shape tokens, not data: InlineLit
	// would render `nan` as the quoted string `'nan'` and `0.0` as the
	// canonicalised `0`, so they ride verbatim (the same posture as
	// IfNonZero's `0.0` fallback in builder.go).
	nan := verbatim("nan")
	zeroF := verbatim("0.0")
	highestBound := Subscript(w.bounds(), Call("length", w.bounds())) // coalesced ExplicitBounds' last entry

	// Lower-edge selectors branch on idx = 1 → 0.0, else the [idx-1]
	// lookup. bound_lo / cum_lo per the interpolation below.
	boundLo := func() Frag { return If(Eq(w.idx(), InlineLit(1)), zeroF, w.boundAt(true)) }
	cumLo := func() Frag { return If(Eq(w.idx(), InlineLit(1)), zeroF, w.cumAt(true)) }

	// Interpolation:
	//   bound_lo + (bound_hi - bound_lo) * (target - cum_lo) / (cum_hi - cum_lo)
	// bound_hi = ExplicitBounds[idx]; cum_hi = cum[idx]; target = phi *
	// observations. The grouping parens match the legacy emitter exactly:
	//   (bound_lo + (bound_hi - bound_lo) * (((target) - cum_lo) / (cum_hi - cum_lo)))
	//
	// Prometheus divides the rank offset before multiplying by the bucket width.
	// Keeping that order preserves its Float64 rounding for rate-derived counts.
	interp := Paren(
		Add(
			boundLo(),
			Mul(
				Paren(Sub(w.boundAt(false), boundLo())),
				Paren(Div(
					Paren(Sub(w.target(), cumLo())),
					Paren(Sub(w.cumAt(false), cumLo())),
				)),
			),
		),
	)

	// if(idx = length(cum) AND hasOverflowRung, highest_bound, <interp>) —
	// the +Inf bucket (only the trailing bucket crosses target) returns
	// the highest explicit bound.
	//
	// hasOverflowRung guards this against a row whose BucketCounts is the
	// SAME length as ExplicitBounds — the OTel-canonical shape always
	// carries one more count than bound (the overflow rung above the
	// highest boundary, folded in unconditionally by
	// classicBucketMergeRunsExpr on the cumulative path too), but the
	// corpus also seeds the equal-length shape that simply omits it (see
	// readSeededClassicHistograms). There idx landing on the LAST rung is
	// the highest FINITE bucket, not an overflow one beyond it — its
	// upper bound still has a real predecessor to interpolate from, and
	// short-circuiting to highestBound skips that interpolation and
	// answers with the raw bound instead of Prometheus's own
	// bucketQuantile result. cumCount != boundCount is exactly the
	// "genuine overflow rung present" test.
	//
	// Nested inside the else: upstream's `b == 0 && buckets[0].UpperBound
	// <= 0` short-circuit. The interpolation below assumes the first
	// bucket spans `(0, ExplicitBounds[1]]`, which is only a bucket when
	// that bound is positive. OTel permits negative and zero explicit
	// bounds, and there the assumed lower edge sits ABOVE the upper one:
	// interpolating across `[0, -10]` walks a negative-width interval and
	// answers with a number no observation could have produced. Upstream
	// returns the bound itself, so every rank landing in that bucket
	// reports its upper edge. The branch order matches BucketQuantile's
	// switch exactly — a lone +Inf bucket satisfies both predicates and
	// upstream resolves it as the trailing bucket.
	lowestBound := Subscript(w.bounds(), InlineLit(1))
	firstBucketNonPositive := hqAllOf(Eq(w.idx(), InlineLit(1)), Lte(lowestBound, InlineLit(0)))
	hasOverflowRung := Neq(w.cumCount(), w.boundCount())

	// noFiniteBuckets mirrors upstream bucketQuantile's `len(buckets) < 2`
	// guard: when ExplicitBounds carries NO entries at all, the row's only
	// bucket is the trailing +Inf overflow rung — a single-bucket
	// histogram, for which Prometheus's own quantile is undefined (every
	// observation sits in a half-open (0, +Inf] range with no finite edge
	// to interpolate against). Without this guard the highest-bound
	// branch below indexes `_cerb_hqc_bounds[length(_cerb_hqc_bounds)]`
	// — position 0 of an EMPTY coalesced bounds array — which ClickHouse
	// resolves to a silent 0.0 default rather than the correct nan. A
	// real-CH differential caught this
	// (TestHistogramQuantile_RankWalkNative_DifferentialRealCH's
	// "inf_only_rung" case): the native rank-walk path already answers
	// nan here on its own (an ARRAY JOIN window of a lone (+Inf, total)
	// pair leaves quantilePrometheusHistogram with no finite rung to
	// interpolate against either), so this guard brings the classic
	// (fan-out) path into agreement rather than changing the reference
	// answer. hasOverflowRung is always true whenever noFiniteBuckets
	// holds (cumCount = boundCount + 1 = 1 when boundCount = 0), and idx
	// always lands on that lone rung (length(cum) = 1), so this case
	// never reaches the firstBucketNonPositive branch's own
	// bounds[1]-indexing else-arm below.
	noFiniteBuckets := Eq(w.boundCount(), InlineLit(0))
	idxBranch := If(
		hqAllOf(Eq(w.idx(), Call("length", w.cum())), hasOverflowRung),
		If(noFiniteBuckets, nan, highestBound),
		If(firstBucketNonPositive, lowestBound, interp),
	)

	return hqPhiDomain(h, w, w.emptyLadderNaN(nan, idxBranch))
}

// hqPhiDomain answers BucketQuantile's leading phi switch
// (promql/quantile.go) ahead of inDomain, the answer for a phi in [0, 1]:
// a NaN phi answers NaN, phi < 0 answers -Inf and phi > 1 answers +Inf,
// before the ladder — its +Inf rung, its observations — is read at all. So
// an out-of-domain phi answers its infinity over a histogram with no
// observations, or with no +Inf rung, too.
//
// A literal phi is resolved here, at emit time, so its statement carries
// only the answer it reaches. A computed phi (h.PhiExpr, typically a
// scalar subquery, which CH evaluates once and folds as a constant) is
// resolved by ClickHouse; it can be NaN at runtime (PromQL `scalar()` over
// zero or many series), so its chain leads with the isNaN test, and every
// comparison after it would read false on NaN.
func hqPhiDomain(h *chplan.HistogramQuantile, w hqClassicWriters, inDomain Frag) Frag {
	nan, negInf, posInf := verbatim("nan"), verbatim("-inf"), verbatim("inf")
	if h.PhiExpr == nil {
		switch {
		case math.IsNaN(h.Phi):
			return nan
		case h.Phi < 0:
			return negInf
		case h.Phi > 1:
			return posInf
		}
		return inDomain
	}
	return If(Call("isNaN", w.phi()), nan,
		If(Lt(w.phi(), InlineLit(0)), negInf,
			If(Gt(w.phi(), InlineLit(1)), posInf, inDomain)))
}

// histogramFractionValueFrag renders Prometheus's BucketFraction
// (promql/quantile.go) between h.Fraction's bounds over the prepared,
// unrepaired ladder: NaN for a histogram with no observations (and so for
// one with no +Inf rung, which the lowering collapses to that) or a NaN
// bound, 0 when lower >= upper, and otherwise the difference of the two
// bounds' interpolated ranks over the observations. helpers must name the
// staged lowerRank / upperRank columns as well as the ladder ones.
func histogramFractionValueFrag(h *chplan.HistogramQuantile, helpers hqClassicHelperColumns) Frag {
	w := newHQClassicWriters(h, helpers)
	nan := verbatim("nan")
	lower, lowerLit, lowerIsLit := hqScalar(h.Fraction.Lower)
	upper, upperLit, upperIsLit := hqScalar(h.Fraction.Upper)
	// BucketFraction clamps a rank above the observations to them; a NaN
	// rank compares false and stays NaN, so this is no `least`.
	clamped := func(rank string) Frag {
		return If(Gt(Col(rank), w.observations()), w.observations(), Col(rank))
	}
	fraction := Div(Paren(Sub(clamped(helpers.upperRank), clamped(helpers.lowerRank))), w.observations())
	var core Frag
	if lowerIsLit && upperIsLit {
		switch {
		case math.IsNaN(lowerLit) || math.IsNaN(upperLit):
			core = nan
		case lowerLit >= upperLit:
			core = verbatim("0.0")
		default:
			core = fraction
		}
	} else {
		core = If(Or(Call("isNaN", lower()), Call("isNaN", upper())), nan,
			If(Gte(lower(), upper()), verbatim("0.0"), fraction))
	}
	return w.emptyLadderNaN(nan, core)
}

// hqScalar renders a fraction bound: a fresh Frag per call (so a computed
// bound re-emits its own `?` placeholders at every position, as a computed
// phi does), and the literal value when the bound is one.
func hqScalar(e chplan.Expr) (render func() Frag, lit float64, isLit bool) {
	render = func() Frag { return func(b *Builder) { _ = b.Expr(e) } }
	if f, ok := e.(*chplan.LitFloat); ok {
		return render, f.V, true
	}
	return render, 0, false
}

// hqClassicWriters bundles the per-row sub-expression Frag builders the
// classic-bucket emission composes. Each field is a closure returning a
// FRESH Frag so a sub-expression rendered at several positions re-emits
// its own `?` placeholders, matching the legacy emitter's per-position
// re-emission.
type hqClassicWriters struct {
	phi           func() Frag
	keptBoundMask func() Frag
	buckets       func() Frag
	bounds        func() Frag
	ladder        func() Frag
	cum           func() Frag
	observations  func() Frag
	target        func() Frag
	idx           func() Frag
	cumAt         func(offsetMinusOne bool) Frag
	boundAt       func(offsetMinusOne bool) Frag
	boundCount    func() Frag
	cumCount      func() Frag

	// signed is h.BucketCountsSigned: the ladder's rungs may be negative
	// or NaN.
	signed bool
	// computed is true when the kernel's scalar arguments are evaluated
	// by ClickHouse rather than folded literals; see firstIndexWhere.
	computed bool
}

// newHQClassicWriters builds the writer set for one emission stage.
// helpers names the quantities already materialised into derived-query
// columns: a named column short-circuits its writer to a plain Col read,
// an empty name re-derives the expression inline. classicLadderStages
// hands each stage only the columns the stages beneath it produced, so
// the inline forms are what the staging itself renders; a caller that
// passes the zero value gets the fully inlined expression.
func newHQClassicWriters(h *chplan.HistogramQuantile, helpers hqClassicHelperColumns) hqClassicWriters {
	bc := h.BucketCountsColumn
	eb := h.ExplicitBoundsColumn
	w := hqClassicWriters{signed: h.BucketCountsSigned, computed: h.PhiExpr != nil}
	if h.Fraction != nil {
		_, _, lowerLit := hqScalar(h.Fraction.Lower)
		_, _, upperLit := hqScalar(h.Fraction.Upper)
		w.computed = !lowerLit || !upperLit
	}

	// BucketCounts is Array(UInt64) in the OTel-CH schema, and a ladder a
	// producer cumulates from it stays UInt64. The downstream linear-interpolation
	// arithmetic mixes those with Float64 ExplicitBounds and the `0.0`
	// edge-case literals, which CH rejects with NO_COMMON_TYPE
	// ("some are integers and some are floating point"). Cast BucketCounts
	// to Array(Float64) once at the entry so every sum / cumsum derives
	// Float64 and the interpolation arithmetic stays in a single numeric
	// domain.
	w.buckets = func() Frag {
		if helpers.buckets != "" {
			return Col(helpers.buckets)
		}
		return Call("arrayMap", Lambda1("x", Call("toFloat64", BareIdent("x"))), Col(bc))
	}
	w.boundCount = func() Frag { return Call("length", Col(eb)) }
	w.cumCount = func() Frag { return Call("length", w.buckets()) }

	// Coalesce buckets that share an upper bound before the ladder is
	// read — BucketQuantile and BucketFraction both call coalesceBuckets
	// (promql/quantile.go) on their sorted buckets first.
	//
	// keptBoundMask: the keep mask over ExplicitBounds, set on the first
	// element of every run of equal bounds. It compares each bound with
	// the one before it by zipping the array against itself shifted right
	// by one (a leading NaN, which compares unequal to everything, stands
	// in front of the first bound), so no lambda reads the bounds through
	// a capture: ClickHouse replicates a captured array once per element
	// of the array being mapped, which made the index-walk form of this
	// coalescing — and the two gathers below it — quadratic in the row's
	// bucket count.
	//
	// The ladder past the bounds array is carried untouched. That tail is
	// the overflow rung the schema carries when BucketCounts runs one
	// longer than ExplicitBounds; rebuilding it from the total instead
	// would ADD a rung whenever the two arrays are the same length, so it
	// is carried across verbatim and the ladder's height is preserved
	// exactly. A counts array SHORTER than the bounds is zero-padded to the
	// bounds' length first, which is what reading past its end answered.
	w.keptBoundMask = func() Frag {
		if helpers.keptMask != "" {
			return Col(helpers.keptMask)
		}
		shifted := Call("arraySlice", Call("arrayPushFront", Col(eb), verbatim("nan")), InlineLit(1), w.boundCount())
		return Call("arrayMap", Lambda2("b", "p", Neq(BareIdent("b"), BareIdent("p"))), Col(eb), shifted)
	}
	w.bounds = func() Frag {
		if helpers.bounds != "" {
			return Col(helpers.bounds)
		}
		return Call("arrayFilter", Lambda2("b", "k", BareIdent("k")), Col(eb), w.keptBoundMask())
	}

	// ladder is the coalesced cumulative ladder, before any repair. A run
	// of equal bounds is one rung holding the SUM of the run's counts, as
	// coalesceBuckets adds them: each is a separate cumulative sample
	// (`le="1"` and `le="1.0"` are two series of the same bound). The sum
	// is a left fold from the run's first count, coalesceBuckets' own
	// order of additions.
	w.ladder = func() Frag {
		if helpers.ladder != "" {
			return Col(helpers.ladder)
		}
		padded := func(ladder Frag) Frag {
			return Call("arrayResize", ladder, Call("greatest", w.cumCount(), w.boundCount()))
		}
		tail := func(ladder Frag) Frag {
			return Call("arraySlice", padded(ladder), Add(w.boundCount(), InlineLit(1)))
		}
		const runParam, accParam, countParam = "_cerb_hqc_run", "_cerb_hqc_sum", "_cerb_hqc_count"
		paired := Call("arraySlice", padded(w.buckets()), InlineLit(1), w.boundCount())
		runs := Call("arraySplit", Lambda2("c", "k", BareIdent("k")), paired, w.keptBoundMask())
		run := BareIdent(runParam)
		sum := Call("arrayFold",
			Lambda2(accParam, countParam, Add(BareIdent(accParam), BareIdent(countParam))),
			Call("arrayPopFront", run), Subscript(run, InlineLit(1)))
		return Call("arrayConcat", Call("arrayMap", Lambda1(runParam, sum), runs), tail(w.buckets()))
	}

	// cum is the ladder the kernel reads: the coalesced ladder repaired by
	// ensureMonotonicAndIgnoreSmallDeltas for a quantile, the coalesced
	// ladder itself for a fraction, which BucketFraction reads unrepaired.
	w.cum = func() Frag {
		if helpers.cum != "" {
			return Col(helpers.cum)
		}
		if h.Fraction != nil {
			return w.ladder()
		}
		return hqMonotonicRepair(w.ladder())
	}

	// observations is Prometheus's `observations` (quantile.go): the
	// ladder's top rung, read after the repair — which raises it to the
	// running maximum when the top rung dips below a rung under it.
	w.observations = func() Frag {
		if helpers.observations != "" {
			return Col(helpers.observations)
		}
		return Subscript(w.cum(), Call("length", w.cum()))
	}

	// phi renders the phi parameter: the computed expression when PhiExpr
	// is set, the inline float literal (query-shape param, mirrors
	// holtWintersValueFrag's sf / tf) otherwise. Re-invoked at each phi
	// position so each carries its own `?` placeholder for the PhiExpr
	// case — matching the legacy emitter's per-position re-emission.
	w.phi = func() Frag {
		if h.PhiExpr != nil {
			return func(b *Builder) { _ = b.Expr(h.PhiExpr) }
		}
		return InlineLit(h.Phi)
	}
	// target = (phi * observations), the desired cumulative-count cutoff.
	w.target = func() Frag { return Paren(Mul(w.phi(), w.observations())) }

	// idx is the 1-based rung the rank walk stops at: BucketQuantile's
	// sort.Search over every rung but the last for the first whose count
	// reaches target, or the last rung when none does — see rankSearch.
	w.idx = func() Frag {
		if helpers.idx != "" {
			return Col(helpers.idx)
		}
		return w.rankSearch()
	}
	// idxAtOffset renders `<idx>` or `<idx> - 1` (the `idx - 1` lower-edge
	// lookups). offsetMinusOne selects the `- 1` form.
	idxAtOffset := func(offsetMinusOne bool) Frag {
		if offsetMinusOne {
			return Sub(w.idx(), InlineLit(1))
		}
		return w.idx()
	}
	w.cumAt = func(offsetMinusOne bool) Frag {
		return Subscript(w.cum(), idxAtOffset(offsetMinusOne))
	}
	w.boundAt = func(offsetMinusOne bool) Frag {
		return Subscript(w.bounds(), idxAtOffset(offsetMinusOne))
	}

	return w
}

// rankSearch renders BucketQuantile's rank walk (promql/quantile.go):
//
//	b := sort.Search(len(buckets)-1, func(i int) bool { return buckets[i].Count >= rank })
//
// as the 1-based rung index b + 1.
//
// On a ladder of non-negative finite rungs (one folded from per-bucket
// counts, or from rates of them) the repair leaves the ladder
// non-decreasing, so the predicate is monotone and the first rung that
// reaches the rank is the one sort.Search finds: a first-index scan answers
// it. The top rung is the total, which phi * total never exceeds, so the
// scan always finds a rung.
//
// A signed ladder (chplan.HistogramQuantile.BucketCountsSigned) is searched
// with sort.Search's own bisection, because there the two part: a NaN rung
// compares false wherever it sits, so the bisection steps over a NaN a scan
// would stop after. When no rung below the last reaches the rank — a NaN
// rank, or a total below phi * total on a negative ladder — the search
// answers the last rung, the +Inf bucket, which answers the highest finite
// bound.
//
// The bisection is an arrayFold carrying the search's half-open interval
// [lo, hi) over ceil(log2(n + 1)) steps, the count that narrows n rungs to
// one; a step on an empty interval leaves it as it is. The fold reads the
// ladder through a capture, so ClickHouse replicates it once per step —
// logarithmically many copies, not one per rung. A computed target is
// rebound as a lambda parameter first, as firstIndexWhere explains.
func (w hqClassicWriters) rankSearch() Frag {
	if !w.signed {
		return w.firstIndexWhere(w.cum(), w.target(), Gte)
	}
	const accParam, stepParam, targetParam = "_cerb_hqc_search", "_cerb_hqc_step", "_cerb_hqc_rank"
	searched := func() Frag {
		return Call("toInt64", Call("greatest", Sub(Call("length", w.cum()), InlineLit(1)), InlineLit(0)))
	}
	steps := Call("toUInt32", Call("ceil", Call("log2", Add(searched(), InlineLit(1)))))
	lo := func() Frag { return TupleIndex(BareIdent(accParam), 1) }
	hi := func() Frag { return TupleIndex(BareIdent(accParam), 2) }
	mid := func() Frag { return Call("intDiv", Add(lo(), hi()), InlineLit(2)) }
	search := func(target Frag) Frag {
		reaches := Gte(Subscript(w.cum(), Add(mid(), InlineLit(1))), target)
		step := If(Lt(lo(), hi()),
			If(reaches, Tuple(lo(), mid()), Tuple(Add(mid(), InlineLit(1)), hi())),
			BareIdent(accParam))
		fold := Call("arrayFold", Lambda2(accParam, stepParam, step), Call("range", steps),
			Tuple(Call("toInt64", InlineLit(0)), searched()))
		return Add(TupleIndex(fold, 1), InlineLit(1))
	}
	if !w.computed {
		return search(w.target())
	}
	bound := func(b *Builder) { b.Lambda([]string{targetParam}, search(BareIdent(targetParam))) }
	return Subscript(Call("arrayMap", bound, Array(w.target())), InlineLit(1))
}

// firstIndexWhere renders arrayFirstIndex(x -> cmp(x, target), arr): the
// 1-based position of arr's first element standing in relation cmp to
// target, or 0.
//
// A computed target (w.computed): ClickHouse 24.8 rejects a scalar
// subquery anywhere in arrayFirstIndex's argument tree with ILLEGAL_COLUMN
// ("Unexpected type of filter column") — the lambda's comparison result
// stops being the plain UInt8 filter column the higher-order filter
// machinery expects (newer CH accepts it). Wrapping the predicate as
// `(if(<cmp>, 1, 0) = 1)` restores the constant-folded UInt8 the 24.8
// filter path requires. The literal path keeps the bare comparison.
//
// A computed target also embeds the scalar's correlated per-anchor
// lookup (it closes over the outer row's `anchor_ts`). ClickHouse's
// lambda analyzer only resolves a bound lambda parameter or another
// enclosing lambda's parameter inside a lambda body — not an arbitrary
// outer-SELECT column or subquery — so embedding target directly in
// `x -> ...` fails with "Unknown expression or function identifier
// `anchor_ts` in scope x -> ...". Mapping a lambda over the one-element
// array [target] evaluates target once, outside any lambda, and rebinds it
// as a genuine lambda parameter that the nested `x -> ...` may then
// reference like any enclosing closure. A SELECT-scope alias (hqNativeLet)
// would not do: the older analyzer substitutes an alias's expression at
// every read, so the correlated lookup would land back inside `x -> ...`.
func (w hqClassicWriters) firstIndexWhere(arr, target Frag, cmp func(l, r Frag) Frag) Frag {
	const elemParam, targetParam = "c", "_cerb_hqc_target"
	if !w.computed {
		return Call("arrayFirstIndex", Lambda1(elemParam, cmp(BareIdent(elemParam), target)), arr)
	}
	pred := Paren(Eq(If(cmp(BareIdent(elemParam), BareIdent(targetParam)), InlineLit(1), InlineLit(0)), InlineLit(1)))
	search := Call("arrayFirstIndex", Lambda1(elemParam, pred), arr)
	bound := func(b *Builder) { b.Lambda([]string{targetParam}, search) }
	return Subscript(Call("arrayMap", bound, Array(target)), InlineLit(1))
}

// fractionIdx renders the rank-walk stop index of one fraction bound v:
// the 1-based position, among the coalesced finite bounds followed by the
// +Inf rung, of the first bucket whose upper bound exceeds v — the bucket
// BucketFraction's walk sets v's rank in. 0 when none does, which only a
// v of +Inf (or NaN, answered before the rank is read) reaches.
func (w hqClassicWriters) fractionIdx(v chplan.Expr) Frag {
	render, _, _ := hqScalar(v)
	finite := w.firstIndexWhere(w.bounds(), render(), Gt)
	return If(Neq(finite, InlineLit(0)), finite,
		If(Lt(render(), verbatim("inf")), Add(Call("length", w.bounds()), InlineLit(1)), InlineLit(0)))
}

// fractionRank renders BucketFraction's interpolated rank of the bound v
// (promql/quantile.go), whose walk stops in bucket j (fractionIdx): the
// cumulative count at v. The walk's buckets are the coalesced finite rungs
// followed by the +Inf rung, whose count is the observations.
//
//   - j = 0 (v is +Inf): the walk never sets the rank, which is then the
//     observations.
//   - v at or below the bucket's lower bound: the rank is the cumulative
//     count below the bucket. Only the first bucket's assumed lower bound
//     can exceed v — 0 when its upper bound is positive, else -Inf — and a
//     v equal to a bound lands on the next bucket's lower edge.
//   - lower bound -Inf: the bucket's own count, as interpolateLinearly
//     answers rather than read Inf/Inf.
//   - otherwise the linear interpolation, in Prometheus's order of
//     operations: rank + (count - rank) * (v - lower) / (upper - lower).
//     The +Inf bucket's upper bound makes that the rank below it.
//
// The caller clamps a rank above the observations to them.
func (w hqClassicWriters) fractionRank(v func() Frag, j Frag) Frag {
	zero, negInf, posInf := verbatim("0.0"), verbatim("-inf"), verbatim("inf")
	n := func() Frag { return Call("length", w.bounds()) }
	first := func() Frag { return Eq(j, InlineLit(1)) }
	overflow := func() Frag { return Gt(j, n()) }
	firstUpper := If(Gt(n(), InlineLit(0)), Subscript(w.bounds(), InlineLit(1)), posInf)
	lowerBound := func() Frag {
		return If(first(), If(Lte(firstUpper, InlineLit(0)), negInf, zero), Subscript(w.bounds(), Sub(j, InlineLit(1))))
	}
	upperBound := func() Frag { return If(overflow(), posInf, Subscript(w.bounds(), j)) }
	rankBelow := func() Frag { return If(first(), zero, Subscript(w.cum(), Sub(j, InlineLit(1)))) }
	count := func() Frag { return If(overflow(), w.observations(), Subscript(w.cum(), j)) }
	interpolated := Add(rankBelow(), Div(
		Paren(Mul(Paren(Sub(count(), rankBelow())), Paren(Sub(v(), lowerBound())))),
		Paren(Sub(upperBound(), lowerBound())),
	))
	return If(Eq(j, InlineLit(0)), w.observations(),
		If(Gte(lowerBound(), v()), rankBelow(),
			If(Eq(lowerBound(), negInf), count(), interpolated)))
}

// classicRepairExactRungCap is the longest ladder hqMonotonicRepair repairs
// with Prometheus's relative tolerance. A longer ladder gets the repair
// without it (hqMonotonicRepair), so it can answer what Prometheus does not
// (#4883).
//
// The cap is the longest ladder whose exact repair stays within twice the
// latency and peak memory of the tolerance-free repair, on the ladders that
// cost the exact repair most: every rung a near record, the scan running the
// ladder's whole length. Measured with `histogram_quantile(0.5, sum by (le)
// (x_bucket))` over 100-bucket series whose bounds interleave into one ladder
// of the given length, rungs 1e13 + k%2, 1e13 + k and 1e13 + 15k (k the
// rung's index), as the worst ratio of the three, median of seven runs:
//
//	rungs   26.8.36.3 latency  26.8.36.3 memory  26.3.17.56 latency  26.3.17.56 memory
//	 1500   1.69x              1.26x             1.82x               1.36x
//	 2000   1.75x              1.69x             1.85x               1.91x
//	 2250   1.81x              1.99x             2.13x               1.91x
//	 2500   1.99x              1.99x             2.12x               1.91x
//	 3000   2.13x              2.26x             2.24x               2.45x
//
// The cost is arrayFold's: it evaluates its lambda once per element of the
// array it folds, about 4 KiB and 12-40 microseconds per step on one row, so
// the scan grows linearly with the ladder from a constant no rewrite of the
// lambda removes.
const classicRepairExactRungCap = 2000

// hqMonotonicRepair renders Prometheus's ensureMonotonicAndIgnoreSmallDeltas
// (promql/quantile.go, v3.16.0) over ladder, a column reference, for
// a ladder of at most classicRepairExactRungCap rungs. The repair scans the
// ladder carrying the previous KEPT value: a rung equal to it, or within the
// relative tolerance promSmallDeltaTolerance of it (almost.Equal), or below
// it, takes the kept value and leaves it unchanged; any other rung is kept
// and becomes the new kept value. So a NaN rung stays NaN and becomes the
// kept value, a rung after a NaN is kept as it is, and a run of rungs each
// within the tolerance of the last kept one snaps to it even when the run
// drifts past the tolerance in total.
//
// A ladder longer than classicRepairExactRungCap gets the same repair with no
// tolerance: each rung is the maximum of the rungs from the last NaN rung (or
// the first rung) through it (hqPrefixMax), so a rung above the kept value by
// less than the tolerance is kept as it is rather than snapped to the kept
// value. Prometheus applies the tolerance at any length, so over such a
// ladder the two can answer different quantiles.
//
// Until a NEAR record — a rung above the running maximum but within the
// tolerance of it — the kept value is the running maximum restarted after
// every NaN rung: a rung at or below it is held, and a rung above it is
// kept. So a ladder holding no near record repairs to hqPrefixMax, a few
// sorts and linear passes. A ladder holding one needs the scan, but the scan
// restarts at every rung above the running maximum by more than the
// tolerance: such a rung is above every earlier kept value by more than the
// tolerance too, so it is kept. The ladder is split into chunks at those
// rungs; a chunk holding no near record takes the running maximum, and a
// chunk holding one is scanned (hqMonotonicRepairScan). ClickHouse evaluates
// each `if` branch only for the rows that take it, so a ladder without a
// near record never reaches the scan.
//
// Most ladders need no repair at all: each rung is kept as it is. The repair
// tests that first (hqLadderSettled) and returns such a ladder unchanged, so
// only the rows that need the repair evaluate it.
func hqMonotonicRepair(ladder Frag) Frag {
	const lowerParam, upperParam, maxParam = "_cerb_hqs_l", "_cerb_hqs_u", "_cerb_hqm_max"
	lower, upper := func() Frag { return BareIdent(lowerParam) }, func() Frag { return BareIdent(upperParam) }
	withTolerance := func() Frag { return Lte(Call("length", ladder), InlineLit(classicRepairExactRungCap)) }
	// A ladder needs no repair when each rung is kept as it is: under the
	// tolerance, when it equals the rung below it or is above it by more than
	// the tolerance; without it, when it is at or above the rung below it.
	// By induction the kept value at every rung is then the rung itself. A
	// NaN rung fails every test, so a ladder holding one is never settled.
	settled := If(withTolerance(),
		hqLadderAll(ladder, Or(Eq(upper(), lower()), And(Gt(upper(), lower()), Not(hqAlmostEqual(lower, upper)))), lowerParam, upperParam),
		hqLadderAll(ladder, Gte(upper(), lower()), lowerParam, upperParam))
	// The running maximum is rendered once: ClickHouse evaluates an
	// expression two lazily evaluated branches share for every row, so a
	// copy in each branch would sort every settled ladder too.
	repaired := letBindFrag(maxParam, hqPrefixMax(ladder), func(runningMax Frag) Frag {
		return Call("if", withTolerance(), hqMonotonicRepairUnsettled(ladder, runningMax), runningMax)
	})
	return Call("if", settled, ladder, repaired)
}

// hqLadderAll renders whether cond, a condition over the adjacent rungs
// lowerParam and upperParam, holds for every pair of adjacent rungs of
// ladder.
func hqLadderAll(ladder, cond Frag, lowerParam, upperParam string) Frag {
	return Call("arrayAll", foldLambda(cond, lowerParam, upperParam), Call("arrayPopBack", ladder), Call("arrayPopFront", ladder))
}

// hqMonotonicRepairUnsettled renders hqMonotonicRepair's tolerance repair
// for a ladder its settled test does not settle, given runningMax, the
// ladder's hqPrefixMax.
func hqMonotonicRepairUnsettled(ladder, runningMax Frag) Frag {
	const (
		nearParam, startsParam                    = "_cerb_hqm_near", "_cerb_hqm_starts"
		valueParam, belowParam, belowMaxParam     = "_cerb_hqm_v", "_cerb_hqm_b", "_cerb_hqm_bm"
		belowLadderParam, belowRunningMaxParam    = "_cerb_hqm_bl", "_cerb_hqm_brm"
		flagParam                                 = "_cerb_hqm_f"
		chunkParam, maxChunkParam, nearChunkParam = "_cerb_hqm_c", "_cerb_hqm_mc", "_cerb_hqm_nc"
	)
	// below(arr) is arr moved one rung up, NaN under the first rung.
	below := func(arr Frag) Frag {
		return Call("arrayPopBack", Call("arrayConcat", Array(verbatim("nan")), arr))
	}
	value, belowMax := func() Frag { return BareIdent(valueParam) }, func() Frag { return BareIdent(belowMaxParam) }
	// restarts: the first rung, a NaN rung, or the rung after one.
	restarts := func() Frag { return Paren(Or(Call("isNaN", BareIdent(belowParam)), Call("isNaN", value()))) }
	above := func() Frag { return Gt(value(), belowMax()) }
	anyFlag := func(flags Frag) Frag { return Call("arrayExists", Lambda1(flagParam, BareIdent(flagParam)), flags) }
	// Both per-rung maps read the ladder and the running maximum moved one
	// rung up, so each shifted array is bound once rather than rendered in
	// each map.
	return letBindFrag(belowLadderParam, below(ladder), func(belowLadder Frag) Frag {
		return letBindFrag(belowRunningMaxParam, below(runningMax), func(belowRunningMax Frag) Frag {
			// perRung maps every rung, with the rung and the running
			// maximum below it, to cond.
			perRung := func(cond Frag) Frag {
				return Call("arrayMap", foldLambda(cond, valueParam, belowParam, belowMaxParam), ladder, belowLadder, belowRunningMax)
			}
			nearRecords := perRung(And(Not(restarts()), above(), hqAlmostEqual(belowMax, value)))
			chunkStarts := perRung(Or(restarts(), And(above(), Not(hqAlmostEqual(belowMax, value)))))
			return letBindFrag(nearParam, nearRecords, func(near Frag) Frag {
				scanned := letBindFrag(startsParam, chunkStarts, func(starts Frag) Frag {
					chunks := func(arr Frag) Frag {
						return Call("arraySplit", Lambda2(valueParam, flagParam, BareIdent(flagParam)), arr, starts)
					}
					chunk := Call("if", anyFlag(BareIdent(nearChunkParam)), hqMonotonicRepairScan(BareIdent(chunkParam)), BareIdent(maxChunkParam))
					return Call("arrayFlatten", Call("arrayMap",
						foldLambda(chunk, chunkParam, maxChunkParam, nearChunkParam),
						chunks(ladder), chunks(runningMax), chunks(near)))
				})
				return Call("if", anyFlag(near), scanned, runningMax)
			})
		})
	})
}

// hqMonotonicRepairScan renders the repair hqMonotonicRepair describes as
// the scan itself over chunk, a lambda parameter holding no NaN rung. One
// arrayFold over the chunk's rungs carries (kept value, position, positions
// where a rung became the kept value), seeded with the first rung at
// position 1. The kept positions expand into one mark per rung — each gap
// between two kept positions becomes that many marks, the last one set —
// and arrayFill carries each kept rung forward over the rungs held at it.
// The fold reads the rungs alone and the marks capture no array: arrayFold
// pays for every array it folds at every step, and a lambda that captures
// an array copies it once per element it maps.
func hqMonotonicRepairScan(chunk Frag) Frag {
	const (
		accParam, rungParam, gapParam = "_cerb_hqc_acc", "_cerb_hqc_rung", "_cerb_hqc_gap"
		keptParam, rungAtParam        = "_cerb_hqc_kept", "_cerb_hqc_at"
	)
	acc := func(n int) Frag { return TupleIndex(BareIdent(accParam), n) }
	kept := func() Frag { return acc(1) }
	rung := func() Frag { return BareIdent(rungParam) }
	pos := func() Frag { return Add(acc(2), InlineLit(1)) }
	held := Paren(Or(Lte(rung(), kept()), hqAlmostEqual(kept, rung)))
	step := If(held, Tuple(kept(), pos(), acc(3)), Tuple(rung(), pos(), Call("arrayPushBack", acc(3), pos())))
	seed := Tuple(Subscript(chunk, InlineLit(1)), Call("toUInt64", InlineLit(1)), Array(Call("toUInt64", InlineLit(1))))
	fold := Call("arrayFold", foldLambda(step, accParam, rungParam), Call("arraySlice", chunk, InlineLit(2)), seed)
	return letBindFrag(keptParam, TupleIndex(fold, 3), func(keptAt Frag) Frag {
		gaps := Call("arrayPopFront", Call("arrayDifference", Call("arrayPushFront", keptAt, InlineLit(0))))
		expand := Lambda1(gapParam, Call("arrayPushBack", Call("arrayWithConstant", Sub(BareIdent(gapParam), InlineLit(1)), InlineLit(0)), InlineLit(1)))
		marks := Call("arrayResize", Call("arrayFlatten", Call("arrayMap", expand, gaps)), Call("length", chunk), InlineLit(0))
		filled := Call("arrayFill", Lambda2(rungParam, rungAtParam, BareIdent(rungAtParam)), chunk, marks)
		return Call("arrayMap", Lambda2(rungParam, keptParam, If(Eq(rung(), BareIdent(keptParam)), rung(), BareIdent(keptParam))), chunk, filled)
	})
}

// hqPrefixMax renders the repair of a ladder holding no near record
// (hqMonotonicRepair): each rung is the maximum of the rungs from the last
// NaN rung (or the first rung) through it, except that a NaN rung, and a
// rung equal to that maximum, stays as it is (the two differ only in the
// sign of a zero).
//
// A rung is a RECORD when it is the strict maximum of its run so far.
// Ranking the rungs by (run, value), an earlier rung ranking above a later
// equal one and NaN ranked 0, turns "strict maximum of the run so far" into
// "its rank equals the running maximum of the ranks": a run's rungs all
// outrank the runs before it, so its first rung is a record. The running
// maximum of integers is exact through the drawdown recurrence
// g[i] = max(0, g[i-1] + r[i-1] - r[i]) (arrayCumSumNonNegative over the
// negated rank differences), max = r + g. arrayFill then carries each record
// forward over the rungs that are not records.
func hqPrefixMax(ladder Frag) Frag {
	const (
		rankParam                       = "_cerb_hqp_rank"
		idxParam, valueParam, runParam  = "_cerb_hqp_i", "_cerb_hqp_v", "_cerb_hqp_s"
		aParam, bParam, diffParam, keep = "_cerb_hqp_a", "_cerb_hqp_b", "_cerb_hqp_d", "_cerb_hqp_k"
	)
	value, a, b := BareIdent(valueParam), BareIdent(aParam), BareIdent(bParam)
	run := Call("arrayCumSum", Call("arrayMap", Lambda1(valueParam, Call("toUInt64", Call("isNaN", value))), ladder))
	sortKey := Tuple(BareIdent(runParam), If(Call("isNaN", value), InlineLit(0), value), Neg(Call("toInt64", BareIdent(idxParam))))
	byRank := Call("arraySort", foldLambda(sortKey, idxParam, valueParam, runParam), Call("arrayEnumerate", ladder), ladder, run)
	positions := Call("arraySort", Lambda2(idxParam, valueParam, value), Call("arrayEnumerate", ladder), byRank)
	ranks := Call("arrayMap", Lambda2(aParam, valueParam, If(Call("isNaN", value), InlineLit(0), Call("toInt64", a))), positions, ladder)
	return letBindFrag(rankParam, ranks, func(r Frag) Frag {
		drawdown := Call("arrayCumSumNonNegative", Call("arrayMap", Lambda1(diffParam, Neg(BareIdent(diffParam))), Call("arrayDifference", r)))
		runningMax := Call("arrayMap", Lambda2(aParam, bParam, Add(a, b)), r, drawdown)
		record := Call("arrayMap", Lambda2(aParam, bParam, And(Gt(a, InlineLit(0)), Eq(a, b))), r, runningMax)
		filled := Call("arrayFill", Lambda2(valueParam, keep, BareIdent(keep)), ladder, record)
		return Call("arrayMap", Lambda2(aParam, valueParam, If(Or(Call("isNaN", value), Eq(value, a)), value, a)), filled, ladder)
	})
}

// Prometheus's almost.Equal constants (util/almost/almost.go) and the
// tolerance BucketQuantile hands it (promql/quantile.go).
const (
	// promSmallDeltaTolerance is quantile.go's smallDeltaTolerance.
	promSmallDeltaTolerance = 1e-12
	// float64MinNormal is almost.go's minNormal, the smallest positive
	// normal float64.
	float64MinNormal = 0x1p-1022
)

// hqAllOf renders the conjunction of conds as nested if()s,
// `if(c1, if(c2, c3, 0), 0)`: true where every cond is, false otherwise, as
// `c1 AND c2 AND c3` is for the non-nullable conditions the quantile kernels
// test. The kernels' row-level answers spell their conjunctions this way
// because ClickHouse's analyzer answers an `and` of comparisons in a
// projection with its compare-chain pass (optimize_and_compare_chain), which
// walks the whole query tree beneath the projection: over the stacked ladder
// stages of a histogram quantile that walk measured about a third of the
// request's ClickHouse CPU on 26.3 and 26.8, for no comparison it could add.
// An `and` inside a lambda body does not start the walk, so the kernels'
// lambdas keep And.
func hqAllOf(conds ...Frag) Frag {
	last := len(conds) - 1
	all := conds[last]
	for i := last - 1; i >= 0; i-- {
		all = If(conds[i], all, InlineLit(0))
	}
	return all
}

// hqAlmostEqual renders Prometheus's almost.Equal(a, b, promSmallDeltaTolerance)
// for two Float64 values: both NaN; or, when either is zero or their
// magnitudes sum below the smallest normal, a difference below
// tolerance * minNormal; otherwise a difference below tolerance relative
// to the sum of their magnitudes (capped at MaxFloat64). Equal values are
// the caller's own test, ahead of this one. A ladder never carries the
// staleness-marker NaN the reference tests first: the engine drops stale
// samples before a function sees its input. The disjunction is
// parenthesised, so it composes under AND and NOT.
func hqAlmostEqual(a, b func() Frag) Frag {
	abs := func(x Frag) Frag { return Call("abs", x) }
	magnitude := func() Frag { return Paren(Add(abs(a()), abs(b()))) }
	diff := func() Frag { return abs(Paren(Sub(a(), b()))) }
	tiny := Paren(Or(Eq(a(), InlineLit(0)), Eq(b(), InlineLit(0)), Lt(magnitude(), InlineLit(float64MinNormal))))
	relative := If(tiny,
		Lt(diff(), Paren(Mul(InlineLit(promSmallDeltaTolerance), InlineLit(float64MinNormal)))),
		Lt(Div(diff(), Call("least", magnitude(), InlineLit(math.MaxFloat64))), InlineLit(promSmallDeltaTolerance)))
	return Paren(Or(And(Call("isNaN", a()), Call("isNaN", b())), relative))
}

// emptyLadderNaN answers NaN for a histogram with no observations, as
// Prometheus's bucketQuantile does, and value otherwise. A row with no
// buckets at all is one of them: its ladder is empty or zero-padded to the
// bounds' length, so its top rung reads 0 too.
//
// The guard renders `value * if(observations = 0, nan, 1)`. Multiplying by 1
// returns value unchanged and multiplying by NaN gives NaN, signed zeros,
// infinities and NaN included. Every operand value reads is defined on an
// empty or all-zero ladder: array subscripts past the end read 0, the float
// divisions give NaN or an infinity, and the ladder is padded to the bounds'
// length; the rank-walk kernel sizes the native aggregate's counts by that
// padded ladder, so its two arrays stay aligned on such a row too
// (histogramQuantileRankWalkNativeValueFrag). The guard stays out of any
// branch condition because of what ClickHouse does with a row-dependent
// `if`: it evaluates the branch for only the rows its mask selects, and
// filters every array column that branch reads down to those rows first.
// Over the per-series range quantile of a rate, the branch form
// `if(length(BucketCounts) = 0, nan, if(observations = 0, nan, value))`
// peaked at 815 MiB on 26.3.17.56 and 824 MiB on 26.8.36.3, against 173 and
// 165 MiB as a factor (https://github.com/tsouza/cerberus/issues/4518).
func (w hqClassicWriters) emptyLadderNaN(nan, value Frag) Frag {
	return Mul(value, If(Eq(w.observations(), InlineLit(0)), nan, InlineLit(1)))
}
