package promql

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// stripBucketSuffix returns a copy of matchers where any
// `__name__=<X>_bucket` matcher has the `_bucket` suffix removed.
//
// The Prometheus classic-histogram convention exposes one time series per
// bucket under the name `<metric>_bucket` with a `le=<bound>` label
// distinguishing them. OTel-CH stores the same data as one row per
// observation with parallel `BucketCounts` × `ExplicitBounds` arrays
// under the bare metric name (`<metric>`, no suffix), so a query
// like `rate(http_server_request_duration_seconds_bucket[5m])` must
// be translated to a filter against `MetricName='http_server_request_duration_seconds'`
// to find any rows.
//
// Strip is applied at every classic-histogram lowering path (bare or
// aggregated, instant or range). The exponential / native-histogram
// path uses its own metric-name routing (ExpHistogramSuffix) so it
// doesn't share this behaviour.
func stripBucketSuffix(matchers []*labels.Matcher) []*labels.Matcher {
	out := make([]*labels.Matcher, len(matchers))
	for i, m := range matchers {
		if m.Name == model.MetricNameLabel && m.Type == labels.MatchEqual && strings.HasSuffix(m.Value, bucketSuffix) {
			// labels.NewMatcher recompiles a regex when applicable; for
			// MatchEqual that's cheap. Build a fresh matcher rather
			// than mutating the input — the parser may reuse the
			// matcher slice across lowering passes.
			copied, err := labels.NewMatcher(m.Type, m.Name, strings.TrimSuffix(m.Value, bucketSuffix))
			if err != nil {
				// Defensive: NewMatcher only errors on regex compile;
				// MatchEqual cannot. Forward the original on the
				// near-impossible failure path so the lowering still
				// produces a valid plan.
				out[i] = m
				continue
			}
			out[i] = copied
			continue
		}
		out[i] = m
	}
	return out
}

// histogramQuantileMatcherPredicate builds the row filter for a
// classic-histogram quantile selector.
//
// A `__name__` matcher pinned with `=` keeps the [stripBucketSuffix]
// rewrite: the user named exactly one metric and the OTel-CH histogram
// row carries its bare base name.
//
// An UNPINNED `__name__` matcher (`=~` / `!~` / `!=`) is instead a
// predicate over the Prometheus WIRE name, which no OTel-CH column
// holds — the wire surface of a classic histogram is the synthetic
// `<base>_bucket` / `<base>_count` / `<base>_sum` triple. Reference
// Prometheus's histogram_quantile skips every input series that carries
// no `le` label, so of that triple only `<base>_bucket` reaches the
// interpolation; the matcher is therefore evaluated against
// `concat(MetricName, '_bucket')` and the `_count` / `_sum` members need
// no arm at all. Testing the bare stored name (as the pinned path does)
// matches no row, answering the empty vector where the reference
// answers a quantile.
//
// A PINNED `__name__=` matcher additionally enforces the strict wire
// contract (#1483): the bare classic-histogram spelling `<base>` (no
// `_bucket` / `_count` / `_sum` suffix) is not a queryable series at
// all — reference Prometheus's classic-histogram wire surface is exactly
// the `<base>_bucket` / `<base>_count` / `<base>_sum` triple, and
// histogram_quantile additionally drops every input series without an
// `le` label, so of that triple only `<base>_bucket` ever reaches
// interpolation. A pin naming anything else (including the bare base
// name, which no Prom wire series exposes) must resolve to zero rows —
// not fall through to the OTel-CH storage row, which DOES live under the
// bare name and would over-answer with a real quantile the reference
// never computes.
//
// A `le` matcher is split out rather than folded into the row predicate:
// OTel-CH classic-histogram rows carry no `le` column (the bucket ladder
// lives in the parallel BucketCounts / ExplicitBounds arrays), so
// resolving it the way every other label resolves — an Attributes-map
// lookup — matches no row. The caller narrows BucketCounts /
// ExplicitBounds to the matched buckets instead (see
// [classicBucketLeRestriction]); this function only reports which
// matchers those are.
//
// Matcher order is preserved so an all-pinned, `le`-free selector folds
// to exactly the predicate `buildPredicate(stripBucketSuffix(...))`
// produced before the unpinned arm and the `le` split existed.
//
// Classification is delegated to wireArms (#1756): WireArmWireBound picks
// out the `le` split, WireArmWireNameUnpinned picks out the synthetic-name
// arm, and WireArmWireNamePinned's ResolveName call reproduces the strict
// bare-name rejection below — DecisionUnsatisfiable short-circuits exactly
// like the pre-migration inline check did.
//
// The unpinned regex matchers are resolved to the stored names they accept
// first, over window ([resolvedNameMatchers]), so the MetricName primary
// key prunes the scan by them.
func histogramQuantileMatcherPredicate(matchers []*labels.Matcher, s schema.Metrics, window *readWindow) (chplan.Expr, []*labels.Matcher) {
	bucketWireName := func() chplan.Expr { return syntheticMetricNameExpr(s, bucketSuffix) }
	stripped := stripBucketSuffix(matchers)
	w := wireArms(matchers)
	var unpinned []*labels.Matcher
	for i, m := range matchers {
		if w.Arms[i] == WireArmWireNameUnpinned {
			unpinned = append(unpinned, m)
		}
	}
	unpinned, membership := resolvedNameMatchers(unpinned, []string{s.HistogramTable}, bucketWireName, s, window)
	out := membership
	var leMatchers []*labels.Matcher
	for i, m := range matchers {
		switch w.Arms[i] {
		case WireArmWireBound:
			leMatchers = append(leMatchers, m)
		case WireArmWireNameUnpinned:
			if slices.Contains(unpinned, m) {
				out = andExpr(out, metricNamePredicateOn(m, s, bucketWireName))
			}
		case WireArmWireNamePinned:
			if decision, _ := w.ResolveName(i, bucketSuffix); decision == DecisionUnsatisfiable {
				// Strict bare-name rejection (#1483, MAINTAINER DECISION 1):
				// short-circuit the whole predicate to unsatisfiable rather
				// than let a bare-name pin resolve against the OTel-CH
				// storage row.
				return &chplan.LitBool{V: false}, nil
			}
			out = andExpr(out, companionBasePredicate(stripped[i], bucketSuffix, s))
		default: // WireArmStorage
			out = andExpr(out, matcherToExpr(stripped[i], s))
		}
	}
	return out, leMatchers
}

// phiArg carries histogram_quantile's phi argument in either literal
// or computed form. Exactly one side is meaningful: expr == nil means
// the literal `lit` (folded at lowering time — the common case);
// expr != nil means a runtime-computed scalar (a ScalarSubquery built
// by lowerScalarArg from `scalar(<vector>)` and friends) that the
// emitters render in place of the literal. Maps 1:1 onto the
// Phi / PhiExpr field pair on chplan.HistogramQuantile{,Native}.
//
// fraction, when set, turns the classic-bucket kernel into
// histogram_fraction's: the node answers BucketFraction between the two
// bounds instead of a quantile, and lit / expr are unused. Every
// classic-bucket constructor copies it onto chplan.HistogramQuantile, so
// histogram_fraction reads exactly the ladders histogram_quantile does.
type phiArg struct {
	lit      float64
	expr     chplan.Expr
	fraction *chplan.HistogramFraction
}

// computed reports whether any of the kernel's scalar arguments is
// evaluated by ClickHouse rather than folded at lowering time.
func (p phiArg) computed() bool {
	if p.fraction != nil {
		_, lowerLit := p.fraction.Lower.(*chplan.LitFloat)
		_, upperLit := p.fraction.Upper.(*chplan.LitFloat)
		return !lowerLit || !upperLit
	}
	return p.expr != nil
}

// histogramKernelVectorArg is the instant-vector argument of a
// classic-bucket kernel call: histogram_quantile(phi, v) and
// histogram_fraction(lower, upper, v) both take it last.
func histogramKernelVectorArg(c *parser.Call) parser.Expr {
	return c.Args[len(c.Args)-1]
}

// lowerHistogramKernelScalars lowers a classic-bucket kernel call's scalar
// arguments under ctx: histogram_quantile's phi, or histogram_fraction's
// two bounds. A literal folds at lowering time; anything else binds as a
// scalar-subquery expression the emitters render in its place, with the
// domain branches (NaN, phi outside [0, 1], lower >= upper) resolved at
// runtime instead.
func lowerHistogramKernelScalars(c *parser.Call, s schema.Metrics, ctx lowerCtx) (phiArg, error) {
	if c.Func.Name == histogramFractionFn {
		lower, err := histogramFractionBound(c.Args[0], s, ctx)
		if err != nil {
			return phiArg{}, err
		}
		upper, err := histogramFractionBound(c.Args[1], s, ctx)
		if err != nil {
			return phiArg{}, err
		}
		return phiArg{fraction: &chplan.HistogramFraction{Lower: lower, Upper: upper}}, nil
	}
	if lit, ok := tryScalarLiteral(c.Args[0]); ok {
		return phiArg{lit: lit}, nil
	}
	expr, err := lowerScalarArg(c.Args[0], s, ctx)
	if err != nil {
		return phiArg{}, err
	}
	return phiArg{expr: expr}, nil
}

// lowerHistogramQuantile handles `histogram_quantile(phi, X)`. X is
// either:
//
//   - A bare `*parser.VectorSelector` naming a histogram metric —
//     classic (target table `otel_metrics_histogram`) or exponential /
//     native (target table `otel_metrics_exponential_histogram`); OR
//
//   - A composition of `sum [by/without]` aggregations and range-vector
//     functions (`rate`, `increase`) wrapping a bare VectorSelector —
//     i.e. the canonical Prom idiom
//     `histogram_quantile(phi, sum by(le)(rate(metric_bucket[5m])))`.
//     The OTel-CH classic-histogram representation is one row per series
//     with parallel `BucketCounts` × `ExplicitBounds` arrays (no `le`
//     label per row), so the lowering rewrites the inner chain to:
//
//   - Filter the histogram-table Scan to the rate's time window.
//
//   - Collect every in-window row's `ExplicitBounds` × `BucketCounts`
//     pair per by/without group (the `le` label is implicit in the array
//     position and is dropped from the by-clause silently), then merge
//     them over the UNION of their bounds in the cumulative per-`le`
//     domain, reducing each rung with the aggregation's fold — see
//     classicBucketMergeRunsExpr and classicBucketLadderFold.
//
// The native (exp-histogram) path answers the bare selector here, and the
// range-wrapped and aggregated shapes through lowerHistogramKernelAggShape.
//
// Routing decision: the metric-name suffix configured on
// schema.Metrics.ExpHistogramSuffix (default `"_exp_hist"`) selects
// the native path; everything else falls through to the classic
// path. PromQL itself has no naming convention for exp histograms;
// this is a cerberus-side heuristic, configurable per deployment. A
// histogram_fraction over a bare selector does not use it
// (lowerHistogramKernelBare).
//
// Lowering produces either a chplan.HistogramQuantile (classic) or
// chplan.HistogramQuantileNative (exp). The chsql emitter renders the
// quantile arithmetic in two flavours: linear interpolation across
// ExplicitBounds × BucketCounts for the classic case, log-scale
// midpoint estimation across PositiveBucketCounts for the native case.
//
// The result is wrapped in a Project to match the Sample contract
// downstream — `MetricName=”` (Prom quantile drops __name__),
// `Attributes` reconstructed from the per-row Attributes column,
// `TimeUnix = now64(9)` (instant eval anchor), `Value` from the
// interpolated quantile.
func lowerHistogramQuantile(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if c.Func.Name == histogramQuantileFn && len(c.Args) != 2 {
		return nil, fmt.Errorf("promql: histogram_quantile expects 2 arguments, got %d", len(c.Args))
	}
	arg := histogramKernelVectorArg(c)
	// Recognise the canonical Prom idiom — `sum [by/without](rate(...))`
	// — and dispatch to the aggregated-input path. The walker only accepts
	// shapes whose underlying terminal is a bare VectorSelector; anything
	// else falls through to today's bare-selector path (which still emits
	// the existing error message if the shape isn't recognised).
	shape, matched := matchHistogramAggIdiom(arg, s, ctx.lookback())
	if matched && shape.windowRange <= 0 {
		// A range expression under a millisecond (`[1ms/2]`) evaluates to
		// the zero-width window Prometheus reads it as, which holds no
		// sample, so the windowed function answers no series and
		// histogram_quantile the empty vector. The aggregated lowerings
		// bind their window's left bound and staleness lower bound from
		// windowRange unconditionally, so a window that is not positive
		// never reaches them.
		phi, err := lowerHistogramKernelScalars(c, s, ctx)
		if err != nil {
			return nil, err
		}
		return emptyKernelFold(phi, s, ctx)
	}
	if matched {
		// The per-`le` rung fold is resolved here rather than in the
		// matcher because `quantile`'s parameter may be a computed
		// scalar, which needs the schema + lowering context. The fold is
		// only ever read by a classic-bucket lowering, so it is bound
		// under that family's scalar scope; the shaping operators that
		// leave it nil never read it.
		fold, isSum, err := classicBucketLadderFold(
			shape.agg, s, histogramScalarArgCtx(shape.selector, ctx),
		)
		if err != nil {
			return nil, err
		}
		shape.classicFold = fold
		shape.classicFoldIsSum = isSum
	}

	// The bare-selector fallthrough is resolved here rather than after the
	// aggregated dispatch because it, together with the shape above,
	// decides which scope a computed phi lands in — and that has to be
	// settled before phi is lowered.
	vs, isBare := unwrapVectorSelector(arg)

	phi, err := lowerHistogramKernelScalars(c, s, phiScalarArgCtx(shape, matched, vs, isBare, s, ctx))
	if err != nil {
		return nil, err
	}

	if matched && histogramAggShapeLowerable(shape, s) {
		return lowerHistogramKernelAggShape(c, arg, shape, phi, s, ctx)
	}

	// A matched CLASSIC-bucket idiom that is not lowerable is precisely one
	// whose aggregation has no entry in classicBucketLadderFold — the
	// series-SHAPING operators, which reduce nothing and so cannot be
	// expressed as a per-`le` rung fold. Prometheus evaluates them over
	// ordinary float bucket series, and so does cerberus here: the argument
	// goes through the ordinary pipeline (which fans the bucket arrays into
	// `le`-labelled samples) and the ladder is reassembled afterwards. The
	// exp-histogram half deliberately stays out: reference Prometheus DROPS
	// native-histogram samples under every aggregation but sum / avg, so
	// the empty fallback below is its answer there, not a gap.
	if matched && !shape.native {
		return lowerHistogramQuantileClassicFloat(arg, phi, s, ctx)
	}

	if !isBare {
		// The argument may still be a native-histogram MERGE shape that
		// matchHistogramAggIdiom's walker does not recognise —
		// `hist_a + hist_b`, `2 * hist`, an on()/ignoring() sum, … . Those
		// answer histogram-valued under reference Prometheus (the binop /
		// scalar-scaling machinery composes with sum()/avg() exactly the
		// way [isExpHistogramValuedShape]'s own doc describes), so they
		// carry a real merged distribution for histogram_quantile to walk
		// — not the `le`-labelled float samples the fallback below
		// reassembles a ladder from (cerberus issue #2554).
		if phi.fraction != nil {
			if node, matched, err := lowerHistogramValueFnHistogramValuedArg(c, arg, s, ctx); matched {
				return node, err
			}
		} else if node, matched, err := lowerHistogramQuantileHistogramValuedArg(arg, phi, s, ctx); matched {
			return node, err
		}

		// Unrecognised inner shape — `sum by(le)(irate(m_bucket[5m]))`,
		// `m_bucket * 2`, `histogram_quantile(0.9, sum(up))`, … .
		// Reference Prometheus accepts any instant-vector second argument:
		// classic-histogram interpolation reads each float sample's `le`
		// label, and samples WITHOUT an `le` label are skipped (with an
		// info annotation) — so a non-bucket input evaluates to an EMPTY
		// vector, not an error (see promql/engine.go's histogram_quantile
		// float-bucket path).
		//
		// The ordinary pipeline carries exactly that representation: it
		// fans a `<base>_bucket` selector into one Sample row per bucket
		// with a synthesised `le` label (wrapHistogramBucketFanout), and
		// every function, aggregation and operator has a float lowering
		// over those rows. So the argument is lowered as an ordinary float
		// expression (preserving its own rejection/typing errors) and the
		// ladder is reassembled from its `le`-labelled samples, exactly as
		// for the shaping aggregations above. A sample with no parseable
		// `le` drops out of that reassembly, so a non-bucket argument
		// still answers the reference's empty vector — and an argument
		// whose label algebra already rules out `le` (mayCarryBucketBound:
		// `sum(up)`, `vector(1)`, `up * 2`, `abs(up)`, …), or whose own
		// lowering already folded it to zero rows (planProvablyEmpty),
		// folds to that empty vector without being evaluated at all.
		// Where the algebra rules `le` out only by assuming a plain-named
		// series stores none (`up * 2`), and the stored-`le` index serves
		// every table the argument reads, the argument is evaluated
		// behind a gate the index answers instead (storedBucketBoundGate).
		//
		// A mixed relation an intermediate wrapper already lowered
		// (cerberus issue #3562: `histogram_quantile(0.9,
		// sort_by_label(h or f, l))`) is not such a pipeline: its
		// histogram partition is interpolated exactly as the direct mixed
		// `or`'s is above.
		inner, err := lower(arg, s, ctx)
		if err != nil {
			return nil, err
		}
		return histogramQuantileOverUnrecognisedArg(c, inner, phi, s, ctx)
	}

	return lowerHistogramKernelBare(c, vs, phi, s, ctx)
}

