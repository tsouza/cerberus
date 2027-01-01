package promql

import (
	"slices"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// vector_match_names.go decides how a vector-vector binary operation reads
// its operands' metric names ([chplan.MatchNames]). Prometheus tells two
// series apart by every label, `__name__` included: two series that differ
// only in their name are two members of one match group (#4793), and
// `on(__name__)` matches on the name (#4803). The join reads a side's names
// only where they can matter, so a join of two operands that each read one
// metric keeps the label-only shape.

// nameState is how many metric names an expression's series can carry.
type nameState int

const (
	// namesNone: every series carries no metric name.
	namesNone nameState = iota
	// namesOne: every series carries the same Prometheus metric name.
	namesOne
	// namesVary: two series can differ in their metric name alone.
	namesVary
)

// vectorMatchNames returns the MatchNames of a join of lhs and rhs under
// vm: which sides' names vary, and the wire-name expression whenever a side
// varies or the match is on `__name__`.
func vectorMatchNames(lhs, rhs parser.Expr, vm *parser.VectorMatching, s schema.Metrics) chplan.MatchNames {
	names := chplan.MatchNames{
		LeftVaries:  exprNameState(lhs) == namesVary,
		RightVaries: exprNameState(rhs) == namesVary,
	}
	onName := vm != nil && vm.On && slices.Contains(vm.MatchingLabels, model.MetricNameLabel)
	if names.LeftVaries || names.RightVaries || onName {
		names.Wire = wireMetricNameExpr(&chplan.ColumnRef{Name: s.MetricNameColumn})
	}
	return names
}

// binaryMatchClause is b's on or ignoring clause, the default match on every
// label when b has none.
func binaryMatchClause(b *parser.BinaryExpr) chplan.VectorMatch {
	match := chplan.VectorMatch{}
	if b.VectorMatching != nil {
		match.Labels = append([]string(nil), b.VectorMatching.MatchingLabels...)
		match.On = b.VectorMatching.On
	}
	return match
}

// vectorSetOpMatch is b's on or ignoring clause as a set operator matches
// under it ([binaryMatchClause]). Only on(__name__) matches on the metric
// name, while the label map of a series whose name was written holds it
// ([rewriteLabels]), so any other match over such an operand leaves
// `__name__` out.
func vectorSetOpMatch(b *parser.BinaryExpr) chplan.VectorMatch {
	match := binaryMatchClause(b)
	if !match.On && (writesMetricName(b.LHS) || writesMetricName(b.RHS)) {
		match.Labels = append(match.Labels, model.MetricNameLabel)
	}
	return match
}

// wireMetricNameExpr is the SQL mirror of format.WireMetricName over the
// stored name name: its Prometheus-grammar spelling where the wire spells it
// so ([grammarWireSpelling]), the stored name otherwise. A name the wire
// spells in the grammar holds no character outside it but `.` and `/`
// separators, so writing those as `_` ([wireSeparatorPattern]) is its
// grammar spelling; the class matches no invalid UTF-8 byte, so the
// rewrite needs no invalid-UTF-8 guard.
func wireMetricNameExpr(name chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		grammarWireSpelling(name),
		&chplan.FuncCall{Fn: chplan.FnRegexReplaceAll, Args: []chplan.Expr{
			chplan.CloneExpr(name),
			&chplan.LitString{V: wireSeparatorPattern},
			&chplan.LitString{V: "_"},
		}},
		chplan.CloneExpr(name),
	}}
}

// wireSeparatorPattern matches the separators a metric name the wire
// spells in the Prometheus grammar holds outside the grammar.
const wireSeparatorPattern = "[./]"

// exprNameState returns how many metric names e's series can carry,
// following which operations keep `__name__` in the reference engine (with
// delayed name removal off, as the parity oracle runs it). An expression it
// does not recognise counts as namesVary: reading a name the series never
// differ in costs the join a guard, never an answer.
func exprNameState(e parser.Expr) nameState {
	switch v := e.(type) {
	case *parser.ParenExpr:
		return exprNameState(v.Expr)
	case *parser.StepInvariantExpr:
		return exprNameState(v.Expr)
	case *parser.NumberLiteral, *parser.StringLiteral:
		return namesNone
	case *parser.VectorSelector:
		// A `__name__` equality selects one wire name, every stored
		// spelling of it included.
		if metricNameFromMatchers(v.LabelMatchers) != "" {
			return namesOne
		}
		return namesVary
	case *parser.MatrixSelector:
		return exprNameState(v.VectorSelector)
	case *parser.SubqueryExpr:
		return exprNameState(v.Expr)
	case *parser.UnaryExpr:
		if v.Op == parser.SUB {
			return namesNone
		}
		return exprNameState(v.Expr)
	case *parser.AggregateExpr:
		return aggregateNameState(v)
	case *parser.Call:
		return callNameState(v)
	case *parser.BinaryExpr:
		return binaryNameState(v)
	}
	return namesVary
}

