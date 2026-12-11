package promql

import (
	"fmt"
	"math"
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
//     info annotation;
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

// exponentialBucketRadix is the radix of the standard exponential bucket
// boundaries: at scale n every boundary is 2^(k·2^-n).
const exponentialBucketRadix = 2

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
	matching, ok := histFloatVectorJoinMatching(b.VectorMatching, true)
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
// drops its samples, so the answer is the vector operand(s), lowered so
// their own errors surface, with every row filtered out. Reference also
// attaches an incompatible-types info annotation to a dropped sample,
// which cerberus has no wire channel for.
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
	if lhs == nil {
		return &chplan.Filter{Input: rhs, Predicate: &chplan.LitBool{V: false}}, nil
	}
	if !mixedRowsNeedPreparation(lhs) && liveSampleKind(lhs) != chplan.SampleKindHistogram {
		return &chplan.Filter{Input: lhs, Predicate: &chplan.LitBool{V: false}}, nil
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
	histograms, err := trimSampleRows(lhs, mixedDiscriminatorHistogram, append(trimForwarded(s.MetricNameColumn, s.AttributesColumn, s.TimestampColumn), trimForwarded(trimHistogramColumns(histogramProjectionSchema(s))...)...), s)
	if err != nil {
		return nil, err
	}
	if liveSampleKind(rhs) == chplan.SampleKindHistogram {
		return &chplan.Filter{Input: histograms, Predicate: &chplan.LitBool{V: false}}, nil
	}
	floats, err := trimSampleRows(rhs, mixedDiscriminatorFloat, trimForwarded(s.MetricNameColumn, s.AttributesColumn, s.TimestampColumn, s.ValueColumn), s)
	if err != nil {
		return nil, err
	}
	matching, ok := histFloatVectorJoinMatching(b.VectorMatching, true)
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
// float/histogram `or` and whose right operand is a scalar.
func trimOverMixedExpHistogramSetOp(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (setOp *parser.BinaryExpr, upper bool, point parser.Expr, ok bool) {
	b, isBin := unwrapBinaryExpr(expr)
	if !isBin || !isTrimOp(b.Op) || !isScalarTypedOperand(b.RHS) || isScalarTypedOperand(b.LHS) {
		return nil, false, nil, false
	}
	inner, matched := mixedExpHistogramSetOp(b.LHS, s, ctx)
	if !matched {
		return nil, false, nil, false
	}
	return inner, b.Op == parser.TRIM_UPPER, b.RHS, true
}

// lowerTrimOverMixedExpHistogramSetOp lowers the shape
// [trimOverMixedExpHistogramSetOp] recognised.
func lowerTrimOverMixedExpHistogramSetOp(setOp *parser.BinaryExpr, upper bool, pointExpr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	inner, err := lowerMixedExpHistogramSetOp(setOp, s, ctx)
	if err != nil {
		return nil, err
	}
	point, err := lowerScalarArg(pointExpr, s, ctx)
	if err != nil {
		return nil, err
	}
	return trimMixedPlan(inner, upper, point, s)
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
	carried = append(carried, trimForwarded(trimHistogramColumns(histogramProjectionSchema(s))...)...)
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
	carried := trimForwarded(append(cols, trimHistogramColumns(histSchema)...)...)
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

// trimPointLog2 returns the log2 of a literal trim point's absolute value,
// folded at lowering time with Go's math.Log2 — the function reference
// itself calls. ClickHouse's log2 can land one ULP away from it, and an
// interpolated bucket count carries that ULP onto the wire, where
// reference prints every bucket count in full. A point that varies by row
// (a computed scalar or a float vector) returns nil and is left to
// ClickHouse's log2 (#4804).
func trimPointLog2(point chplan.Expr) chplan.Expr {
	lit, ok := point.(*chplan.LitFloat)
	if !ok {
		return nil
	}
	return hvLit(math.Log2(math.Abs(lit.V)))
}

// trimStages builds the trim fold over input in three projections: the
// carried columns published under their canonical names together with
// the trim point, the trimmed fields computed under their own aliases
// next to the untouched carried columns, and the trimmed fields renamed
// onto the histogram column names ([trimHistogramFields] explains the
// split). carried must publish every histogram column the fold reads.
func trimStages(input chplan.Node, carried []chplan.Projection, upper bool, point chplan.Expr, s schema.Metrics) chplan.Node {
	h := histogramProjectionSchema(s)
	base := &chplan.Project{
		Roles:       metricRoles(s),
		Input:       input,
		Projections: append(slices.Clone(carried), chplan.Projection{Expr: point, Alias: trimPointAlias}),
	}
	computed, renamed := trimHistogramFields(upper, trimPoint{value: &chplan.ColumnRef{Name: trimPointAlias}, log2: trimPointLog2(point)}, h)
	trimmed := map[string]bool{}
	for _, r := range renamed {
		trimmed[r.Alias] = true
	}
	var untouched []chplan.Projection
	for _, c := range carried {
		if !trimmed[c.Alias] {
			untouched = append(untouched, trimForwarded(c.Alias)...)
		}
	}
	computedRow := &chplan.Project{Roles: metricRoles(s), Input: base, Projections: append(slices.Clone(untouched), computed...)}
	return &chplan.Project{Roles: metricRoles(s), Input: computedRow, Projections: append(untouched, renamed...)}
}

// trimHistogramColumns lists the nine histogram columns of h.
func trimHistogramColumns(h schema.Metrics) []string {
	return []string{
		h.CountColumn, h.SumColumn, h.ScaleColumn, h.ZeroThresholdColumn, h.ZeroCountColumn,
		h.PositiveOffsetColumn, h.PositiveBucketCountsColumn, h.NegativeOffsetColumn, h.NegativeBucketCountsColumn,
	}
}

// trimForwarded projects each named column under its own name.
func trimForwarded(cols ...string) []chplan.Projection {
	projs := make([]chplan.Projection, 0, len(cols))
	for _, col := range cols {
		projs = append(projs, chplan.Projection{Expr: &chplan.ColumnRef{Name: col}, Alias: col})
	}
	return projs
}

// trimHistogramFields renders the five count-bearing fields of a trimmed
// histogram — Count, Sum, ZeroCount and both bucket ladders — over a row
// publishing h's histogram columns. The surviving bucket counts are
// Float64: a bucket containing the trim point keeps a fraction of its
// count.
//
// The fields come back in two stages: computed, aliased apart from every
// input column, and renamed, which publishes them under the histogram
// column names. Every computed field reads several input columns, and
// ClickHouse resolves a name in a SELECT list to that list's own alias
// before the input column, so computing them under their final names in
// one SELECT would let one field read another's trimmed value.
func trimHistogramFields(upper bool, tp trimPoint, h schema.Metrics) (computed, renamed []chplan.Projection) {
	point := tp.value
	pos := trimLadder(h.PositiveBucketCountsColumn, h.PositiveOffsetColumn, true, upper, tp, h)
	neg := trimLadder(h.NegativeBucketCountsColumn, h.NegativeOffsetColumn, false, upper, tp, h)
	zeroKeep, zeroTerm := trimZeroBucket(upper, point, h)

	trimmed := hvOr(
		hvOr(trimLadderChanged(h.PositiveBucketCountsColumn, pos.keep), trimLadderChanged(h.NegativeBucketCountsColumn, neg.keep)),
		hvBin(chplan.OpNe, zeroKeep, hvFloat(hvCol(h.ZeroCountColumn))),
	)
	// Reference accumulates the surviving count and sum bucket by bucket —
	// positive ladder, negative ladder, then the zero bucket — so the
	// totals sum one concatenated array in that order.
	total := func(pos, neg, zero chplan.Expr) chplan.Expr {
		return hvCall(chplan.FnArraySum, hvCall(chplan.FnArrayConcat, pos, neg, hvCall(chplan.FnArray, zero)))
	}
	ifTrimmed := func(recomputed chplan.Expr, col string) chplan.Expr {
		return hvCall(chplan.FnIf, trimmed, recomputed, hvFloat(hvCol(col)))
	}
	fields := []struct {
		expr chplan.Expr
		col  string
	}{
		{ifTrimmed(total(pos.keep, neg.keep, zeroKeep), h.CountColumn), h.CountColumn},
		{ifTrimmed(total(pos.term, neg.term, zeroTerm), h.SumColumn), h.SumColumn},
		{zeroKeep, h.ZeroCountColumn},
		{pos.keep, h.PositiveBucketCountsColumn},
		{neg.keep, h.NegativeBucketCountsColumn},
	}
	for _, f := range fields {
		alias := trimmedFieldAliasPrefix + f.col
		computed = append(computed, chplan.Projection{Expr: f.expr, Alias: alias})
		renamed = append(renamed, chplan.Projection{Expr: &chplan.ColumnRef{Name: alias}, Alias: f.col})
	}
	return computed, renamed
}

// trimmedFieldAliasPrefix prefixes the alias a trimmed field is computed
// under before [trimHistogramFields] renames it.
const trimmedFieldAliasPrefix = "_trim_"

// trimmedLadder is one bucket ladder after the trim: keep holds each
// bucket's surviving count, term each bucket's contribution to the
// recomputed Sum.
type trimmedLadder struct {
	keep, term chplan.Expr
}

// Lambda parameter names of the per-bucket trim fold.
const (
	trimParamCount = "c"
	trimParamIndex = "i"
	trimParamKeep  = "k"
)

// trimLadder renders reference's trimBucket over every bucket of one
// ladder. OTel bucket i (1-based) of a ladder at offset o covers absolute
// values (2^((o+i-1)·w), 2^((o+i)·w)] with w = 2^-Scale — the bounds
// getBound reports for the same bucket — mirrored onto the negative axis
// for the negative ladder. A bucket with no observations contributes
// nothing, as reference skips it.
func trimLadder(countsCol, offsetCol string, positive, upper bool, tp trimPoint, h schema.Metrics) trimmedLadder {
	point := tp.value
	width := hvPow(hvLit(exponentialBucketRadix), hvSub(hvLit(0), hvFloat(hvCol(h.ScaleColumn))))
	index := hvAdd(hvFloat(hvCol(offsetCol)), hvSub(hvFloat(hvBare(trimParamIndex)), hvLit(1)))
	absLower := hvPow(hvLit(exponentialBucketRadix), hvMul(index, width))
	absUpper := hvPow(hvLit(exponentialBucketRadix), hvMul(hvAdd(index, hvLit(1)), width))
	lower, upperBound := absLower, absUpper
	if !positive {
		lower, upperBound = hvSub(hvLit(0), absUpper), hvSub(hvLit(0), absLower)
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
	below := hvMul(count, trimFractionBelow(tp, lower, upperBound))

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
	term := hvCall(chplan.FnIf, empty, hvLit(0), hvMul(mid, keep))
	perBucket := func(body chplan.Expr) chplan.Expr {
		return hvCall(chplan.FnArrayMap,
			&chplan.Lambda{Params: []string{trimParamCount, trimParamIndex}, Body: body},
			hvCol(countsCol), hvCall(chplan.FnArrayEnumerate, hvCol(countsCol)))
	}
	return trimmedLadder{keep: perBucket(keep), term: perBucket(term)}
}

// trimFractionBelow is reference's Bucket.FractionBelow with exponential
// interpolation: the share of the bucket [lower, upper] at or below the
// point, computed linearly over log2 of the absolute bounds, mirrored for
// a negative bucket. tp.log2, when set, stands in for log2(|point|).
func trimFractionBelow(tp trimPoint, lower, upper chplan.Expr) chplan.Expr {
	log2Abs := func(e chplan.Expr) chplan.Expr { return hvCall(chplan.FnLog2, hvCall(chplan.FnAbs, e)) }
	logLower, logUpper, logV := log2Abs(lower), log2Abs(upper), tp.log2
	if logV == nil {
		logV = log2Abs(tp.value)
	}
	positive := hvDiv(hvSub(logV, logLower), hvSub(logUpper, logLower))
	negative := hvSub(hvLit(1), hvDiv(hvSub(logV, logUpper), hvSub(logLower, logUpper)))
	return hvCall(chplan.FnIf, hvBin(chplan.OpGt, tp.value, hvLit(0)), positive, negative)
}

// trimLadderChanged reports whether the trim changed any bucket of a
// ladder: reference recomputes Count and Sum only then.
func trimLadderChanged(countsCol string, keep chplan.Expr) chplan.Expr {
	return hvCall(chplan.FnArrayExists,
		&chplan.Lambda{
			Params: []string{trimParamCount, trimParamKeep},
			Body:   hvBin(chplan.OpNe, hvFloat(hvBare(trimParamCount)), hvBare(trimParamKeep)),
		},
		hvCol(countsCol), keep)
}

// trimZeroBucket renders reference's computeZeroBucketTrim: the zero
// bucket spans [-ZeroThreshold, ZeroThreshold], narrowed to the
// non-negative half when only positive buckets hold observations and to
// the non-positive half when only negative ones do, and is trimmed with
// linear interpolation. It returns the surviving zero count and its
// contribution to the recomputed Sum.
func trimZeroBucket(upper bool, point chplan.Expr, h schema.Metrics) (keep, term chplan.Expr) {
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

	var mid chplan.Expr
	if upper {
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), atOrBelowLower, hvLit(0), atOrAboveUpper, count,
			hvMul(count, hvDiv(hvSub(point, lower), width)))
		mid = hvCall(chplan.FnMultiIf, atOrBelowLower, hvLit(0), atOrAboveUpper, whole, hvDiv(hvAdd(lower, point), hvLit(pairMeanDivisor)))
	} else {
		keep = hvCall(chplan.FnMultiIf, empty, hvLit(0), atOrBelowLower, count, atOrAboveUpper, hvLit(0),
			hvMul(count, hvDiv(hvSub(upperBound, point), width)))
		mid = hvCall(chplan.FnMultiIf, atOrBelowLower, whole, atOrAboveUpper, hvLit(0), hvDiv(hvAdd(point, upperBound), hvLit(pairMeanDivisor)))
	}
	return keep, hvCall(chplan.FnIf, empty, hvLit(0), hvMul(mid, keep))
}