// lowerHistogramKernelAggShape is lowerHistogramQuantile's aggregated-input
// path: shape is the matched, lowerable `sum [by/without](rate(...))` idiom
// over arg, and phi the kernel's lowered scalars. A native-histogram
// selector merges and interpolates its exponential buckets, or hands a
// fraction to lowerNativeHistogramValueFn; a classic one folds its `le`
// rungs into the shared classic kernel.
func lowerHistogramKernelAggShape(c *parser.Call, arg parser.Expr, shape histogramAggShape, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if shape.native {
		if phi.fraction != nil {
			return lowerNativeHistogramValueFn(c, s, ctx)
		}
		// Range mode: fan the exp-histogram merge + quantile
		// interpolation across the request's step grid, or — under an
		// absolute `@` — evaluate it once at the pin and broadcast.
		switch rangeGridShapeFor(shape.selector, ctx) {
		case gridFanout:
			return lowerHistogramQuantileNativeAggRange(shape, phi, s, ctx), nil
		case gridBroadcast:
			inner, err := lowerHistogramQuantileNativeAgg(shape, phi, s, ctx)
			if err != nil {
				return nil, err
			}
			return broadcastHistogramAtPin(inner, s, ctx), nil
		}
		return lowerHistogramQuantileNativeAgg(shape, phi, s, ctx)
	}
	if plan, ok, err := tryLowerHistogramQuantileNativeBucketRates(shape, phi, s, ctx, func() (phiArg, error) {
		return lowerHistogramKernelScalars(c, s, ctx)
	}, func() (chplan.Node, error) {
		return lower(arg, s, ctx)
	}); ok {
		return plan, err
	}
	// Range mode: build a per-step plan that fans the bucket
	// aggregation + quantile interpolation across the request's step
	// grid, or — under an absolute `@` — evaluate it once at the pin
	// and broadcast that value over the grid.
	switch rangeGridShapeFor(shape.selector, ctx) {
	case gridFanout:
		return lowerHistogramQuantileClassicAggRange(shape, phi, s, ctx), nil
	case gridBroadcast:
		inner, err := lowerHistogramQuantileAgg(shape, phi, s, ctx)
		if err != nil {
			return nil, err
		}
		return broadcastHistogramAtPin(inner, s, ctx), nil
	}
	return lowerHistogramQuantileAgg(shape, phi, s, ctx)
}

// lowerHistogramKernelBare is lowerHistogramQuantile's bare-selector path
// over vs, with phi the kernel's lowered scalars: the exponential-histogram
// quantile (or, for a fraction, lowerNativeHistogramValueFn) over a native
// histogram, the classic kernel over the selector's bucket arrays otherwise.
//
// A fraction reads the kinds [histogramFractionKinds] names.
func lowerHistogramKernelBare(c *parser.Call, vs *parser.VectorSelector, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if phi.fraction != nil {
		classic, native := histogramFractionKinds(vs, s, ctx)
		switch {
		case classic && native:
			return lowerHistogramFractionBothKinds(c, vs, phi, s, ctx)
		case native:
			return lowerNativeHistogramValueFn(c, s, ctx)
		}
		return lowerHistogramKernelBareClassic(vs, phi, s, ctx)
	}
	if namesExpHistogram(vs, s) {
		// Range mode (ctx.step > 0): build a per-step plan that fans the
		// exponential-histogram quantile interpolation across the
		// request's step grid. Each anchor independently runs the LWR
		// projection over the per-row exp-histogram fields and feeds a
		// merged distribution into HistogramQuantileNative, so the matrix
		// pivot sees one quantile row per (series, anchor) rather than
		// the single instant-mode `now64(9)` row repeated for every
		// step. An absolute `@` pins that window for the whole query, so
		// it is evaluated once and broadcast instead.
		switch rangeGridShapeFor(vs, ctx) {
		case gridFanout:
			return lowerHistogramQuantileNativeBareRange(vs, phi, s, ctx), nil
		case gridBroadcast:
			inner, err := lowerHistogramQuantileNative(vs, phi, s, ctx)
			if err != nil {
				return nil, err
			}
			return broadcastHistogramAtPin(inner, s, ctx), nil
		}
		return lowerHistogramQuantileNative(vs, phi, s, ctx)
	}

	return lowerHistogramKernelBareClassic(vs, phi, s, ctx)
}

// histogramFractionKinds reports which histograms a histogram_fraction over
// the bare selector vs reads: classic ones, native ones or both.
//
// One pinned name is a native histogram's unless it is a classic histogram's
// `_bucket` series: no classic row answers any other name
// ([histogramQuantileMatcherPredicate]), and a native histogram carries its
// name whether or not it ends in the exponential-histogram suffix. A selector
// of no one name reads both, less the kind its known names rule out
// ([histogramKindsNamed]) and one whose table is not read. Where the native
// histograms cannot be read, the suffix alone decides.
func histogramFractionKinds(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (classic, native bool) {
	if !expHistogramLoweringAvailable(s, ctx) || ctx.unreadTable(s.ExpHistogramTable) {
		native = namesExpHistogram(vs, s)
		return !native, native
	}
	if !hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
		classic = strings.HasSuffix(metricNameFromMatchers(vs.LabelMatchers), bucketSuffix)
		return classic, !classic
	}
	classic, native = histogramKindsNamed(vs.LabelMatchers)
	if native && ctx.unreadTable(s.HistogramTable) {
		classic = false
	}
	return classic, native
}

// lowerHistogramFractionBothKinds is histogram_fraction over a selector of
// classic and native histograms: the fraction of every one of either kind it
// selects, which the two tables hold apart. Both drop their name, so a classic
// and a native histogram of one label set are two series Prometheus refuses to
// answer in one vector.
func lowerHistogramFractionBothKinds(c *parser.Call, vs *parser.VectorSelector, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	native, err := lowerNativeHistogramValueFn(c, s, ctx)
	if err != nil {
		return nil, err
	}
	classic, err := lowerHistogramKernelBareClassic(vs, phi, s, ctx)
	if err != nil {
		return nil, err
	}
	union := &chplan.UnionAll{Inputs: []chplan.Node{classic, native}}
	attributes, timestamp := &chplan.ColumnRef{Name: s.AttributesColumn}, &chplan.ColumnRef{Name: s.TimestampColumn}
	guarded := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          union,
		GroupBy:        []chplan.Expr{attributes},
		GroupByAliases: []string{s.AttributesColumn},
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}}, Alias: s.ValueColumn},
		},
		Having: duplicateLabelsetRowCountGuardExpr(),
	}
	if rangeGridShapeFor(vs, ctx) == gridSingleAnchor {
		// Each half stamps the instant it evaluates at itself.
		guarded.AggFuncs = append(guarded.AggFuncs, chplan.AggFunc{Fn: chplan.FnAny, Args: []chplan.Expr{timestamp}, Alias: s.TimestampColumn})
	} else {
		guarded.GroupBy = append(guarded.GroupBy, timestamp)
		guarded.GroupByAliases = append(guarded.GroupByAliases, s.TimestampColumn)
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: guarded,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// histogramKindsNamed reports which histograms the `__name__` matchers can
// name: a classic one by its `_bucket` series, as a pinned selector names it,
// and a native one by any other name. Both, unless a regular expression that
// matches a finite set of names rules one out.
func histogramKindsNamed(matchers []*labels.Matcher) (classic, native bool) {
	classic, native = true, true
	for _, m := range matchers {
		if m.Name != model.MetricNameLabel || m.Type != labels.MatchRegexp {
			continue
		}
		names := m.SetMatches()
		if len(names) == 0 {
			continue
		}
		isBucket := func(name string) bool { return strings.HasSuffix(name, bucketSuffix) }
		classic = classic && slices.ContainsFunc(names, isBucket)
		native = native && slices.ContainsFunc(names, func(name string) bool { return !isBucket(name) })
	}
	return classic, native
}

// lowerHistogramKernelBareClassic is [lowerHistogramKernelBare] over the
// classic bucket arrays vs selects.
func lowerHistogramKernelBareClassic(vs *parser.VectorSelector, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	// Range mode: build a per-step plan that fans the classic-histogram
	// bucket array forward through a StepGrid + LWR window so each step
	// in `[start, end]` emits its own quantile row. Pool-AK flagged the
	// now64(9) hardcode in this lowering as the `histogram_quantile
	// classic-bucket still hardcodes now64(9) in range mode` bug surfaced
	// when finishing the per-step LWR rework (PR #347). An absolute `@`
	// pins one window for the whole query, so it is evaluated once and
	// broadcast over the grid rather than fanned.
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		return lowerHistogramQuantileClassicBareRange(vs, phi, s, ctx), nil
	case gridBroadcast:
		inner, err := lowerHistogramQuantileClassicBare(vs, phi, s, ctx)
		if err != nil {
			return nil, err
		}
		return broadcastHistogramAtPin(inner, s, ctx), nil
	}
	return lowerHistogramQuantileClassicBare(vs, phi, s, ctx)
}

// histogramQuantileOverUnrecognisedArg is lowerHistogramQuantile's
// unrecognised-inner-shape fallback over arg's ordinary lowering inner:
// see the comment at its call site.
func histogramQuantileOverUnrecognisedArg(c *parser.Call, inner chplan.Node, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if err := requireMixedPlanPolicy(inner, mixedHistogramValueFamily, mixedBespoke); err != nil {
		return nil, err
	}
	if mixedRowsNeedPreparation(inner) {
		partition := wrapMixedHistogramPartition(inner, s)
		if phi.fraction != nil {
			return lowerHistogramValueFnOverProjection(c, partition, s, ctx)
		}
		return lowerHistogramQuantileNativeOverProjection(partition, phi, s), nil
	}
	if planProvablyEmpty(inner) {
		return emptyKernelFold(phi, s, ctx)
	}
	if arg := histogramKernelVectorArg(c); !mayCarryBucketBound(arg) {
		site, ok := storedBucketBoundGate(arg, inner, s)
		if !ok || ctx.foldStoredBucketBounds {
			return emptyKernelFold(phi, s, ctx)
		}
		ctx.storedBucketBounds.record(site)
		inner = gateLeafScans(inner, func() chplan.Expr { return site.predicate(s) })
	}
	return lowerHistogramQuantileClassicFloatOverPlan(inner, phi, floatLadderSigned, s, ctx), nil
}

// emptyKernelFold is [emptyVectorFold] for a kernel call whose scalar
// arguments are phi. PromQL evaluates them whatever the vector holds, so the
// query fails where one of them does: the fold's value reads each computed
// one, though no row carries it.
func emptyKernelFold(phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	fold, err := emptyVectorFold(s, ctx)
	if err != nil || !phi.computed() {
		return fold, err
	}
	value := phi.expr
	if phi.fraction != nil {
		value = hvAdd(phi.fraction.Lower, phi.fraction.Upper)
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: fold,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: value, Alias: s.ValueColumn},
		},
	}, nil
}

// histogramScalarArgCtx returns the context a computed scalar argument of
// a histogram_quantile call over vs must be lowered under.
//
// A computed scalar compiles to a per-step map subscripted by the column
// naming the current evaluation step (see lowerCtx.scalarAnchorColumn).
// The *Range fan-out lowerings evaluate above a per-anchor fan-out, whose
// scope names the step stepGridAnchorColumn and does NOT carry the Sample
// timestamp column — that is the projection's own output. Every other
// shape, instant and `@`-pinned broadcast alike, embeds the scalar in a
// row position where the Sample timestamp column is in scope.
func histogramScalarArgCtx(vs *parser.VectorSelector, ctx lowerCtx) lowerCtx {
	if rangeGridShapeFor(vs, ctx) == gridFanout {
		return ctx.withStepGridAnchor()
	}
	return ctx
}

// phiScalarArgCtx resolves histogramScalarArgCtx for phi, whose selector
// depends on which of lowerHistogramQuantile's three dispatch families
// claims the call: the aggregated idiom, the bare selector, or the
// float-bucket fallbacks. Both fallbacks — a matched-but-unfoldable
// shaping aggregation and an unrecognised inner shape — lower their
// argument through the ordinary sample pipeline, so their scope carries
// the Sample timestamp column and ctx passes through unchanged.
//
// A matched-and-lowerable idiom — exp-histogram or classic alike — keeps
// evaluating above its per-anchor fan-out (histogramScalarArgCtx's
// stepGridAnchorColumn scope): lowerHistogramQuantileNativeAgg{,Range}
// for exp-histogram, lowerHistogramQuantileAgg/…AggRange's array-domain
// rung fold for classic. tryLowerHistogramQuantileNativeBucketRates is
// the one exception — its float-domain reuse
// (lowerHistogramQuantileClassicFloatOverPlan) re-forms a Sample-row
// contract keyed on the Sample timestamp column instead, so it re-lowers
// phi itself under the ordinary ctx when it takes over, rather than
// reusing the stepGridAnchorColumn-scoped phi built here.
func phiScalarArgCtx(
	shape histogramAggShape,
	matched bool,
	vs *parser.VectorSelector,
	isBare bool,
	s schema.Metrics,
	ctx lowerCtx,
) lowerCtx {
	switch {
	case matched && histogramAggShapeLowerable(shape, s):
		return histogramScalarArgCtx(shape.selector, ctx)
	case matched, !isBare:
		return ctx
	default:
		return histogramScalarArgCtx(vs, ctx)
	}
}

// lowerHistogramQuantileClassicBare is the instant-mode lowering for
// `histogram_quantile(phi, <bare classic-histogram selector>)` — one
// quantile row per series over the newest sample within the selector's
// anchor. It is the pinned-`@` half of the range-mode split as well as
// the instant path, which is why it is named alongside its three
// siblings (lowerHistogramQuantileAgg / …Native / …NativeAgg) rather
// than left inline.
func lowerHistogramQuantileClassicBare(
	vs *parser.VectorSelector,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	// Target the classic-histogram table directly. OTel-CH classic
	// histograms are one row per series with parallel BucketCounts +
	// ExplicitBounds arrays (no `le` label per row), under the bare
	// metric name. Strip the conventional `_bucket` suffix off the
	// `__name__` matcher so a Grafana query of
	// `rate(<X>_bucket[5m])` filters against `MetricName='<X>'`.
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.HistogramTable), Table: s.HistogramTable}
	pred, leMatchers := histogramQuantileMatcherPredicate(vs.LabelMatchers, s, nameResolutionWindow(vs, ctx))
	pred, err := andInstantWindow(pred, vs, s.TimestampColumn, ctx)
	if err != nil {
		return nil, err
	}
	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	// Each `le` rung takes its own newest sample in the window, which a
	// bucket-layout change parts from the series' newest row — see
	// classic_bucket_bare_ladder.go.
	ladder := classicBareLadder(classicBareInstantLayouts(classicBareRows(input, s), s), []string{s.AttributesColumn}, leMatchers, s)

	hq := &chplan.HistogramQuantile{
		Input:                ladder,
		Phi:                  phi.lit,
		PhiExpr:              phi.expr,
		Fraction:             phi.fraction,
		BucketCountsColumn:   s.BucketCountsColumn,
		ExplicitBoundsColumn: s.ExplicitBoundsColumn,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}
	hq = ctx.lowerers.QuantileRankWalk.LowerQuantileRankWalk(hq)

	// Wrap in a Project to match the Sample-row contract downstream
	// (MetricName='', Attributes=<gkey>, TimeUnix=now64(9), Value=value).
	// Mirrors wrapAggregateForSample in lower.go.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: chplan.NowNano(), Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// histogramQuantilesMinArgs is the smallest legal arity of
// `histogram_quantiles(<vector>, "<label>", <phi>, ...)`: a vector, the
// quantile-label name, and at least one phi.
const histogramQuantilesMinArgs = 3

