package ast

import (
	"slices"
	"strings"
)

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

// FetchRequest is reference Tempo's fetch request for a whole query
// (FetchSpansRequest, built by RootExpr.extractConditions): the first-pass
// conditions, in the order extractConditions appends them, the
// AllConditions flag, the second-pass conditions and SecondPassSelectAll.
type FetchRequest struct {
	Conditions          []FetchCondition
	AllConditions       bool
	SecondPass          []FetchCondition
	SecondPassSelectAll bool
}

// FetchRequest returns reference Tempo's fetch request for r, its metrics
// pipeline's conditions and the metrics engine's span start time included.
func (r *RootExpr) FetchRequest() FetchRequest {
	if r == nil {
		return FetchRequest{AllConditions: true}
	}
	c := fetchConditions{all: true}
	c.pipeline(r.Pipeline)
	if r.MetricsPipeline != nil {
		c.metrics(r.MetricsPipeline)
		// The metrics engine reads every span's start time
		// (CompileMetricsQueryRange).
		c.readInSecondPass(NewIntrinsic(IntrinsicSpanStartTime))
	}
	return FetchRequest{Conditions: c.conds, AllConditions: c.all, SecondPass: c.secondPass, SecondPassSelectAll: c.selectAll}
}

// fetchConditions accumulates the first-pass conditions (conds), the
// second-pass ones (secondPass) and the AllConditions flag the way Tempo's
// FetchSpansRequest does.
type fetchConditions struct {
	conds      []FetchCondition
	secondPass []FetchCondition
	all        bool
	selectAll  bool
	// numeric holds the attributes the spanset pipeline reads as numbers
	// (NumericReads).
	numeric []Attribute
	// spanRefs memoises referencesSpan per binary operation.
	spanRefs map[*BinaryOperation]bool
}

// NumericReads returns the attributes r's spanset pipeline reads as numbers:
// an operand of arithmetic or of a unary minus, the operand of a max(),
// min(), sum() or avg() spanset aggregate, and an operand of an ordering
// comparison (<, <=, >, >=) or of a comparison with arithmetic, whose other
// side is neither a literal nor a string field (name, rootName and the
// other string intrinsics, which only a string compares with). A literal
// operand types the comparison itself (FetchCondition.Operand). An attribute
// repeats once per read.
func (r *RootExpr) NumericReads() []Attribute {
	if r == nil {
		return nil
	}
	c := fetchConditions{all: true}
	c.pipeline(r.Pipeline)
	return c.numeric
}

// readNumeric records the attribute operands among operands as numeric
// reads.
func (c *fetchConditions) readNumeric(operands ...FieldExpression) {
	for _, o := range operands {
		if a, ok := o.(Attribute); ok {
			c.numeric = append(c.numeric, a)
		}
	}
}

// isArithmetic reports whether op is an arithmetic operator.
func (op Operator) isArithmetic() bool {
	switch op {
	case OpAdd, OpSub, OpMult, OpDiv, OpMod, OpPower:
		return true
	}
	return false
}

// isOrdering reports whether op is an ordering comparison.
func (op Operator) isOrdering() bool {
	switch op {
	case OpGreater, OpGreaterEqual, OpLess, OpLessEqual:
		return true
	}
	return false
}

// isArithmeticOperation reports whether e is an arithmetic operation.
func isArithmeticOperation(e FieldExpression) bool {
	switch v := e.(type) {
	case *BinaryOperation:
		return v != nil && v.Op.isArithmetic()
	case UnaryOperation:
		return v.Op == OpSub
	}
	return false
}

// referencesSpan is ReferencesSpan, remembering the answer for each binary
// operation over another operation. The walk asks it of the operands of
// every operation it visits, so without the memo a chain of n operations is
// walked n times.
func (c *fetchConditions) referencesSpan(fe FieldExpression) bool {
	switch e := fe.(type) {
	case *BinaryOperation:
		if e == nil {
			return false
		}
		if !isOperation(e.LHS) && !isOperation(e.RHS) {
			return ReferencesSpan(e)
		}
		if refs, ok := c.spanRefs[e]; ok {
			return refs
		}
		refs := c.referencesSpan(e.LHS) || c.referencesSpan(e.RHS)
		if c.spanRefs == nil {
			c.spanRefs = map[*BinaryOperation]bool{}
		}
		c.spanRefs[e] = refs
		return refs
	case UnaryOperation:
		return c.referencesSpan(e.Expression)
	}
	return ReferencesSpan(fe)
}

func (c *fetchConditions) add(a Attribute, op Operator, operand Static) {
	c.conds = append(c.conds, FetchCondition{Attribute: a, Op: op, Operand: operand})
}

