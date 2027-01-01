package promql

import (
	"fmt"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerBinary handles PromQL BinaryExpr.
//
// Supported shapes:
//   - scalar OP scalar → constant-folded at lowering time via
//     [TryFoldScalar] and emitted as a synthetic 1-row vector.
//     Comparison ops require the `bool` modifier (Prom's rule for
//     scalar-vs-scalar; without `bool` the parser rejects the query
//     before we ever see it).
//   - scalar OP vector / vec OP scalar with arithmetic op → Project that
//     maps Value through the op. If the scalar side is itself a foldable
//     scalar tree (`(1+2) + vec`), [tryScalarLiteral] reduces it to a
//     single LitFloat first.
//   - scalar OP vector / vec OP scalar with comparison op → Filter on
//     the comparison (bool modifier off) or Project producing 1.0/0.0
//     (bool modifier on)
//   - vector OP vector → VectorJoin with default / `on(...)` /
//     `ignoring(...)` matching plus `group_left(...)` /
//     `group_right(...)` cardinality modifiers
//   - vector set ops (`and` / `or` / `unless`) → VectorSetOp keyed on
//     the match-key signature. PromQL's parser enforces many-to-many
//     for these (no `group_left` / `group_right`); the chsql emitter
//     renders them as IN / NOT IN against a DISTINCT signature
//     subquery, or as a left + anti-right UNION ALL for `or`.
func lowerBinary(b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.atNode(b)
	// Scalar-only fold first: when BOTH sides resolve to a constant we
	// materialise a 1-row synthetic vector with the folded value.
	// TryFoldScalar walks NumberLiteral / ParenExpr / UnaryExpr /
	// arithmetic BinaryExpr / bool-comparison BinaryExpr; we also need
	// it to handle the deeply-nested arithmetic cases like
	// `(1+2)*(3+4)`. The walk only succeeds when both sides reduce, so
	// a `(1+2) + vec` mixed shape falls through to the vector/scalar
	// path below.
	if v, ok := TryFoldScalar(b); ok {
		return syntheticScalarVector(&chplan.LitFloat{V: v}, nil, s, ctx), nil
	}

	// A binary operator reference Prometheus answers by dropping every
	// sample — an incompatible histogram/float or histogram/histogram
	// operand pair — is answered empty wherever it sits, not only at the
	// query root [lowerRoot] sweeps. Nested, it reaches this generic
	// lowering through the operand of an enclosing operator or function,
	// whose histogram operand the float lowering below cannot read.
	if plan, matched, err := lowerExpHistogramDroppingShape(b, s, ctx); matched {
		return plan, err
	}

	// Vector set operators (`and` / `or` / `unless`) take a separate
	// path: their result rows come from one side verbatim (and / unless)
	// or are a union of both sides (or) — there's no per-pair value
	// expression. PromQL's parser enforces many-to-many matching for
	// these, so the cardinality modifiers we honour for arithmetic /
	// comparison V-V binops don't apply.
	if b.Op.IsSetOperator() {
		return lowerVectorSetOp(b, s, ctx)
	}

	// The native-histogram trim operators have no float arithmetic: a
	// histogram operand is trimmed by the histogram-valued recognizers
	// before this function is reached, so here they only drop samples or
	// refuse two scalars.
	if isTrimOp(b.Op) {
		return lowerTrimBinary(b, s, ctx)
	}

	op, err := promBinaryOp(b.Op)
	if err != nil {
		return nil, err
	}

	lhsScalar, lhsIsScalar := tryScalarLiteral(b.LHS)
	rhsScalar, rhsIsScalar := tryScalarLiteral(b.RHS)

	switch {
	case lhsIsScalar && rhsIsScalar:
		// Should not happen — TryFoldScalar above already covers every
		// shape tryScalarLiteral covers. Keep the error as a safety
		// net so a future divergence between the two surfaces here
		// instead of silently producing wrong SQL.
		return nil, fmt.Errorf("promql: scalar-only binary expression not folded (op %s) — internal invariant violation", b.Op.String())
	case lhsIsScalar:
		return lowerVectorScalar(b.RHS, s, op, lhsScalar, true /*scalarOnLeft*/, b.ReturnBool, ctx)
	case rhsIsScalar:
		return lowerVectorScalar(b.LHS, s, op, rhsScalar, false, b.ReturnBool, ctx)
	default:
		return lowerVectorVector(b, s, op, ctx)
	}
}

// lowerVectorVector handles the vector-vector case: both sides lower to a
// Node, and the result is a VectorJoin that the emitter renders as an
// INNER JOIN of per-series latest samples.
//
// Cardinality modifiers (`group_left` / `group_right`) and Include labels
// thread through to chplan.VectorJoin; the chsql emitter shapes the
// per-side aggregation accordingly. `CardManyToMany` is rejected — the
// parser only sets it for set operators (`and`/`or`/`unless`), which
// promBinaryOp doesn't yet support anyway, but we surface a clean
// "many-to-many matching not allowed" error to match Prometheus's wording
// rather than the lower-level "binary op unsupported".
//
// The `bool` modifier on a comparison op (`lhs > bool rhs`) threads into
// `chplan.VectorJoin.ReturnBool`; the emitter wraps the per-pair binary
// result in `toFloat64(...)` so every matched pair surfaces as 1.0 / 0.0
// rather than the comparison dropping non-matching rows. The modifier is
// rejected for non-comparison ops to match Prometheus's parser-level
// guard ("bool modifier is only allowed for comparison operators").
func lowerVectorVector(b *parser.BinaryExpr, s schema.Metrics, op chplan.BinaryOp, ctx lowerCtx) (chplan.Node, error) {
	if b.ReturnBool && !isComparison(op) {
		return nil, fmt.Errorf("promql: 'bool' modifier is only allowed on comparison binary ops")
	}

	// `<exp-hist shape> (==|!=) bool <exp-hist shape>` — a genuinely
	// FLOAT-valued result (reference's VectorBinop overrides the
	// histogram result to nil for the `bool` modifier), so it cannot
	// route through [lowerExpHistogramValuedShape]'s histogram-valued
	// recursive gate the way the non-bool histogram compare and the
	// `+`/`-` merge do. This entry point — reached for every
	// vector-vector binop regardless of nesting depth — is where that
	// gate's own doc says a bool-histogram-compare picks up instead. See
	// [expHistogramHistogramCompareBoolBinop]'s doc (histogram_native_binop_eq.go).
	if lhs, rhs, ne, vm, ok := expHistogramHistogramCompareBoolBinop(b, s, ctx); ok {
		return lowerExpHistogramHistogramCompareBoolBinop(lhs, rhs, ne, vm, s, ctx)
	}

	card := chplan.CardOneToOne
	var include []string
	if b.VectorMatching != nil {
		switch b.VectorMatching.Card {
		case parser.CardOneToOne:
			card = chplan.CardOneToOne
		case parser.CardManyToOne:
			card = chplan.CardManyToOne
		case parser.CardOneToMany:
			card = chplan.CardOneToMany
		case parser.CardManyToMany:
			return nil, fmt.Errorf("promql: many-to-many matching not allowed: matching labels must be unique on one side")
		default:
			return nil, fmt.Errorf("promql: unsupported vector-matching cardinality %d", b.VectorMatching.Card)
		}
		if len(b.VectorMatching.Include) > 0 {
			if card == chplan.CardOneToOne {
				return nil, fmt.Errorf("promql: many-to-many matching not allowed: matching labels must be unique on one side; use group_left/group_right when projecting include labels")
			}
			include = append([]string(nil), b.VectorMatching.Include...)
		}
		// group_left/right without explicit on/ignoring is allowed
		// (matches the full-Attributes intersection, which the
		// emitter's "many" aggregation handles by construction).
	}

	// A mixed float/histogram leg ([isMixedRelationShape]) joins its
	// partner through the discriminator-aware fold below, so a
	// histogram-valued partner is lowered through its own histogram
	// lowering rather than the plain path, which has no lowering for a
	// bare histogram selector at all.
	mixedPartner := isMixedRelationShape(b.LHS, s, ctx) || isMixedRelationShape(b.RHS, s, ctx)
	left, err := lowerMixedJoinLeg(b.LHS, mixedPartner, s, ctx)
	if err != nil {
		return nil, err
	}
	right, err := lowerMixedJoinLeg(b.RHS, mixedPartner, s, ctx)
	if err != nil {
		return nil, err
	}
	// Synthetic-scalar fold: when BOTH legs lower to the canonical
	// 4-slot synthetic-vector shape ([syntheticScalarVector]), the
	// VectorJoin emit path collapses each side to one row via the
	// per-side argMax wrap and then joins on (MetricName, Attributes)
	// — yielding 1 × 1 = 1 row instead of Prom's N rows per step.
	// This shows up as 12 compat-lane shape-diffs for the
	// `time() OP time()` family (all 6 arithmetic + 6 bool comparisons).
	// The fix mirrors the literal-literal fold one level above: rebuild
	// a single Project over the shared synthetic source with the
	// combined value expression, skipping VectorJoin entirely.
	//
	// Gated on default matching (no on/ignoring/group_left/group_right
	// modifiers) — two empty-label legs only join correctly via the
	// full-Attributes intersection, and any `on(<label>)` / Include
	// shape against empty Attributes is semantically incoherent (Prom
	// errors out). Keeping the gate narrow means anything cardinality-
	// modifier-shaped still flows through the existing V-V path.
	if isSyntheticScalarPlan(left, s) && isSyntheticScalarPlan(right, s) && isDefaultMatching(b.VectorMatching) {
		return foldSyntheticBinary(left, right, op, b.ReturnBool, s), nil
	}

	// Asymmetric synthetic fold: when EXACTLY ONE leg is the synthetic-
	// scalar shape and the other is a real metric vector, the
	// VectorJoin's per-side argMax wrap would key the synthetic side on
	// (MetricName="", Attributes={}) and the metric side on its real
	// (MetricName, {instance, job, ...}) — the INNER JOIN on full
	// Attributes finds zero matches and the result is empty. Prom's
	// semantics broadcast the synthetic scalar across every (series,
	// step) row of the real side. We rebuild that here by promoting
	// the synthetic's Value expression into a per-step / per-row scalar
	// and routing through the vector-scalar binop shape (Project Value
	// through the op, or Filter for bare-comparison). The synthetic
	// side's Value expression may reference `anchor_ts` (range mode);
	// the metric side's outer projection re-aliases `anchor_ts` →
	// TimeUnix, so we rewrite ColumnRef{anchor_ts} → ColumnRef{TimeUnix}
	// before splicing.
	//
	// The `time() <op> metric` and `metric <op> time()` shapes collapse
	// to empty without this rewrite. Gated on default matching for the
	// same reasons as the both-synthetic fold above.
	//
	// Broadcast is correct ONLY when the synthetic side is a genuine
	// scalar (time(), zero-arg date fns, a scalar() fold). `vector(x)`
	// also lowers to the synthetic-scalar IR shape, but PromQL types it
	// as an instant VECTOR carrying empty `{}` labels — so `vector(1) +
	// metric` is a vector-vector op matching on ALL labels, and `{}`
	// never matches `{instance, job, ...}` (zero matches → empty result,
	// NOT a broadcast). isVectorTypedSyntheticOperand peels the
	// parser-level wrappers to detect that case and falls through to the
	// regular VectorJoin, where the empty-label row joins by full
	// Attributes and yields the empty result Prometheus produces.
	if isDefaultMatching(b.VectorMatching) {
		lSynth := isSyntheticScalarPlan(left, s) && !isVectorTypedSyntheticOperand(b.LHS)
		rSynth := isSyntheticScalarPlan(right, s) && !isVectorTypedSyntheticOperand(b.RHS)
		switch {
		case lSynth && !rSynth:
			return foldSyntheticVectorBinary(left, right, b.RHS, op, true /*scalarOnLeft*/, b.ReturnBool, s, ctx)
		case !lSynth && rSynth:
			return foldSyntheticVectorBinary(right, left, b.LHS, op, false /*scalarOnLeft*/, b.ReturnBool, s, ctx)
		}
	}

	match := chplan.VectorMatch{Names: vectorMatchNames(b.LHS, b.RHS, b.VectorMatching, s)}
	if b.VectorMatching != nil {
		match.Labels = append([]string(nil), b.VectorMatching.MatchingLabels...)
		match.On = b.VectorMatching.On
	}

	// A live mixed leg — a mixed `or` that an intermediate wrapper
	// (sort_by_label, limitk, a subquery select, a further set operator)
	// already lowered, so lowerRoot's own `(h or f) OP v` recognisers
	// never saw it — cannot go through the plain VectorJoin
	// below, which reads a histogram row's placeholder Value as a float
	// sample: reference scales, merges or drops such a pair by its
	// per-row payload kinds. It joins through the same discriminator-aware
	// fold the direct roots use instead ([lowerMixedVectorJoinBinary]),
	// with the other leg widened to the mixed contract.
	if isMixedJoinLeg(left) || isMixedJoinLeg(right) {
		return lowerVectorVectorOverMixedPlan(left, right, op, match, card, include, b.ReturnBool, s, ctx)
	}

	// Range mode (ctx.step > 0): both sides materialise per-step rows
	// (one per series × anchor) via wrapRangeLatestPerSeries / the
	// matrix RangeWindow. The V-V join must step-align so each anchor
	// joins its own pair, otherwise the per-side aggregation collapses
	// N anchors onto a single match-key (roleOne) or the join finds N×N
	// matches per series (roleMany). Lifting `StepAligned` onto the
	// VectorJoin lets the emitter add TimestampColumn to both the
	// per-side GROUP BY and the JOIN's ON clause; instant mode keeps
	// the byte-stable shape (StepAligned=false default).
	stepAligned := ctx.step > 0

	return guardJoinOutputCollision(&chplan.VectorJoin{
		Left:             left,
		Right:            right,
		Op:               op,
		Match:            match,
		Card:             card,
		Include:          include,
		ReturnBool:       b.ReturnBool,
		StepAligned:      stepAligned,
		ArgAndMaxFusion:  ctx.lowerers.ArgAndMaxFusion,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
	}, s, ctx), nil
}

// lowerMixedJoinLeg lowers one operand of a vector-vector binop. Beside a
// mixed relation (`mixedPartner`), a histogram-valued (or `and`/`unless`-
// forwarded histogram) leg lowers through its own histogram lowering;
// every other leg, and every leg of a binop with no mixed operand, takes
// the ordinary [lowerVectorVectorOperand].
func lowerMixedJoinLeg(expr parser.Expr, mixedPartner bool, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if mixedPartner && isExpHistogramValuedShape(expr, s, ctx) {
		return lowerExpHistogramSetOpOperand(expr, s, ctx)
	}
	return lowerVectorVectorOperand(expr, s, ctx)
}

// isMixedJoinLeg reports whether a lowered leg forces the mixed join: a
// live mixed relation, or a histogram-valued one ([lowerMixedJoinLeg]
// produces it only beside a mixed partner) — the plain [chplan.VectorJoin]
// would read either's histogram placeholder Value as a float sample.
func isMixedJoinLeg(node chplan.Node) bool {
	return mixedRowsNeedPreparation(node) || liveSampleKind(node) == chplan.SampleKindHistogram
}

// lowerVectorVectorOverMixedPlan is [lowerVectorVector]'s arm for a leg
// that is an already-lowered live mixed relation (cerberus issue #3562).
// The vector-arithmetic / vector-comparison family authorizes the site
// for its bespoke fold, both legs are brought to the fourteen-column
// contract ([mixedJoinOperand] — the other leg widened whether it is
// float, histogram-valued or itself mixed), and the operator folds
// through [lowerMixedVectorJoinBinary] exactly as the direct
// `(h or f) OP v` roots do.
func lowerVectorVectorOverMixedPlan(left, right chplan.Node, op chplan.BinaryOp, match chplan.VectorMatch, card chplan.VectorCard, include []string, returnBool bool, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	family := mixedVectorBinaryFamily(op)
	if err := requireMixedPlanPolicy(nil, family, mixedBespoke); err != nil {
		return nil, err
	}
	leftNode, err := mixedJoinOperand(left, s)
	if err != nil {
		return nil, err
	}
	rightNode, err := mixedJoinOperand(right, s)
	if err != nil {
		return nil, err
	}
	return lowerMixedVectorJoinBinary(newMixedVectorJoin(leftNode, rightNode, match, card, include, s, ctx), op, returnBool, s, ctx)
}

// isDefaultMatching reports whether the parser's VectorMatching slot
// is the "no explicit matching modifier" shape — nil, or set to the
// default one-to-one card with no matching labels / no include labels.
// The synthetic-scalar fold only fires for this shape; anything more
// specific (on/ignoring/group_left/group_right) flows through the
// regular VectorJoin path so cardinality / include semantics still
// route through the V-V emitter.
func isDefaultMatching(vm *parser.VectorMatching) bool {
	if vm == nil {
		return true
	}
	return vm.Card == parser.CardOneToOne &&
		len(vm.MatchingLabels) == 0 &&
		len(vm.Include) == 0 &&
		!vm.On
}

// isVectorTypedSyntheticOperand reports whether a binop operand is a
// `vector(...)` Call — a PromQL ValueTypeVector that lowers to the same
// synthetic-scalar IR shape as a genuine scalar but must NOT broadcast.
//
// `vector(1)` is an instant vector with empty `{}` labels and value 1 at
// every step. A V-V op against it (`vector(1) + demo_num_cpus`) matches
// on ALL labels, and `{}` can never match `{instance, job, ...}` → zero
// matches → empty result. The broadcast path (foldSyntheticVectorBinary)
// would wrongly treat it as a scalar, so the asymmetric synthetic fold
// excludes vector-typed operands and lets them flow through VectorJoin.
//
// Genuine scalars (time(), zero-arg date functions, scalar() folds) are
// ValueTypeScalar and return false here, so `scalar(x) + metric` still
// broadcasts. ParenExpr / StepInvariantExpr wrappers are peeled so
// `(vector(1)) + metric` and step-invariant-wrapped forms are detected.
func isVectorTypedSyntheticOperand(e parser.Expr) bool {
	for {
		switch n := e.(type) {
		case *parser.ParenExpr:
			e = n.Expr
		case *parser.StepInvariantExpr:
			e = n.Expr
		default:
			call, ok := e.(*parser.Call)
			return ok && call.Func != nil && call.Func.Name == "vector"
		}
	}
}

// foldSyntheticBinary builds the combined Project for a V-V binop
// where both legs are synthetic-scalar shapes. The returned plan is a
// single 4-slot Project over the shared `OneRow` / `StepGrid` source
// with the per-leg Value expressions woven together.
//
// The MetricName + Attributes + TimeUnix slots reuse the left leg's
// expressions verbatim — both legs lowered through
// [syntheticScalarVector] so the timestamp expression already
// reflects the requested instant (`now64(9)` / a literal anchor) or
// the per-step `anchor_ts` column. Choosing the left leg's timestamp
// over the right's is arbitrary; the values are equal by construction
// (both threaded from the same lowerCtx).
//
// Op-by-op Value shape:
//
//   - Arithmetic op: `(lhs_value OP rhs_value)`.
//   - Comparison op + `bool` modifier: `toFloat64(lhs_value OP rhs_value)`
//     (1.0 / 0.0 per step, matching PromQL's vector-bool semantics).
//   - Comparison op WITHOUT `bool`: Prom's V-V comparison-as-filter rule
//     applies — preserve LHS Value where the comparison holds, drop
//     rows where it doesn't. We keep `lhs_value` in the Value slot and
//     wrap the Project in a Filter on the comparison expression so
//     the rendered SQL drops non-matching rows at the WHERE level.
//     None of the 12 reported compat shape-diffs hit this branch
//     (all of them carry the `bool` modifier when comparing two
//     scalars), but we round it out for completeness — without the
//     modifier the Prom parser permits the shape and the comparator
//     in the harness would otherwise see another diff.
func foldSyntheticBinary(left, right chplan.Node, op chplan.BinaryOp, returnBool bool, s schema.Metrics) chplan.Node {
	lhsVal := syntheticValueExpr(left)
	rhsVal := syntheticValueExpr(right)
	cmpExpr := chplan.Expr(&chplan.Binary{Op: op, Left: lhsVal, Right: rhsVal})
	leftProject := left.(*chplan.Project)

	var newValue chplan.Expr
	switch {
	case !isComparison(op):
		newValue = cmpExpr
	case returnBool:
		newValue = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{cmpExpr}}
	default:
		// Bare V-V comparison: Value is the LHS sample value (Prom's
		// "preserve LHS where comparison holds" rule); the Filter
		// below drops non-matching rows.
		newValue = lhsVal
	}

	combined := &chplan.Project{
		Roles: metricRoles(s),
		Input: syntheticSource(left),
		Projections: []chplan.Projection{
			leftProject.Projections[0], // "" AS MetricName
			leftProject.Projections[1], // <empty-map> AS Attributes
			leftProject.Projections[2], // <ts_expr> AS TimeUnix
			{Expr: newValue, Alias: s.ValueColumn},
		},
	}

	if isComparison(op) && !returnBool {
		return &chplan.Filter{
			Input:     combined,
			Predicate: cmpExpr,
		}
	}
	return combined
}