// lowerHistogramQuantiles handles the experimental, variadic
// `histogram_quantiles(<vector>, "<labelName>", phi0, phi1, ...)`.
//
// Reference Prometheus semantics (promql.funcHistogramQuantiles):
// compute `histogram_quantile(phi_i, <vector>)` for EACH phi in one pass
// over the input, and for every (input series × phi) emit one output
// series whose label set is the input series' labels with `__name__`
// dropped and a new label `<labelName>=<FormatOpenMetricsFloat(phi)>`
// attached. The phi label value uses OpenMetrics float formatting
// (`0` → `"0.0"`, `1` → `"1.0"`, `0.5` → `"0.5"`, `-0.1` → `"-0.1"`).
// Out-of-domain phi (< 0 / > 1 / NaN) carries the same per-quantile
// warning + saturating value as the singular function — that behaviour
// lives entirely inside the per-phi kernel, so reusing it gives parity
// for free.
//
// Lowering strategy: fan out over the variadic phi list. Each phi
// reuses lowerHistogramQuantile as the per-phi kernel by synthesising a
// singular `histogram_quantile(phi_i, <vector>)` call, then wraps the
// kernel's Sample-row output in a Project that overrides the Attributes
// map with `mapConcat(Attributes, map('<labelName>', '<phiStr>'))` —
// the same label-injection shape histogram_bucket.go uses for `le`.
// mapConcat with the synthetic single-entry map on the right overwrites
// any pre-existing `<labelName>` key, matching Prom's
// `NewBuilder(lbls).Set(labelName, phiStr)`. The per-phi arms are then
// stitched with UNION ALL: each arm produces a disjoint label set (the
// phi label differs), so UNION ALL is the correct, dedup-free
// concatenation. A single-phi call collapses to the lone arm (UnionAll
// rejects degenerate single-arm unions), so the phi label is still
// injected but no union is emitted.
func lowerHistogramQuantiles(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) < histogramQuantilesMinArgs {
		return nil, fmt.Errorf(
			"promql: histogram_quantiles expects at least %d arguments (vector, label, phi...), got %d",
			histogramQuantilesMinArgs, len(c.Args),
		)
	}
	vectorArg := c.Args[0]
	labelName, err := stringArg(c.Args[1], "histogram_quantiles", "label")
	if err != nil {
		return nil, err
	}

	phiArgs := c.Args[2:]
	levels, shareableKernelPhi, allConstant := constantHistogramQuantileLevels(phiArgs)
	if allConstant && shareableKernelPhi != nil {
		kernelCall := &parser.Call{
			Func: parser.Functions["histogram_quantile"],
			Args: parser.Expressions{shareableKernelPhi, vectorArg},
		}
		kernel, err := lowerHistogramQuantile(kernelCall, s, ctx)
		if err != nil {
			return nil, err
		}
		shared, replacements := lowerSharedHistogramQuantileKernels(kernel, labelName, levels)
		if replacements > 0 {
			return shared, nil
		}
	}

	arms := make([]chplan.Node, 0, len(phiArgs))
	for _, phiExpr := range phiArgs {
		// Reuse the singular kernel: synthesise
		// `histogram_quantile(phi_i, <vector>)`. The kernel handles every
		// input shape (classic / native bare selector, the sum-rate idiom)
		// plus the phi-domain saturation + computed-phi paths, so the
		// plural function inherits all of it.
		kernelCall := &parser.Call{
			Func: parser.Functions["histogram_quantile"],
			Args: parser.Expressions{phiExpr, vectorArg},
		}
		kernel, err := lowerHistogramQuantile(kernelCall, s, ctx)
		if err != nil {
			return nil, err
		}

		// Attach the quantile label. The label VALUE is the OpenMetrics
		// float rendering of phi. When phi is a literal (the common case)
		// we fold it at lowering time so the label is a static string.
		// A computed phi (`histogram_quantiles(v, "q", scalar(x))`, which
		// reference Prometheus type-checks and answers by reading phi[0].F
		// per step) renders the same formatting at query time — see
		// [openMetricsFloatExpr].
		var phiLabel chplan.Expr
		if phiLit, ok := tryScalarLiteral(phiExpr); ok {
			phiLabel = &chplan.LitString{V: labels.FormatOpenMetricsFloat(phiLit)}
		} else {
			phiLabel, err = openMetricsFloatExpr(func() (chplan.Expr, error) {
				return lowerScalarArg(phiExpr, s, ctx)
			})
			if err != nil {
				return nil, err
			}
		}
		// No canonicalisation here: the kernel below already binds
		// Attributes canonically and mapConcat appends to that, so every
		// row of one logical series gets the same key order. A stored
		// label named labelName is stripped first: Prometheus SETS the
		// quantile label, and mapConcat keeps duplicate keys rather than
		// letting the later one win.
		arm, err := projectAttributesOverInner(kernel, s, mixedHistogramValueFamily, func(refs sampleRoleRefs) chplan.Expr {
			return &chplan.FuncCall{
				Fn: chplan.FnMapMerge,
				Args: []chplan.Expr{
					&chplan.MapWithoutKeys{Map: refs.Attributes, Keys: []string{labelName}},
					&chplan.FuncCall{
						Fn: chplan.FnMap,
						Args: []chplan.Expr{
							&chplan.LitString{V: labelName},
							phiLabel,
						},
					},
				},
			}
		})
		if err != nil {
			return nil, err
		}
		arms = append(arms, arm)
	}

	if len(arms) == 1 {
		return arms[0], nil
	}
	return &chplan.UnionAll{Inputs: arms}, nil
}

// constantHistogramQuantileLevels returns the complete ordered constant-level
// description and one in-domain phi suitable for lowering the shared kernel.
// A computed level makes the whole call ineligible: returning immediately
// avoids leaving a partially initialized Levels slice that no caller may use.
func constantHistogramQuantileLevels(
	phiArgs parser.Expressions,
) ([]chplan.HistogramQuantileLevel, parser.Expr, bool) {
	if len(phiArgs) <= 1 {
		return nil, nil, false
	}

	levels := make([]chplan.HistogramQuantileLevel, len(phiArgs))
	var shareableKernelPhi parser.Expr
	for i, phiExpr := range phiArgs {
		phi, ok := tryScalarLiteral(phiExpr)
		if !ok {
			return nil, nil, false
		}
		levels[i] = chplan.HistogramQuantileLevel{
			Phi:   phi,
			Label: labels.FormatOpenMetricsFloat(phi),
		}
		if shareableKernelPhi == nil && !math.IsNaN(phi) && phi >= 0 && phi <= 1 {
			shareableKernelPhi = phiExpr
		}
	}
	return levels, shareableKernelPhi, true
}

// lowerSharedHistogramQuantileKernels replaces the singular histogram
// kernels produced from one histogram_quantiles vector argument with plural
// kernels. Equivalence is guaranteed by construction: the caller lowers the
// source vector exactly once, so every kernel reached here is one physical arm
// of the same PromQL input (for example a range wrapper or temporality split),
// not an independently matched sibling query.
//
// Recursing through plan wrappers makes sharing independent of parser spelling:
// parentheses and matcher order are already canonicalised, while by/without,
// instant/range, classic/native and broadcast/fanout shapes keep their normal
// lowering and differ only in where the histogram kernel sits.
func lowerSharedHistogramQuantileKernels(
	n chplan.Node,
	labelName string,
	levels []chplan.HistogramQuantileLevel,
) (chplan.Node, int) {
	copyLevels := func() []chplan.HistogramQuantileLevel {
		return append([]chplan.HistogramQuantileLevel(nil), levels...)
	}
	switch h := n.(type) {
	case *chplan.HistogramQuantile:
		return &chplan.HistogramQuantiles{
			Histogram: h,
			LabelName: labelName,
			Levels:    copyLevels(),
		}, 1
	case *chplan.HistogramQuantileNative:
		return &chplan.HistogramQuantilesNative{
			Histogram: h,
			LabelName: labelName,
			Levels:    copyLevels(),
		}, 1
	}

	replacements := 0
	rewritten, _ := chplan.RewriteChildren(n, func(child chplan.Node) (chplan.Node, bool) {
		out, count := lowerSharedHistogramQuantileKernels(child, labelName, levels)
		replacements += count
		return out, count > 0
	})
	return rewritten, replacements
}

// openMetricsFloatExpr renders Prometheus's
// `labels.FormatOpenMetricsFloat` for a RUNTIME float expression — the
// label value `histogram_quantiles` stamps on each per-phi arm when phi
// is computed rather than literal.
//
// Reference (prometheus/model/labels): the hardcoded cases 1 / 0 / -1 /
// NaN / ±Inf, then `strconv.FormatFloat(f, 'g', -1, 64)`, with `".0"`
// appended when that result carries neither `.` nor `e`. The `%g` half is
// [qlcommon.ShortestGExpr]; this function is the OpenMetrics layout over it.
//
// The hardcoded cases sit INSIDE the decomposition's bindings rather than
// short-circuiting them, because ClickHouse evaluates an `arrayMap`
// lambda's body for every element regardless of which `multiIf` arm wins.
// That is safe: the decomposition reads a NaN or infinity's rendering as
// an ordinary digit string and answers something the arm below discards —
// see [qlcommon.ShortestGExpr]'s own note on `toInt64OrZero`.
//
// `newPhi` mints the phi expression; it is called twice (the value and
// its CH rendering) because chplan Expr trees must stay trees. It is a
// factory rather than a value for the same reason limitRatioPredicate's
// is.
func openMetricsFloatExpr(newPhi func() (chplan.Expr, error)) (chplan.Expr, error) {
	phiValue, err := newPhi()
	if err != nil {
		return nil, err
	}
	phiDigits, err := newPhi()
	if err != nil {
		return nil, err
	}
	call := func(fn chplan.Fn, args ...chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: fn, Args: args}
	}
	str := func(v string) chplan.Expr { return &chplan.InlineString{V: v} }
	f := func(v float64) chplan.Expr { return &chplan.LitFloat{V: v} }
	bin := func(op chplan.BinaryOp, l, r chplan.Expr) chplan.Expr {
		return &chplan.Binary{Op: op, Left: l, Right: r}
	}
	return qlcommon.ShortestGExpr(phiValue, phiDigits, func(g qlcommon.ShortestGParts) chplan.Expr {
		v := g.Value
		// CH's fixed notation already matches Go's over the whole [-4, 6)
		// exponent range; only Go's trailing `.0` for integral values is
		// missing.
		fixed := call(chplan.FnConcat, g.Sign,
			call(chplan.FnIf, bin(chplan.OpGt, g.PointPos, &chplan.LitInt{V: 0}),
				g.Rendered, call(chplan.FnConcat, g.Rendered, str(".0"))))
		return call(chplan.FnMultiIf,
			call(chplan.FnIsNaN, v), str("NaN"),
			bin(chplan.OpEq, v, f(1)), str("1.0"),
			bin(chplan.OpEq, v, f(0)), str("0.0"),
			bin(chplan.OpEq, v, f(-1)), str("-1.0"),
			bin(chplan.OpAnd, call(chplan.FnIsInfinite, v), bin(chplan.OpGt, v, f(0))), str("+Inf"),
			call(chplan.FnIsInfinite, v), str("-Inf"),
			g.UseSci, g.Sci,
			fixed)
	}), nil
}

// histogramAggShape collects the bits we need to build the
// aggregated-input plan for `histogram_quantile(phi, <agg>(rate(<sel>[range])))`.
//
// `selector` is the underlying bare VectorSelector (carrying the metric
// name + label matchers). `agg` carries
// the AggregateExpr metadata (Op, Grouping, Without) when a wrapping
// aggregation is present; nil means "no aggregation wrap, just rate(...)".
type histogramAggShape struct {
	selector *parser.VectorSelector
	// native is whether selector names an exponential histogram
	// ([namesExpHistogram]). Only a shape of matchHistogramAggIdiom, which
	// takes either kind, carries it.
	native bool
	// windowRange is the window the shape reduces over, and every shape
	// matchHistogramAggIdiom yields carries a STRICTLY POSITIVE one: the
	// `[range]` of the wrapping range-vector function, which the
	// PromQL grammar's positive_duration_expr refuses to parse as anything
	// else, or instantLookback (5m) for the #1692 no-range-wrapper shape.
	// lowerHistogramQuantileAgg and lowerHistogramQuantileNativeAgg bind the
	// window's left bound and its staleness lower bound from it
	// unconditionally, and
	// histogram_quantile_window_range_test.go:`func TestMatchHistogramAggIdiomAlwaysYieldsPositiveWindowRange(`
	// pins that positivity at both sources.
	windowRange time.Duration
	// matrix is the matched range-vector selector, nil for a shape with no
	// `[range]` of its own. The instant-domain fit records how far the
	// edges of a window it cut back to the stored range lie beyond the cut
	// under this selector ([domainFit.windowBeyond]).
	matrix *parser.MatrixSelector
	// startBeyond and endBeyond are how far the start and the end of the
	// window Prometheus reads lie beyond the window the shape reads, set
	// by [histogramAggShape.withWindowBeyond] on the lowerings that
	// extrapolate to them and zero everywhere else.
	startBeyond, endBeyond time.Duration
	// windowFn is the matched range-vector function name. It decides
	// both how a series' in-window samples reduce to one value per `le`
	// (histogramWindowFold) and how many samples that reduction needs
	// before it emits anything (histogramWindowMinSamples).
	windowFn string
	agg      *parser.AggregateExpr
	// classicFold is the per-`le` rung reduction the classic-histogram
	// paths apply, resolved from `agg` by classicBucketLadderFold (SUM
	// when `agg` is nil — a bare `rate(...)` still folds every in-window
	// row of a series into one ladder). nil means no classic lowering
	// exists for that operator. The matcher leaves this unset; the
	// dispatcher fills it, because resolving `quantile`'s parameter needs
	// the schema + lowering context the matcher does not have.
	classicFold classicBucketRungFold
	// classicFoldIsSum is true exactly when classicFold is the SUM
	// reduction — the only fold classicBucketMergeShapingSumMap
	// (classic_bucket_merge_summap.go) may replace. Set alongside
	// classicFold by the same dispatcher assignment, from
	// classicBucketLadderFold's own isSum return.
	classicFoldIsSum bool
}

// histogramWindowMinSamples maps a matched range-vector function to the
// number of samples reference PromQL needs inside `[range]` before it emits
// at an anchor. rate / increase span a delta between two points and emit
// nothing with fewer; sum_over_time, avg_over_time, max_over_time,
// min_over_time and last_over_time fold whatever is there, so one sample is
// a valid window.
func histogramWindowMinSamples(fn string) int {
	switch fn {
	case rateWindowFn, increaseWindowFn, deltaWindowFn, irateWindowFn, ideltaWindowFn:
		return rateMinSamples
	}
	return stalenessMinSamples
}

// withWindowBeyond returns shape carrying how far the edges of the window
// Prometheus reads lie beyond the window the shape reads, which differ
// only for a window the instant-domain fit cut back to the stored range.
// A lowering that extrapolates a single instant's window to its edges
// calls it, and so records that it reads them ([domainFit.checkBeyondRead]).
func (shape histogramAggShape) withWindowBeyond(ctx lowerCtx) histogramAggShape {
	shape.startBeyond, shape.endBeyond = ctx.domain.windowBeyond(shape.matrix)
	return shape
}

// ratePerSecond is `rate`'s divisor, the length in seconds of the window
// Prometheus reads, or nil for every other function.
func (shape histogramAggShape) ratePerSecond() chplan.Expr {
	if shape.windowFn != rateWindowFn {
		return nil
	}
	return &chplan.LitFloat{V: (shape.windowRange + shape.startBeyond + shape.endBeyond).Seconds()}
}

// minSamples is the matched function's per-series "no sample emitted"
// floor. Reference PromQL applies it to each SERIES independently, so the
// per-series stage is the only place it can be enforced.
func (shape histogramAggShape) minSamples() int {
	return histogramWindowMinSamples(shape.windowFn)
}

// matchHistogramAggIdiom walks the expression tree looking for the
// shape `[sum|avg by/without (...) ((paren))*] <range-fn>((paren)*
// <VectorSelector>[range])`. Returns the captured shape on a match.
//
// Accepted shapes (after peeling ParenExpr / StepInvariantExpr at each
// level):
//   - rate(metric_bucket[5m])
//   - increase(metric_bucket[5m])
//   - sum_over_time(metric_bucket[5m])   (DELTA-histogram aggregation)
//   - avg_over_time / max_over_time / min_over_time / last_over_time
//     (metric_bucket[5m])                (classic histograms only)
//   - sum by(le)(rate(metric_bucket[5m]))
//   - avg by(le)(rate(metric_bucket[5m]))
//   - sum by(le)(sum_over_time(metric_bucket[5m]))
//   - sum without(...) (rate(metric_bucket[5m]))
//   - avg without(...) (increase(metric_bucket[5m]))
//
//   - min / max / count / group / stddev / stdvar / quantile in place of
//     sum / avg (classic histograms only — see classicBucketLadderFold)
//
// Anything else returns ok=false and the caller falls through to the
// bare-selector path: range-vector functions outside the list above, and
// deeper nestings (e.g. `sum(sum(...))`).
//
// WHICH aggregation operators lower is deliberately not decided here.
// The matcher captures any aggregation wrapper; classicBucketLadderFold
// answers whether that operator has a per-`le` rung reduction, and
// histogramAggShapeLowerable combines that with the metric's histogram
// flavour. Keeping the operator table in one place is what let `quantile`
// join the set without a second gate to update.

// classicBucketRungFold reduces one `le` rung's per-row cumulative counts
// into the group's rung for that bound. `rungs` is an Array expression
// holding the contributing rows' cumulative counts at that bound.
type classicBucketRungFold func(rungs chplan.Expr) chplan.Expr

// promGroupSampleValue is the value PromQL's `group` aggregation writes
// into every output sample. It carries no data from the input, only the
// fact that the group exists.
const promGroupSampleValue = 1.0