// aggregateNameState: topk, bottomk, limitk and limit_ratio keep their
// input series; count_values writes its value into the label it names,
// which can be `__name__`; every other aggregation drops the name unless it
// groups by it.
func aggregateNameState(a *parser.AggregateExpr) nameState {
	switch a.Op {
	case parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
		return exprNameState(a.Expr)
	case parser.COUNT_VALUES:
		if label, ok := a.Param.(*parser.StringLiteral); !ok || label.Val == model.MetricNameLabel {
			return namesVary
		}
	}
	if a.Without || !slices.Contains(a.Grouping, model.MetricNameLabel) {
		return namesNone
	}
	return exprNameState(a.Expr)
}

// nameDroppingFunctions are the instant-vector functions whose output
// series carry no metric name in the reference engine.
var nameDroppingFunctions = map[string]bool{
	"abs": true, "ceil": true, "floor": true, "round": true, "exp": true, "sqrt": true,
	"ln": true, "log2": true, "log10": true, "sgn": true, "clamp": true, "clamp_max": true,
	"clamp_min": true, "sin": true, "cos": true, "tan": true, "asin": true, "acos": true,
	"atan": true, "sinh": true, "cosh": true, "tanh": true, "asinh": true, "acosh": true,
	"atanh": true, "rad": true, "deg": true, "histogram_count": true, "histogram_sum": true,
	"histogram_avg": true, "histogram_stddev": true, "histogram_stdvar": true,
	"histogram_fraction": true, "histogram_quantile": true, "histogram_quantiles": true,
	"days_in_month": true, "day_of_month": true, "day_of_week": true, "day_of_year": true,
	"hour": true, "minute": true, "month": true, "year": true, "timestamp": true,
	"start_timestamp": true, "absent": true, "absent_over_time": true, "vector": true,
}

// nameKeepingRangeFunctions are the range-vector functions that keep their
// input series' names; every other one drops it.
var nameKeepingRangeFunctions = map[string]bool{"last_over_time": true, "first_over_time": true}

// callNameState: label_replace and label_join can write `__name__`; a
// name-dropping function, or a range function other than the two that keep
// the name, carries none; any other function keeps the names of the series
// its arguments carry.
func callNameState(c *parser.Call) nameState {
	name := c.Func.Name
	if callWritesMetricName(c) {
		return namesVary
	}
	if nameDroppingFunctions[name] {
		return namesNone
	}
	state := namesNone
	for i, arg := range c.Args {
		if i < len(c.Func.ArgTypes) && c.Func.ArgTypes[i] == parser.ValueTypeMatrix && !nameKeepingRangeFunctions[name] {
			continue
		}
		if t := arg.Type(); t != parser.ValueTypeVector && t != parser.ValueTypeMatrix {
			continue
		}
		state = combineNameStates(state, exprNameState(arg))
	}
	return state
}

// callWritesMetricName reports whether c is a label_replace or label_join
// whose destination label is `__name__`.
func callWritesMetricName(c *parser.Call) bool {
	if c.Func.Name != fnLabelReplace && c.Func.Name != fnLabelJoin {
		return false
	}
	dst, ok := tryStringLiteral(c.Args[labelFunctionDstArg])
	return ok && dst == model.MetricNameLabel
}

// writesMetricName reports whether e calls a label function that writes
// `__name__` anywhere.
func writesMetricName(e parser.Expr) bool {
	found := false
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		if c, ok := n.(*parser.Call); ok && callWritesMetricName(c) {
			found = true
		}
		return nil
	})
	return found
}

// labelFunctionDstArg is the position of label_replace's and label_join's
// destination label argument.
const labelFunctionDstArg = 1