// foldSyntheticVectorBinary handles the asymmetric case where one leg
// of a vector-vector binop is a synthetic-scalar shape (e.g. `time()`,
// `vector(N)`, zero-arg date fn) and the other is a real metric vector.
// The synthetic side acts as a per-step / per-row scalar broadcast
// across every (series, step) row of the metric side — matching
// Prom's semantics for `time() + metric`, `metric > time()`, etc.
//
// synth is the synthetic-scalar leg; vec is the real-vector leg.
// scalarOnLeft tracks the original PromQL operand order so non-
// commutative ops (SUB, DIV, MOD, POW) and comparisons preserve
// orientation. returnBool wraps comparison ops in `toFloat64(...)`
// for the 1.0 / 0.0 vector-bool result.
//
// The result shape mirrors [lowerVectorScalar]:
//
//   - Arithmetic op: Project ["" AS MetricName, Attributes, TimeUnix,
//     (<synth_val> OP Value) AS Value] over the vec leg. The
//     MetricName column is rewritten to an empty literal per Prom's
//     derived-sample rule (`time() <op> metric` is not the same
//     series as `metric`, so `__name__` drops). Same rule as #359
//     applied to instant fns / scalar-vec binops / V-V binops.
//   - Comparison op + `bool` modifier: Project with
//     `toFloat64(<synth_val> OP Value) AS Value`; MetricName is
//     likewise emptied (bool-compared rows are derived samples).
//   - Comparison op WITHOUT `bool`: Filter on `<synth_val> OP Value`
//     keeping the vec leg's columns intact (Prom's "preserve LHS
//     where comparison holds" rule reduces here to "preserve vec
//     rows where comparison holds" since the synthetic side has no
//     labels of its own to keep — and Prom's bare-comparison rule
//     preserves __name__ when the op filters rather than transforms).
//
// Range mode rewiring: the synthetic leg's Value expression may
// reference `ColumnRef{anchor_ts}` (the per-step anchor introduced by
// [syntheticScalarVector] via [rewriteAnchorRefs]); the vec leg's
// outer projection from [wrapRangeLatestPerSeries] re-aliases
// `anchor_ts` → TimeUnix, so we rewrite ColumnRef{anchor_ts} →
// ColumnRef{TimeUnix} before splicing the synthetic value into the
// vec leg's row stream. Instant-mode synthetic Values are pure
// literal expressions (`toFloat64(toUnixTimestamp64Nano(<lit>) /
// 1e9)`) with no ColumnRefs, so the rewrite is a no-op there.
//
// Mixed float/histogram vec legs are admitted under the SCALAR binary
// families, not the vector-vector ones: a synthetic scalar (`time()`,
// `scalar(...)`) is a scalar in Prometheus's evaluator, which drops
// histogram samples for a histogram-vs-scalar comparison, `+`, `-` and
// the rest of the non-scaling arithmetic, so the float-only narrowing
// this fold applies is the reference behaviour for those. The scaling
// operators (`* k`, `/ k`) are the one place that narrowing would be
// wrong — Prometheus scales the histogram — so a live mixed vec leg
// under them scales through [scaleMixedPlan] with the synthetic leg's
// per-row value as the scale, exactly as a literal scalar would.
func foldSyntheticVectorBinary(
	synth, vec chplan.Node,
	vecExpr parser.Expr,
	op chplan.BinaryOp,
	scalarOnLeft, returnBool bool,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	family := mixedScalarBinaryFamily(op, scalarOnLeft)
	if family == mixedScaleFamily && mixedRowsNeedPreparation(vec) {
		return scaleMixedPlanUnderPolicy(vec, op, rewriteAnchorToTimeUnix(syntheticValueExpr(synth), s), scalarOnLeft, s)
	}
	if err := requireMixedPlanPolicy(vec, family, mixedFloatOnly); err != nil {
		return nil, err
	}
	synthVal := rewriteAnchorToTimeUnix(syntheticValueExpr(synth), s)
	vecValue := chplan.Expr(&chplan.ColumnRef{Name: s.ValueColumn})

	var lhs, rhs chplan.Expr
	if scalarOnLeft {
		lhs, rhs = synthVal, vecValue
	} else {
		lhs, rhs = vecValue, synthVal
	}
	opExpr := &chplan.Binary{Op: op, Left: lhs, Right: rhs}

	if isComparison(op) && !returnBool {
		vec = mixedRowsFloatOnly(vec)
		return &chplan.Filter{Input: vec, Predicate: opExpr}, nil
	}

	// RangeWindow-aware projection — same rationale as lowerVectorScalar:
	// a bare INSTANT RangeWindow vec leg (`sum_over_time(m[5m]) - time()`)
	// exposes only (Attributes, Value), so a TimeUnix passthrough would
	// raise CH UNKNOWN_IDENTIFIER. For a selector / already-canonicalised
	// vec leg the helper emits the identical 4-column shape.
	return guardedValueProjection(vec, vecExpr, s, ctx, family, func(refs sampleRoleRefs) chplan.Expr {
		scalarValue := rewriteAnchorToTimeUnix(syntheticValueExpr(synth), refs.sourceMetrics(s))
		var left, right chplan.Expr = refs.Value, scalarValue
		if scalarOnLeft {
			left, right = scalarValue, refs.Value
		}
		value := &chplan.Binary{Op: op, Left: left, Right: right}
		if isComparison(op) && returnBool {
			return &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{value}}
		}
		return value
	})
}