// classicBucketLadderFold maps a PromQL aggregation to the ClickHouse
// reduction that folds one `le` rung across a group's rows.
//
// Prometheus aggregates classic histograms in the CUMULATIVE domain: each
// input series is one already-cumulative float sample per `le`, and
// `sum by(le)` / `max by(le)` / … reduce those floats rung by rung. This
// table is that reduction transcribed — which is why it is total over
// every non-parameterised aggregation rather than the `sum` / `avg`
// whitelist an element-wise PER-BUCKET collapse forces. A per-bucket
// collapse is only sound for reducers that commute with the running
// total (`sum`, and `avg` by scale-invariance); folding in the cumulative
// domain has no such restriction because the ladder is built BEFORE the
// reduction. See classicBucketMergeRunsExpr for that construction.
//
// `quantile(phi, ...)` is the one PARAMETERISED aggregation with an
// entry: it reduces each `le` group to a single value exactly as `min` /
// `stddev` do, so it folds a rung like any other reducer — see
// promQuantileRungFold. The other three (`topk` / `bottomk` /
// `count_values`) have no entry because they are not reductions at all:
// `topk` / `bottomk` SELECT a subset of the input series and keep their
// full label sets, and `count_values` MINTS a label whose values are
// sample values. Neither collapses an `le` group to one value per rung,
// so no fold could express them without inventing a number.
//
// A nil result means "this operator has no per-rung reduction", and it is
// the routing signal lowerHistogramQuantile uses to send the query through
// lowerHistogramQuantileClassicFloat instead — the float-domain evaluator
// that reproduces what Prometheus does with these operators.
// The bool return is classicFoldIsSum: true exactly when the returned fold
// is the SUM reduction (the nil-agg bare-rate case, or parser.SUM) — the
// only fold classic_bucket_merge_summap.go's sumMap-based shaping may
// replace. See histogramAggShape.classicFoldIsSum.
func classicBucketLadderFold(agg *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (classicBucketRungFold, bool, error) {
	arrayFold := func(fn chplan.Fn) classicBucketRungFold {
		return func(rungs chplan.Expr) chplan.Expr {
			return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{rungs}}
		}
	}
	// reduceFold's agg parameter is arrayReduce's aggregate-name STRING
	// argument (see chplan.FnArrayReduce's doc comment) — data CH
	// interprets, not a chsql-resolved Fn — so it stays a string.
	reduceFold := func(agg string) classicBucketRungFold {
		return func(rungs chplan.Expr) chplan.Expr {
			return &chplan.FuncCall{
				Fn:   chplan.FnArrayReduce,
				Args: []chplan.Expr{&chplan.LitString{V: agg}, rungs},
			}
		}
	}
	if agg == nil {
		// A bare `rate(...)` with no aggregation wrapper still folds every
		// in-window row of a series into one ladder, and summing is what
		// that window collapse means.
		return arrayFold(chplan.FnArraySum), true, nil
	}
	switch agg.Op {
	case parser.SUM:
		return arrayFold(chplan.FnArraySum), true, nil
	case parser.AVG:
		return arrayFold(chplan.FnArrayAvg), false, nil
	case parser.MIN:
		return arrayFold(chplan.FnArrayMin), false, nil
	case parser.MAX:
		return arrayFold(chplan.FnArrayMax), false, nil
	case parser.COUNT:
		// Prom's `count` is the number of contributing series at that
		// `le`; here it is the number of contributing ROWS, the same
		// window model every other fold on this path uses.
		return arrayFold(chplan.FnLength), false, nil
	case parser.GROUP:
		return func(chplan.Expr) chplan.Expr {
			return &chplan.LitFloat{V: promGroupSampleValue}
		}, false, nil
	case parser.STDDEV:
		// Prom's stddev / stdvar are POPULATION statistics over the
		// group's samples (promql/engine.go), so stddevPop / varPop.
		return reduceFold("stddevPop"), false, nil
	case parser.STDVAR:
		return reduceFold("varPop"), false, nil
	case parser.QUANTILE:
		phi, err := lowerQuantileParamArg(agg.Param, s, ctx)
		if err != nil {
			return nil, false, err
		}
		return promQuantileRungFold(phi), false, nil
	}
	return nil, false, nil
}

// lowerQuantileParamArg resolves `quantile(<param>, ...)`'s scalar
// parameter into the plan expression the rung fold interpolates with:
// a folded literal for the common `quantile(0.9, ...)` form, otherwise
// the scalar-subquery expression lowerScalarArg builds for a computed
// parameter (`quantile(scalar(x), ...)`). Mirrors how the phi argument of
// histogram_quantile itself is resolved — see phiArg.
func lowerQuantileParamArg(e parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Expr, error) {
	if lit, ok := tryScalarLiteral(e); ok {
		return &chplan.LitFloat{V: lit}, nil
	}
	return lowerScalarArg(e, s, ctx)
}

// promQuantileRungFold folds one `le` rung with PromQL's `quantile`
// aggregation — a transcription of prometheus/promql/quantile.go's
// `quantile()` helper, which is exact linear interpolation between the
// two order statistics straddling `phi * (n - 1)`:
//
//	sort(rungs); rank := phi * (n - 1)
//	lo := floor(rank); hi := min(n - 1, lo + 1); w := rank - lo
//	rungs[lo] * (1 - w) + rungs[hi] * w
//
// Transcribed rather than delegated to ClickHouse's `quantile(phi)`
// aggregate because that one is an APPROXIMATE reservoir-sampling
// estimator (non-deterministic above 8192 samples), while this fold's
// result feeds bucket interpolation that reads the RATIOS between rungs —
// so an estimator's error moves the answer. The arithmetic here is
// exact for any rung count.
//
// A rung array is never empty (a union bound exists because at least one
// row's layout carries it, and the +Inf rung folds over every row), so
// upstream's `len(values) == 0 → NaN` guard has no reachable counterpart.
// An out-of-domain phi is not interpolated at all: PromQL replaces the
// aggregation's value with NaN / ±Inf, so every rung of the ladder
// carries that constant. A literal phi resolves that at lowering time; a
// computed one resolves it at runtime, pairing the sentinel-clamped
// parameter with the matching output guard exactly as the generic
// `quantile` aggregation lowering does.
func promQuantileRungFold(phi chplan.Expr) classicBucketRungFold {
	if lit, ok := phi.(*chplan.LitFloat); ok {
		if infValue, outOfRange := outOfRangePhiInf(lit.V); outOfRange {
			return func(chplan.Expr) chplan.Expr {
				return &chplan.LitFloat{V: infValue}
			}
		}
		return promQuantileInterpolateFold(phi)
	}
	return func(rungs chplan.Expr) chplan.Expr {
		return outOfRangePhiGuardExpr(
			phi,
			promQuantileInterpolateFold(sanitizedPhiParamExpr(phi))(rungs),
		)
	}
}

// promQuantileInterpolateFold is the interpolation itself, for a phi
// already known to be in [0, 1].
func promQuantileInterpolateFold(phi chplan.Expr) classicBucketRungFold {
	return func(rungs chplan.Expr) chplan.Expr {
		sorted := chplan.Expr(&chplan.BareIdent{Name: paramSortedRungs})
		rank := chplan.Expr(&chplan.BareIdent{Name: paramQuantileRank})
		lastIdx := subExpr(toFloat64Expr(&chplan.FuncCall{
			Fn: chplan.FnLength, Args: []chplan.Expr{sorted},
		}), &chplan.LitInt{V: 1})

		lo := &chplan.FuncCall{Fn: chplan.FnFloor, Args: []chplan.Expr{rank}}
		hi := &chplan.FuncCall{Fn: chplan.FnLeast, Args: []chplan.Expr{
			lastIdx, addExpr(lo, &chplan.LitInt{V: 1}),
		}}
		weight := subExpr(rank, lo)

		interpolated := addExpr(
			mulExpr(rungAt(sorted, lo), subExpr(&chplan.LitInt{V: 1}, weight)),
			mulExpr(rungAt(sorted, hi), weight),
		)

		// `phi` is bound once inside the rank, and the sorted array once
		// by the outer binding, so neither the (possibly subquery-valued)
		// parameter nor the rung array is re-evaluated per reference.
		return bindOnce(
			paramSortedRungs,
			&chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{rungs}},
			bindOnce(paramQuantileRank, mulExpr(phi, lastIdx), interpolated),
		)
	}
}

// rungAt indexes a sorted rung array by a zero-based float position,
// converting to ClickHouse's one-based integer subscript.
func rungAt(sorted, idx chplan.Expr) chplan.Expr {
	return &chplan.Subscript{
		Container: sorted,
		Key: addExpr(
			&chplan.FuncCall{Fn: chplan.FnToUInt64, Args: []chplan.Expr{idx}},
			&chplan.LitInt{V: 1},
		),
	}
}

// bindOnce binds `value` to the lambda parameter `name` for the duration
// of `body`, so a sub-expression referenced several times is evaluated
// once. ClickHouse has no `let`, and repeating a rung array (itself an
// arrayFilter over an arrayMap) per reference would both bloat the SQL
// and re-run the filter — `arrayMap(<name> -> body, array(value))[1]` is
// the single-element-array idiom that stands in for one.
func bindOnce(name string, value, body chplan.Expr) chplan.Expr {
	return &chplan.Subscript{
		Container: &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{name}, Body: body},
			&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{value}},
		}},
		Key: &chplan.LitInt{V: 1},
	}
}

func addExpr(l, r chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpAdd, Left: l, Right: r}
}

func subExpr(l, r chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpSub, Left: l, Right: r}
}

func mulExpr(l, r chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpMul, Left: l, Right: r}
}

func leastExpr(l, r chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnLeast, Args: []chplan.Expr{l, r}}
}

func greatestExpr(l, r chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnGreatest, Args: []chplan.Expr{l, r}}
}

func toFloat64Expr(e chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{e}}
}

// expHistogramAggOpIsMergeable reports whether a PromQL aggregation over
// NATIVE (exponential) histogram series has a merged-distribution
// lowering. Prometheus merges native histograms under `sum` and `avg`;
// every other aggregation DROPS histogram samples with an annotation, so
// an empty result is the reference answer there and the dispatcher lets
// the shape fall through to the empty fold.
func expHistogramAggOpIsMergeable(op parser.ItemType) bool {
	return op == parser.SUM || op == parser.AVG
}

// histogramAggShapeLowerable reports whether a matched aggregation idiom
// has a lowering for the histogram flavour its metric is stored in. The
// two flavours diverge because Prometheus itself does: classic buckets
// are ordinary float series that every aggregation reduces, while native
// histogram samples are dropped by everything except `sum` / `avg`.
func histogramAggShapeLowerable(shape histogramAggShape, s schema.Metrics) bool {
	if shape.native {
		return shape.agg == nil || expHistogramAggOpIsMergeable(shape.agg.Op)
	}
	if shape.agg != nil && !shape.agg.Without && !slices.Contains(shape.agg.Grouping, bucketBoundLabel) {
		// A by() aggregation that omits le collapses the Prometheus bucket
		// series into samples with no bucket-bound label. The float fallback
		// filters those samples, matching histogram_quantile's empty result.
		return false
	}
	return shape.classicFold != nil
}

// namesExpHistogram reports whether vs pins its metric to a name that carries
// the exponential-histogram suffix, written before the braces or as a
// `__name__` matcher. The parser leaves vs.Name empty for the second spelling,
// so the name is read from the matchers, which hold both.
func namesExpHistogram(vs *parser.VectorSelector, s schema.Metrics) bool {
	return s.IsExpHistogramMetric(metricNameFromMatchers(vs.LabelMatchers))
}

func matchHistogramAggIdiom(e parser.Expr, s schema.Metrics, lookback time.Duration) (histogramAggShape, bool) {
	e = peelWrappers(e)

	// Try an outer aggregation wrapper. Which operators actually have a
	// classic-histogram lowering is decided by classicBucketLadderFold,
	// not here — this walker only captures the shape.
	var agg *parser.AggregateExpr
	if a, ok := e.(*parser.AggregateExpr); ok {
		agg = a
		e = peelWrappers(a.Expr)
	}

	// #1692: `histogram_quantile(phi, sum by(le)(<bucket-selector>))` with
	// NO wrapping rate / increase / sum_over_time. This form only exists
	// here when an aggregation DID wrap the selector — with no aggregation
	// at all, `e` is already a bare VectorSelector that the caller's own
	// unwrapVectorSelector fallback routes through lowerHistogramQuantileClassicBare
	// / the native bare-selector path; matching it again here would just
	// duplicate that routing. windowFn="" is the sentinel this shape
	// carries: histogramWindowFold treats it as ordinary instant-vector
	// "latest sample in the staleness lookback" semantics (latestSampleFold)
	// rather than a windowed rate/increase/sum_over_time reduction, and
	// windowRange is set to instantLookback (Prom's 5m default) so the SQL
	// time-window filter matches what a bare selector would use.
	//
	// Gated on the same strict wire-name test #1483 enforces downstream
	// (histogramQuantileMatcherPredicate): a PINNED `__name__` that names
	// neither a `_bucket`-suffixed classic series nor a registered
	// exp-histogram metric holds no bucket arrays, so it must keep
	// falling through to the "unrecognised inner shape" fallback below —
	// matching it here would wrongly route non-bucket aggregations like
	// `sum(up)` through the array-domain histogram machinery instead of
	// the fallback, which answers from whatever `le` labels the float
	// samples carry (none, for `sum(up)`, which it folds to empty).
	// An UNPINNED name (regex / negated matcher) is left to the same
	// downstream wire-name handling the rate/increase/sum_over_time arm
	// already relies on without a name check here.
	if agg != nil {
		if vs, ok := e.(*parser.VectorSelector); ok {
			name, native := metricNameFromMatchers(vs.LabelMatchers), namesExpHistogram(vs, s)
			if name == "" || strings.HasSuffix(name, bucketSuffix) || native {
				return histogramAggShape{
					selector:    vs,
					native:      native,
					windowRange: lookback,
					windowFn:    "",
					agg:         agg,
				}, true
			}
		}
	}

	// Inner must be one of the range-vector calls below over a MatrixSelector.
	call, ok := e.(*parser.Call)
	if !ok {
		return histogramAggShape{}, false
	}
	classicOnly := false
	switch call.Func.Name {
	case avgOverTimeWindowFn, maxOverTimeWindowFn, minOverTimeWindowFn, lastOverTimeWindowFn:
		// Each `le` rung of a classic histogram is an ordinary float
		// series to Prometheus, so these reduce it rung by rung like any
		// other float series: the window's mean, maximum, minimum or
		// newest cumulative count (histogramWindowFold). They are matched
		// for classic buckets only. An exponential histogram keeps its own
		// over-time lowerings (overTimeOverExpHistogram,
		// lastFirstOverExpHistogram), and Prometheus drops histogram
		// samples under max_over_time / min_over_time.
		classicOnly = true
	case rateWindowFn, increaseWindowFn, sumOverTimeWindowFn:
		// Supported range-vector functions on the histogram-array path.
		// `histogram_quantile` is SCALE-INVARIANT — it interpolates the
		// ratio of cumulative bucket counts, so it yields the identical
		// quantile whether the per-`le` window aggregate is a per-second
		// `rate`, a windowed `increase`, or a windowed `sum_over_time`.
		// `sum_over_time(<base>_bucket[w])` is the canonical aggregation for
		// DELTA-temporality histograms (each point is a per-window delta;
		// summing the deltas over the window is the total per `le`), so
		// `histogram_quantile(phi, sum by(le)(sum_over_time(<base>_bucket[w])))`
		// — the shape GCP / OTel delta-histogram dashboards emit — must
		// resolve, not collapse to the empty non-bucket fallback.
	default:
		return histogramAggShape{}, false
	}
	if len(call.Args) != 1 {
		return histogramAggShape{}, false
	}
	ms, ok := peelWrappers(call.Args[0]).(*parser.MatrixSelector)
	if !ok {
		return histogramAggShape{}, false
	}
	vs, ok := peelWrappers(ms.VectorSelector).(*parser.VectorSelector)
	if !ok {
		return histogramAggShape{}, false
	}
	native := namesExpHistogram(vs, s)
	if classicOnly && native {
		return histogramAggShape{}, false
	}
	return histogramAggShape{
		selector:    vs,
		native:      native,
		windowRange: ms.Range,
		matrix:      ms,
		windowFn:    call.Func.Name,
		agg:         agg,
	}, true
}

