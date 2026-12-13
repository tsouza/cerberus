package promql

import (
	"time"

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
// pair — so each dropped pairing is a condition of the query's annotation
// statement ([Annotations.Statement]): a sample of the vector operand
// against a scalar one, a pair of samples the operator's matching pairs at
// one instant for two vectors. The trim's condition plans evaluate each
// operand once for all its pairings, telling the pairings apart by each
// row's sample kind.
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

// trimPairing is a pairing of the sample kind of a trim's left operand
// with that of its right one.
type trimPairing struct{ left, right chplan.SampleKind }

// trimConditionEpoch is the timestamp a condition row carries: the row
// stands for a condition, not a sample, so its instant means nothing.
var trimConditionEpoch = time.Unix(0, 0).UTC()

// recordTrimInfos records, for the trim b whose operands lowered to lhs
// and rhs — nil for a scalar operand — the reference's info for each
// pairing of their sample kinds the trim drops, under a condition the
// plans [trimConditionPlans] builds answer.
func recordTrimInfos(ctx lowerCtx, b *parser.BinaryExpr, lhs, rhs chplan.Node, s schema.Metrics) {
	if ctx.annotations == nil {
		return
	}
	conditions := map[trimPairing]string{}
	for _, lk := range trimSampleKinds(lhs) {
		for _, rk := range trimSampleKinds(rhs) {
			if lk == chplan.SampleKindHistogram && rk == chplan.SampleKindFloat {
				// The trim itself: the histogram is kept, trimmed.
				continue
			}
			conditions[trimPairing{lk, rk}] = ctx.recordConditionalAnnotation(
				annotations.NewIncompatibleTypesInBinOpInfo(sampleKindNames[lk], b.Op.String(), sampleKindNames[rk], b.PositionRange()),
			)
		}
	}
	if len(conditions) == 0 {
		return
	}
	for _, plan := range trimConditionPlans(b, lhs, rhs, conditions, s, ctx) {
		ctx.recordCondition(plan)
	}
}

// trimConditionPlans returns the plans reading a row named conditions[p]
// for each pairing p the trim b meets, its operands lowered to lhs and
// rhs (nil for a scalar). The rows are those of the vector operand
// against a scalar one, and otherwise the rows of one operand that b's
// matching pairs with a row of the other at the same instant — an `and`
// over the two. The operand whose rows name the pairing is the one whose
// kind varies: one plan evaluates each operand once. Only two live mixed
// operands need a plan per kind of the right one, reading each operand
// once per plan.
func trimConditionPlans(b *parser.BinaryExpr, lhs, rhs chplan.Node, conditions map[trimPairing]string, s schema.Metrics, ctx lowerCtx) []chplan.Node {
	byLeft := func(rk chplan.SampleKind) map[chplan.SampleKind]string {
		names := map[chplan.SampleKind]string{}
		for p, name := range conditions {
			if p.right == rk {
				names[p.left] = name
			}
		}
		return names
	}
	byRight := func(lk chplan.SampleKind) map[chplan.SampleKind]string {
		names := map[chplan.SampleKind]string{}
		for p, name := range conditions {
			if p.left == lk {
				names[p.right] = name
			}
		}
		return names
	}
	lks, rks := trimSampleKinds(lhs), trimSampleKinds(rhs)
	switch {
	case lhs == nil:
		return []chplan.Node{namedTrimRows(rhs, byRight(chplan.SampleKindFloat), nil, b, s, ctx)}
	case rhs == nil:
		return []chplan.Node{namedTrimRows(lhs, byLeft(chplan.SampleKindFloat), nil, b, s, ctx)}
	case len(rks) == 1:
		return []chplan.Node{namedTrimRows(lhs, byLeft(rks[0]), trimKindRows(rhs, rks, s), b, s, ctx)}
	case len(lks) == 1:
		return []chplan.Node{namedTrimRows(rhs, byRight(lks[0]), trimKindRows(lhs, lks, s), b, s, ctx)}
	}
	var plans []chplan.Node
	for _, rk := range rks {
		if names := byLeft(rk); len(names) > 0 {
			plans = append(plans, namedTrimRows(lhs, names, trimKindRows(rhs, []chplan.SampleKind{rk}, s), b, s, ctx))
		}
	}
	return plans
}

// namedTrimRows reads the rows of node whose sample kind names holds —
// those of them b's matching pairs with a row of other at the same
// instant when other is set — each as a row whose metric name is the name
// its kind has in names and whose value is its kind's [trimKindTag].
func namedTrimRows(node chplan.Node, names map[chplan.SampleKind]string, other chplan.Node, b *parser.BinaryExpr, s schema.Metrics, ctx lowerCtx) chplan.Node {
	var kinds []chplan.SampleKind
	for _, kind := range trimSampleKinds(node) {
		if _, ok := names[kind]; ok {
			kinds = append(kinds, kind)
		}
	}
	rows := trimKindRows(node, kinds, s)
	if other != nil {
		match := chplan.VectorMatch{}
		if b.VectorMatching != nil {
			match.Labels = append([]string(nil), b.VectorMatching.MatchingLabels...)
			match.On = b.VectorMatching.On
		}
		rows = &chplan.VectorSetOp{
			Left:             rows,
			Right:            other,
			Op:               chplan.VectorSetAnd,
			Match:            match,
			StepAligned:      ctx.step > 0,
			MetricNameColumn: s.MetricNameColumn,
			AttributesColumn: s.AttributesColumn,
			TimestampColumn:  s.TimestampColumn,
			ValueColumn:      s.ValueColumn,
		}
	}
	var name chplan.Expr = &chplan.LitString{V: names[kinds[0]]}
	if len(kinds) > 1 {
		name = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{
				Op:    chplan.OpEq,
				Left:  &chplan.ColumnRef{Name: s.ValueColumn},
				Right: &chplan.LitFloat{V: trimKindTag(chplan.SampleKindHistogram)},
			},
			&chplan.LitString{V: names[chplan.SampleKindHistogram]},
			&chplan.LitString{V: names[chplan.SampleKindFloat]},
		}}
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: rows,
		Projections: []chplan.Projection{
			{Expr: name, Alias: s.MetricNameColumn},
			{Expr: emptyAttrsMap(), Alias: s.AttributesColumn},
			{Expr: chplan.TimeLiteral(trimConditionEpoch), Alias: s.TimestampColumn},
			// The kind tag passes through unchanged: a new expression
			// aliased to the value column would shadow the column the
			// name reads in ClickHouse's alias resolution.
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// trimKindTag is the value a row of kind kind carries out of
// [trimKindRows]: its mixed-relation discriminator.
func trimKindTag(kind chplan.SampleKind) float64 {
	if kind == chplan.SampleKindHistogram {
		return mixedDiscriminatorHistogram
	}
	return mixedDiscriminatorFloat
}

// trimKindRows returns node's samples of the kinds kinds, a subset of
// [trimSampleKinds] of node, as canonical float Samples carrying each
// sample's metric name, labels and instant, and its kind's
// [trimKindTag] as value. It reads a copy of node, so the plan shares no
// node with the plan the query runs.
func trimKindRows(node chplan.Node, kinds []chplan.SampleKind, s schema.Metrics) chplan.Node {
	node = chplan.CloneNode(node)
	row := node.RowType()
	column := func(role chplan.ColumnRole, canonical string) chplan.Expr {
		if ref, ok, err := resolveOptionalSampleRole(row, role); err == nil && ok {
			return ref
		}
		return &chplan.ColumnRef{Name: canonical}
	}
	input := node
	var tag chplan.Expr = &chplan.LitFloat{V: trimKindTag(kinds[0])}
	if mixedRowsNeedPreparation(node) {
		discriminator := requireSampleRole(row, chplan.RoleDiscriminator)
		if len(kinds) == 1 {
			input = &chplan.Filter{
				Input: node,
				Predicate: &chplan.Binary{
					Op:    chplan.OpEq,
					Left:  discriminator,
					Right: &chplan.LitInt{V: int64(trimKindTag(kinds[0]))},
				},
			}
		} else {
			tag = &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{discriminator}}
		}
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: column(chplan.RoleMetricName, s.MetricNameColumn), Alias: s.MetricNameColumn},
			{Expr: column(chplan.RoleAttributes, s.AttributesColumn), Alias: s.AttributesColumn},
			{Expr: column(chplan.RoleTimestamp, s.TimestampColumn), Alias: s.TimestampColumn},
			{Expr: tag, Alias: s.ValueColumn},
		},
	}
}