// rewriteAnchorToTimeUnix walks expr and replaces every
// `ColumnRef{anchor_ts}` with `ColumnRef{<TimestampColumn>}`. Used by
// [foldSyntheticVectorBinary] to thread a synthetic-leg Value
// expression (which references `anchor_ts` in range mode) onto the
// vector leg, whose outer projection has already renamed the per-step
// anchor column to the canonical TimeUnix slot.
//
// The walk covers FuncCall args and Binary children — the shape
// [syntheticScalarVector] / [rewriteAnchorRefs] produce. Other Expr
// types (literals, MapAccess, etc.) don't carry anchor_ts references
// in the synthetic-scalar shape and pass through unchanged.
func rewriteAnchorToTimeUnix(expr chplan.Expr, s schema.Metrics) chplan.Expr {
	if expr == nil {
		return nil
	}
	switch v := expr.(type) {
	case *chplan.ColumnRef:
		if v.Name == "anchor_ts" && v.Qualifier == "" {
			return &chplan.ColumnRef{Name: s.TimestampColumn}
		}
		return expr
	case *chplan.FuncCall:
		newArgs := make([]chplan.Expr, len(v.Args))
		for i, a := range v.Args {
			newArgs[i] = rewriteAnchorToTimeUnix(a, s)
		}
		// Preserve the sealed function symbol while rebuilding its arguments.
		return &chplan.FuncCall{Fn: v.Fn, Args: newArgs}
	case *chplan.Binary:
		return &chplan.Binary{
			Op:    v.Op,
			Left:  rewriteAnchorToTimeUnix(v.Left, s),
			Right: rewriteAnchorToTimeUnix(v.Right, s),
		}
	}
	return expr
}