// lowerHistogramQuantileAgg builds the chplan tree for
// `histogram_quantile(phi, sum [by/without] (rate(<sel>[range])))`
// against the OTel-CH classic-histogram table.
//
// The shape of the produced tree:
//
//	Project [Sample-row contract]
//	  HistogramQuantile phi=phi, cumulative, groupBy=[Attributes]
//	    Project [Attributes, ladder AS BucketCounts, ExplicitBounds]
//	      Project [Attributes (rebuilt from gkeys), merged ladder, union bounds]
//	        Aggregate groupBy=[<user labels>] funcs=[groupArray(ExplicitBounds), groupArray(BucketCounts)]
//	          Filter <metric matchers> AND TimeUnix in (anchor-Range, anchor]
//	            Scan(otel_metrics_histogram)
//
// When `agg` is nil (bare `rate(...)` with no surrounding `sum`),
// the Aggregate groups by the full Attributes map (preserving per-series
// identity), and the inner Project re-surfaces Attributes as-is.
//
// The array-domain path applies only when a `by(...)` aggregation retains
// `le`. OTel-CH stores that label in the parallel bucket arrays, so it is
// omitted from the physical group key: `sum by(le)(...)` collapses to one
// group, while `sum by(le, job)(...)` groups by `job` alone. When `by(...)`
// omits `le`, the ordinary float-bucket path preserves Prometheus's empty
// histogram_quantile result.
//
// For `sum without (k1, k2, ...)`, the standard MapWithoutKeys group
// expression is used (le is not special; if the user lists it, the
// downstream `mapFilter` simply removes a non-existent key).
func lowerHistogramQuantileAgg(shape histogramAggShape, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vs := shape.selector
	shape = shape.withWindowBeyond(ctx)

	// Build the Scan + Filter. The metric-name matcher and any
	// user-supplied label matchers go straight through buildPredicate;
	// the rate's [range] adds the time-bound window. `_bucket` suffix
	// strip mirrors the bare-selector path — see stripBucketSuffix.
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.HistogramTable), Table: s.HistogramTable}
	pred, leMatchers := histogramQuantileMatcherPredicate(vs.LabelMatchers, s, nameResolutionWindow(vs, ctx))

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	// Anchor backfill mirrors selectorAnchor: keep the eval anchor sticky
	// to the surrounding query's end timestamp so the time window stays
	// deterministic across calls (matches what timeBoundExpr does for the
	// bare-selector path under hasModifier).
	if !anchor.anchored() && !ctx.end.IsZero() {
		anchor.setEnd(ctx.end.UTC())
	}
	// Upper bound: TimeUnix <= anchor (Prom's right-closed window).
	rangeEnd := windowRightBoundExpr(anchor)
	pred = andExpr(pred, timeBoundExpr(s.TimestampColumn, anchor))
	// Lower bound: TimeUnix > anchor - Range (Prom's left-open window).
	// shape.windowRange is strictly positive on every shape
	// matchHistogramAggIdiom produces — see [histogramAggShape.windowRange] —
	// so the window always has a real left bound.
	rangeStart := windowLeftBoundExpr(anchor, shape.windowRange)
	pred = andExpr(pred, stalenessLowerBoundExpr(s.TimestampColumn, anchor, shape.windowRange))
	pred = withHistogramRangeStaleDrop(pred, s)

	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	input = classicBucketLeRestriction(input, leMatchers, s)

	// Stage 1: reduce each SERIES' in-window samples to one row, applying
	// the range-vector function's own reduction and its per-series sample
	// floor. Without it the stage below would fold across time and series
	// at once — see histogram_quantile_window.go.
	perSeries := classicBucketWindowStage(input, shape, rangeStart, rangeEnd, s, ctx.resourceBounds)

	// Stage 2: the user's aggregation across those per-series rows.
	// GroupBy comes from the surrounding `sum` clause (dropping `le` from
	// by-lists since OTel-CH classic histograms have no per-bucket rows).
	// The bucket aggregates collect every row's layout + counts so the
	// reshape can merge them across layouts — see
	// classicBucketMergeShaping.
	userGroupBy, userAliases, attrsRebuild := histogramAggGroupBy(
		shape.agg, &chplan.ColumnRef{Name: s.AttributesColumn}, s,
	)
	shaping := ctx.lowerers.ClassicBucketMerge.LowerClassicBucketMerge(shape.classicFold, shape.classicFoldIsSum, s)
	agg := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              perSeries,
		GroupBy:            userGroupBy,
		GroupByAliases:     userAliases,
		AggFuncs:           shaping.aggs,
		DropEmptyOnNoGroup: true,
	}
	// Inner Projects re-shape the aggregate output back into the
	// histogram-row contract HistogramQuantile expects: an Attributes
	// column (rebuilt from the gkey aliases) plus the merged
	// BucketCounts + ExplicitBounds pair.
	rebuilt := shaping.reshape(agg, []chplan.Projection{
		{Expr: attrsRebuild, Alias: s.AttributesColumn},
	}, s)

	hq := &chplan.HistogramQuantile{
		Input:                rebuilt,
		Phi:                  phi.lit,
		PhiExpr:              phi.expr,
		Fraction:             phi.fraction,
		BucketCountsColumn:   s.BucketCountsColumn,
		ExplicitBoundsColumn: s.ExplicitBoundsColumn,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}
	hq = ctx.lowerers.QuantileRankWalk.LowerQuantileRankWalk(hq)

	// Final Sample-row wrapping, same as the bare-selector path.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: chplan.NowNano(), Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// Aliases for the classic-histogram layout merge. The `_hq_` prefix keeps
// them out of the user-label namespace, matching the native-histogram
// merge aliases further down this file.
const (
	// hqAggBoundsListAlias / hqAggCountsListAlias hold the group's
	// groupArray of each row's ExplicitBounds / BucketCounts array.
	hqAggBoundsListAlias = "_hq_bounds_list"
	hqAggCountsListAlias = "_hq_counts_list"
	// hqAggMergedAlias holds the group's merged layout and its
	// not-yet-repaired cumulative ladder, as tuple(bounds, ladder). One
	// sort-and-split pass produces both, so they share one Project layer and
	// the repair layer above reads them by position.
	hqAggMergedAlias = "_hq_merged"
)

// Lambda parameter names for the layout-merge expressions. `bs` / `cs`
// are one row's ExplicitBounds / BucketCounts; `b` / `c` are one bucket's
// bound and count inside a row.
const (
	paramRowBounds   = "bs"
	paramRowCounts   = "cs"
	paramBucketBound = "b"
	paramBucketCount = "c"
	// paramSortedRungs / paramQuantileRank are promQuantileRungFold's
	// single-evaluation bindings: one rung group sorted ascending, and
	// the interpolation rank `phi * (n - 1)` over it.
	paramSortedRungs  = "qs"
	paramQuantileRank = "qr"
)

// classicBucketFiniteExpr reports whether v is neither NaN nor +/-Inf.
//
// Real OTLP data can carry a literal non-finite value inside
// ExplicitBounds (unvalidated input, not a cerberus invariant); folding
// it into the layout union unfiltered leaks it into the node's own
// output ExplicitBounds, where emitHistogramQuantile's overflow-bucket
// clamp (internal/chsql/histogram_quantile.go's highestBound) can return
// it directly as the answered quantile (#2495). This mirrors the same
// isFinite-filtering fix the (since-removed, #2511) window-slide path
// applied at the chplan level, where the sealed Fn vocabulary exposes
// isNaN / isInfinite as separate symbols rather than a combined isFinite
// one.
func classicBucketFiniteExpr(v chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
		&chplan.Binary{
			Op:    chplan.OpOr,
			Left:  &chplan.FuncCall{Fn: chplan.FnIsNaN, Args: []chplan.Expr{v}},
			Right: &chplan.FuncCall{Fn: chplan.FnIsInfinite, Args: []chplan.Expr{v}},
		},
	}}
}

// classicBucketFiniteBoundsRestriction narrows a classic-histogram row's
// BucketCounts x ExplicitBounds arrays to drop any INTERIOR non-finite
// bound (and its paired per-bucket count) — the bare-selector sibling of
// #2495's fix (classicBucketRowEntriesExpr, classic_bucket_bound_runs.go), a pre-release audit finding: `histogram_quantile(0.9, m_bucket)`
// (no `le` matcher, routed through lowerHistogramQuantileClassicBare) had
// no finite-filtering at all, while `histogram_quantile(0.9, sum by(le)
// (rate(m_bucket[5m])))` (the aggregated/merge path) already did — a real
// OTLP row can carry a malformed non-finite `le` boundary inside its
// storage ExplicitBounds, and forwarding it unfiltered leaks it into the
// node's own output ExplicitBounds where emitHistogramQuantile's
// overflow-bucket clamp can return it directly as the answered quantile.
//
// Unlike the merge path (which folds MANY rows' layouts into one union),
// this operates on ONE row's own arrays. The canonical OTel wire shape has
// BucketCounts one longer than ExplicitBounds (the trailing, unpaired
// overflow bucket — "observations above every explicit bound"), but this
// repo's own tests, tooling and the rest of this file do NOT treat that as
// the only legal shape: readSeededClassicHistograms (test/spec/parity_chdb.go)
// documents and reconstructs an EQUAL-length row as "no overflow bucket",
// classicBucketRowEntriesExpr's `arraySlice(cs, 1, length(bs))` already
// tolerates it (an equal-length `cs` yields every element, same as an N+1
// one clipped to N), and classicBucketLeStringExpr's `idx > length(bounds)`
// mapping only ever synthesises "+Inf" when a genuine overflow position
// exists. An index-based restriction — instead of the pairwise arrayFilter
// this function used before — matches that existing convention: index
// positions 1..length(ExplicitBounds) are always the "paired" bucket range
// regardless of which shape BucketCounts has, and whatever sits AFTER that
// range (nothing, for the equal-length shape; exactly one entry, for the
// canonical N+1 shape) is the unpaired overflow count, forwarded
// unconditionally. arraySlice's offset-only form answers `[]` rather than
// erroring when the offset lands past the array's end, so the equal-length
// shape falls out with no separate branch.
//
// Dropping interior position i from ExplicitBounds drops BucketCounts[i]
// too, in lockstep, so the two stay paired; subscripting rather than
// slicing means an all-non-finite or empty row still answers cleanly
// through HistogramQuantile's own existing NaN guards instead of throwing.
// Mirrors hqFloatPairedLadderExpr's identical "drop interior pairs, keep
// the trailing rung" shape for the float-domain path
// (histogram_quantile_float.go), and classicBucketLeRestriction's identical
// index-position idiom (histogram_quantile_le.go) for the `le`-matcher
// case just above this one in the lowering.
func classicBucketFiniteBoundsRestriction(input chplan.Node, s schema.Metrics) chplan.Node {
	eb := chplan.Expr(&chplan.ColumnRef{Name: s.ExplicitBoundsColumn})
	bc := chplan.Expr(&chplan.ColumnRef{Name: s.BucketCountsColumn})

	n := &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{eb}}

	// keptIdx = the 1-based positions in [1, length(ExplicitBounds)] whose
	// bound is finite, in ascending order (arrayFilter preserves source
	// order). Shared with classicBucketSumMapRowArgs
	// (classic_bucket_merge_summap.go) — see
	// classicBucketFiniteBoundKeptIndicesExpr's own doc.
	keptIdx := classicBucketFiniteBoundKeptIndicesExpr(eb)

	finiteBounds := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{"i"},
			Body:   &chplan.Subscript{Container: eb, Key: &chplan.BareIdent{Name: "i"}},
		},
		keptIdx,
	}}
	pairedCounts := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{"i"},
			Body:   &chplan.Subscript{Container: bc, Key: &chplan.BareIdent{Name: "i"}},
		},
		keptIdx,
	}}
	// overflowCounts = whatever of BucketCounts sits past the paired
	// range: empty for the equal-length "no overflow" shape, the single
	// trailing +Inf overflow count for the canonical N+1 shape.
	overflowCounts := &chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
		bc, addExpr(n, &chplan.LitInt{V: 1}),
	}}
	newBucketCounts := &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{pairedCounts, overflowCounts}}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Replacements: []chplan.Projection{
			{Expr: newBucketCounts, Alias: s.BucketCountsColumn},
			{Expr: finiteBounds, Alias: s.ExplicitBoundsColumn},
		},
	}
}

// classicBucketShaping bundles a classic-histogram group's bucket
// aggregates with the reshape they owe the HistogramQuantile node.
type classicBucketShaping struct {
	aggs []chplan.AggFunc
	// fold names the per-rung reduction the groupArray-fold layout merge
	// applies. Unused (but still set) when sumMap is true — see
	// classicBucketMergeShapingSumMap's own doc.
	fold classicBucketRungFold
	// sumMap selects classic_bucket_merge_summap.go's sumMap ladder (over
	// per-row cumulative counts) instead of the groupArray sort-and-split
	// fold. The two ladders answer identically; only their cost differs. Only
	// classicBucketMergeShapingSumMap ever sets it, and only ever for the
	// SUM fold — see ClassicBucketMergeLowerer (lower_strategy.go).
	sumMap bool
}

// classicBucketMergeShaping is the shaping for the aggregated classic
// paths: collect every row's layout and counts, then merge them.
func classicBucketMergeShaping(fold classicBucketRungFold, s schema.Metrics) classicBucketShaping {
	return classicBucketShaping{
		aggs: []chplan.AggFunc{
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
		},
		fold: fold,
	}
}

// reshape wraps a grouped node in the Projects that surface the
// histogram-row contract (ExplicitBoundsColumn + BucketCountsColumn),
// carrying `passthrough` through every layer it adds. The BucketCounts it
// surfaces is a cumulative ladder (chplan.HistogramQuantile's
// BucketCountsColumn contract).
func (sh classicBucketShaping) reshape(
	group chplan.Node,
	passthrough []chplan.Projection,
	s schema.Metrics,
) chplan.Node {
	// Layer 1: the merged layout (every distinct bound any row carried)
	// and the per-`le` ladder folded across the group's rows, as one
	// tuple. Both constructions answer the same question — the cumulative
	// count at each union bound, folded over the rows whose OWN layout
	// carries it — and both produce it one rung at a time rather than by
	// accumulating, so a rung can dip below the one beneath it; the
	// kernel's ensureMonotonicAndIgnoreSmallDeltas repair answers that
	// (chplan.HistogramQuantile). See classic_bucket_bound_runs.go and
	// classic_bucket_merge_summap.go.
	mergedExpr := classicBucketMergeRunsExpr(sh.fold,
		&chplan.ColumnRef{Name: hqAggBoundsListAlias},
		&chplan.ColumnRef{Name: hqAggCountsListAlias})
	if sh.sumMap {
		mergedExpr = classicBucketSumMapMergedExpr()
	}
	merged := append(slices.Clone(passthrough), chplan.Projection{Expr: mergedExpr, Alias: hqAggMergedAlias})

	// Layer 2: the ladder and the layout unpacked into the BucketCounts /
	// ExplicitBounds slots HistogramQuantile reads.
	mergedRef := chplan.Expr(&chplan.ColumnRef{Name: hqAggMergedAlias})
	unpacked := make([]chplan.Projection, 0, len(passthrough)+2)
	for _, p := range passthrough {
		unpacked = append(unpacked, chplan.Projection{Expr: &chplan.ColumnRef{Name: p.Alias}, Alias: p.Alias})
	}
	unpacked = append(
		unpacked,
		chplan.Projection{Expr: tupleAt(mergedRef, runsTupleValues), Alias: s.BucketCountsColumn},
		chplan.Projection{Expr: tupleAt(mergedRef, runsTupleBounds), Alias: s.ExplicitBoundsColumn},
	)

	return &chplan.Project{
		Roles:       metricScanRoles(s, s.HistogramTable),
		Input:       &chplan.Project{Roles: metricScanRoles(s, s.HistogramTable), Input: group, Projections: merged},
		Projections: unpacked,
	}
}

// classicBucketRowTotalExpr renders ONE row's +Inf rung — its total
// observation count — from the row's counts array bound to
// paramRowCounts.
//
// The ladder is a FLOAT domain throughout. Stored counts are unsigned, and
// the per-series stage differences its ladder into per-bucket counts, so
// leaving them unsigned makes a legitimate negative difference underflow —
// and makes CH infer a Variant(Int64, UInt64) that no array aggregate
// accepts. Prometheus's classic buckets are float samples anyway.
func classicBucketRowTotalExpr() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{
		&chplan.FuncCall{
			Fn:   chplan.FnArraySum,
			Args: []chplan.Expr{&chplan.BareIdent{Name: paramRowCounts}},
		},
	}}
}

// histogramAggGroupBy translates the user's `sum [by/without]` clause
// into the chplan.Aggregate.GroupBy + GroupByAliases + the
// Attributes-rebuild expression for the wrapping Project.
//
// agg == nil collapses to a single-group aggregation (the user only
// wrote `rate(...)` with no `sum` wrapper) — still useful because the
// rate's time window still applies.
//
// `identity` is the expression every key is derived from — the series'
// Prometheus-visible label set. It is a parameter rather than a fixed
// [histogramIdentityExpr] because this runs as the SECOND stage of the
// classic-bucket lowering, over the per-series stage's output, where the
// label set is the already-canonicalised Attributes COLUMN that stage
// projected rather than the raw table columns it was built from. Passing
// the raw-column expression there would reference columns the per-series
// grouping has already consumed.
//
// When the caller does pass the raw-column expression, that is a
// series-identity binding site: the whole-Map shapes go through
// [canonicalGroupKeyExpr]. See its doc for why the histogram paths bind
// their own keys instead of routing through the selector projection. A
// key derived from an earlier stage's aliased output inherits that
// canonicalisation and must not be re-wrapped.
func histogramAggGroupBy(agg *parser.AggregateExpr, identity chplan.Expr, s schema.Metrics) ([]chplan.Expr, []string, chplan.Expr) {
	if agg == nil {
		// `histogram_quantile(phi, rate(metric[5m]))` — group by series
		// identity so each series gets its own bucket-rate vector.
		return []chplan.Expr{identity},
			[]string{"gkey_0"},
			&chplan.ColumnRef{Name: "gkey_0"}
	}
	if agg.Without {
		// `sum without (...)` — single group key derived from
		// mapFilter on Attributes. `le` doesn't exist in OTel-CH but
		// listing it is harmless (no-op key removal). Empty `without ()`
		// is the degenerate "remove nothing" shape: group by the full
		// Attributes map directly (CH rejects mapFilter with an empty
		// IN list as a syntax error).
		if len(agg.Grouping) == 0 {
			return []chplan.Expr{identity},
				[]string{"gkey_0"},
				&chplan.ColumnRef{Name: "gkey_0"}
		}
		return []chplan.Expr{
				&chplan.MapWithoutKeys{
					Map:  identity,
					Keys: append([]string(nil), agg.Grouping...),
				},
			},
			[]string{"gkey_0"},
			&chplan.ColumnRef{Name: "gkey_0"}
	}
	// `sum by (...)` — drop `le` from the user's list (the bucket
	// distribution lives in the array, not in an Attributes key).
	labels := dropLabel(agg.Grouping, bucketBoundLabel)
	if len(labels) == 0 {
		// Either `sum by()` or `sum by(le)` — collapse to a single
		// group and project an empty Attributes map. This is the same
		// path emptyAttrsMap takes in wrapAggregateForSample.
		return nil, nil, emptyAttrsMap()
	}
	groupBy := make([]chplan.Expr, len(labels))
	aliases := make([]string, len(labels))
	mapArgs := make([]chplan.Expr, 0, len(labels)*2)
	for i, label := range labels {
		alias := fmt.Sprintf("gkey_%d", i)
		groupBy[i] = attributeLookupExpr(identity, label)
		aliases[i] = alias
		mapArgs = append(
			mapArgs,
			&chplan.LitString{V: label},
			&chplan.ColumnRef{Name: alias},
		)
	}
	// `sum by (job, instance) (<native histogram>)` over series whose `job`
	// label is absent produces a gkey with the CH-Map default empty string
	// (attributeLookupExpr's Attributes/ResourceAttributes lookup returns ''
	// when the key is missing). PromQL's canonical Labels representation
	// drops empty-valued labels, so wrap the map() literal with
	// MapWithoutEmptyValues to strip those entries before the wire layer
	// renders them — the same fix wrapAggregateForSample applies on the
	// float aggregation path (#2163: without it, cerberus answered
	// `{job=""}` where the reference oracle and the float path both answer
	// `{}`).
	attrs := &chplan.MapWithoutEmptyValues{
		Map: &chplan.FuncCall{Fn: chplan.FnMap, Args: mapArgs},
	}
	return groupBy, aliases, attrs
}