// combineNameStates is the state of series drawn from two expressions: two
// expressions that each read one name may read different ones.
func combineNameStates(a, b nameState) nameState {
	switch {
	case a == namesNone:
		return b
	case b == namesNone:
		return a
	}
	return namesVary
}

// binaryNameState follows resultMetric: arithmetic and a `bool` comparison
// drop the name, a filtering comparison keeps the outer operand's, a set
// operator keeps its left operand's (`or` the names of both), a group_x
// include of `__name__` takes the "one" operand's, and one-to-one matching
// then keeps only the matching labels (`on`) or deletes them (`ignoring`).
func binaryNameState(b *parser.BinaryExpr) nameState {
	lt, rt := b.LHS.Type(), b.RHS.Type()
	if lt == parser.ValueTypeScalar && rt == parser.ValueTypeScalar {
		return namesNone
	}
	if lt == parser.ValueTypeScalar || rt == parser.ValueTypeScalar {
		vec := b.LHS
		if lt == parser.ValueTypeScalar {
			vec = b.RHS
		}
		if b.Op.IsComparisonOperator() && !b.ReturnBool {
			return exprNameState(vec)
		}
		return namesNone
	}
	vm := b.VectorMatching
	switch b.Op {
	case parser.LAND, parser.LUNLESS:
		return exprNameState(b.LHS)
	case parser.LOR:
		if exprNameState(b.LHS) == namesNone && exprNameState(b.RHS) == namesNone {
			return namesNone
		}
		return namesVary
	}
	outer, one := b.LHS, b.RHS
	if vm != nil && vm.Card == parser.CardOneToMany {
		outer, one = b.RHS, b.LHS
	}
	if vm != nil && slices.Contains(vm.Include, model.MetricNameLabel) {
		return exprNameState(one)
	}
	if !b.Op.IsComparisonOperator() || b.ReturnBool {
		return namesNone
	}
	if vm != nil && vm.Card == parser.CardOneToOne && vm.On != slices.Contains(vm.MatchingLabels, model.MetricNameLabel) {
		return namesNone
	}
	return exprNameState(outer)
}

// guardJoinOutputCollision aborts a vector join whose result can hold two
// samples with one label set at a step: Prometheus refuses such a result
// ("vector cannot contain metrics with the same labelset"). Matching
// `on(__name__)` keys each match group by the metric name, and an operation
// that then drops the name leaves two groups that differ only in it with
// one label set, which can only happen when the outer operand's names vary
// (#4803). Every other join is returned unchanged: its groups' result label
// sets differ in a matching label, or in the name the result keeps.
func guardJoinOutputCollision(j *chplan.VectorJoin, s schema.Metrics, ctx lowerCtx) chplan.Node {
	outerVaries := j.Match.Names.LeftVaries
	if j.Card == chplan.CardOneToMany {
		outerVaries = j.Match.Names.RightVaries
	}
	onName := j.Match.On && slices.Contains(j.Match.Labels, model.MetricNameLabel)
	dropsName := (!isComparison(j.Op) || j.ReturnBool) && !slices.Contains(j.Include, model.MetricNameLabel)
	if !onName || !dropsName || !outerVaries {
		return j
	}
	groupBy := []chplan.Expr{chplan.CanonicalAttributesExpr(&chplan.ColumnRef{Name: s.AttributesColumn})}
	aliases := []string{s.AttributesColumn}
	// `any` is exact, not a pick: the HAVING has already aborted every
	// group holding more than one joined row.
	aggs := []chplan.AggFunc{{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}}, Alias: s.ValueColumn}}
	if j.StepAligned {
		groupBy = append(groupBy, &chplan.ColumnRef{Name: s.TimestampColumn})
		aliases = append(aliases, s.TimestampColumn)
	} else {
		aggs = append(aggs, chplan.AggFunc{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}}, Alias: s.TimestampColumn})
	}
	guarded := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          j,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		AggFuncs:       aggs,
		Having: duplicateLabelsetAbortExpr(
			&chplan.Binary{Op: chplan.OpGt, Left: &chplan.FuncCall{Fn: chplan.FnCount}, Right: &chplan.LitInt{V: 1}},
			ctx, timeSeriesTagsToGroupExpr(s),
		),
	}
	return &chplan.Project{Roles: metricRoles(s), Input: guarded, Projections: []chplan.Projection{
		{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
		{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
	}}
}