// lowerVectorSetOp lowers a PromQL vector set operator (`and`, `or`,
// `unless`) into a chplan.VectorSetOp node. Each side lowers
// independently to a row-per-series shape (instant) or a row-per-
// (series, anchor) shape (range); the chsql emitter then filters /
// unions them by their match-key signature.
//
// PromQL's parser enforces many-to-many matching for set ops — it
// upgrades CardOneToOne to CardManyToMany at parse time, and rejects
// `group_left` / `group_right` explicitly ("set operations must
// always be many-to-many"). So this lowering deliberately ignores
// `b.VectorMatching.Card` / `b.VectorMatching.Include`: there is no
// cardinality knob to honour, only the match-key shape.
//
// The match-key signature defaults to the full Attributes map.
// `on(labels)` projects only the named keys; `ignoring(labels)`
// projects the complement. The emitter uses the same
// matchKeyGroupExpr helper as VectorJoin so the signature shape
// stays in sync across both V-V binop families.
//
// Each operand lowers through [lowerVectorSetOpOperand]
// (histogram_native_set_op.go), which routes a histogram-VALUED operand
// through its own histogram-aware lowering — reachable here for a
// float/histogram MIXED set op (cerberus issue #2325: one side already
// reduced to a float, e.g. via histogram_quantile(), the other a raw
// histogram selector) since [lowerRoot]'s own histogram-valued dispatch
// only recognises the shape where BOTH sides are histogram-valued
// (cerberus issue #2324 / #2326, histogram_native_set_op.go's
// [expHistogramSetOp]) and falls through to this generic path otherwise
// — and, since cerberus issue #2555, for an operand that is itself a
// MIXED `or` (histogram_native_mixed_or.go's [mixedExpHistogramSetOp]),
// nested here rather than only reachable at the query root.
//
// The resulting VectorSetOp.Histogram / Mixed flags — which shape the
// emitter's per-arm canonicalisation and the OUTER SELECT's column list
// both use — are decided from the ACTUAL physical sample contract of each
// side ([chplan.LiveSampleKind]), not from a pre-lowering AST guess: `and` /
// `unless` forward exactly one side's rows verbatim (the other side's
// own value type never reaches the wire, only its label signature does),
// so the output is that FORWARDED (left) side's shape regardless of what
// the other side is — Mixed included, since a Mixed-shaped forwarded
// operand's own fourteen columns flow through the semi-/anti-join
// unchanged exactly like a Histogram-shaped one already did. `or` unions
// both sides' rows, which cerberus cannot represent when the two sides
// disagree between the two PURE shapes (Histogram vs Sample) — the
// whole-query sample-contract decision (the physical schema feeding
// internal/api/prom/handler.go's wrapWithSampleProjection) and the
// emitter's positional UNION ALL both assume one shape for the entire
// result — so that mismatch is rejected explicitly rather than emitted
// as invalid SQL or silently dropping a side's histogram. A Mixed operand
// on EITHER side of `or` sidesteps that mismatch entirely: it has already
// resolved its own internal float/histogram split, so it unions with a
// Histogram-shaped, Sample-shaped, or another Mixed-shaped other arm the
// same way [lowerMixedExpHistogramSetOp] already unions a pure Histogram
// arm with a pure Sample one — internal/chsql's mixedVectorSetOpArmFrag
// classifies each arm by its own [chplan.LiveSampleKind] and forwards an
// already-Mixed arm's real per-row discriminator unchanged instead of
// resynthesising one it doesn't need. cerberus issue #2571 widened
// [mixedExpHistogramSetOp] itself (the recognizer this function's own
// leftHistogram != rightHistogram mismatch guard falls back on rejecting
// when NEITHER side already resolved as Mixed) to see an `and`/`unless`
// chain that forwards a histogram-valued shape arbitrarily many levels
// deep — see [expHistogramForwardingSetOp]
// (histogram_native_set_op.go) — so that shape is now caught upstream,
// before this function's operands are even lowered, rather than
// reaching this mismatch guard at all.
func lowerVectorSetOp(b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	kind, err := promVectorSetOpKind(b.Op)
	if err != nil {
		return nil, err
	}
	if b.ReturnBool {
		return nil, fmt.Errorf("promql: 'bool' modifier is only allowed on comparison binary ops")
	}

	left, err := lowerVectorSetOpOperand(b.LHS, s, ctx, mixedSetOperandFamily)
	if err != nil {
		return nil, err
	}
	right, err := lowerVectorSetOpOperand(b.RHS, s, ctx, mixedSetOperandFamily)
	if err != nil {
		return nil, err
	}

	leftKind := chplan.LiveSampleKind(left)
	rightKind := chplan.LiveSampleKind(right)
	if err := requireVectorSetOpSampleKind("left", leftKind); err != nil {
		return nil, err
	}
	if err := requireVectorSetOpSampleKind("right", rightKind); err != nil {
		return nil, err
	}
	leftHistogram := leftKind == chplan.SampleKindHistogram
	rightHistogram := rightKind == chplan.SampleKindHistogram
	// cerberus issue #2555: either operand may itself already be a Mixed
	// VectorSetOp, resolved as a NESTED operand of THIS set op via
	// [lowerVectorSetOpOperand] rather than only at the query root. A
	// Mixed operand's own internal float/histogram split is already
	// resolved (that is what "mixed-or" means), so it is tracked here as
	// its own third shape, distinct from a pure HistogramRowShape operand
	// — `leftHistogram`/`rightHistogram` are both false for a Mixed
	// operand, exactly as they would be for a plain float one.
	leftMixed := leftKind == chplan.SampleKindMixed
	rightMixed := rightKind == chplan.SampleKindMixed

	match := chplan.VectorMatch{}
	if b.VectorMatching != nil {
		match.Labels = append([]string(nil), b.VectorMatching.MatchingLabels...)
		match.On = b.VectorMatching.On
	}
	if !match.On && (writesMetricName(b.LHS) || writesMetricName(b.RHS)) {
		// The label map of a series whose name was written holds it
		// ([rewriteLabels]), and only on(__name__) matches on the name.
		match.Labels = append(match.Labels, model.MetricNameLabel)
	}

	if kind == chplan.VectorSetOr {
		switch {
		case leftMixed || rightMixed:
			// cerberus issue #2555: at least one arm is already Mixed —
			// `or`'s union only needs the two arms to agree in SHAPE, and
			// a Mixed arm composes with any of the other two shapes (see
			// this function's own doc comment above). Left/Right stay in
			// source order; internal/chsql's emitter classifies each arm
			// independently by its own chplan.LiveSampleKind, so no
			// "which side is which" flag is needed the way the
			// construct-from-two-pure-shapes case
			// ([lowerMixedExpHistogramSetOp]) needs MixedHistogramOnLeft.
			// A Mixed arm paired with a histogram-valued one reaches this
			// arm too: [mixedExpHistogramSetOp] declines that pair rather
			// than reading the Mixed arm as its float side.
			return &chplan.VectorSetOp{
				Left:             left,
				Right:            right,
				Op:               kind,
				Match:            match,
				StepAligned:      ctx.step > 0,
				Mixed:            true,
				MetricNameColumn: s.MetricNameColumn,
				AttributesColumn: s.AttributesColumn,
				TimestampColumn:  s.TimestampColumn,
				ValueColumn:      s.ValueColumn,
			}, nil
		case leftHistogram != rightHistogram:
			// cerberus issue #2330: neither side is Mixed, so this is a
			// genuine unconstructed shape mismatch between the two PURE
			// shapes — cerberus has no wire representation for a query
			// result that is per-row float or histogram outside the
			// Mixed contract, only one shape for the whole query (see
			// physical sample schema / VectorSetOp.Histogram).
			//
			// This is reached only when NEITHER side's operand was
			// recognised, before lowering, as histogram-valued by
			// [mixedExpHistogramSetOp] (which would have routed the
			// whole expression through [lowerMixedExpHistogramSetOp]
			// instead, building Mixed deliberately) — cerberus issue
			// #2571 extended that recognizer (and
			// [lowerMixedExpHistogramOperands]'s matching operand
			// lowering) to see an `and`/`unless` chain that FORWARDS a
			// histogram-valued shape arbitrarily many levels deep
			// ([expHistogramForwardingSetOp],
			// histogram_native_set_op.go), closing the gap where this
			// function's own [chplan.LiveSampleKind]-based leftHistogram /
			// rightHistogram computation could already see the
			// mismatch — because the operand actually WAS lowered
			// successfully to Histogram-shaped by
			// [lowerVectorSetOpOperand]'s generic [lower] fallback —
			// but the static recognizer upstream could not, so this
			// error path was reached instead of the dedicated Mixed
			// construction. A wrapper with its own mixed recognizer is
			// lowered through that recognizer as an operand
			// ([lowerVectorSetOpOperand], cerberus issue #3823), so what
			// remains unreached here is only a genuinely unrecognised
			// composition — a mixed `or` nested under a wrapper that
			// has not itself been taught to accept a Mixed-shaped input.
			return nil, fmt.Errorf(
				"promql: 'or' between a float-valued and a histogram-valued operand is not supported; " +
					"'and'/'unless' support mixing them",
			)
		}
	}

	// Range mode (ctx.step > 0): both arms materialise per-step rows
	// under the shared grid anchor, and PromQL evaluates the set op
	// once per evaluation timestamp — so the match key is
	// (signature, anchor). Instant mode carries one row per series with
	// an arm-local timestamp, so it keys on the signature alone.
	return &chplan.VectorSetOp{
		Left:        left,
		Right:       right,
		Op:          kind,
		Match:       match,
		StepAligned: ctx.step > 0,
		// `and`/`unless` always forward the LEFT side's own rows; a
		// homogeneous `or` has leftHistogram == rightHistogram (asserted
		// above — the Mixed case already returned), so either reads the
		// same answer. Mixed mirrors Left's own shape (cerberus issue
		// #2555): when the FORWARDED side is itself Mixed-shaped, the
		// output is that same fourteen-column contract, carried through
		// the semi-/anti-join unchanged.
		Histogram:        leftHistogram,
		Mixed:            leftMixed,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
	}, nil
}