// dropLabel returns a copy of labels with every occurrence of `name`
// removed. Used to strip `le` from PromQL `by(...)` lists on the
// histogram-aggregation path (cerberus's classic histograms have no
// per-bucket rows, so `le` cannot be a real grouping key).
func dropLabel(labels []string, name string) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l == name {
			continue
		}
		out = append(out, l)
	}
	return out
}

// andExpr returns `a AND b`. Either operand may be nil, in which case
// the other is returned unchanged. nil + nil → nil.
func andExpr(a, b chplan.Expr) chplan.Expr {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return &chplan.Binary{Op: chplan.OpAnd, Left: a, Right: b}
}

// lowerHistogramQuantileNative builds the chplan.HistogramQuantileNative
// IR for the exp-histogram path. Mirrors the classic-path scaffold:
// Scan or Filter against the exp-histogram table, then wrap in a
// Project to satisfy the Sample-row contract downstream.
//
// This is the instant-mode entry point — query_range traffic dispatches
// to lowerHistogramQuantileNativeBareRange (bare selector) or
// lowerHistogramQuantileNativeAggRange (aggregated idiom), which fan
// the same quantile interpolation across a StepGrid + per-anchor
// lookback window. The instant lowering keeps `TimeUnix = now64(9)`
// because instant queries have a single evaluation anchor.
func lowerHistogramQuantileNative(vs *parser.VectorSelector, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := buildPredicate(vs.LabelMatchers, s)
	pred, err := andInstantWindow(pred, vs, s.TimestampColumn, ctx)
	if err != nil {
		return nil, err
	}
	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}

	hq := &chplan.HistogramQuantileNative{
		Input:                      latestSampleAgg(input, nativeExpHistValuedLatestAggs(s), s),
		Phi:                        phi.lit,
		PhiExpr:                    phi.expr,
		ScaleColumn:                s.ScaleColumn,
		ZeroCountColumn:            s.ZeroCountColumn,
		ZeroThresholdColumn:        s.ZeroThresholdColumn,
		PositiveOffsetColumn:       s.PositiveOffsetColumn,
		PositiveBucketCountsColumn: s.PositiveBucketCountsColumn,
		NegativeOffsetColumn:       s.NegativeOffsetColumn,
		NegativeBucketCountsColumn: s.NegativeBucketCountsColumn,
		CountColumn:                s.CountColumn,
		SumColumn:                  s.SumColumn,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: chplan.NowNano(), Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// lowerHistogramQuantileHistogramValuedArg is lowerHistogramQuantile's own
// "try the HISTOGRAM-VALUED retry" opt-in for its non-bare, non-agg-idiom
// argument, factored out to keep that branch a single flat check —
// mirroring the `if node, ok, err := lowerExpHistogramArgAsCanonicalFloat(...);
// ok { … }` shape every float-only wrapper in this package already uses at
// its own callsite — rather than nesting the match/error/shape checks
// inline, which golangci-lint's nestif gate flags past a threshold.
// matched=false leaves the caller's own "unrecognised inner shape" empty
// fallback untouched.
func lowerHistogramQuantileHistogramValuedArg(
	arg parser.Expr,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) (node chplan.Node, matched bool, err error) {
	hist, matched, err := lowerExpHistogramValuedShape(arg, s, ctx)
	if !matched {
		// A mixed float/histogram `or` argument (cerberus issue #2618) —
		// see histogram_native_mixed_or_value_fn.go's own doc for why
		// reference's "skip every non-histogram row" rule composes by
		// reducing to just the mixed shape's histogram partition.
		b, ok := mixedOrHistogramValuedArg(arg, s, ctx)
		if !ok {
			return nil, false, nil
		}
		hist, err = lowerWithBespokeMixedOperandPolicy(mixedHistogramValueFamily, mixedOperandAdmission, func() (chplan.Node, error) {
			return lowerMixedOrHistogramValuedArg(b, s, ctx)
		})
	}
	if err != nil {
		return nil, true, err
	}
	// SampleKind, not a *chplan.HistogramProjection type assertion: a
	// set-op operand (histogram_native_set_op.go) answers histogram-valued
	// as a *chplan.VectorSetOp with Histogram=true, publishing the
	// identical nine-column contract under a different node type.
	// the schema classifier validates the complete histogram contract across
	// every such producer.
	if kind := hist.RowType().SampleKind(); kind != chplan.SampleKindHistogram {
		return nil, true, fmt.Errorf("promql: internal invariant violated: exp-histogram lowering produced %s sample kind (%T), want histogram", kind, hist)
	}
	return lowerHistogramQuantileNativeOverProjection(hist, phi, s), true, nil
}

// lowerHistogramQuantileNativeOverProjection is the nested-argument
// counterpart to lowerHistogramQuantileNative / …NativeAgg: hp is an
// ALREADY-lowered histogram-valued plan (sum()/avg()/rate()/a
// histogram-histogram binop/a set-op/…) whose own lowering already resolved
// instant-vs-range mode, the newest-sample collapse, and (for a merging
// shape) the cross-series distribution add. HistogramQuantileNative's
// Input contract is purely per-row (see its chplan doc: "Input produces
// rows surfacing the exp-histogram columns … Typically Scan or Filter"),
// so hp — already one row per (series[, anchor]) — composes directly
// without re-deriving the merge lowerHistogramQuantileNativeAgg's own
// Aggregate + Project stages build for the `sum by(le) (rate(...))`
// idiom. Both Attributes and Timestamp are threaded through GroupBy so a
// range-mode hp's own per-anchor timestamp survives into the wrapping
// Sample projection instead of being overwritten by a hardcoded
// now64(9), unlike the instant-only …NativeAgg scaffold above (cerberus
// issue #2554).
//
// hp's nine structural columns are read under [histogramProjectionSchema],
// not s directly: every [chplan.HistogramRowShape] producer (a
// HistogramProjection, a Histogram-flagged VectorSetOp, …) publishes
// them under the FIXED chplan.Histogram*Column aliases rather than the
// schema's own raw names (see chsql's emitHistogramProjection /
// emitVectorSetOp) — s's own names would resolve to columns hp never
// publishes. Attributes/Timestamp stay under s's own names: those come
// from hp's GroupByAliases, which every histogram-valued lowering
// threads from the ORIGINAL schema unchanged (nativeHistogramProjection).
func lowerHistogramQuantileNativeOverProjection(hp chplan.Node, phi phiArg, s schema.Metrics) chplan.Node {
	histSchema := storedThresholdSchema(histogramProjectionSchema(s), s)
	hq := &chplan.HistogramQuantileNative{
		Input:                      hp,
		Phi:                        phi.lit,
		PhiExpr:                    phi.expr,
		ScaleColumn:                histSchema.ScaleColumn,
		ZeroCountColumn:            histSchema.ZeroCountColumn,
		ZeroThresholdColumn:        histSchema.ZeroThresholdColumn,
		PositiveOffsetColumn:       histSchema.PositiveOffsetColumn,
		PositiveBucketCountsColumn: histSchema.PositiveBucketCountsColumn,
		NegativeOffsetColumn:       histSchema.NegativeOffsetColumn,
		NegativeBucketCountsColumn: histSchema.NegativeBucketCountsColumn,
		CountColumn:                histSchema.CountColumn,
		SumColumn:                  histSchema.SumColumn,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
			&chplan.ColumnRef{Name: s.TimestampColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn, s.TimestampColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}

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

// Aliases used by lowerHistogramQuantileNativeAgg to thread per-row
// exp-histogram fields through the Aggregate → Project stack. The
// `_hq_` prefix avoids collision with user-supplied labels (Prom's
// `__name__` is reserved; cerberus's gkey aliases use `gkey_<n>`;
// nothing else writes `_hq_*` columns).
const (
	hqAggMergedScaleAlias     = "_hq_merged_scale"
	hqAggScalesArrayAlias     = "_hq_scales"
	hqAggPosOffsetsArrayAlias = "_hq_pos_offsets"
	hqAggPosBucketsArrayAlias = "_hq_pos_buckets"
	hqAggNegOffsetsArrayAlias = "_hq_neg_offsets"
	hqAggNegBucketsArrayAlias = "_hq_neg_buckets"
	// hqAggSeriesOrderKeyAlias names the across-series merge's per-row sort
	// key: one groupArray, positionally aligned with the five arrays above,
	// of each row's own canonicalised series identity. See
	// expHistogramMergeSeriesOrderKeyExpr and expHistogramSortRowsByKeyExpr
	// for why the merge needs it — cerberus issue #2254.
	hqAggSeriesOrderKeyAlias = "_hq_series_order_key"
)

// Lambda parameter names for the exp-histogram bucket expressions. One
// (scale, offset, buckets) triple is ONE stored row's distribution.
//
// Shared by the across-series merge and the across-time window
// reduction: both bind the same triple over the same groupArray lists,
// and naming them once is what keeps the two reductions reading the
// same row shape.
const (
	paramExpRowScale   = "s"
	paramExpRowOffset  = "off"
	paramExpRowBuckets = "arr"
)

// lowerHistogramQuantileNativeAgg builds the chplan tree for
// `histogram_quantile(phi, sum [by/without] (rate(<sel>_exp_hist[range])))`
// against the OTel-CH exponential (native) histogram table.
//
// The shape of the produced tree mirrors lowerHistogramQuantileAgg's
// classic-histogram counterpart: a per-SERIES stage reduces each series'
// in-window samples across TIME with the range-vector function's own
// fold (histogram_quantile_native_window.go), and only then does the
// across-SERIES stage merge those distributions (scale-fold +
// offset-align + zero-pad) for HistogramQuantileNative to walk:
//
//	Project [Sample-row contract]
//	  HistogramQuantileNative phi=phi, groupBy=[Attributes]
//	    Project [Attributes (rebuilt from gkeys), Scale, ZeroCount, ZeroThreshold,
//	             PositiveOffset, PositiveBucketCounts,
//	             NegativeOffset, NegativeBucketCounts]
//	      Aggregate groupBy=[<user labels>] funcs=<expHistogramMergeAggs>
//	        Project [Attributes, Scale, ZeroCount,
//	                 {Positive,Negative}{Offset,BucketCounts}]  ← per-series
//	          Filter _hq_samples >= <range-vector function's floor>
//	            Aggregate groupBy=[Attributes] funcs=[
//	                min(Scale)                       AS _hq_merged_scale,
//	                max(ZeroThreshold)               AS ZeroThreshold,
//	                groupArray(Scale)                AS _hq_scales,
//	                groupArray(ZeroCount)            AS _hq_zero_counts,
//	                groupArray(PositiveOffset)       AS _hq_pos_offsets,
//	                groupArray(PositiveBucketCounts) AS _hq_pos_buckets,
//	                groupArray(NegativeOffset)       AS _hq_neg_offsets,
//	                groupArray(NegativeBucketCounts) AS _hq_neg_buckets,
//	                groupArray(TimeUnix)             AS _hq_ts_list,
//	                <sample count>                   AS _hq_samples,
//	            ]
//	              Filter <metric matchers> AND TimeUnix in (anchor-Range, anchor]
//	                Scan(otel_metrics_exponential_histogram)
//
// The merge algorithm in the inner Project (see
// expHistogramMergeOffsetExpr + expHistogramMergeBucketsExpr) mirrors
// Prometheus's FloatHistogram.Add semantics:
//
//   - Scale folding: per-row downscale to min(Scale) via the canonical
//     "absolute bucket idx >> (origScale - targetScale)" mapping
//     (model/histogram/float_histogram.go § targetIdx). Uniform-Scale
//     groups (the common case) collapse to identity since delta = 0.
//
//   - Offset alignment: each row's downscaled bucket array contributes
//     to the merged array starting at "PositiveOffset >> delta"
//     (absolute bucket index at merged scale). The merged array spans
//     [arrayMin(downscaled_offset), arrayMax(downscaled_offset+downscaled_length))
//     across rows, zero-padding rows that don't cover the full range.
//
//   - ZeroCount sums across SERIES, because distributions add; across
//     TIME it goes through the same fold as every other bucket, since
//     the zero bucket of a cumulative histogram is a counter too (see
//     hqWindowZeroCountsArrayAlias). ZeroThreshold takes the max across
//     rows (the merged zero bucket spans the largest individual zero
//     bucket).
//
// The `le` label is silently dropped from any user-supplied `by(...)`
// grouping on the native path too (cerberus's exp histograms never
// carry an `le` label — the bucket distribution lives in the
// PositiveBucketCounts array with PositiveOffset shifting the
// starting absolute index per series). Mirrors classic-agg's behaviour.
func lowerHistogramQuantileNativeAgg(shape histogramAggShape, phi phiArg, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vs := shape.selector
	shape = shape.withWindowBeyond(ctx)

	// Build the Scan + Filter. Same shape as the classic-agg path: the
	// metric-name + label matchers go through buildPredicate; the
	// rate's [range] adds the time-bound window.
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := buildPredicate(vs.LabelMatchers, s)

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	if !anchor.anchored() && !ctx.end.IsZero() {
		anchor.setEnd(ctx.end.UTC())
	}
	rangeEnd := windowRightBoundExpr(anchor)
	pred = andExpr(pred, timeBoundExpr(s.TimestampColumn, anchor))
	// The window's left bound, from the same always-positive windowRange
	// lowerHistogramQuantileAgg binds it from.
	rangeStart := windowLeftBoundExpr(anchor, shape.windowRange)
	pred = andExpr(pred, stalenessLowerBoundExpr(s.TimestampColumn, anchor, shape.windowRange))
	pred = withHistogramRangeStaleDrop(pred, s)

	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}

	// Stage 1: reduce each SERIES' in-window samples to one distribution,
	// applying the range-vector function's own reduction and its
	// per-series sample floor. Without it the stage below would fold
	// across time and series at once — see
	// histogram_quantile_native_window.go.
	perSeries := expHistogramWindowStage(input, shape, rangeStart, rangeEnd, s, ctx)

	// Stage 2: the user's aggregation across those per-series rows. Its
	// keys bind from the per-series stage's already-canonical Attributes
	// column rather than re-deriving them from the raw table, which is no
	// longer in scope above stage 1.
	groupBy, groupByAliases, attrsRebuild := histogramAggGroupBy(
		shape.agg, &chplan.ColumnRef{Name: s.AttributesColumn}, s,
	)
	agg := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              perSeries,
		GroupBy:            groupBy,
		GroupByAliases:     groupByAliases,
		AggFuncs:           hqQuantileRankScalarMergeAggs(s),
		DropEmptyOnNoGroup: true,
	}

	// Inner Project re-shapes the aggregate output into the exp-histogram
	// row contract HistogramQuantileNative expects: Attributes (rebuilt
	// from gkeys) + the merged Scale / ZeroCount / ZeroThreshold +
	// the folded {Positive,Negative}{Offset,BucketCounts}. Routed through
	// expHistogramMergeSortStage first — see its doc for why.
	rebuilt := &chplan.Project{
		Roles: metricScanRoles(s, s.ExpHistogramTable),
		Input: expHistogramMergeSortStage(agg, ctx.resourceBounds.HistogramMergeMaxCostUnits),
		Projections: append(
			[]chplan.Projection{{Expr: attrsRebuild, Alias: s.AttributesColumn}},
			hqQuantileRankScalarMergeProjections(s)...,
		),
	}

	hq := &chplan.HistogramQuantileNative{
		Input:                      rebuilt,
		Phi:                        phi.lit,
		PhiExpr:                    phi.expr,
		ScaleColumn:                s.ScaleColumn,
		ZeroCountColumn:            s.ZeroCountColumn,
		ZeroThresholdColumn:        s.ZeroThresholdColumn,
		PositiveOffsetColumn:       s.PositiveOffsetColumn,
		PositiveBucketCountsColumn: s.PositiveBucketCountsColumn,
		NegativeOffsetColumn:       s.NegativeOffsetColumn,
		NegativeBucketCountsColumn: s.NegativeBucketCountsColumn,
		CountColumn:                s.CountColumn,
		SumColumn:                  s.SumColumn,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}

	// Final Sample-row wrapping, same as the bare-selector / classic-agg paths.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: chplan.NowNano(), Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// expHistogramMergeOffsetExpr renders the merged PositiveOffset (or
// NegativeOffset) for a group of native-histogram rows: the minimum of
// per-row downscaled-to-merged-scale offsets over the rows that carry a
// bucket, exactly the start [expHistogramMergeBucketsBoundsExpr] aligns
// the merged bucket array to — the two MUST agree or the array's first
// element would sit at a different absolute index than the offset claims.
// See [expHistogramMergedStartExpr] for the expression and the empty-row
// rule.
func expHistogramMergeOffsetExpr(offArrAlias, bucArrAlias, scalesArrAlias, mergedScaleAlias string) chplan.Expr {
	return expHistogramMergedStartExpr(
		&chplan.ColumnRef{Name: scalesArrAlias},
		&chplan.ColumnRef{Name: offArrAlias},
		&chplan.ColumnRef{Name: bucArrAlias},
		&chplan.ColumnRef{Name: mergedScaleAlias},
	)
}

// expHistogramMergedStartExpr renders a group's merged bucket-range start:
// the minimum of the per-row downscaled offsets, over the rows whose
// ladder holds at least one bucket.
//
// Emitted CH expression:
//
//	arrayMin(arrayFilter((x, am) -> length(am) > 0,
//	                     arrayMap((sm, om) -> bitShiftRight(om, sm - <mergedScale>), <scalesArr>, <offArr>),
//	                     <bucArr>))
//
// CH's bitShiftRight on signed Int32 performs arithmetic right shift,
// matching Prometheus's "(idx >> delta)" semantics for negative bucket
// indices (sub-1 latencies). When all rows share Scale the delta is 0 for
// every row, so the shift is identity and the merged start reduces to the
// minimum offset among the non-empty rows.
//
// A row with an EMPTY ladder — an all-zero-observation series, which the
// OTel SDK and the CH exporter write as an offset (0) with no buckets — has
// no bucket position at all, so its offset is filtered out before the
// minimum: left in, it would stretch the merged range from its offset to
// the real rows' buckets, and the width-driven scale refinement
// ([refinedMergeScaleExpr]) would then downscale the whole group for a row
// that contributes nothing. A group whose every row is empty has no start;
// arrayMin over the empty filtered array renders 0, and
// [expHistogramMergeBucketsBoundsExpr]'s length is 0 for that group, so
// nothing reads that start.
func expHistogramMergedStartExpr(scalesArr, offArr, bucArr, mergedScale chplan.Expr) chplan.Expr {
	downscaledStarts := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramExpMergeRowScale, paramExpMergeRowOffset},
				Body: &chplan.FuncCall{
					Fn: chplan.FnBitShiftRight,
					Args: []chplan.Expr{
						&chplan.BareIdent{Name: paramExpMergeRowOffset},
						&chplan.Binary{
							Op:    chplan.OpSub,
							Left:  &chplan.BareIdent{Name: paramExpMergeRowScale},
							Right: mergedScale,
						},
					},
				},
			},
			scalesArr,
			offArr,
		},
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayMin, Args: []chplan.Expr{
		&chplan.FuncCall{
			Fn: chplan.FnArrayFilter,
			Args: []chplan.Expr{
				&chplan.Lambda{
					Params: []string{paramExpMergeRowStart, paramExpMergeRowBuckets},
					Body:   expHistogramLadderNonEmptyExpr(&chplan.BareIdent{Name: paramExpMergeRowBuckets}),
				},
				downscaledStarts,
				bucArr,
			},
		},
	}}
}

