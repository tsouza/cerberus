package ast

import "slices"

// This file answers one question about a parsed search query: does
// reference Tempo leave a trace-level search-summary field unset for it?
//
// Tempo fills a search summary's trace-level fields (rootServiceName,
// rootTraceName, durationMs) from the spanset the pipeline returns. A
// `by(...)` or `coalesce()` stage returns fresh spansets that carry none of
// those fields, and the storage layer backfills them from its second fetch
// pass. That pass skips every trace-level intrinsic the first pass already
// read for all candidate spans: one whose first-pass condition has no
// predicate (OpNone), or any of them when every condition must hold
// (AllConditions). See SearchMetaConditionsWithout in Tempo's
// pkg/traceql/storage.go and the rebatch copy in vparquet5's
// block_traceql.go. A `select(...)` stage, and every stage after it, reads
// in the second pass instead, and a second-pass read of the intrinsic fills
// the field again. So a regrouped search that reads such an intrinsic in the
// first pass, and not in the second, reports its field empty.
//
// The walk below mirrors Tempo's extractConditions (pkg/traceql/ast.go,
// ast_conditions.go) for the parts that decide that outcome: which
// attributes reach each pass with which operator, and when AllConditions
// is cleared.

// RegroupLeavesTraceFieldUnset reports whether reference Tempo's search
// response leaves the trace-level field backed by intrinsic in empty for this
// query: the pipeline regroups its spansets (`by(...)` or `coalesce()`), the
// first fetch pass already read in for every candidate span, and the second
// pass does not read it.
//
// Only the trace-level intrinsics that back a search-summary field
// (IntrinsicTraceRootService, IntrinsicTraceRootSpan,
// IntrinsicTraceDuration) are meaningful arguments; any other returns false.
func (r *RootExpr) RegroupLeavesTraceFieldUnset(in Intrinsic) bool {
	if r == nil {
		return false
	}
	switch in {
	case IntrinsicTraceRootService, IntrinsicTraceRootSpan, IntrinsicTraceDuration:
	default:
		return false
	}
	if !pipelineRegroups(r.Pipeline) {
		return false
	}
	c := fetchConditions{all: true}
	c.pipeline(r.Pipeline)
	for _, fc := range c.secondPass {
		if fc.Attribute.Intrinsic == in {
			return false
		}
	}
	for _, fc := range c.conds {
		if fc.Attribute.Intrinsic == in && (fc.Op == OpNone || c.all) {
			return true
		}
	}
	return false
}

// pipelineRegroups reports whether a stage of p returns new spansets — a
// `by(...)` or `coalesce()` stage, directly or in a nested pipeline. A
// regrouping operand of a spanset operation does not count: the operation
// answers a clone of its input spanset (Tempo's addSpanset), which keeps the
// input's trace-level fields.
func pipelineRegroups(p Pipeline) bool {
	for _, elem := range p.Elements {
		if elemRegroups(elem) {
			return true
		}
	}
	return false
}

func elemRegroups(elem any) bool {
	switch e := elem.(type) {
	case GroupOperation, CoalesceOperation:
		return true
	case Pipeline:
		return pipelineRegroups(e)
	}
	return false
}

// FetchCondition is one condition of reference Tempo's fetch request
// (pkg/traceql storage.go Condition): an attribute the fetch layer reads, and
// the predicate it reads it under, Op over the literal Operand. Op is OpNone
// for an attribute read with no predicate; OpExists and OpNotExists take no
// operand. SecondPass marks a condition of the second fetch pass
// (FetchSpansRequest.SecondPassConditions), which reads the spans the first
// pass returned again after the pipeline evaluated them.
type FetchCondition struct {
	Attribute  Attribute
	Op         Operator
	Operand    Static
	SecondPass bool
}

// FetchConditions returns the conditions reference Tempo's fetch request
// holds for r's spanset pipeline, first pass then second pass, in the order
// its extractConditions appends them (RootExpr.extractConditions; a metrics
// pipeline's own conditions are not included). Its storage layer loads, for
// each span it returns, the value of every attribute a condition names when
// the value satisfies that condition's predicate or the condition has none;
// those values are the span attributes /api/search returns
// (engine.go asTraceSearchMetadata).
func (r *RootExpr) FetchConditions() []FetchCondition {
	if r == nil {
		return nil
	}
	c := fetchConditions{all: true}
	c.pipeline(r.Pipeline)
	second := slices.Clone(c.secondPass)
	for i := range second {
		second[i].SecondPass = true
	}
	return append(slices.Clip(c.conds), second...)
}

// FetchAllConditions reports whether reference Tempo's fetch request for r's
// spanset pipeline sets AllConditions: its first pass returns only the spans
// that satisfy every first-pass condition.
func (r *RootExpr) FetchAllConditions() bool {
	if r == nil {
		return false
	}
	c := fetchConditions{all: true}
	c.pipeline(r.Pipeline)
	return c.all
}

// fetchConditions accumulates the first-pass conditions (conds), the
// second-pass ones (secondPass) and the AllConditions flag the way Tempo's
// FetchSpansRequest does.
type fetchConditions struct {
	conds      []FetchCondition
	secondPass []FetchCondition
	all        bool
}

