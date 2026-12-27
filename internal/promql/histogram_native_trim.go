package promql

import (
	"fmt"
	"slices"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// histogram_native_trim.go answers the native-histogram trim operators
// `</` (TRIM_UPPER) and `>/` (TRIM_LOWER), following reference
// Prometheus's vectorElemBinop (promql/engine.go):
//
//   - histogram `</` float trims the observations above the float,
//     histogram `>/` float the observations below it
//     (`hlhs.Copy().TrimBuckets(rhs, isUpperTrim)`), keeping the sample
//     and its metric name — the trim operators do not change the metric
//     schema;
//   - every other operand pairing (float/float, float/histogram,
//     histogram/histogram) drops the sample with an incompatible-types
//     info annotation, which ClickHouse finds pairs for
//     ([recordTrimInfos]);
//   - two scalar operands fail the query with `operator "</" not allowed
//     for Scalar operations` (scalarBinop's panic, recovered by the
//     engine as an execution error).
//
// [trimHistogramProjection] is FloatHistogram.TrimBuckets for standard
// exponential buckets, computed by ClickHouse over the published
// histogram row: each bucket either survives whole, loses everything, or
// — when it contains the trim point — keeps the share of its count on
// the kept side of the point, interpolated on the logarithmic scale
// (Bucket.FractionBelow). When any bucket changed, Count and Sum are
// recomputed from the surviving buckets, each contributing its count
// times the geometric midpoint of its surviving interval; otherwise both
// are left as they were.

// pairMeanDivisor divides the sum of two bounds into their arithmetic
// mean, the midpoint reference gives a linearly interpolated interval.
const pairMeanDivisor = 2

// isTrimOp reports whether op is one of the two native-histogram trim
// operators.
func isTrimOp(op parser.ItemType) bool {
	return op == parser.TRIM_UPPER || op == parser.TRIM_LOWER
}

// trimScalarOperandsError is reference Prometheus's evaluation error for a
// trim operator between two scalars.
func trimScalarOperandsError(op parser.ItemType) error {
	return &EvaluationError{err: fmt.Errorf("operator %q not allowed for Scalar operations", op.String())}
}

// expHistogramTrimBinop recognises `<exp-hist shape> (</|>/) <float>`,
// where the float operand is a scalar or a float vector, and returns the
// histogram side and the float side.
func expHistogramTrimBinop(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (histSide, floatSide parser.Expr, b *parser.BinaryExpr, ok bool) {
	b, isBin := unwrapBinaryExpr(expr)
	if !isBin || !isTrimOp(b.Op) {
		return nil, nil, nil, false
	}
	if !isExpHistogramValuedShape(b.LHS, s, ctx) || isExpHistogramValuedShape(b.RHS, s, ctx) {
		return nil, nil, nil, false
	}
	// A mixed float/histogram relation on the right is not a float
	// operand — see [expHistogramDroppingVectorBinop]'s identical decline.
	if isMixedRelationShape(b.RHS, s, ctx) {
		return nil, nil, nil, false
	}
	return b.LHS, b.RHS, b, true
}

// lowerExpHistogramTrimBinop lowers the shape [expHistogramTrimBinop]
// recognised. A scalar float side trims every histogram row by the same
// point; a float vector side joins the histogram against it through
// [chplan.HistogramFloatVectorJoin], the join histogram scaling by a float
// vector uses, and trims each matched row by its partner's value.
func lowerExpHistogramTrimBinop(histSide, floatSide parser.Expr, b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	hp, err := lowerExpHistogramValuedOperand(histSide, s, ctx)
	if err != nil {
		return nil, err
	}
	upper := b.Op == parser.TRIM_UPPER
	if isScalarTypedOperand(floatSide) {
		point, err := lowerScalarArg(floatSide, s, ctx)
		if err != nil {
			return nil, err
		}
		return trimHistogramProjection(hp, upper, point, &chplan.ColumnRef{Name: s.MetricNameColumn}, s), nil
	}
	matching, ok := histFloatVectorJoinMatching(b, true, false, s)
	if !ok {
		return nil, fmt.Errorf("promql: unsupported vector-matching cardinality for %s", b.Op.String())
	}
	floatNode, err := lower(floatSide, s, ctx)
	if err != nil {
		return nil, err
	}
	if err := requireFloatVectorBinopOperand(floatNode); err != nil {
		return nil, err
	}
	return trimJoined(hp, floatNode, upper, matching, s, ctx), nil
}

// trimJoined trims each histogram row of hist by the value of its matched
// float sample in floats.
func trimJoined(hist, floats chplan.Node, upper bool, matching histFloatJoinMatching, s schema.Metrics, ctx lowerCtx) chplan.Node {
	join := matching.join(hist, floats, s, ctx)
	name := chplan.Expr(&chplan.ColumnRef{Name: s.MetricNameColumn})
	if !trimJoinKeepsName(matching.match, matching.card) {
		name = &chplan.LitString{V: ""}
	}
	return trimHistogramProjection(join, upper, &chplan.ColumnRef{Name: s.ValueColumn}, name, s)
}

// trimJoinKeepsName reports whether a histogram-vs-float-vector trim keeps
// the histogram operand's metric name, per reference's resultMetric: the
// operator itself never drops it, and one-to-one matching then keeps only
// the on() labels or drops the ignoring() ones, `__name__` included.
func trimJoinKeepsName(match chplan.VectorMatch, card chplan.VectorCard) bool {
	if card != chplan.CardOneToOne {
		return true
	}
	named := slices.Contains(match.Labels, model.MetricNameLabel)
	if match.On {
		return named
	}
	return !named
}

// lowerTrimBinary answers a trim operator [lowerBinary] reached: no
// histogram-valued recognizer claimed the expression. Two scalars fail
// the query the way reference does. A left operand whose lowered plan
// still carries histogram rows — a live mixed relation, or a histogram
// plan no recognizer named — has those rows trimmed by the right operand
// ([trimHistogramRows]) and its float rows dropped. Every other pairing
// drops its samples, so the answer is the empty vector: the operands are
// lowered so their own errors surface, and the plan reads none of them
// ([emptyVectorFold]). The incompatible-sample-types infos reference
// attaches to the dropped pairs are conditions of the query's annotation
// statement ([recordTrimInfos]), which reads the operands instead.
func lowerTrimBinary(b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	lhsScalar, rhsScalar := isScalarTypedOperand(b.LHS), isScalarTypedOperand(b.RHS)
	if lhsScalar && rhsScalar {
		return nil, trimScalarOperandsError(b.Op)
	}
	lowerOperand := func(operand parser.Expr, scalar bool) (chplan.Node, chplan.Expr, error) {
		if scalar {
			point, err := lowerScalarArg(operand, s, ctx)
			return nil, point, err
		}
		node, err := lowerVectorVectorOperand(operand, s, ctx)
		return node, nil, err
	}
	lhs, _, err := lowerOperand(b.LHS, lhsScalar)
	if err != nil {
		return nil, err
	}
	rhs, point, err := lowerOperand(b.RHS, rhsScalar)
	if err != nil {
		return nil, err
	}
	recordTrimInfos(ctx, b, lhs, rhs, s)
	if lhs == nil || (!mixedRowsNeedPreparation(lhs) && liveSampleKind(lhs) != chplan.SampleKindHistogram) {
		return emptyVectorFold(s, ctx)
	}
	return trimHistogramRows(lhs, rhs, point, b, s, ctx)
}

// trimHistogramRows trims the histogram rows of lhs, a live mixed
// relation or a histogram plan, by the right operand of b: point when it
// is a scalar, rhs when it is a vector. A vector right operand pairs each
// histogram row with its matched float sample through
// [chplan.HistogramFloatVectorJoin]; its histogram rows trim nothing, as
// reference drops a histogram/histogram pair.
func trimHistogramRows(lhs, rhs chplan.Node, point chplan.Expr, b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	upper := b.Op == parser.TRIM_UPPER
	if rhs == nil {
		if mixedRowsNeedPreparation(lhs) {
			return trimMixedPlanUnderPolicy(lhs, upper, point, s)
		}
		return trimHistogramProjection(lhs, upper, point, &chplan.ColumnRef{Name: s.MetricNameColumn}, s), nil
	}
	histograms, err := trimSampleRows(lhs, mixedDiscriminatorHistogram, append(forwardedColumns(s.MetricNameColumn, s.AttributesColumn, s.TimestampColumn), forwardedColumns(trimHistogramColumns(histogramProjectionSchema(s))...)...), s)
	if err != nil {
		return nil, err
	}
	if liveSampleKind(rhs) == chplan.SampleKindHistogram {
		return emptyVectorFold(s, ctx)
	}
	floats, err := trimSampleRows(rhs, mixedDiscriminatorFloat, forwardedColumns(s.MetricNameColumn, s.AttributesColumn, s.TimestampColumn, s.ValueColumn), s)
	if err != nil {
		return nil, err
	}
	matching, ok := histFloatVectorJoinMatching(b, true, false, s)
	if !ok {
		return nil, fmt.Errorf("promql: unsupported vector-matching cardinality for %s", b.Op.String())
	}
	return trimJoined(histograms, floats, upper, matching, s, ctx), nil
}

// trimSampleRows narrows node to the rows of one sample kind when it is a
// live mixed relation — keeping the rows whose discriminator is kind and
// publishing cols under their canonical names — and returns any other
// node unchanged.
func trimSampleRows(node chplan.Node, kind int64, cols []chplan.Projection, s schema.Metrics) (chplan.Node, error) {
	if !mixedRowsNeedPreparation(node) {
		return node, nil
	}
	if err := requireMixedPlanPolicy(node, mixedTrimFamily, mixedBespoke); err != nil {
		return nil, err
	}
	row := node.RowType()
	roles := map[string]chplan.ColumnRole{
		s.MetricNameColumn: chplan.RoleMetricName,
		s.AttributesColumn: chplan.RoleAttributes,
		s.TimestampColumn:  chplan.RoleTimestamp,
		s.ValueColumn:      chplan.RoleValue,
	}
	projs := make([]chplan.Projection, len(cols))
	for i, c := range cols {
		projs[i] = c
		if role, ok := roles[c.Alias]; ok {
			projs[i].Expr = requireSampleRole(row, role)
		}
	}
	filtered := &chplan.Filter{
		Input: node,
		Predicate: &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  requireSampleRole(row, chplan.RoleDiscriminator),
			Right: &chplan.LitInt{V: kind},
		},
	}
	return &chplan.Project{Roles: metricRoles(s), Input: filtered, Projections: projs}, nil
}

// trimOverMixedExpHistogramSetOp recognises `(<h> or <f>) (</|>/)
// <scalar>`: a trim operator whose left operand is a mixed
// float/histogram `or` and whose right operand is a scalar. It returns the
// `or` and the trim.
func trimOverMixedExpHistogramSetOp(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (setOp, trim *parser.BinaryExpr, ok bool) {
	b, isBin := unwrapBinaryExpr(expr)
	if !isBin || !isTrimOp(b.Op) || !isScalarTypedOperand(b.RHS) || isScalarTypedOperand(b.LHS) {
		return nil, nil, false
	}
	inner, matched := mixedExpHistogramSetOp(b.LHS, s, ctx)
	if !matched {
		return nil, nil, false
	}
	return inner, b, true
}

// lowerTrimOverMixedExpHistogramSetOp lowers the shape
// [trimOverMixedExpHistogramSetOp] recognised.
func lowerTrimOverMixedExpHistogramSetOp(setOp, trim *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	inner, err := lowerMixedExpHistogramSetOp(setOp, s, ctx)
	if err != nil {
		return nil, err
	}
	point, err := lowerScalarArg(trim.RHS, s, ctx)
	if err != nil {
		return nil, err
	}
	recordTrimInfos(ctx, trim, inner, nil, s)
	return trimMixedPlan(inner, trim.Op == parser.TRIM_UPPER, point, s)
}

// trimMixedPlanUnderPolicy authorizes the scalar-trim family's
// existing-plan rule and trims the live mixed relation inner.
func trimMixedPlanUnderPolicy(inner chplan.Node, upper bool, point chplan.Expr, s schema.Metrics) (chplan.Node, error) {
	if err := requireMixedPlanPolicy(inner, mixedTrimFamily, mixedBespoke); err != nil {
		return nil, err
	}
	return trimMixedPlan(inner, upper, point, s)
}

// trimMixedPlan keeps the histogram rows of the mixed relation inner,
// trimmed by point, and drops its float rows: reference trims a
// histogram sample and drops a float one. The result keeps the mixed
// fourteen-column contract, so every consumer of a mixed relation reads
// it unchanged.
func trimMixedPlan(inner chplan.Node, upper bool, point chplan.Expr, s schema.Metrics) (chplan.Node, error) {
	if kind := liveSampleKind(inner); kind != chplan.SampleKindMixed {
		return nil, fmt.Errorf("promql: mixed trim operand has %s sample schema", kind)
	}
	row := inner.RowType()
	discriminator := requireSampleRole(row, chplan.RoleDiscriminator)
	histograms := &chplan.Filter{
		Input: inner,
		Predicate: &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  discriminator,
			Right: &chplan.LitInt{V: mixedDiscriminatorHistogram},
		},
	}
	carried := []chplan.Projection{
		{Expr: requireSampleRole(row, chplan.RoleMetricName), Alias: s.MetricNameColumn},
		{Expr: requireSampleRole(row, chplan.RoleAttributes), Alias: s.AttributesColumn},
		{Expr: requireSampleRole(row, chplan.RoleTimestamp), Alias: s.TimestampColumn},
		{Expr: requireSampleRole(row, chplan.RoleValue), Alias: s.ValueColumn},
	}
	carried = append(carried, forwardedColumns(trimHistogramColumns(histogramProjectionSchema(s))...)...)
	carried = append(carried, chplan.Projection{Expr: discriminator, Alias: mixedDiscriminatorColumn})
	return trimStages(histograms, carried, upper, point, s), nil
}

// trimHistogramProjection wraps hp, a histogram-shaped node, in the
// TrimBuckets fold by point: every row keeps its labels, its metric name
// as nameExpr reads it, and its bucket layout, with the count-bearing
// fields trimmed.
func trimHistogramProjection(hp chplan.Node, upper bool, point, nameExpr chplan.Expr, s schema.Metrics) *chplan.HistogramProjection {
	histSchema := histogramProjectionSchema(s)
	cols := []string{s.AttributesColumn, s.TimestampColumn}
	if _, ok := nameExpr.(*chplan.ColumnRef); ok {
		cols = append(cols, s.MetricNameColumn)
		nameExpr = &chplan.ColumnRef{Name: s.MetricNameColumn}
	}
	carried := forwardedColumns(append(cols, trimHistogramColumns(histSchema)...)...)
	return nativeHistogramProjection(
		trimStages(hp, carried, upper, point, s),
		nameExpr,
		&chplan.ColumnRef{Name: s.TimestampColumn},
		histSchema,
	)
}

// trimPointAlias names the column the trim point is evaluated into once
// per row, so the fold, which reads it many times, does not repeat a
// point expression that may carry a whole scalar subquery.
const trimPointAlias = "_trim_point"

// trimPoint is the trim point the fold reads: its value, and the log2 of
// its absolute value the exponential interpolation compares against.
type trimPoint struct {
	value, log2 chplan.Expr
}

// Columns the trim fold computes ahead of the bucket ladders, read back by
// name: the reference's bound fractions, each ladder's bounds and their
// log2, and the log2 of the trim point.
const (
	trimBoundsTableAlias = "_trim_bound_fractions"
	trimPosBoundsAlias   = "_trim_pos_bounds"
	trimNegBoundsAlias   = "_trim_neg_bounds"
	trimPosLog2Alias     = "_trim_pos_log2"
	trimNegLog2Alias     = "_trim_neg_log2"
	trimPointLog2Alias   = "_trim_point_log2"
)

// Lambda parameter names of the bound and log2 arrays.
const (
	trimParamBoundIndex = "j"
	trimParamBound      = "b"
)

// trimLadderBoundsExpr is the n+1 absolute bounds of a ladder of n buckets
// at offset offsetCol: position j (1-based) holds the reference's bound of
// index offset+j-1 ([ExponentialBucketBound]), the lower bound of OTel
// bucket j and the upper bound of bucket j-1, read from the fraction table
// column table.
func trimLadderBoundsExpr(countsCol, offsetCol string, h schema.Metrics) chplan.Expr {
	idx := func() chplan.Expr {
		return hvAdd(hvCall(chplan.FnToInt64, hvCol(offsetCol)), hvCall(chplan.FnToInt64, hvBare(trimParamBoundIndex)))
	}
	scale := func() chplan.Expr { return hvCol(h.ScaleColumn) }
	return hvCall(chplan.FnArrayMap,
		&chplan.Lambda{Params: []string{trimParamBoundIndex}, Body: chplan.ExponentialBoundExpr(idx, scale, hvCol(trimBoundsTableAlias))},
		hvCall(chplan.FnRange, hvAdd(hvCall(chplan.FnLength, hvCol(countsCol)), hvInt(1))))
}

// trimLog2sExpr is chplan.GoLog2Expr of every bound of the bounds column col.
func trimLog2sExpr(col string) chplan.Expr {
	return hvCall(chplan.FnArrayMap,
		&chplan.Lambda{Params: []string{trimParamBound}, Body: chplan.GoLog2Expr(hvBare(trimParamBound))},
		hvCol(col))
}

// trimStages builds the trim fold over input in six projections: the
// carried columns published under their canonical names together with the
// trim point and the reference's bound fractions; each ladder's bounds; the
// log2 of those bounds and of the point, computed as Go's math.Log2 does
// ([chplan.GoLog2Expr]), so the interpolation reads the reference's own inputs
// (#4804); the surviving zero count and bucket ladders, which the recomputed
// Count and Sum read several times each; Count and Sum, every trimmed field
// under its own alias next to the untouched carried columns; and the trimmed fields renamed onto the
// histogram column names ([trimHistogramFields] explains the split).
// carried must publish every histogram column the fold reads.
func trimStages(input chplan.Node, carried []chplan.Projection, upper bool, point chplan.Expr, s schema.Metrics) chplan.Node {
	h := histogramProjectionSchema(s)
	forward := func(extra ...string) []chplan.Projection {
		// The capacity is a hint on a slice only appended to and read, so
		// no capacity make accepts changes the plan
		// (histogram_native_trim_mutation_test.go).
		names := make([]string, 0, len(carried)+len(extra))
		for _, c := range carried {
			names = append(names, c.Alias)
		}
		return forwardedColumns(append(names, extra...)...)
	}
	base := &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: append(slices.Clone(carried),
			chplan.Projection{Expr: point, Alias: trimPointAlias},
			chplan.Projection{Expr: chplan.ExponentialBoundsTableExpr(), Alias: trimBoundsTableAlias}),
	}
	bounds := &chplan.Project{
		Roles: metricRoles(s),
		Input: base,
		Projections: append(forward(trimPointAlias),
			chplan.Projection{Expr: trimLadderBoundsExpr(h.PositiveBucketCountsColumn, h.PositiveOffsetColumn, h), Alias: trimPosBoundsAlias},
			chplan.Projection{Expr: trimLadderBoundsExpr(h.NegativeBucketCountsColumn, h.NegativeOffsetColumn, h), Alias: trimNegBoundsAlias}),
	}
	logs := &chplan.Project{
		Roles: metricRoles(s),
		Input: bounds,
		Projections: append(forward(trimPointAlias, trimPosBoundsAlias, trimNegBoundsAlias),
			chplan.Projection{Expr: trimLog2sExpr(trimPosBoundsAlias), Alias: trimPosLog2Alias},
			chplan.Projection{Expr: trimLog2sExpr(trimNegBoundsAlias), Alias: trimNegLog2Alias},
			chplan.Projection{Expr: chplan.GoLog2Expr(hvCall(chplan.FnAbs, hvCol(trimPointAlias))), Alias: trimPointLog2Alias}),
	}
	kept, computed, renamed := trimHistogramFields(upper, trimPoint{value: hvCol(trimPointAlias), log2: hvCol(trimPointLog2Alias)}, h)
	keptRow := &chplan.Project{
		Roles:       metricRoles(s),
		Input:       logs,
		Projections: append(forward(trimPointAlias, trimPosBoundsAlias, trimNegBoundsAlias), kept...),
	}
	trimmed := map[string]bool{}
	for _, r := range renamed {
		trimmed[r.Alias] = true
	}
	var untouched []chplan.Projection
	for _, c := range carried {
		if !trimmed[c.Alias] {
			untouched = append(untouched, forwardedColumns(c.Alias)...)
		}
	}
	computedRow := &chplan.Project{Roles: metricRoles(s), Input: keptRow, Projections: append(slices.Clone(untouched), computed...)}
	return &chplan.Project{Roles: metricRoles(s), Input: computedRow, Projections: append(untouched, renamed...)}
}