// expHistogramLadderNonEmptyExpr renders `length(buckets) > 0`: whether a
// row's ladder carries any bucket position at all.
func expHistogramLadderNonEmptyExpr(buckets chplan.Expr) chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpGt,
		Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{buckets}},
		Right: &chplan.LitInt{V: 0},
	}
}

// Lambda parameter names for the merged-range start/end expressions: one
// (scale, offset, buckets) triple per stored row, plus the row's already
// downscaled start for the non-empty filter that reads it alongside the
// row's buckets.
const (
	paramExpMergeRowScale   = "sm"
	paramExpMergeRowOffset  = "om"
	paramExpMergeRowBuckets = "am"
	paramExpMergeRowStart   = "st"
)

// expHistogramEmptyLadderEndSentinel stands in for the downscaled END of
// a row whose ladder is empty. Such a row has no bucket position, so it
// must not extend the merged range: pushed below every reachable end —
// offsets are Int32, a ladder's last index is offset + length - 1, and an
// arithmetic right shift never carries a value below MinInt32 — the
// sentinel loses every arrayMax against a real row, and a group whose
// every row is empty gets a merged length of greatest(0, sentinel - start
// + 1) = 0, the empty output ladder it should have.
const expHistogramEmptyLadderEndSentinel = int64(math.MinInt32) - 1

// expHistogramEmptyLadderStartSentinel is the START-side counterpart of
// [expHistogramEmptyLadderEndSentinel], for a merge path that reduces
// per-row starts with a scalar MIN rather than an array it can filter
// (exp_histogram_merge_summap.go's window chain): above every reachable
// start, it loses every MIN against a real row, and an all-empty group's
// width is greatest(0, endSentinel - startSentinel + 1) = 0.
const expHistogramEmptyLadderStartSentinel = int64(math.MaxInt32) + 1

// expHistogramMergeBucketsExpr renders the merged PositiveBucketCounts
// (or NegativeBucketCounts) for a group of native-histogram rows: a
// scale-folded, offset-aligned, zero-padded, element-wise sum.
//
// Algorithm: for each target absolute bucket index `T` in
// [merged_offset, merged_offset + merged_length), the merged value is
//
//	sumKahan_{row i} arrayReduce('sumKahan', arrayMap(j ->
//	    if((off_i + j - 1) >> delta_i == T, arr_i[j], 0),
//	    arrayEnumerate(arr_i)))
//
// where delta_i = scales_arr[i] - merged_scale (per-row downscale
// distance), j is 1-based (array position inside row i's bucket
// array), and (off_i + j - 1) is the absolute bucket index of position
// j at row i's original scale.
//
// merged_length is computed as
//
//	max((off_i + length(arr_i) - 1) >> delta_i) -
//	    min(off_i >> delta_i) + 1
//
// across rows. Rows with empty bucket arrays contribute zero to every
// target position (no `j` in arrayEnumerate of empty array).
//
// offArrAlias/bucArrAlias/scalesArrAlias MUST already be sorted into the
// deterministic per-series order [expHistogramMergeSortStage] pins
// (cerberus issue #2254) before they reach here — this function no
// longer sorts them itself. It used to call
// [expHistogramSortRowsByKeyExpr] inline, once per call, but that call
// sat inside the arrayMap(t -> ...) this function itself builds below,
// so ClickHouse re-ran all three arraySort calls once per target bucket
// instead of once per output row (cerberus issue #2267). Sorting once,
// upstream, in expHistogramMergeSortStage's own Project — outside any
// per-bucket loop — removes the redundant work without touching the
// #2254 fix's actual correctness properties.
func expHistogramMergeBucketsExpr(offArrAlias, bucArrAlias, scalesArrAlias, mergedScaleAlias string) chplan.Expr {
	const paramT = "t"

	mergedScale := &chplan.ColumnRef{Name: mergedScaleAlias}
	scalesArr := &chplan.ColumnRef{Name: scalesArrAlias}
	offArr := &chplan.ColumnRef{Name: offArrAlias}
	bucArr := &chplan.ColumnRef{Name: bucArrAlias}

	// Outer: arrayMap(t -> rowsSum, range(toUInt64(mergedLength))).
	// `t` is 0-based; the inner expression reconstructs the absolute
	// target index as mergedStart + t. CH's `range(N)` produces
	// [0, N) over UInt64; toUInt64 keeps the cast explicit so the SQL
	// parses cleanly even when mergedLength is computed from signed
	// values. mergedStart is read from inside that lambda, so it is bound
	// once outside it — see expHistogramOverMergedBucketRangeExpr.
	return expHistogramOverMergedBucketRangeExpr(
		scalesArr, offArr, bucArr, mergedScale,
		func(mergedStart, mergedLength chplan.Expr) chplan.Expr {
			rowsSum := expHistogramMergeBucketsRowsSumExpr(scalesArr, offArr, bucArr, mergedScale, mergedStart, paramT)
			return &chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{
						Params: []string{paramT},
						Body:   rowsSum,
					},
					&chplan.FuncCall{
						Fn: chplan.FnRange,
						Args: []chplan.Expr{
							&chplan.FuncCall{Fn: chplan.FnToUInt64, Args: []chplan.Expr{mergedLength}},
						},
					},
				},
			}
		},
	)
}

// expHistogramMergeBucketsBoundsExpr builds the bucket-merge expression's
// target range. Returned mergedStart is [expHistogramMergedStartExpr] — the
// arrayMin of the non-empty rows' downscaled offsets; mergedEnd is the
// arrayMax of the per-row downscaled last indices with every empty row's
// end replaced by [expHistogramEmptyLadderEndSentinel], so an empty row
// never widens the range and an all-empty group produces a zero-length
// output array (see [expHistogramMergedLengthExpr]).
//
// Both are array folds over a per-row arrayMap — real work, linear in the
// group's rows — so they are returned unrendered for
// [expHistogramOverMergedBucketRangeExpr] to bind once each, and every
// reader, the length included, reads the bindings. Only that binder calls
// this.
func expHistogramMergeBucketsBoundsExpr(scalesArr, offArr, bucArr, mergedScale chplan.Expr) (mergedStart, mergedEnd chplan.Expr) {
	shift := &chplan.Binary{
		Op:    chplan.OpSub,
		Left:  &chplan.BareIdent{Name: paramExpMergeRowScale},
		Right: mergedScale,
	}
	// per-row downscaled end: arrayMap((sm, om, am) -> if(length(am) > 0, bitShiftRight(om + length(am) - 1, sm - merged_scale), <end sentinel>), scalesArr, offArr, bucArr)
	rowEnd := &chplan.FuncCall{
		Fn: chplan.FnBitShiftRight,
		Args: []chplan.Expr{
			&chplan.Binary{
				Op:   chplan.OpAdd,
				Left: &chplan.BareIdent{Name: paramExpMergeRowOffset},
				Right: &chplan.Binary{
					Op:    chplan.OpSub,
					Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{&chplan.BareIdent{Name: paramExpMergeRowBuckets}}},
					Right: &chplan.LitInt{V: 1},
				},
			},
			shift,
		},
	}
	downscaledEnds := &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramExpMergeRowScale, paramExpMergeRowOffset, paramExpMergeRowBuckets},
				Body: &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
					expHistogramLadderNonEmptyExpr(&chplan.BareIdent{Name: paramExpMergeRowBuckets}),
					rowEnd,
					&chplan.LitInt{V: expHistogramEmptyLadderEndSentinel},
				}},
			},
			scalesArr,
			offArr,
			bucArr,
		},
	}

	mergedStart = expHistogramMergedStartExpr(scalesArr, offArr, bucArr, mergedScale)
	mergedEnd = &chplan.FuncCall{Fn: chplan.FnArrayMax, Args: []chplan.Expr{downscaledEnds}}
	return mergedStart, mergedEnd
}

// expHistogramMergedLengthExpr renders greatest(0, end - start + 1): the
// merged range's bucket count, clamped to 0 for a group no row
// contributes to.
func expHistogramMergedLengthExpr(start, end chplan.Expr) chplan.Expr {
	return greatestExpr(&chplan.LitInt{V: 0}, addExpr(subExpr(end, start), &chplan.LitInt{V: 1}))
}

// paramExpMergedStart and paramExpMergedEnd are the lambda parameter
// names [expHistogramOverMergedBucketRangeExpr] binds the merged bucket
// range's start and end to. Both are per-GROUP quantities — one fold over
// the group's rows each — read by the length and, for the start, by every
// target bucket, so binding them once is what keeps them from being
// recomputed per target bucket or re-rendered per reader. See hqLet.
const (
	paramExpMergedStart = "mst"
	paramExpMergedEnd   = "mnd"
)

// expHistogramOverMergedBucketRangeExpr binds the merged bucket range's
// start and end ONCE and hands `body` the start's binding plus the range
// length spelled in terms of both bindings, so a caller can build its own
// per-target-bucket loop over range(toUInt64(mergedLength)) without the
// start's own expression landing inside that loop.
//
// This is the [expHistogramMergeBucketsExpr] doc's cerberus issue #2267
// hazard applied to the OTHER O(rows) sub-expression in the same position.
// #2267 hoisted the three arraySort calls out of the per-target-bucket
// arrayMap; mergedStart — an arrayMin over a per-row arrayMap, so also
// linear in the group's rows — stayed inside it, and every caller then read
// it from within its own lambda. Because a chplan.Expr tree is a DAG in Go
// but the emitter renders it as a TREE (see hqLet), each of those reads was
// a full second copy of the arrayMin, evaluated once per target bucket:
// rows x buckets work where rows + buckets suffices. Binding it here makes
// every reader — the length included — a bare identifier.
//
// The end is bound in the same lambda, beside the start, rather than in a
// binding of its own: several callers read the length twice, and a second
// one-element arrayMap nested inside the first would capture every array
// the body reads once more per row.
//
// ClickHouse lambdas capture their enclosing scope, so `body` may nest the
// binding arbitrarily deep inside further lambdas, which is exactly what
// each caller's per-target-bucket loop does.
func expHistogramOverMergedBucketRangeExpr(
	scalesArr, offArr, bucArr, mergedScale chplan.Expr,
	body func(mergedStart, mergedLength chplan.Expr) chplan.Expr,
) chplan.Expr {
	start, end := expHistogramMergeBucketsBoundsExpr(scalesArr, offArr, bucArr, mergedScale)
	startRef := &chplan.BareIdent{Name: paramExpMergedStart}
	endRef := &chplan.BareIdent{Name: paramExpMergedEnd}
	return &chplan.Subscript{
		Container: &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramExpMergedStart, paramExpMergedEnd},
				Body:   body(startRef, expHistogramMergedLengthExpr(startRef, endRef)),
			},
			&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{start}},
			&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{end}},
		}},
		Key: &chplan.LitInt{V: 1},
	}
}

// expHistogramMergeBucketsRowsSumExpr builds the per-target-bucket
// row-sum used inside the outer arrayMap. For target offset `t`
// (0-based; absolute index = mergedStart + t), it sums every row's
// contribution at that bucket: a Kahan-Neumaier compensated sum
// (arrayReduce('sumKahan', …), the same reducer
// expHistogramValuedOverTimeFold applies across TIME) over rows of the
// per-row arrayMap that picks bucket[j] when (off + j - 1) >> (s -
// merged_scale) == mergedStart + t, else 0.
//
// Reference Prometheus adds native histograms across a `sum()` group with
// FloatHistogram.KahanAdd — itself a Neumaier-compensated recurrence, not
// a plain float add — so a plain arraySum here would diverge from it at
// the ULP level even once the row order matches (cerberus issue #2254).
// scalesArr/offArr/bucArr are expected to already be reordered — by
// [expHistogramMergeSortStage], upstream of [expHistogramMergeBucketsExpr]
// — to match reference Prometheus's own series-fold order — sumKahan
// still is not perfectly order-invariant in general (only plain addition
// commutes; compensated summation only bounds the error), so getting the
// order right is what the compensation alone cannot buy back.
func expHistogramMergeBucketsRowsSumExpr(scalesArr, offArr, bucArr, mergedScale, mergedStart chplan.Expr, paramT string) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnArrayReduce,
		Args: []chplan.Expr{
			&chplan.LitString{V: expHistogramKahanAggName},
			expHistogramRowContribsExpr(
				scalesArr, offArr, bucArr,
				expHistogramBucketRowContribExpr(mergedScale, mergedStart, paramT),
			),
		},
	}
}

// promHistogramKahanSum mirrors Prometheus v3.11's FloatHistogram.KahanAdd
// scalar recurrence, including its Neumaier improvement and the final
// compensation addition performed by the SUM aggregation. Starting at
// (sum=0, compensation=0) is equivalent to Prometheus copying the first
// histogram and folding the remainder, because the first recurrence has
// exactly zero compensation.
func promHistogramKahanSum(values chplan.Expr) chplan.Expr {
	const (
		paramKahanAcc   = "kh_acc"
		paramKahanValue = "kh_x"
		paramKahanTotal = "kh_total"
		paramKahanFinal = "kh_final"
	)

	tupleElement := func(tuple chplan.Expr, index int64) chplan.Expr {
		return &chplan.FuncCall{
			Fn:   chplan.FnTupleElement,
			Args: []chplan.Expr{tuple, &chplan.LitInt{V: index}},
		}
	}
	bindOne := func(param string, value, body chplan.Expr) chplan.Expr {
		return &chplan.Subscript{
			Container: &chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{Params: []string{param}, Body: body},
					&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{value}},
				},
			},
			Key: &chplan.LitInt{V: 1},
		}
	}

	acc := &chplan.BareIdent{Name: paramKahanAcc}
	value := &chplan.BareIdent{Name: paramKahanValue}
	accSum := tupleElement(acc, 1)
	accCompensation := tupleElement(acc, 2)
	total := &chplan.Binary{Op: chplan.OpAdd, Left: accSum, Right: value}
	boundTotal := &chplan.BareIdent{Name: paramKahanTotal}
	correction := &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.Binary{
				Op:    chplan.OpGe,
				Left:  &chplan.FuncCall{Fn: chplan.FnAbs, Args: []chplan.Expr{accSum}},
				Right: &chplan.FuncCall{Fn: chplan.FnAbs, Args: []chplan.Expr{value}},
			},
			&chplan.Binary{
				Op:    chplan.OpAdd,
				Left:  &chplan.Binary{Op: chplan.OpSub, Left: accSum, Right: boundTotal},
				Right: value,
			},
			&chplan.Binary{
				Op:    chplan.OpAdd,
				Left:  &chplan.Binary{Op: chplan.OpSub, Left: value, Right: boundTotal},
				Right: accSum,
			},
		},
	}
	nextCompensation := &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnIsInfinite, Args: []chplan.Expr{boundTotal}},
			&chplan.LitFloat{V: 0},
			&chplan.Binary{Op: chplan.OpAdd, Left: accCompensation, Right: correction},
		},
	}
	next := bindOne(
		paramKahanTotal,
		total,
		&chplan.FuncCall{
			Fn: chplan.FnTuple,
			Args: []chplan.Expr{
				boundTotal,
				nextCompensation,
			},
		},
	)
	folded := &chplan.FuncCall{
		Fn: chplan.FnArrayFold,
		Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{paramKahanAcc, paramKahanValue}, Body: next},
			values,
			&chplan.FuncCall{
				Fn: chplan.FnTuple,
				Args: []chplan.Expr{
					&chplan.LitFloat{V: 0},
					&chplan.LitFloat{V: 0},
				},
			},
		},
	}
	final := &chplan.BareIdent{Name: paramKahanFinal}
	return bindOne(
		paramKahanFinal,
		folded,
		&chplan.Binary{
			Op:    chplan.OpAdd,
			Left:  tupleElement(final, 1),
			Right: tupleElement(final, 2),
		},
	)
}