func requireVectorSetOpSampleKind(side string, kind chplan.SampleKind) error {
	switch kind {
	case chplan.SampleKindFloat, chplan.SampleKindHistogram, chplan.SampleKindMixed:
		return nil
	default:
		return fmt.Errorf("promql: vector set op %s operand has %s sample schema", side, kind)
	}
}

// promVectorSetOpKind maps a PromQL parser set-op token to the chplan
// VectorSetOpKind constant.
func promVectorSetOpKind(op parser.ItemType) (chplan.VectorSetOpKind, error) {
	switch op {
	case parser.LAND:
		return chplan.VectorSetAnd, nil
	case parser.LOR:
		return chplan.VectorSetOr, nil
	case parser.LUNLESS:
		return chplan.VectorSetUnless, nil
	}
	return "", fmt.Errorf("promql: not a vector set operator: %s", op.String())
}

// promBinaryOp maps a PromQL parser op to the chplan op. Arithmetic and
// comparison ops are handled here; vector set ops (and / or / unless)
// take a separate path via [lowerVectorSetOp].
func promBinaryOp(op parser.ItemType) (chplan.BinaryOp, error) {
	switch op {
	case parser.ADD:
		return chplan.OpAdd, nil
	case parser.SUB:
		return chplan.OpSub, nil
	case parser.MUL:
		return chplan.OpMul, nil
	case parser.DIV:
		return chplan.OpDiv, nil
	case parser.MOD:
		return chplan.OpMod, nil
	case parser.POW:
		return chplan.OpPow, nil
	case parser.ATAN2:
		// `v1 atan2 v2` is an arithmetic binary operator in PromQL
		// (introduced in Prom 2.31): per-pair `math.Atan2(l, r)` with
		// the same matching / `__name__`-dropping rules as `+` / `*`.
		return chplan.OpAtan2, nil
	case parser.EQLC:
		return chplan.OpEq, nil
	case parser.NEQ:
		return chplan.OpNe, nil
	case parser.LSS:
		return chplan.OpLt, nil
	case parser.LTE:
		return chplan.OpLe, nil
	case parser.GTR:
		return chplan.OpGt, nil
	case parser.GTE:
		return chplan.OpGe, nil
	case parser.TRIM_UPPER, parser.TRIM_LOWER:
		// The trim operators have no chplan op: they trim a histogram
		// or drop the sample, which lowerTrimBinary and the
		// histogram-valued recognizers answer before op mapping.
		return "", fmt.Errorf("promql: trim operator %s should route through lowerTrimBinary", op.String())
	}
	if op.IsSetOperator() {
		// Set ops are dispatched via [lowerVectorSetOp] before this
		// function is called; reaching here means an internal mis-
		// routing — surface a clear invariant error rather than a
		// silently misleading "unsupported".
		return "", fmt.Errorf("promql: vector set op %s should route through lowerVectorSetOp", op.String())
	}
	return "", fmt.Errorf("promql: binary op %s unsupported", op.String())
}