// trimHistogramColumns lists the nine histogram columns of h.
func trimHistogramColumns(h schema.Metrics) []string {
	return []string{
		h.CountColumn, h.SumColumn, h.ScaleColumn, h.ZeroThresholdColumn, h.ZeroCountColumn,
		h.PositiveOffsetColumn, h.PositiveBucketCountsColumn, h.NegativeOffsetColumn, h.NegativeBucketCountsColumn,
	}
}

// trimHistogramFields renders the five count-bearing fields of a trimmed
// histogram — Count, Sum, ZeroCount and both bucket ladders — over a row
// publishing h's histogram columns. The surviving bucket counts are
// Float64: a bucket containing the trim point keeps a fraction of its
// count.
//
// The fields come back in three stages. kept holds the surviving zero count
// and bucket ladders, computed the recomputed Count and Sum, which read the
// kept columns, beside those columns forwarded; both alias their fields apart
// from every input column, and renamed publishes them under the histogram
// column names. Every computed field reads several input columns, and
// ClickHouse resolves a name in a SELECT list to that list's own alias
// before the input column, so computing them under their final names in
// one SELECT would let one field read another's trimmed value.
func trimHistogramFields(upper bool, tp trimPoint, h schema.Metrics) (kept, computed, renamed []chplan.Projection) {
	pos := trimLadder(h.PositiveBucketCountsColumn, trimPosBoundsAlias, trimPosLog2Alias, true, upper, tp)
	neg := trimLadder(h.NegativeBucketCountsColumn, trimNegBoundsAlias, trimNegLog2Alias, false, upper, tp)
	zero := trimZeroBucket(upper, tp.value, h)
	kept = []chplan.Projection{
		{Expr: zero.keep, Alias: trimmedFieldAlias(h.ZeroCountColumn)},
		{Expr: pos.keep, Alias: trimmedFieldAlias(h.PositiveBucketCountsColumn)},
		{Expr: neg.keep, Alias: trimmedFieldAlias(h.NegativeBucketCountsColumn)},
	}
	keptCol := func(col string) chplan.Expr { return hvCol(trimmedFieldAlias(col)) }

	trimmed := hvOr(
		hvOr(trimLadderChanged(h.PositiveBucketCountsColumn), trimLadderChanged(h.NegativeBucketCountsColumn)),
		hvBin(chplan.OpNe, keptCol(h.ZeroCountColumn), hvFloat(hvCol(h.ZeroCountColumn))),
	)
	// Reference accumulates the surviving count and sum bucket by bucket —
	// positive ladder, negative ladder, then the zero bucket — so the
	// totals sum one concatenated array in that order.
	total := func(pos, neg, zero chplan.Expr) chplan.Expr {
		return hvCall(chplan.FnArraySum, hvCall(chplan.FnArrayConcat, pos, neg, hvCall(chplan.FnArray, zero)))
	}
	ifTrimmed := func(recomputed chplan.Expr, col string) chplan.Projection {
		return chplan.Projection{
			Expr:  hvCall(chplan.FnIf, trimmed, recomputed, hvFloat(hvCol(col))),
			Alias: trimmedFieldAlias(col),
		}
	}
	computed = []chplan.Projection{
		ifTrimmed(total(
			keptCol(h.PositiveBucketCountsColumn), keptCol(h.NegativeBucketCountsColumn), keptCol(h.ZeroCountColumn),
		), h.CountColumn),
		ifTrimmed(total(pos.term, neg.term, zero.term), h.SumColumn),
	}
	for _, k := range kept {
		computed = append(computed, forwardedColumns(k.Alias)...)
	}
	for _, col := range []string{
		h.CountColumn, h.SumColumn, h.ZeroCountColumn, h.PositiveBucketCountsColumn, h.NegativeBucketCountsColumn,
	} {
		renamed = append(renamed, chplan.Projection{Expr: keptCol(col), Alias: col})
	}
	return kept, computed, renamed
}

