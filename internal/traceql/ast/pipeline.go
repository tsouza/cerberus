package ast

import "strings"

// RootExpr is the parsed query. A plain spanset query populates only
// Pipeline; a metrics query additionally populates MetricsPipeline (the
// first stage) and, optionally, MetricsSecondStage.
type RootExpr struct {
	Pipeline           Pipeline
	MetricsPipeline    FirstStageElement
	MetricsSecondStage SecondStageElement
	Hints              *Hints
}

// String renders the spanset pipeline and each metrics stage present,
// separated by ` | `, then the hints.
func (r RootExpr) String() string {
	stages := []string{r.Pipeline.String()}
	if r.MetricsPipeline != nil {
		stages = append(stages, r.MetricsPipeline.String())
	}
	if r.MetricsSecondStage != nil {
		stages = append(stages, r.MetricsSecondStage.String())
	}
	return strings.Join(stages, " | ") + r.Hints.String()
}

// Hints carries `with(...)` query hints. cerberus does not act on any hint
// during lowering yet; the field exists so the parser can attach them and
// round-trip the query string.
type Hints struct {
	Hints []*Hint
}

func (h *Hints) String() string {
	if h == nil || len(h.Hints) == 0 {
		return ""
	}
	parts := make([]string, len(h.Hints))
	for i, hint := range h.Hints {
		parts[i] = hint.Name + "=" + hint.Value.String()
	}
	return " with(" + strings.Join(parts, ", ") + ")"
}

// Hint is one `name=value` entry inside a `with(...)` clause.
type Hint struct {
	Name  string
	Value Static
}

// Pipeline is the ordered list of stages making up `{ ... } | a | b`.
type Pipeline struct {
	Elements []PipelineElement
}

func (Pipeline) isPipelineElement()   {}
func (Pipeline) isSpansetExpression() {}

func (p Pipeline) String() string {
	parts := make([]string, len(p.Elements))
	for i, e := range p.Elements {
		parts[i] = e.String()
	}
	return strings.Join(parts, " | ")
}

// SpansetFilter is a `{ <expression> }` stage.
type SpansetFilter struct {
	Expression FieldExpression
}

func (SpansetFilter) isPipelineElement()   {}
func (SpansetFilter) isSpansetExpression() {}

func (f SpansetFilter) String() string {
	return "{ " + f.Expression.String() + " }"
}

// SpansetOperation combines two spanset expressions with a structural or
// set operator (`>>`, `&&`, `||`, …).
type SpansetOperation struct {
	Op  Operator
	LHS SpansetExpression
	RHS SpansetExpression
}

func (SpansetOperation) isPipelineElement()   {}
func (SpansetOperation) isSpansetExpression() {}

// String renders each operand in parentheses, as the reference does, so the
// printed text parses back to the same tree.
func (o SpansetOperation) String() string {
	return "(" + o.LHS.String() + ") " + o.Op.String() + " (" + o.RHS.String() + ")"
}

// ScalarFilter compares two scalar expressions (`| count() > 2`).
type ScalarFilter struct {
	Op  Operator
	LHS ScalarExpression
	RHS ScalarExpression
}

func (ScalarFilter) isPipelineElement()   {}
func (ScalarFilter) isSpansetExpression() {}

func (f ScalarFilter) String() string {
	return wrapScalar(f.LHS) + " " + f.Op.String() + " " + wrapScalar(f.RHS)
}

// GroupOperation is a `| by(<expression>)` stage.
type GroupOperation struct {
	Expression FieldExpression
}

func (GroupOperation) isPipelineElement() {}

func (o GroupOperation) String() string {
	return "by(" + o.Expression.String() + ")"
}

// CoalesceOperation is the `| coalesce()` stage.
type CoalesceOperation struct{}

func (CoalesceOperation) isPipelineElement() {}

func (CoalesceOperation) String() string { return "coalesce()" }

// SelectOperation is a `| select(a, b, ...)` stage. The selected
// attributes are private and reached through Attrs so the slice cannot be
// mutated by callers.
type SelectOperation struct {
	attrs []Attribute
}

func newSelectOperation(attrs []Attribute) SelectOperation {
	return SelectOperation{attrs: attrs}
}

// Attrs returns the attributes named by the select stage.
func (s SelectOperation) Attrs() []Attribute { return s.attrs }

func (SelectOperation) isPipelineElement() {}

func (o SelectOperation) String() string {
	parts := make([]string, len(o.attrs))
	for i, a := range o.attrs {
		parts[i] = a.String()
	}
	return "select(" + strings.Join(parts, ", ") + ")"
}

// Aggregate is an aggregate over a spanset (`count()`, `sum(<expr>)` and the
// like). A parsed query holds it as an operand of a scalar filter
// (`{ } | count() > 1`) or as the last stage of a ScalarPipeline; it is
// never a pipeline stage of its own. The op and inner expression are private
// and exposed through Op and InnerExpr.
type Aggregate struct {
	op AggregateOp
	e  FieldExpression
}

func newAggregate(op AggregateOp, e FieldExpression) Aggregate {
	return Aggregate{op: op, e: e}
}

// Op returns the aggregate function.
func (a Aggregate) Op() AggregateOp { return a.op }

// InnerExpr returns the aggregated expression (nil for count()).
func (a Aggregate) InnerExpr() FieldExpression { return a.e }

func (Aggregate) isScalarExpression() {}

func (a Aggregate) impliedType() StaticType {
	if a.op == AggregateCount {
		return TypeInt
	}
	if a.e == nil {
		return TypeAttribute
	}
	return a.e.impliedType()
}

// String renders `op(operand)`, with empty parentheses when there is no
// operand (`count()`).
func (a Aggregate) String() string {
	operand := ""
	if a.e != nil {
		operand = a.e.String()
	}
	return a.op.String() + "(" + operand + ")"
}

// ScalarPipeline is a parenthesised pipeline that ends in an aggregate,
// `({ } | count())`: a scalar operand of the comparison a query may consist
// of, `({ } | count()) > 1`. Stages holds the pipeline before the aggregate.
type ScalarPipeline struct {
	Stages    Pipeline
	Aggregate Aggregate
}

func (ScalarPipeline) isScalarExpression() {}

// impliedType is the type of the aggregate the pipeline ends in.
func (p ScalarPipeline) impliedType() StaticType {
	return p.Aggregate.impliedType()
}

// String renders the pipeline in its parentheses, its stages joined by a
// bare `|`, as the reference prints a pipeline inside the validation
// messages that quote one.
func (p ScalarPipeline) String() string {
	parts := make([]string, 0, len(p.Stages.Elements)+1)
	for _, e := range p.Stages.Elements {
		parts = append(parts, e.String())
	}
	parts = append(parts, p.Aggregate.String())
	return "(" + strings.Join(parts, "|") + ")"
}