// metrics mirrors the metrics functions' extractConditions: the
// aggregated attribute and each by() attribute are read with no predicate in
// the second pass, unless a pass already reads them; compare() reads every
// field of the spans it is handed (SecondPassSelectAll).
func (c *fetchConditions) metrics(fs FirstStageElement) {
	switch m := fs.(type) {
	case *MetricsAggregate:
		c.readInSecondPass(m.Attribute())
		for _, b := range m.GroupBy() {
			if c.all {
				c.readInSecondPass(b)
			} else if !slices.ContainsFunc(c.secondPass, func(fc FetchCondition) bool { return fc.Attribute.SameField(b) }) {
				c.secondPass = append(c.secondPass, FetchCondition{Attribute: b, Op: OpNone})
			}
		}
	case *AverageOverTimeAggregator:
		c.readInSecondPass(m.Attribute())
		for _, b := range m.GroupBy() {
			c.readInSecondPass(b)
		}
	case *MetricsCompare:
		c.selectAll = true
	}
}

// readInSecondPass appends a no-predicate second-pass read of a, unless a is
// the zero Attribute or either pass already names it (HasAttribute).
func (c *fetchConditions) readInSecondPass(a Attribute) {
	if a.Name == "" && a.Intrinsic == IntrinsicNone {
		return
	}
	for _, list := range [][]FetchCondition{c.conds, c.secondPass} {
		if slices.ContainsFunc(list, func(fc FetchCondition) bool { return fc.Attribute.SameField(a) }) {
			return
		}
	}
	c.secondPass = append(c.secondPass, FetchCondition{Attribute: a, Op: OpNone})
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
	c.numeric = append(c.numeric, stage.numeric...)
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
		c.filter(expr)
		return
	}
	switch e := elem.(type) {
	case GroupOperation:
		c.field(e.Expression)
		c.all = false
	case SpansetOperation:
		// SpansetOperation.extractConditions: a structural operator reads
		// its relation's nested-set intrinsic with no predicate.
		if in, ok := structuralIntrinsic(e.Op); ok {
			c.add(NewIntrinsic(in), OpNone, Static{})
		}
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
	case Pipeline:
		c.pipeline(e)
	}
	// CoalesceOperation reads nothing.
}

// filter mirrors SpansetFilter.extractConditions: the expression's
// conditions, then, for a filter the parser folds to a Static true, a
// span-start-time read with no predicate that matches every span, unless an
// intrinsic is already read with none. A span-free filter staticBool cannot
// fold is read as true, where Tempo folds it to its value (#4625).
func (c *fetchConditions) filter(expr FieldExpression) {
	c.field(expr)
	if c.referencesSpan(expr) {
		return
	}
	if v, known := staticBool(expr); known && !v {
		return
	}
	for _, fc := range c.conds {
		if fc.Attribute.Intrinsic != IntrinsicNone && fc.Op == OpNone {
			return
		}
	}
	c.add(NewIntrinsic(IntrinsicSpanStartTime), OpNone, Static{})
}

// structuralIntrinsic is the nested-set intrinsic a structural spanset
// operator's fetch condition reads, by relation; the spanset `&&` and `||`
// read none.
func structuralIntrinsic(op Operator) (Intrinsic, bool) {
	switch op {
	case OpSpansetDescendant, OpSpansetAncestor, OpSpansetNotDescendant, OpSpansetNotAncestor,
		OpSpansetUnionDescendant, OpSpansetUnionAncestor:
		return IntrinsicStructuralDescendant, true
	case OpSpansetChild, OpSpansetParent, OpSpansetNotChild, OpSpansetNotParent,
		OpSpansetUnionChild, OpSpansetUnionParent:
		return IntrinsicStructuralChild, true
	case OpSpansetSibling, OpSpansetNotSibling, OpSpansetUnionSibling:
		return IntrinsicStructuralSibling, true
	}
	return IntrinsicNone, false
}

// staticBool is the boolean a span-free expression evaluates to, which the
// reference parser folds it to: a boolean literal, a negation, a logical AND
// or OR, or an equality or ordering between literals. known is false for any
// other shape.
func staticBool(e FieldExpression) (v, known bool) {
	switch x := e.(type) {
	case Static:
		return x.Bool()
	case UnaryOperation:
		if x.Op != OpNot {
			return false, false
		}
		v, known = staticBool(x.Expression)
		return !v, known
	case *BinaryOperation:
		if x == nil {
			return false, false
		}
		switch x.Op {
		case OpAnd, OpOr:
			l, lk := staticBool(x.LHS)
			r, rk := staticBool(x.RHS)
			if !lk || !rk {
				return false, false
			}
			if x.Op == OpAnd {
				return l && r, true
			}
			return l || r, true
		case OpEqual, OpNotEqual:
			l, lok := x.LHS.(Static)
			r, rok := x.RHS.(Static)
			if !lok || !rok {
				return false, false
			}
			return l.Equals(&r) == (x.Op == OpEqual), true
		case OpGreater, OpGreaterEqual, OpLess, OpLessEqual:
			l, lok := x.LHS.(Static)
			r, rok := x.RHS.(Static)
			if !lok || !rok {
				return false, false
			}
			return staticOrder(x.Op, l, r)
		}
	}
	return false, false
}