// trimmedFieldAliasPrefix prefixes the alias a trimmed field is computed
// under before [trimHistogramFields] renames it.
const trimmedFieldAliasPrefix = "_trim_"

// trimmedFieldAlias is the alias col's trimmed value is computed under.
func trimmedFieldAlias(col string) string { return trimmedFieldAliasPrefix + col }

// trimmedCounts is a bucket ladder, or the zero bucket, after the trim: keep
// is its surviving count — per bucket for a ladder — and term its
// contribution to the recomputed Sum, which reads keep back from
// [trimmedFieldAlias].
type trimmedCounts struct {
	keep, term chplan.Expr
}

// Lambda parameter names of the per-bucket trim fold.
const (
	trimParamCount = "c"
	trimParamIndex = "i"
	trimParamKeep  = "k"
)

// trimLadder renders reference's trimBucket over every bucket of one
// ladder. OTel bucket i (1-based) covers the absolute values between
// positions i and i+1 of the ladder's bounds column boundsCol — the bounds
// getBound reports for the same bucket — mirrored onto the negative axis
// for the negative ladder, and log2Col holds the log2 of each bound. A
// bucket with no observations contributes nothing, as reference skips it.
func trimLadder(countsCol, boundsCol, log2Col string, positive, upper bool, tp trimPoint) trimmedCounts {
	point := tp.value
	at := func(col string, offset int64) chplan.Expr {
		return hvCall(chplan.FnArrayElement, hvCol(col), hvAdd(hvBare(trimParamIndex), hvInt(offset)))
	}
	absLower, absUpper := at(boundsCol, 0), at(boundsCol, 1)
	logAbsLower, logAbsUpper := at(log2Col, 0), at(log2Col, 1)
	lower, upperBound := absLower, absUpper
	logLower, logUpper := logAbsLower, logAbsUpper
	if !positive {
		lower, upperBound = hvSub(hvLit(0), at(boundsCol, 1)), hvSub(hvLit(0), at(boundsCol, 0))
		logLower, logUpper = logAbsUpper, logAbsLower
	}
	count := hvFloat(hvBare(trimParamCount))
	midpoint := func(lo, hi chplan.Expr) chplan.Expr {
		geoMean := hvCall(chplan.FnSqrt, hvCall(chplan.FnAbs, hvMul(lo, hi)))
		if positive {
			return geoMean
		}
		return hvSub(hvLit(0), geoMean)
	}
	empty := hvBin(chplan.OpEq, hvBare(trimParamCount), hvInt(0))
	below := hvMul(count, trimFractionBelow(tp, logLower, logUpper))

	var keep, mid chplan.Expr
	if upper {
		keepAll := hvBin(chplan.OpLe, upperBound, point)
		contains := hvBin(chplan.OpLt, lower, point)
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), keepAll, count, contains, below, hvLit(0))
		mid = hvCall(chplan.FnMultiIf, keepAll, midpoint(lower, upperBound), contains, midpoint(lower, point), hvLit(0))
	} else {
		keepAll := hvBin(chplan.OpGe, lower, point)
		contains := hvBin(chplan.OpGt, upperBound, point)
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), keepAll, count, contains, hvSub(count, below), hvLit(0))
		mid = hvCall(chplan.FnMultiIf, keepAll, midpoint(lower, upperBound), contains, midpoint(point, upperBound), hvLit(0))
	}
	term := hvCall(chplan.FnIf, empty, hvLit(0), hvMul(mid, hvBare(trimParamKeep)))
	perBucket := []string{trimParamCount, trimParamIndex}
	counts, indexes := hvCol(countsCol), hvCall(chplan.FnArrayEnumerate, hvCol(countsCol))
	return trimmedCounts{
		keep: hvCall(chplan.FnArrayMap, &chplan.Lambda{Params: perBucket, Body: keep}, counts, indexes),
		term: hvCall(chplan.FnArrayMap,
			&chplan.Lambda{Params: append(slices.Clone(perBucket), trimParamKeep), Body: term},
			counts, indexes, hvCol(trimmedFieldAlias(countsCol))),
	}
}

