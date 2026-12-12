package promql

import (
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// histogram_native_trim_info.go records the incompatible-sample-types info
// reference Prometheus attaches to a trim operator's dropped samples
// (vectorElemBinop): every pairing of sample kinds but a histogram trimmed
// by a float drops the pair and raises
// `incompatible sample types encountered for binary operator "</":
// float </ float`, its kinds and operator spelled in the text. The info
// depends on the data — it is raised only when the evaluation meets such a
// pair — so each pairing rides beside the plan with a probe ClickHouse
// answers: a sample of the vector operand against a scalar one, a pair of
// samples the operator's matching pairs at one instant for two vectors.
//
// The reference keeps one info per evaluation step, the one of the last
// dropped pair it iterated, so a step meeting two pairings of different
// kinds reports only one of them, in an order its storage decides; here
// each pairing met at some step reports its own.

// trimSampleKinds returns the sample kinds node's rows can hold, read the
// way [lowerTrimBinary] reads its operands: a live mixed relation holds
// both kinds, a histogram plan histograms, and every other plan, and a
// scalar operand (nil), floats.
func trimSampleKinds(node chplan.Node) []chplan.SampleKind {
	switch {
	case node == nil:
		return []chplan.SampleKind{chplan.SampleKindFloat}
	case mixedRowsNeedPreparation(node):
		return []chplan.SampleKind{chplan.SampleKindFloat, chplan.SampleKindHistogram}
	case liveSampleKind(node) == chplan.SampleKindHistogram:
		return []chplan.SampleKind{chplan.SampleKindHistogram}
	}
	return []chplan.SampleKind{chplan.SampleKindFloat}
}

// sampleKindNames are the reference's names for the sample kinds in an
// incompatible-sample-types info.
var sampleKindNames = map[chplan.SampleKind]string{
	chplan.SampleKindFloat:     "float",
	chplan.SampleKindHistogram: "histogram",
}

// recordTrimInfos records, for the trim b whose operands lowered to lhs
// and rhs — nil for a scalar operand — the reference's info for each
// pairing of their sample kinds the trim drops, with a probe reading the
// pairs of that pairing ([trimPairProbe]).
func recordTrimInfos(ctx lowerCtx, b *parser.BinaryExpr, lhs, rhs chplan.Node, s schema.Metrics) {
	if ctx.annotations == nil {
		return
	}
	for _, lk := range trimSampleKinds(lhs) {
		for _, rk := range trimSampleKinds(rhs) {
			if lk == chplan.SampleKindHistogram && rk == chplan.SampleKindFloat {
				// The trim itself: the histogram is kept, trimmed.
				continue
			}
			ctx.recordAnnotation(Annotation{
				Err:   annotations.NewIncompatibleTypesInBinOpInfo(sampleKindNames[lk], b.Op.String(), sampleKindNames[rk], b.PositionRange()),
				Probe: trimPairProbe(b, lhs, lk, rhs, rk, s, ctx),
			})
		}
	}
}

// trimPairProbe reads at most one pair of samples, a lk sample of lhs
// against a rk sample of rhs, that the trim b meets: a sample of the
// vector operand when the other is a scalar (nil), and otherwise a sample
// of lhs that b's matching pairs with one of rhs at the same instant —
// an `and` over the two kinds' rows on b's matching labels.
func trimPairProbe(b *parser.BinaryExpr, lhs chplan.Node, lk chplan.SampleKind, rhs chplan.Node, rk chplan.SampleKind, s schema.Metrics, ctx lowerCtx) chplan.Node {
	var pairs chplan.Node
	switch {
	case lhs == nil:
		pairs = trimKindRows(rhs, rk, s)
	case rhs == nil:
		pairs = trimKindRows(lhs, lk, s)
	default:
		match := chplan.VectorMatch{}
		if b.VectorMatching != nil {
			match.Labels = append([]string(nil), b.VectorMatching.MatchingLabels...)
			match.On = b.VectorMatching.On
		}
		pairs = &chplan.VectorSetOp{
			Left:             trimKindRows(lhs, lk, s),
			Right:            trimKindRows(rhs, rk, s),
			Op:               chplan.VectorSetAnd,
			Match:            match,
			StepAligned:      ctx.step > 0,
			MetricNameColumn: s.MetricNameColumn,
			AttributesColumn: s.AttributesColumn,
			TimestampColumn:  s.TimestampColumn,
			ValueColumn:      s.ValueColumn,
		}
	}
	return &chplan.Limit{Count: 1, Input: pairs}
}

// trimKindRows returns node's samples of kind kind as canonical float
// Samples carrying each sample's metric name, labels and instant and a
// placeholder value: a live mixed relation's rows of that kind, and every
// row of a node of one kind. It reads a copy of node, so the probe shares
// no node with the plan the query runs.
func trimKindRows(node chplan.Node, kind chplan.SampleKind, s schema.Metrics) chplan.Node {
	node = chplan.CloneNode(node)
	row := node.RowType()
	column := func(role chplan.ColumnRole, canonical string) chplan.Expr {
		if ref, ok, err := resolveOptionalSampleRole(row, role); err == nil && ok {
			return ref
		}
		return &chplan.ColumnRef{Name: canonical}
	}
	input := node
	if mixedRowsNeedPreparation(node) {
		discriminator := int64(mixedDiscriminatorFloat)
		if kind == chplan.SampleKindHistogram {
			discriminator = mixedDiscriminatorHistogram
		}
		input = &chplan.Filter{
			Input: node,
			Predicate: &chplan.Binary{
				Op:    chplan.OpEq,
				Left:  requireSampleRole(row, chplan.RoleDiscriminator),
				Right: &chplan.LitInt{V: discriminator},
			},
		}
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: column(chplan.RoleMetricName, s.MetricNameColumn), Alias: s.MetricNameColumn},
			{Expr: column(chplan.RoleAttributes, s.AttributesColumn), Alias: s.AttributesColumn},
			{Expr: column(chplan.RoleTimestamp, s.TimestampColumn), Alias: s.TimestampColumn},
			{Expr: &chplan.LitFloat{V: histogramSampleValuePlaceholder}, Alias: s.ValueColumn},
		},
	}
}