func (c *fetchConditions) add(a Attribute, op Operator, operand Static) {
	c.conds = append(c.conds, FetchCondition{Attribute: a, Op: op, Operand: operand})
}

// pipeline mirrors Pipeline.extractConditions: after a select() stage every
// remaining stage goes to the second pass (extractToSecondPass).
func (c *fetchConditions) pipeline(p Pipeline) {
	afterSelect := false
	for _, elem := range p.Elements {
		if afterSelect {
			c.toSecondPass(elem)
		} else {
			c.element(elem)
		}
		if _, ok := elem.(SelectOperation); ok {
			afterSelect = true
		}
	}
}

// toSecondPass mirrors extractToSecondPass: the stage's conditions go to the
// second pass, except one whose attribute either pass already reads with no
// predicate. Its AllConditions effect stays with its own throwaway request.
func (c *fetchConditions) toSecondPass(elem any) {
	stage := fetchConditions{}
	stage.element(elem)
	for _, fc := range append(stage.conds, stage.secondPass...) {
		if !c.readsUnfiltered(fc.Attribute) {
			c.secondPass = append(c.secondPass, fc)
		}
	}
}

// readsUnfiltered reports whether either pass already reads a with no
// predicate (HasAttributeWithOp(a, OpNone)).
func (c *fetchConditions) readsUnfiltered(a Attribute) bool {
	for _, list := range [][]FetchCondition{c.conds, c.secondPass} {
		for _, fc := range list {
			if fc.Attribute.SameField(a) && fc.Op == OpNone {
				return true
			}
		}
	}
	return false
}

func (c *fetchConditions) element(elem any) {
	if expr, ok := spansetFilterExpression(elem); ok {
		c.field(expr)
		return
	}
	switch e := elem.(type) {
	case GroupOperation:
		c.field(e.Expression)
		c.all = false
	case SpansetOperation:
		c.element(e.LHS)
		c.element(e.RHS)
		c.all = false
	case ScalarFilter:
		c.scalar(e.LHS)
		c.scalar(e.RHS)
	case SelectOperation:
		// SelectOperation.extractConditions: every selected attribute is
		// read, with no predicate, in the second pass.
		for _, a := range e.Attrs() {
			c.secondPass = append(c.secondPass, FetchCondition{Attribute: a, Op: OpNone})
		}
	case Aggregate:
		c.scalar(e)
	case Pipeline:
		c.pipeline(e)
	}
	// CoalesceOperation reads nothing.
}

func (c *fetchConditions) scalar(se ScalarExpression) {
	switch s := se.(type) {
	case Aggregate:
		c.all = false
		if s.e != nil {
			c.field(s.e)
		}
	case ScalarOperation:
		c.scalar(s.LHS)
		c.scalar(s.RHS)
	case Pipeline:
		c.pipeline(s)
	}
}

// field mirrors the FieldExpression extractConditions methods.
func (c *fetchConditions) field(fe FieldExpression) {
	switch e := fe.(type) {
	case *BinaryOperation:
		if e != nil {
			c.binary(e)
		}
	case UnaryOperation:
		c.unary(e)
	case Attribute:
		c.add(e, OpNone, Static{})
	}
}

// binary mirrors (*BinaryOperation).extractConditions: an attribute
// compared with a literal carries the operator and the literal, unless the
// comparison builds no predicate (literalCondition); any other attribute
// operand is read with no predicate. A literal on the left is kept as the
// operand of the operator unchanged, as Tempo keeps it.
func (c *fetchConditions) binary(o *BinaryOperation) {
	switch l := o.LHS.(type) {
	case Attribute:
		switch r := o.RHS.(type) {
		case Static:
			op, operand := literalCondition(o.Op, r)
			c.add(l, op, operand)
		case Attribute:
			c.add(l, OpNone, Static{})
			c.add(r, OpNone, Static{})
		default:
			c.add(l, OpNone, Static{})
			c.field(o.RHS)
		}
	case Static:
		switch r := o.RHS.(type) {
		case Static:
		case Attribute:
			op, operand := literalCondition(o.Op, l)
			c.add(r, op, operand)
		default:
			c.field(o.RHS)
		}
	default:
		c.field(o.LHS)
		c.field(o.RHS)
		c.all = c.all && o.Op != OpOr
	}
}

// literalCondition is the operator and operand an attribute-vs-literal
// comparison hands the fetch layer: none, which is no predicate, for a
// non-boolean operator, a `!= nil` and a boolean literal under && or ||, and
// the comparison's own otherwise. The parser folds every nil comparison into
// an existence test, so the `!= nil` arm only keeps the mirror whole.
func literalCondition(op Operator, operand Static) (Operator, Static) {
	switch {
	case !op.isBoolean(),
		operand.Type == TypeNil && op == OpNotEqual,
		operand.Type == TypeBoolean && (op == OpOr || op == OpAnd):
		return OpNone, Static{}
	}
	return op, operand
}

// unary mirrors UnaryOperation.extractConditions: an existence test on an
// attribute carries its operator; anything else reads its operand.
func (c *fetchConditions) unary(o UnaryOperation) {
	if a, ok := o.Expression.(Attribute); ok && (o.Op == OpExists || o.Op == OpNotExists) {
		c.add(a, o.Op, Static{})
		return
	}
	c.field(o.Expression)
}