func isComparison(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpEq, chplan.OpNe, chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe:
		return true
	}
	return false
}

// tryScalarLiteral unwraps NumberLiteral, ParenExpr around a literal,
// UnaryExpr(±N), and nested scalar-only arithmetic / bool-comparison
// BinaryExpr at lowering time. Returns the folded value and true on a
// match, or 0+false otherwise. Delegates to [TryFoldScalar] so the
// surface stays in sync — any new scalar shape added there picks up
// here automatically (e.g. `(1+2) + vec` lowers as `3 + vec` because
// the LHS folds to 3).
func tryScalarLiteral(e parser.Expr) (float64, bool) {
	return TryFoldScalar(e)
}

// lowerScalarBinopOperand lowers [lowerVectorScalar]'s vec argument,
// trying the exp-histogram "preserve"/"drop" family opt-in first — exactly
// as every wrapper callsite in this package already does (a Call's single
// vector argument, an AggregateExpr's Expr — cerberus issues
// #2221/#2345/#2456/#2498/#2528) — before falling back to the plain
// [lower] dispatcher.
//
// This closes a structurally different gap from those wrapper callsites
// (cerberus issue #2534): [lowerVectorScalar] is reached from lowerRoot's
// own final `lower(expr, s, ctx)` fallback only after every dedicated
// histogram/scalar recogniser — lowerRoot's own dispatch chain, and
// [lowerExpHistogramValuedShape]'s own [expHistogramScalarBinop] entry —
// has already failed to match the WHOLE outer expression. Both that
// recogniser and its drop-family sibling [expHistogramDroppingScalarBinop]
// match unconditionally whenever vec is directly histogram-valued (there
// is no vector-matching mode for a scalar operand to gate on), so by
// construction vec can never be DIRECTLY one of those shapes here — an
// outer recogniser would already have claimed the whole expression first.
// What escapes undetected is a NESTED composition vec happens to be — a
// drop-family (or preserve-family) binop as ANOTHER binop's own operand,
// e.g. `(demo_latency_exp_hist + 0) * 2` — which none of the outer
// recognisers look inside far enough to see, because they only ever
// inspect the binop's own immediate LHS/RHS, not a further nested
// sub-expression's OWN operand structure.
// [lowerExpHistogramArgAsCanonicalFloat] already tries both families and
// reprojects either to the canonical (MetricName, Attributes, TimeUnix,
// Value) quartet [lowerVectorScalar]'s own arithmetic already expects from
// a plain [lower] result, so no further plumbing is needed once matched.
//
// Deliberately NOT reused for [lowerVectorVector]'s two operands — see
// [lowerVectorVectorOperand]'s own doc for why the vector-vector case
// needs a narrower opt-in.
func lowerScalarBinopOperand(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if node, ok, err := lowerExpHistogramArgAsCanonicalFloat(expr, s, ctx); ok {
		return node, err
	}
	if node, ok, err := lowerMixedRelationOperand(expr, s, ctx); ok {
		return node, err
	}
	return lower(expr, s, ctx)
}