// expHistogramSortRowsByKeyExpr permutes arr into the order orderKey
// sorts into, ascending. Mirrors the ordering idiom
// expHistogramValuedOverTimeFold already uses to fold one series' samples
// in timestamp order: CH's arraySort(func, arr1, arr2) reorders ONLY its
// first array argument, using each element's paired second-argument value
// as the sort key, so calling it once per collected array — all keyed off
// the SAME orderKey array — reorders every array by the identical
// permutation and keeps them positionally aligned to each other
// afterward. See expHistogramMergeSortStage — called once per group
// there rather than once per target bucket, which is why that Project
// stage exists at all (cerberus issue #2267) — and
// [expHistogramPairBucketLadderArgs], which orders the counter-reset
// mask's two bucket ladders by the window's timestamp list for the same
// reason: an ordering that captures nothing (cerberus issue #3239).
func expHistogramSortRowsByKeyExpr(arr, orderKey chplan.Expr) chplan.Expr {
	const (
		paramMergeSortRow = "row"
		paramMergeSortKey = "key"
	)
	return &chplan.FuncCall{
		Fn: chplan.FnArraySort,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramMergeSortRow, paramMergeSortKey},
				Body:   &chplan.BareIdent{Name: paramMergeSortKey},
			},
			arr,
			orderKey,
		},
	}
}

// expHistogramMergeSeriesOrderKeyExpr canonicalises one per-series row's
// own label set into a String the across-series merge can sort by:
// mapSort orders the Map by key so two equal label sets serialise
// identically regardless of the storage order cerberus happened to read
// them back in, and toString renders that into a plain byte-comparable
// String groupArray can collect and expHistogramSortRowsByKeyExpr can key
// on. See expHistogramMergeAggs, its only caller.
func expHistogramMergeSeriesOrderKeyExpr(s schema.Metrics) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnToString,
		Args: []chplan.Expr{canonicalAttributesExpr(&chplan.ColumnRef{Name: s.AttributesColumn})},
	}
}

// expHistogramBucketRowContribExpr renders ONE stored row's count at the
// target bucket, for the row bound to (paramExpRowScale,
// paramExpRowOffset, paramExpRowBuckets) by the caller's lambda and the
// target absolute index mergedStart + paramT.
//
// A row's bucket array is indexed from its OWN offset at its OWN scale,
// so landing it on a shared index means downscaling: position j of row i
// carries absolute index (off_i + j - 1) at scale s_i, which becomes
// (off_i + j - 1) >> (s_i - merged_scale) once folded to the merged
// scale. Several of a row's positions can fold onto the same target.
// Prometheus's kahanReduceResolution combines those positions with the same
// compensated recurrence KahanAdd uses across rows, so both axes must be
// compensated independently.
//
// Shared by the across-series merge and the across-time window
// reduction: both must agree bucket-for-bucket about which stored
// position lands where, and a second transcription of this shift is
// exactly where they would stop agreeing.
func expHistogramBucketRowContribExpr(mergedScale, mergedStart chplan.Expr, paramT string) chplan.Expr {
	// KahanSum(arrayMap(j -> if(bitShiftRight(off + j - 1, s - merged_scale) = T, arr[j], 0), arrayEnumerate(arr))).
	return promHistogramKahanSum(expHistogramBucketPositionPickerExpr(mergedScale, mergedStart, paramT))
}

// expHistogramBucketPositionPickerExpr builds the within-row bucket-position
// picker shared by [expHistogramBucketRowContribExpr] (the cross-series
// Kahan-compensated merge) and [histogramBinopBucketRowContribExpr] (the
// two-operand plain-arithmetic binop, internal/promql/histogram_native_binop.go)
// — for one (s, off, arr) tuple and target absolute index T
// (mergedStart + t), the SLICE of arr whose elements downscale onto T:
//
//	arraySlice(arr, sliceStart, sliceLen)
//
// where [sliceStart, sliceStart+sliceLen) is computed DIRECTLY from
// (s, off, length(arr), mergedScale, T) via arithmetic, never by rescanning
// arr's own arrayEnumerate and comparing every position's downscaled index
// against T (cerberus issue #2500 — see below).
//
// # Why a slice suffices
//
// mergedScale (hqAggMergedScaleAlias) is min(scalesArr), possibly refined
// FURTHER down by [wrapExpHistogramMergeScaleRefinement] (cerberus issue
// #3555) to also bound the merged width — either way it is <= every row's
// own scale, so downscaling only ever COARSENS: ratio = 2^(s-mergedScale)
// is a per-row CONSTANT >= 1 (independent of j), and j ->
// bitShiftRight(off+j-1, s-mergedScale) is therefore a REGULAR, monotonic
// step function of j. Every
// target this row touches corresponds to exactly one CONTIGUOUS run of
// j's — off's own alignment against ratio can only shorten the FIRST and
// LAST such run (a partial chunk), never split one apart in the middle.
// The run for T is thus the intersection of T's own absolute bucket range
// [T*ratio, (T+1)*ratio) with the row's own populated absolute range
// [off, off+length(arr)-1], translated back into a 1-based position in
// arr: chunkStartAbs/chunkEndAbs below compute that intersection, clamped
// (via the outer least/greatest around sliceStart, and greatest(0, ...)
// around sliceLen) so a row that does not touch T at all yields sliceLen
// = 0 — an empty slice, never an out-of-range one (arraySlice tolerates an
// offset past either end of arr as long as the length is 0).
//
// # cerberus issue #2500 — why this used to be O(row-width) per TARGET
//
// This function used to return arr's OWN length, zero everywhere except
// the (0 or few) positions landing on T — an
// `arrayMap(j -> if(...), arrayEnumerate(arr))` picker. Called once per
// target bucket (up to mergedLength of them, per
// [expHistogramMergeBucketsExpr]'s outer arrayMap), that rescanned this
// row's ENTIRE array every time: real ClickHouse 25.9-alpine measurements
// (histogram_merge_bound.go's header doc) showed the resulting cost
// tracking rows x (merged bucket-range width)^3, not the `rows x width`
// #2385 assumed — the per-target-bucket O(row-width) rescan turned what
// looks like a width x series pass into one that is CUBIC in width alone
// whenever a row's own bucket count tracks the merged width (the common
// case).
//
// [promHistogramKahanSum] (the caller Kahan-folding this function's
// result) and [plainArraySum] (the binop caller) are algebraically
// UNCHANGED by dropping the interstitial zeros this slice no longer
// carries: IEEE754 addition of an exact 0 is a no-op for a plain sum, and
// for the Neumaier-compensated recurrence promHistogramKahanSum
// implements, `value = 0` forces `boundTotal = accSum` exactly and
// `correction = 0` exactly (see that function's own `correction` /
// `nextCompensation` branches) — so the folded RESULT is bit-identical to
// folding the old zero-padded array, regardless of how many interstitial
// zeros this slice's absence removes. Only the amount of WORK changes:
// this slice has length <= ratio per target (or exactly 1 when
// s == mergedScale, the common no-collapse case), not the row's full
// width, so summing over mergedLength targets costs this row O(row's own
// width) total — once, not once per target.
//
// The row's scale ratio is left unbound here: a binding around the slice
// would copy the row's whole bucket array once per row and target.
func expHistogramBucketPositionPickerExpr(mergedScale, mergedStart chplan.Expr, paramT string) chplan.Expr {
	rowBuckets := chplan.Expr(&chplan.BareIdent{Name: paramExpRowBuckets})
	sliceStart, sliceLen := expHistogramBucketSliceBoundsExpr(
		expHistogramScaleRatioExpr(&chplan.BareIdent{Name: paramExpRowScale}, mergedScale),
		&chplan.BareIdent{Name: paramExpRowOffset},
		&chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{rowBuckets}},
		mergedStart,
		&chplan.BareIdent{Name: paramT},
	)
	return &chplan.FuncCall{
		Fn:   chplan.FnArraySlice,
		Args: []chplan.Expr{rowBuckets, sliceStart, sliceLen},
	}
}

// expHistogramScaleRatioExpr renders 2^(rowScale - mergedScale): how many
// consecutive absolute buckets at the row's scale fold onto one bucket at
// the merged scale.
//
// Widen BEFORE shifting: ClickHouse can shift the literal 1 at UInt8
// width even when the result type is Int32. Scale gaps >= 8 then wrap to
// zero and silently discard fine-scale bucket contributions.
func expHistogramScaleRatioExpr(rowScale, mergedScale chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnBitShiftLeft,
		Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnToInt64, Args: []chplan.Expr{&chplan.LitInt{V: 1}}}, subExpr(rowScale, mergedScale)},
	}
}

// expHistogramBucketSliceBoundsExpr is the index arithmetic
// [expHistogramBucketPositionPickerExpr] documents, factored out so the
// SAME (offset, length) pair can be handed either to `arraySlice` — one
// target at a time, inside a per-target lambda — or to
// `arrayReduceInRanges`, which folds every target's slice at once from
// OUTSIDE such a lambda ([expHistogramDenseContribsExpr]). Both readings
// must agree bucket-for-bucket about which stored position lands where,
// and a second transcription of this arithmetic is exactly where they
// would stop agreeing.
//
// The returned offset is 1-based and clamped to [1, length(arr)+1]; the
// returned length is clamped to >= 0, so a row that does not touch the
// target yields an EMPTY slice rather than an out-of-range one.
//
// ratio is the row's [expHistogramScaleRatioExpr] — every ratio
// consecutive absolute buckets at row scale fold onto one merged-scale
// bucket — and rowLength is length(<row's bucket array>).
func expHistogramBucketSliceBoundsExpr(
	ratio, rowOffset, rowLength, mergedStart, target chplan.Expr,
) (sliceStart, sliceLen chplan.Expr) {
	// target absolute index = mergedStart + t (t is 0-based).
	targetAbs := addExpr(mergedStart, target)
	// row's own last populated absolute index (off + length(arr) - 1;
	// off - 1 for an empty row, so that row's populated range is empty
	// and it contributes nothing to any target — the same "an empty
	// ladder holds no position" rule expHistogramMergeBucketsBoundsExpr
	// applies when it sizes the merged range).
	rowLastAbs := subExpr(addExpr(rowOffset, rowLength), &chplan.LitInt{V: 1})

	// [chunkStartAbs, chunkEndAbs] = T's own absolute range
	// [T*ratio, (T+1)*ratio - 1] intersected with the row's own populated
	// range [off, rowLastAbs]. An empty intersection (chunkEndAbs <
	// chunkStartAbs) is resolved by sliceLen's own greatest(0, ...) below,
	// not here.
	chunkStartAbs := greatestExpr(rowOffset, mulExpr(targetAbs, ratio))
	chunkEndAbs := leastExpr(
		rowLastAbs,
		subExpr(mulExpr(addExpr(targetAbs, &chplan.LitInt{V: 1}), ratio), &chplan.LitInt{V: 1}),
	)

	// 1-based position of chunkStartAbs within arr, clamped to
	// [1, length(arr)+1] so an empty intersection still yields a
	// syntactically valid (offset, 0) slice rather than an out-of-range
	// offset arraySlice might reject.
	sliceStart = leastExpr(
		greatestExpr(addExpr(subExpr(chunkStartAbs, rowOffset), &chplan.LitInt{V: 1}), &chplan.LitInt{V: 1}),
		addExpr(rowLength, &chplan.LitInt{V: 1}),
	)
	sliceLen = greatestExpr(&chplan.LitInt{V: 0}, addExpr(subExpr(chunkEndAbs, chunkStartAbs), &chplan.LitInt{V: 1}))
	return sliceStart, sliceLen
}

// paramExpDenseTarget is the 0-based target-bucket index
// [expHistogramDenseContribsExpr]'s range-building lambda binds. It binds
// nothing but a scalar, which is the whole point of that function — see
// its doc.
const paramExpDenseTarget = "dk"

// expHistogramDenseContribsExpr renders ONE row's contribution at EVERY
// target bucket of [mergedStart, mergedStart + mergedLength) as a single
// dense array, in the same float domain [expHistogramWindowFloatsExpr]
// moves the window ladder into.
//
// # Why not a per-target lambda
//
// The obvious rendering is `arrayMap(k -> sum(arraySlice(arr, ...)),
// range(mergedLength))`, and that is what the per-target callers
// ([expHistogramMergeBucketsRowsSumExpr],
// [expHistogramWindowBucketsExpr]) build via
// [expHistogramBucketPositionPickerExpr]. It has a cost this rendering
// does not: `arr` is CAPTURED by that lambda, and ClickHouse materialises
// a captured column once per element of the enclosing loop — so a group's
// whole per-row bucket array is rebuilt once per target bucket. Measured
// against a real ClickHouse 26.6.4 on cerberus's own
// `cerberus_queries_duration_exp_hist` telemetry (7 series, 80-155
// stored buckets, ~20 sample pairs per 5m window, a 21-anchor
// query_range), the counter-reset mask built that way peaked at 912 MiB —
// over the 1 GiB CERBERUS_CH_QUERY_MAX_MEMORY default, which is what made
// the compose self-monitoring dashboard's own P95 panel answer 422
// (cerberus issue #3178). The same mask built through this function
// peaked at 238 MiB.
//
// The lever is the capture, not the cardinality: swapping the mask's
// per-target body for a constant left it at 898 MiB, and shrinking the
// per-pair target range to FOUR elements left it at 898 MiB too. What
// moves it is that here the only lambda ranges over target INDICES and
// captures nothing but scalars, while `arr` reaches
// `arrayReduceInRanges` as a plain argument.
//
// # Why the result is the same numbers
//
// `arrayReduceInRanges('sum', ranges, arr)` folds exactly the slices
// [expHistogramBucketSliceBoundsExpr] names — the same slices the
// per-target rendering hands to `arraySlice` — so the two differ only in
// HOW each slice is summed: plain addition here, Prometheus's
// Neumaier-compensated recurrence ([promHistogramKahanSum]) there. The
// values are stored UInt64 bucket counts cast to Float64, so every
// partial sum on either side is an exact integer in Float64 and the two
// agree bit-for-bit. That is the same exactness argument
// histogram_native_window_closed_form.go's header makes for the closed
// form, and it is why this rendering is confined to callers folding
// STORED counts.
//
// ratio is the row's [expHistogramScaleRatioExpr]. It stays unbound: a
// one-element binding around the target-index lambda, per row, measured
// more execution CPU than the renders it saves in planning.
func expHistogramDenseContribsExpr(
	ratio, rowOffset, rowBuckets, mergedStart, mergedLength chplan.Expr,
) chplan.Expr {
	sliceStart, sliceLen := expHistogramBucketSliceBoundsExpr(
		ratio, rowOffset, &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{rowBuckets}}, mergedStart,
		&chplan.BareIdent{Name: paramExpDenseTarget},
	)
	toUInt64 := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToUInt64, Args: []chplan.Expr{e}}
	}
	ranges := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramExpDenseTarget},
			Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
				toUInt64(sliceStart), toUInt64(sliceLen),
			}},
		},
		&chplan.FuncCall{Fn: chplan.FnRange, Args: []chplan.Expr{toUInt64(mergedLength)}},
	}}
	return &chplan.FuncCall{Fn: chplan.FnArrayReduceInRanges, Args: []chplan.Expr{
		&chplan.LitString{V: expHistogramDenseSumAggName},
		ranges,
		expHistogramWindowFloatsExpr(rowBuckets),
	}}
}

// expHistogramDenseSumAggName is the ClickHouse aggregate
// [expHistogramDenseContribsExpr] folds each target's slice with. Plain
// `sum`, not the compensated reducer the per-target sibling uses: see
// that function's "same numbers" argument.
const expHistogramDenseSumAggName = "sum"

// expHistogramRowContribsExpr renders the PER-ROW contributions at one
// target bucket index, positionally aligned with the groupArray lists
// the caller collected: element i is row i's count at that index, after
// the downscale to the merged scale.
//
// It is the seam between the two axes a native-histogram group can be
// reduced along. The across-SERIES merge sums this array
// (expHistogramMergeBucketsRowsSumExpr); the across-TIME window
// reduction folds it in timestamp order under the counter-reset rule
// (expHistogramWindowBucketsExpr). Both need the identical rescaling and
// index-matching underneath, so it lives here once rather than being
// transcribed a second time in the window file — a second copy is
// exactly how the two axes would drift apart on a scale change.
func expHistogramRowContribsExpr(scalesArr, offArr, bucArr, rowContrib chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramExpRowScale, paramExpRowOffset, paramExpRowBuckets},
				Body:   rowContrib,
			},
			scalesArr,
			offArr,
			bucArr,
		},
	}
}

// unwrapVectorSelector peels ParenExpr / StepInvariantExpr wrappers off
// the argument and returns the bare VectorSelector if any. Mirrors what
// tryScalarLiteral does for NumberLiteral, but for the vector arg.
func unwrapVectorSelector(e parser.Expr) (*parser.VectorSelector, bool) {
	for {
		switch v := e.(type) {
		case *parser.VectorSelector:
			return v, true
		case *parser.ParenExpr:
			e = v.Expr
		case *parser.StepInvariantExpr:
			e = v.Expr
		default:
			return nil, false
		}
	}
}
