package promql

import (
	"fmt"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// histogram_native_scalar_binop.go answers every scalar binary operation
// over a native (OTel exponential) histogram shape. `*` and histogram-left
// `/` scale the histogram (#2087); incompatible operations drop the sample
// and produce an empty result (#2189), matching reference Prometheus.
//
// Reference Prometheus answers scalar `*` / `/` over a native-histogram
// sample histogram-valued (promql/engine.go's `vectorElemBinop`):
//
//	case hlhs != nil && hrhs == nil:
//	    case parser.MUL: return 0, hlhs.Copy().Mul(rhs).Compact(0), true, nil, nil
//	    case parser.DIV: return 0, hlhs.Copy().Div(rhs).Compact(0), true, nil, nil
//
// `FloatHistogram.Mul` / `.Div` scale exactly the five COUNT-bearing
// fields — Count, Sum, ZeroCount, and both signed bucket ladders — and
// leave Scale, ZeroThreshold and both bucket offsets alone: those
// describe where the buckets SIT on the value axis, not how much fell
// into them. [scaleHistogramProjection] is that same five-field split,
// generalised from [expHistogramAvgScaleProjections]'s "divide by the
// group's member count" to "scale by an arbitrary PromQL scalar and
// operator" — see that function's doc for why it is factored this way.
//
// In the same reference switch, `+` / `-` / `^` / `%`, the comparison
// family and `atan2` return NewIncompatibleTypesInBinOpInfo and drop the
// sample rather than answering a value. Scalar-left `/` is incompatible
// for the same reason. [expHistogramDroppingScalarBinop] recognises those
// shapes and [lowerExpHistogramScalarBinop]'s drop path preserves their
// own lowering errors before applying a constant-false filter.
//
// This shape composes with the three shipped histogram-VALUED
// lowerings — bare selector (histogram_native_bare.go), sum()/avg()
// (histogram_native_sum.go), and histogram-valued range functions
// (histogram_native_range_fn.go)
// — rather than replacing any of them: [lowerExpHistogramScalarBinop]
// lowers the histogram side through its own existing recognizer and
// lowering pair unchanged, then rewrites the capping
// [chplan.HistogramProjection]'s Input to scale it. `rate()` already
// scales a histogram by a scalar for its own per-second division, but
// does so by composing with the window fold
// (expHistogramValuedWindowFold in histogram_native_range_fn.go) rather than
// this mechanism: a bare selector and `sum()` have no fold in their
// plan for a PromQL-supplied scalar to ride along with, which is why
// this file exists as a THIRD, general-purpose scale layer instead of
// widening the fold.
//
// A `*parser.BinaryExpr` root needs its own dispatch line in
// [lowerRoot]: that function recognises a selector, an aggregation and a
// range-vector call, and a binary expression is none of those, so
// `latency_exp_hist * 2` previously descended through lowerBinary →
// lowerVectorSelector and was rejected before any histogram-aware code
// saw it.

// expHistogramScalarBinop recognises `<exp-hist shape> (*|/) <scalar
// literal>` or its commutative `<scalar> * <exp-hist shape>` sibling,
// and returns the histogram-side sub-expression, the chplan operator,
// and the scalar as a chplan literal.
//
// DIV is not commutative — `scalar / <exp-hist shape>` is not this
// shape's mirror (reference's own switch keys off which OPERAND carries
// the histogram, and a histogram can only be the numerator here) — so
// only the `<exp-hist shape> / <scalar>` order is recognised for it.
func expHistogramScalarBinop(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (histSide parser.Expr, op chplan.BinaryOp, scale chplan.Expr, ok bool) {
	b, isBin := unwrapBinaryExpr(expr)
	if !isBin || (b.Op != parser.MUL && b.Op != parser.DIV) {
		return nil, "", nil, false
	}
	chOp, err := promBinaryOp(b.Op)
	if err != nil {
		return nil, "", nil, false
	}
	if b.Op == parser.MUL {
		if lv, isScalar := tryScalarLiteral(b.LHS); isScalar && isExpHistogramValuedShape(b.RHS, s, ctx) {
			return b.RHS, chOp, &chplan.LitFloat{V: lv}, true
		}
	}
	if rv, isScalar := tryScalarLiteral(b.RHS); isScalar && isExpHistogramValuedShape(b.LHS, s, ctx) {
		return b.LHS, chOp, &chplan.LitFloat{V: rv}, true
	}
	return nil, "", nil, false
}

// expHistogramDroppingScalarBinop recognises the scalar/histogram operand
// pairs for which reference Prometheus emits an incompatible-types info
// annotation and drops the histogram sample. The scalar may sit on either
// side; division is included only when the scalar is on the left because
// histogram/scalar division is the supported scaling shape above.
func expHistogramDroppingScalarBinop(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (histSide parser.Expr, ok bool) {
	b, isBin := unwrapBinaryExpr(expr)
	if !isBin {
		return nil, false
	}
	if _, isScalar := tryScalarLiteral(b.LHS); isScalar &&
		isExpHistogramValuedShape(b.RHS, s, ctx) && expHistogramScalarOpDropsSample(b.Op, false) {
		return b.RHS, true
	}
	if _, isScalar := tryScalarLiteral(b.RHS); isScalar &&
		isExpHistogramValuedShape(b.LHS, s, ctx) && expHistogramScalarOpDropsSample(b.Op, true) {
		return b.LHS, true
	}
	return nil, false
}

func expHistogramScalarOpDropsSample(op parser.ItemType, histogramOnLeft bool) bool {
	switch op {
	case parser.ADD, parser.SUB, parser.POW, parser.MOD,
		parser.EQLC, parser.NEQ, parser.GTR, parser.LSS, parser.GTE, parser.LTE,
		parser.ATAN2:
		return true
	case parser.DIV, parser.TRIM_UPPER, parser.TRIM_LOWER:
		// A histogram divides or trims only as the left operand.
		return !histogramOnLeft
	default:
		return false
	}
}

// unwrapBinaryExpr peels the transparent ParenExpr / StepInvariantExpr
// wrappers the parser can put between the root and a binary expression —
// `(latency_exp_hist * 2)` — and reports the BinaryExpr underneath.
// Mirrors [unwrapVectorSelector] / [unwrapAggregateExpr], which do the
// same for a selector / an aggregation.
func unwrapBinaryExpr(e parser.Expr) (*parser.BinaryExpr, bool) {
	for {
		switch v := e.(type) {
		case *parser.BinaryExpr:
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

// isExpHistogramValuedShape reports whether expr is one of the three shapes
// that answer histogram-valued: a bare exp-histogram selector,
// sum()/avg() over one, or a supported histogram-valued range function over
// one.
//
// The leading [expHistogramLoweringAvailable] check is a COST gate, not a
// correctness one: every arm below either recurses on a strict
// sub-expression or calls a leaf recognizer that applies the same rule
// itself, so this function already answered false for every input whenever
// the rule says no. Removing the check changes no answer — it fails no
// test — it only changes how much work reaching that answer costs, because
// without it the predicate walks the AST and the walk branches once per arm
// per binary node.
//
// Two independent measurements on a depth-4 binary tree put the gate
// between 65x and 170x cheaper than the walk (98ns vs 16.8us on one host,
// 197ns vs ~13us on another). Absolute figures are host-dependent and the
// ratio grows with expression depth; what matters is the order of
// magnitude, and that this walk is what every deployment WITHOUT an
// exp-histogram table, and every metadata full-range lowering, would
// otherwise pay on each recognition.
func isExpHistogramValuedShape(expr parser.Expr, s schema.Metrics, ctx lowerCtx) bool {
	if !expHistogramLoweringAvailable(s, ctx) {
		return false
	}
	if call, ok := labelCallOverExpHistogram(expr, s, ctx); ok {
		return isExpHistogramValuedShape(call.Args[0], s, ctx)
	}
	// info() / sort_by_label() / sort_by_label_desc() over an already
	// histogram-valued base (cerberus issue #2618) — see
	// histogram_native_value_producing_call.go's own doc.
	if _, ok := histogramValuedProducerCall(expr, s, ctx); ok {
		return true
	}
	// `-<exp-hist shape>` / `+<exp-hist shape>` (cerberus issue #2583) —
	// see histogram_native_unary.go.
	if _, _, ok := unaryOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	if _, ok := bareExpHistogramSelector(expr, s, ctx); ok {
		return true
	}
	if _, _, ok := sumOrAvgOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	if _, ok := rangeFnOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	// sum_over_time / avg_over_time and last_over_time / first_over_time
	// over a bare exp-histogram selector (cerberus issue #2619) — the same
	// two producers just added to [lowerExpHistogramValuedShape]'s own
	// chain. Missing here left `count(avg_over_time(m_exp_hist[5m]))` and
	// `count(last_over_time(m_exp_hist[5m]))` unrecognised by
	// [countOrGroupOverExpHistogramValue] even after the producer itself
	// composed under `sum()`/`avg()`.
	if _, ok := overTimeOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	if _, _, _, ok := lastFirstOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	if _, ok := rangeFnOverExpHistogramSubquery(expr, s, ctx); ok {
		return true
	}
	// last_over_time / first_over_time over a subquery whose inner
	// resolves histogram-native (cerberus issue #2569) — see
	// [selectFnHistogramPreservingSubquery]'s own doc for why only these
	// two of [selectFnOverExpHistogramSubquery]'s eight names belong in
	// this predicate.
	if _, ok := selectFnHistogramPreservingSubquery(expr, s, ctx); ok {
		return true
	}
	if agg, ok := mergeableExpHistogramAggregate(expr); ok {
		return isExpHistogramValuedShape(agg.Expr, s, ctx)
	}
	// `limitk(K, <exp-hist shape>)` / `limit_ratio(R, <exp-hist shape>)`
	// (cerberus issue #2575) — limitk/limit_ratio, unlike topk/bottomk,
	// PRESERVE a histogram-valued operand ([lowerLimitKInput], cerberus
	// issue #2518), so a further wrapper around either needs to see that
	// here too. [limitKOrRatioOverExpHistogram] (lower.go) already checks
	// the operand recursively, so no further recursion is needed.
	if _, ok := limitKOrRatioOverExpHistogram(expr, s, ctx); ok {
		return true
	}
	// `<exp-hist shape> (*|/) <float-VECTOR shape>` — the vector-scaling
	// sibling of the compile-time-literal case just below (cerberus issue
	// #2540), answered by [expHistogramFloatVectorScalingBinop]
	// (histogram_native_float_vector_scaling_binop.go, cerberus issues
	// #2339/#2342/#2537). Its result is a *chplan.HistogramProjection
	// rooted in a *chplan.HistogramFloatVectorJoin — exactly as
	// histogram-valued as the literal-scalar case below — so an
	// aggregation wrapping it must see it here too, or every aggregation
	// recognizer that gates on this predicate falls through to the
	// generic lowering and hits [expHistogramSelectorRouting]'s catch-all
	// rejection on the bare histogram operand underneath. Checked BEFORE
	// the literal-scalar block below: that block's own `return scalar`
	// hard-returns false the instant its LHS is histogram-valued,
	// regardless of what the RHS is, which would shadow this shape (a
	// non-literal, non-scalar RHS) before it is ever reached.
	if _, _, _, _, ok := expHistogramFloatVectorScalingBinop(expr, s, ctx); ok {
		return true
	}
	// `<exp-hist shape> (</|>/) <float>` — the trim operators keep the
	// histogram (histogram_native_trim.go). Checked before the
	// literal-scalar block below for the same shadowing reason as the
	// vector-scaling case above.
	if _, _, _, ok := expHistogramTrimBinop(expr, s, ctx); ok {
		return true
	}
	if b, ok := unwrapBinaryExpr(expr); ok {
		if b.Op == parser.MUL {
			if _, scalar := tryScalarLiteral(b.LHS); scalar && isExpHistogramValuedShape(b.RHS, s, ctx) {
				return true
			}
		}
		if (b.Op == parser.MUL || b.Op == parser.DIV) && isExpHistogramValuedShape(b.LHS, s, ctx) {
			_, scalar := tryScalarLiteral(b.RHS)
			return scalar
		}
	}
	// `<exp-hist shape> (+|-) <exp-hist shape>` with default matching
	// (cerberus issue #2263) — see histogram_native_binop.go. Gated on
	// default matching so this predicate only reports true for a shape
	// [lowerExpHistogramHistogramBinop] actually lowers successfully;
	// on()/ignoring()/group_left()/group_right() stay unrecognised here
	// and fall through to that lowering's own explicit rejection.
	if _, _, _, vm, ok := expHistogramHistogramBinop(expr, s, ctx); ok && isDefaultMatching(vm) {
		return true
	}
	// `<exp-hist shape> (and|or|unless) <exp-hist shape>` (cerberus issue
	// #2324) — see histogram_native_set_op.go. Unlike the +/- merge
	// above, on()/ignoring() need no default-matching gate here: a set
	// op's match key is built from Attributes/Timestamp alone, never
	// Value, so the join/union machinery is unaffected by which matching
	// mode is in play.
	if _, ok := expHistogramSetOp(expr, s, ctx); ok {
		return true
	}
	// `<exp-hist shape> (and|unless) <any vector>` forwards the
	// histogram-valued LHS (cerberus issues #2571 and #4800) — see
	// [expHistogramForwardingSetOp].
	if _, ok := expHistogramForwardingSetOp(expr, s, ctx); ok {
		return true
	}
	return false
}

// lowerExpHistogramScalarBinop lowers the shape either scalar-binop
// recognizer accepted. It defers entirely to the histogram side's own
// shipped lowering — unmodified, so a query without the scalar wrapper
// still lowers byte-for-byte the same way. A non-nil dropped, the binary
// expression histSide is an operand of, selects reference's keep=false
// incompatible-types result ([droppedHistogramBinop]); otherwise the
// capping histogram-shaped node is rewritten to scale it.
//
// The histogram side is asserted by validated schema kind
// ([chplan.Schema.SampleKind] == [chplan.SampleKindHistogram]), not by literal Go
// type: [isExpHistogramValuedShape] — the very predicate
// [expHistogramScalarBinop] / [expHistogramDroppingScalarBinop] gate on to
// decide the histogram side is even eligible — reports true for a
// `and`/`or`/`unless` set-op result too (cerberus issue #2324), which
// [lowerExpHistogramValuedShape] lowers to a *chplan.VectorSetOp, not a
// *chplan.HistogramProjection. A strict `node.(*chplan.HistogramProjection)`
// type assertion here rejected that shape with an "internal invariant
// violated" error despite the recognizer having just accepted it as
// histogram-valued (cerberus issue #2557) — the recognizer and this
// lowering disagreeing about which shapes are admissible is exactly what
// this package's doc comment on [lowerExpHistogramValuedShape] says
// pairing them is supposed to prevent. [scaleHistogramProjection] below
// already reads its input by column NAME through a Project (see that
// function's own doc for why it is typed `chplan.Node`, not
// `*chplan.HistogramProjection`), and a histogram-shaped *chplan.VectorSetOp
// publishes those same fixed Histogram*Column aliases
// ([chplan.VectorSetOp.Histogram]'s doc), so accepting any
// histogram-shaped node here — mirroring
// [lowerExpHistogramSetOpOperand]'s identical widening in
// histogram_native_set_op.go — is correct, not merely permissive.
func lowerExpHistogramScalarBinop(histSide parser.Expr, op chplan.BinaryOp, scale chplan.Expr, s schema.Metrics, ctx lowerCtx, dropped *parser.BinaryExpr) (chplan.Node, error) {
	node, matched, err := lowerExpHistogramValuedShape(histSide, s, ctx)
	if !matched {
		return nil, fmt.Errorf("promql: internal invariant violated: exp-histogram scalar-binop matched no known histogram-valued shape for %v", histSide)
	}
	if err != nil {
		return nil, err
	}
	if kind := node.RowType().SampleKind(); kind != chplan.SampleKindHistogram {
		return nil, fmt.Errorf(
			"promql: internal invariant violated: exp-histogram scalar-binop operand lowering published %s sample kind (%T), want histogram",
			kind, node,
		)
	}
	if dropped != nil {
		lhs, rhs := node, chplan.Node(nil)
		if dropped.RHS == histSide {
			lhs, rhs = nil, node
		}
		return droppedHistogramBinop(ctx, dropped, lhs, rhs, node, s)
	}
	return scaleHistogramProjection(node, op, scale, s), nil
}

// scaleHistogramProjection wraps hp in a Project that scales it by
// `scale` under `op` — the same five-field split
// [expHistogramAvgScaleProjections] applies for avg()'s "divide by the
// group's member count", generalised to an arbitrary scalar expression
// and operator (cerberus issue #2087).
//
// hp is typed as a plain chplan.Node (not *chplan.HistogramProjection)
// so [scaleHistogramFloatVectorProjections] (histogram_native_float_
// vector_scaling_binop.go, cerberus issue #2339) can feed it a
// *chplan.HistogramFloatVectorJoin instead: that node's own SELECT
// publishes the identical column shape a *chplan.HistogramProjection
// does (MetricName/Attributes/TimeUnix + the nine fixed
// Histogram*Column fields — see that node's doc) plus one extra Value
// column carrying a PER-ROW scale factor, so the same Project-based
// fold below applies unchanged whether `scale` is a compile-time
// LitFloat or a ColumnRef reading that per-row Value.
func scaleHistogramProjection(hp chplan.Node, op chplan.BinaryOp, scale chplan.Expr, s schema.Metrics) *chplan.HistogramProjection {
	histSchema := histogramProjectionSchema(s)
	passthroughCols := []string{
		s.AttributesColumn,
		s.TimestampColumn,
		histSchema.ScaleColumn,
		histSchema.ZeroThresholdColumn,
		histSchema.PositiveOffsetColumn,
		histSchema.NegativeOffsetColumn,
	}

	// The count-bearing scalars and the two signed bucket ladders are named
	// here rather than inline in their loops so the capacity hint below counts
	// them instead of restating their sizes as literals — a hint that says a
	// different number than the loops append is a hint nobody can read the
	// arithmetic back out of.
	scalarCols := []string{histSchema.CountColumn, histSchema.SumColumn, histSchema.ZeroCountColumn}
	ladderCols := []string{histSchema.PositiveBucketCountsColumn, histSchema.NegativeBucketCountsColumn}

	projs := make([]chplan.Projection, 0, len(passthroughCols)+len(scalarCols)+len(ladderCols))
	for _, col := range passthroughCols {
		projs = append(projs, chplan.Projection{Expr: &chplan.ColumnRef{Name: col}, Alias: col})
	}
	for _, col := range scalarCols {
		projs = append(projs, chplan.Projection{
			Expr:  scaleHistogramScalarExpr(op, &chplan.ColumnRef{Name: col}, scale),
			Alias: col,
		})
	}
	for _, col := range ladderCols {
		projs = append(projs, chplan.Projection{
			Expr:  scaleHistogramLadderExpr(op, &chplan.ColumnRef{Name: col}, scale),
			Alias: col,
		})
	}

	return nativeHistogramProjection(
		&chplan.Project{Roles: metricRoles(s), Input: hp, Projections: projs},
		&chplan.LitString{V: ""},
		&chplan.ColumnRef{Name: s.TimestampColumn},
		histSchema,
	)
}

// scaleHistogramScalarExpr renders `e OP scale` for one scalar
// count-bearing field (Count, Sum, ZeroCount).
func scaleHistogramScalarExpr(op chplan.BinaryOp, e, scale chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: op, Left: e, Right: scale}
}

// scaleHistogramLadderExpr renders an element-wise `arrayMap(b -> b OP
// scale, e)` for one signed bucket ladder — reference's `for i := range
// h.PositiveBuckets { h.PositiveBuckets[i] OP= scalar }`, expressed as a
// single array expression rather than a per-element loop.
func scaleHistogramLadderExpr(op chplan.BinaryOp, e, scale chplan.Expr) chplan.Expr {
	const paramBucket = "b"
	return &chplan.FuncCall{
		Fn: chplan.FnArrayMap,
		Args: []chplan.Expr{
			&chplan.Lambda{
				Params: []string{paramBucket},
				// BareIdent, not ColumnRef: a lambda parameter is bound by
				// the lambda, not read off a row — every other
				// exp-histogram bucket expression in this package spells
				// it that way (see expHistogramBucketRowContribExpr).
				Body: scaleHistogramScalarExpr(op, &chplan.BareIdent{Name: paramBucket}, scale),
			},
			e,
		},
	}
}