// trimFractionBelow is reference's Bucket.FractionBelow with exponential
// interpolation: the share of the bucket at or below the point, computed
// linearly over log2 of the absolute bounds — logLower and logUpper, the
// log2 of the bucket's lower and upper bound's absolute values — mirrored
// for a negative bucket.
func trimFractionBelow(tp trimPoint, logLower, logUpper chplan.Expr) chplan.Expr {
	logV := tp.log2
	positive := hvDiv(hvSub(logV, logLower), hvSub(logUpper, logLower))
	negative := hvSub(hvLit(1), hvDiv(hvSub(chplan.CloneExpr(logV), chplan.CloneExpr(logUpper)), hvSub(chplan.CloneExpr(logLower), chplan.CloneExpr(logUpper))))
	return hvCall(chplan.FnIf, hvBin(chplan.OpGt, tp.value, hvLit(0)), positive, negative)
}

// trimLadderChanged reports whether the trim changed any bucket of a
// ladder: reference recomputes Count and Sum only then.
func trimLadderChanged(countsCol string) chplan.Expr {
	return hvCall(chplan.FnArrayExists,
		&chplan.Lambda{
			Params: []string{trimParamCount, trimParamKeep},
			Body:   hvBin(chplan.OpNe, hvFloat(hvBare(trimParamCount)), hvBare(trimParamKeep)),
		},
		hvCol(countsCol), hvCol(trimmedFieldAlias(countsCol)))
}