func lowerMixedRelationOperand(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if !isMixedRelationShape(expr, s, ctx) {
		return nil, false, nil
	}
	node, err := lowerRoot(expr, s, ctx)
	return node, true, err
}

// lowerVectorVectorOperand lowers one operand of [lowerVectorVector]
// (LHS or RHS), trying ONLY the exp-histogram "drop" family's nested-
// composition opt-in before falling back to the generic [lower]
// dispatcher — unlike [lowerScalarBinopOperand] (the scalar-operand
// sibling this mirrors for cerberus issue #2534), it deliberately does
// NOT also try the "preserve" family.
//
// A drop-family match answers reference's genuinely, unconditionally
// EMPTY result: composing an already-empty vector under ANY further
// vector-vector op or matching mode is still empty, regardless of whether
// cerberus's join machinery happens to support that op/matching-mode
// combination for a NON-empty histogram operand — so resolving it eagerly
// here can never disagree with a matching-mode-aware outer recogniser.
//
// The "preserve" family cannot take the same shortcut: a histogram-valued
// operand is a real, non-empty value that must still flow through the
// correct vector-vector JOIN — and matching-mode-sensitive recognisers
// like [expHistogramFloatVectorScalingBinop]
// (histogram_native_float_vector_scaling_binop.go) deliberately decline
// some on()/group_left()/group_right() combinations that shape does not
// yet support, in which case the query must keep hard-rejecting rather
// than silently discarding the join and answering an empty result.
// Because a DIRECTLY-valued V-V operand is otherwise always claimed by
// one of lowerRoot's own exhaustive, matching-mode-aware dispatches
// before [lowerVectorVector]'s generic fallback is ever reached, trying
// the "preserve" family here would only ever fire on exactly those
// deliberately-unsupported combinations — silently downgrading a correct
// rejection into a wrong empty answer. See
// TestLower_ExpHistogram_FloatVectorScalingBinopStillRejected for the
// regression this scoping avoids.
func lowerVectorVectorOperand(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if node, ok, err := lowerMixedRelationOperand(expr, s, ctx); ok {
		return node, err
	}
	if dropped, ok, err := lowerExpHistogramDroppingShape(expr, s, ctx); ok {
		return dropped, err
	}
	return lower(expr, s, ctx)
}