// staticOrder is the ordering comparison op between two literals: numbers
// (integers and floats, or two durations) by value, strings lexically, as Tempo's
// BinaryOperation.execute compares them. known is false for literals of
// other or mismatched types, which Tempo's comparison answers false for, a
// value this walk leaves to ClickHouse.
func staticOrder(op Operator, l, r Static) (v, known bool) {
	numeric := func(t StaticType) bool { return t == TypeInt || t == TypeFloat }
	var cmp int
	switch {
	case numeric(l.Type) && numeric(r.Type), l.Type == TypeDuration && r.Type == TypeDuration:
		cmp = compareFloat(l.Float(), r.Float())
	case l.Type == TypeString && r.Type == TypeString:
		cmp = strings.Compare(l.EncodeToString(false), r.EncodeToString(false))
	default:
		return false, false
	}
	switch op {
	case OpGreater:
		return cmp > 0, true
	case OpGreaterEqual:
		return cmp >= 0, true
	case OpLess:
		return cmp < 0, true
	case OpLessEqual:
		return cmp <= 0, true
	}
	return false, false
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (c *fetchConditions) scalar(se ScalarExpression) {
	switch s := se.(type) {
	case Aggregate:
		c.all = false
		if s.e != nil {
			if s.op != AggregateCount {
				c.readNumeric(s.e)
			}
			c.field(s.e)
		}
	case ScalarOperation:
		c.scalar(s.LHS)
		c.scalar(s.RHS)
	case ScalarPipeline:
		c.pipeline(s.Stages)
		c.scalar(s.Aggregate)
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
//
// The reference parser folds a span-free operand to a Static, so one here
// takes the Static arms (attributeVsStatic).
func (c *fetchConditions) binary(o *BinaryOperation) {
	lhsStatic, rhsStatic := !c.referencesSpan(o.LHS), !c.referencesSpan(o.RHS)
	switch {
	case o.Op.isArithmetic():
		c.readNumeric(o.LHS, o.RHS)
	case !lhsStatic && !rhsStatic && (o.Op.isOrdering() || isArithmeticOperation(o.LHS) || isArithmeticOperation(o.RHS)) &&
		ImpliedType(o.LHS) != TypeString && ImpliedType(o.RHS) != TypeString:
		c.readNumeric(o.LHS, o.RHS)
	}
	switch {
	case isAttribute(o.LHS) && rhsStatic:
		c.attributeVsStatic(o.LHS.(Attribute), o.Op, o.RHS)
	case isAttribute(o.LHS) && isAttribute(o.RHS):
		c.add(o.LHS.(Attribute), OpNone, Static{})
		c.add(o.RHS.(Attribute), OpNone, Static{})
	case isAttribute(o.LHS):
		c.add(o.LHS.(Attribute), OpNone, Static{})
		c.field(o.RHS)
	case lhsStatic && rhsStatic:
	case lhsStatic && isAttribute(o.RHS):
		c.attributeVsStatic(o.RHS.(Attribute), o.Op, o.LHS)
	case lhsStatic:
		c.field(o.RHS)
	default:
		c.field(o.LHS)
		c.field(o.RHS)
		c.all = c.all && o.Op != OpOr
	}
}

func isAttribute(e FieldExpression) bool {
	_, ok := e.(Attribute)
	return ok
}

// attributeVsStatic adds the condition a comparison between a and the
// span-free operand hands the fetch layer, with the operator as written: the
// literal the parser folds the operand to (a literal itself, or the boolean
// staticBool reads) under literalCondition. An operand of any other shape
// folds to a value this walk does not compute, so a is read with no
// predicate: a superset of the spans the folded condition selects, where
// Tempo reads the folded value (#4625).
func (c *fetchConditions) attributeVsStatic(a Attribute, op Operator, operand FieldExpression) {
	lit, ok := operand.(Static)
	if !ok {
		v, known := staticBool(operand)
		if !known {
			c.add(a, OpNone, Static{})
			return
		}
		lit = NewStaticBool(v)
	}
	op, lit = literalCondition(op, lit)
	c.add(a, op, lit)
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
	if o.Op == OpSub {
		c.readNumeric(o.Expression)
	}
	c.field(o.Expression)
}