// trimZeroBucket renders reference's computeZeroBucketTrim: the zero
// bucket spans [-ZeroThreshold, ZeroThreshold], narrowed to the
// non-negative half when only positive buckets hold observations and to
// the non-positive half when only negative ones do, and is trimmed with
// linear interpolation.
func trimZeroBucket(upper bool, point chplan.Expr, h schema.Metrics) trimmedCounts {
	hasObservations := func(col string) chplan.Expr {
		return hvCall(chplan.FnArrayExists,
			&chplan.Lambda{Params: []string{trimParamCount}, Body: hvBin(chplan.OpNe, hvBare(trimParamCount), hvInt(0))},
			hvCol(col))
	}
	hasPos, hasNeg := hasObservations(h.PositiveBucketCountsColumn), hasObservations(h.NegativeBucketCountsColumn)
	not := func(e chplan.Expr) chplan.Expr { return hvCall(chplan.FnNot, e) }
	and := func(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpAnd, l, r) }
	threshold := hvFloat(hvCol(h.ZeroThresholdColumn))
	lower := hvCall(chplan.FnIf, and(hasPos, not(hasNeg)), hvLit(0), hvSub(hvLit(0), threshold))
	upperBound := hvCall(chplan.FnIf, and(hasNeg, not(hasPos)), hvLit(0), threshold)

	count := hvFloat(hvCol(h.ZeroCountColumn))
	empty := hvBin(chplan.OpEq, hvCol(h.ZeroCountColumn), hvInt(0))
	atOrBelowLower := hvBin(chplan.OpLe, point, lower)
	atOrAboveUpper := hvBin(chplan.OpGe, point, upperBound)
	whole := hvDiv(hvAdd(lower, upperBound), hvLit(pairMeanDivisor))
	width := hvSub(upperBound, lower)

	var keep, mid chplan.Expr
	if upper {
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), atOrBelowLower, hvLit(0), atOrAboveUpper, count,
			hvMul(count, hvDiv(hvSub(point, lower), width)))
		mid = hvCall(chplan.FnMultiIf, atOrBelowLower, hvLit(0), atOrAboveUpper, whole, hvDiv(hvAdd(lower, point), hvLit(pairMeanDivisor)))
	} else {
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), atOrBelowLower, count, atOrAboveUpper, hvLit(0),
			hvMul(count, hvDiv(hvSub(upperBound, point), width)))
		mid = hvCall(chplan.FnMultiIf, atOrBelowLower, whole, atOrAboveUpper, hvLit(0), hvDiv(hvAdd(point, upperBound), hvLit(pairMeanDivisor)))
	}
	return trimmedCounts{
		keep: keep,
		term: hvCall(chplan.FnIf, empty, hvLit(0), hvMul(mid, hvCol(trimmedFieldAlias(h.ZeroCountColumn)))),
	}
}