// lowerVectorScalar lowers a binary expression mixing a vector and a
// scalar. Arithmetic ops are mapped through a Project that replaces
// `Value` with `(scalar OP Value)` or `(Value OP scalar)`. Comparison ops
// without the `bool` modifier emit a Filter (keep all samples where the
// predicate holds); with `bool` they emit a Project producing 1.0/0.0
// per sample.
//
// scalarOnLeft flips the operand order — important for non-commutative
// ops like SUB and DIV and for comparisons (`5 > up` vs `up > 5`).
func lowerVectorScalar(vec parser.Expr, s schema.Metrics, op chplan.BinaryOp, scalar float64, scalarOnLeft, returnBool bool, ctx lowerCtx) (chplan.Node, error) {
	inner, err := lowerScalarBinopOperand(vec, s, ctx)
	if err != nil {
		return nil, err
	}
	if mixedScalarBinaryFamily(op, scalarOnLeft) == mixedArithmeticFamily {
		return finishScalarArithmetic(inner, vec, s, ctx, op, scalar, scalarOnLeft, scalarArithmeticGuarded)
	}
	if isComparison(op) {
		return finishScalarComparison(inner, vec, s, ctx, op, scalar, scalarOnLeft, returnBool, scalarComparisonGuarded)
	}
	// Histogram-scaling operators retain their separate family authority:
	// a live mixed operand — a mixed `or` an intermediate wrapper already
	// lowered, so lowerRoot's `(h or f) * k` recogniser never saw it —
	// scales both row shapes in place through the root's own fold
	// (cerberus issue #3562); a float operand takes the derived-sample
	// projection.
	if mixedRowsNeedPreparation(inner) {
		return scaleMixedPlanUnderPolicy(inner, op, &chplan.LitFloat{V: scalar}, scalarOnLeft, s)
	}
	return guardedValueProjection(inner, vec, s, ctx, mixedScalarBinaryFamily(op, scalarOnLeft), func(refs sampleRoleRefs) chplan.Expr {
		return scalarBinaryValue(refs.Value, op, scalar, scalarOnLeft)
	})
}

// scaleMixedPlanUnderPolicy authorizes the scalar-scale family's
// existing-plan rule and scales the live mixed relation `inner` through
// [scaleMixedPlan]. It is the one entry every scale consumer of an
// already-lowered mixed plan uses — the literal-scalar arm of
// [lowerVectorScalar], the synthetic-scalar arm of
// [foldSyntheticVectorBinary], and unary minus ([lowerUnary], as `* -1`).
func scaleMixedPlanUnderPolicy(inner chplan.Node, op chplan.BinaryOp, scale chplan.Expr, scalarOnLeft bool, s schema.Metrics) (chplan.Node, error) {
	if err := requireMixedPlanPolicy(inner, mixedScaleFamily, mixedBespoke); err != nil {
		return nil, err
	}
	return scaleMixedPlan(inner, op, scale, scalarOnLeft, s)
}

// includeOverlayAttributesExpr returns a group_left(<labels>) /
// group_right(<labels>) output label map: the "many" side's map with
// every include label taken from the "one" side, or deleted where the one
// side lacks it (Prometheus's `resultMetric` sets an include label only
// when the one side's value is non-empty and deletes it otherwise).
//
//	mapConcat(
//	    mapFilter((k, v) -> k NOT IN (<include>), <many>),
//	    mapFilter((k, v) -> (k IN (<include>)) AND (v != ''), <one>))
//
// ClickHouse's mapConcat keeps duplicate keys instead of letting the
// later one win, so the include keys are stripped from <many> before the
// concat; the result then carries one value per key for grouping, joins
// and the wire alike. chsql's includeOverlayAttributesFrag renders the
// same map for the plain and histogram-float vector joins.
func includeOverlayAttributesExpr(many, one chplan.Expr, include []string) chplan.Expr {
	list := make([]chplan.Expr, len(include))
	for i, lbl := range include {
		list[i] = &chplan.LitString{V: lbl}
	}
	key := &chplan.BareIdent{Name: "k"}
	base := &chplan.FuncCall{Fn: chplan.FnMapFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.InList{Left: key, List: list, Negated: true}},
		many,
	}}
	overlay := &chplan.FuncCall{Fn: chplan.FnMapFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{"k", "v"}, Body: &chplan.Binary{
			Op:   chplan.OpAnd,
			Left: &chplan.InList{Left: key, List: list},
			Right: &chplan.Binary{
				Op:    chplan.OpNe,
				Left:  &chplan.BareIdent{Name: "v"},
				Right: &chplan.LitString{V: ""},
			},
		}},
		one,
	}}
	return &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{base, overlay}}
}
