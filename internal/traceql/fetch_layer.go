package traceql

import (
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file reproduces which spans reference Tempo's fetch layer hands its
// engine. Tempo evaluates a query's spanset pipeline only over the spans its
// storage layer returns for the query's fetch request (Engine.ExecuteSearch;
// the metrics engine fetches the same way), and that request is built from
// the whole query (RootExpr.extractConditions, mirrored by
// traceql.RootExpr.FetchRequest). The storage layer's first pass
// (vparquet4/vparquet5 block_traceql.go, createAllIterator) returns:
//
//   - with AllConditions set, the spans that satisfy every condition. The
//     conditions on one field are read together, so a span satisfies the
//     field when it satisfies any one of them;
//   - with AllConditions cleared (an OR, a spanset operation, a by(), an
//     aggregate, or a condition on an unscoped attribute), every span that
//     satisfies at least one condition, or every span when a condition is
//     on a trace-level intrinsic, since no span is then filtered;
//   - every span, when the request holds no condition.
//
// A condition with no predicate (OpNone) on an intrinsic or on a field the
// storage layer keeps in a dedicated column is satisfied by every span: the
// column is read for every row, and a missing value reads as the string
// "nil". On any other attribute it is satisfied by the spans that carry the
// attribute.
//
// The engine then evaluates each spanset filter over those spans, so a
// filter answers only spans that satisfy both it and the fetch layer. A
// negation contributes its operand's conditions un-negated
// (UnaryOperation.extractConditions), and a comparison with a literal on the
// left keeps its operator as written, so the two can disagree:
// `{ !(kind = server) }` fetches the server spans and rejects every one, and
// `{ "2" < span.x }` fetches the spans with `span.x < "2"`.

// fetchRestriction is the predicate a span satisfies when reference Tempo's
// fetch layer returns it, over the fields of one span. With all set it is the
// conjunction of groups, each the disjunction of the conditions on one
// field; otherwise it is the disjunction of the single group.
type fetchRestriction struct {
	all    bool
	groups [][]fetchPart
}

// fetchPart is one condition of the request and the predicate a span
// satisfies when it satisfies it (fetchConditionPredicate).
type fetchPart struct {
	cond traceql.FetchCondition
	pred traceql.FieldExpression
}

// fetchRestrictionOf returns the restriction reference Tempo's fetch layer
// applies to expr's spans, or nil when it returns every span.
func fetchRestrictionOf(expr *traceql.RootExpr) *fetchRestriction {
	conds, all := expr.FetchRequest()
	if len(conds) == 0 {
		return nil
	}
	if slices.ContainsFunc(conds, func(c traceql.FetchCondition) bool { return unscopedAttribute(c.Attribute) }) {
		all = false
	}
	if !all {
		var group []fetchPart
		for _, c := range conds {
			if traceLevelIntrinsic(c.Attribute) || satisfiedByEverySpan(c) {
				return nil
			}
			group = appendUnique(group, c)
		}
		return &fetchRestriction{groups: [][]fetchPart{group}}
	}
	var fields []traceql.Attribute
	var groups [][]fetchPart
	everySpan := map[int]bool{}
	for _, c := range conds {
		i := slices.IndexFunc(fields, c.Attribute.SameField)
		if i < 0 {
			fields = append(fields, c.Attribute)
			groups = append(groups, nil)
			i = len(fields) - 1
		}
		if satisfiedByEverySpan(c) {
			everySpan[i] = true
			continue
		}
		groups[i] = appendUnique(groups[i], c)
	}
	var restricting [][]fetchPart
	for i, g := range groups {
		if !everySpan[i] {
			restricting = append(restricting, g)
		}
	}
	if len(restricting) == 0 {
		return nil
	}
	return &fetchRestriction{all: true, groups: restricting}
}

// appendUnique appends c's part to list unless one with the same predicate
// is in it.
func appendUnique(list []fetchPart, c traceql.FetchCondition) []fetchPart {
	part := fetchPart{cond: c, pred: fetchConditionPredicate(c)}
	if slices.ContainsFunc(list, func(x fetchPart) bool { return x.pred.String() == part.pred.String() }) {
		return list
	}
	return append(list, part)
}

// unscopedAttribute reports whether a is an attribute with no scope
// (`.foo`), which the storage layer matches on either the span or its
// resource and which clears AllConditions.
func unscopedAttribute(a traceql.Attribute) bool {
	return a.Intrinsic == traceql.IntrinsicNone && a.Scope == traceql.AttributeScopeNone && !a.Parent
}

// traceLevelIntrinsic reports whether a is an intrinsic of the whole trace,
// which the storage layer reads per trace and not per span.
func traceLevelIntrinsic(a traceql.Attribute) bool {
	return a.Intrinsic != traceql.IntrinsicNone && isTraceScopedIntrinsic(a.Intrinsic)
}

// satisfiedByEverySpan reports whether every span satisfies c: c reads, with
// no predicate, an intrinsic or a field the storage layer keeps in a
// dedicated column.
func satisfiedByEverySpan(c traceql.FetchCondition) bool {
	if c.Op != traceql.OpNone {
		return false
	}
	a := c.Attribute
	if a.Intrinsic != traceql.IntrinsicNone {
		return true
	}
	switch a.Scope {
	case traceql.AttributeScopeResource:
		return slices.Contains(wellKnownResourceAttrs, a.Name)
	case traceql.AttributeScopeSpan:
		return slices.Contains(wellKnownSpanAttrs, a.Name)
	}
	return false
}

// fetchConditionPredicate is the predicate a span satisfies when it
// satisfies c: the attribute's presence for a condition with no predicate,
// the existence test for an existence condition, and otherwise the
// attribute compared with the operand by c's operator.
func fetchConditionPredicate(c traceql.FetchCondition) traceql.FieldExpression {
	switch c.Op {
	case traceql.OpNone:
		return traceql.UnaryOperation{Op: traceql.OpExists, Expression: c.Attribute}
	case traceql.OpExists, traceql.OpNotExists:
		return traceql.UnaryOperation{Op: c.Op, Expression: c.Attribute}
	}
	return &traceql.BinaryOperation{Op: c.Op, LHS: c.Attribute, RHS: c.Operand}
}

// withFetchedSpans returns p with every spanset filter of reference Tempo's
// first fetch pass, which ends at a select() stage, evaluated only over the
// spans its fetch layer returns for expr (restrictToFetched). p is expr's
// spanset pipeline, possibly rewritten.
func withFetchedSpans(expr *traceql.RootExpr, p traceql.Pipeline) traceql.Pipeline {
	r := fetchRestrictionOf(expr)
	if r == nil {
		return p
	}
	return r.pipeline(p)
}

func (r *fetchRestriction) pipeline(p traceql.Pipeline) traceql.Pipeline {
	elements := slices.Clone(p.Elements)
	for i, el := range elements {
		if _, ok := el.(traceql.SelectOperation); ok {
			break
		}
		if _, ok := el.(*traceql.SelectOperation); ok {
			break
		}
		elements[i] = r.element(el)
	}
	return traceql.Pipeline{Elements: elements}
}

func (r *fetchRestriction) element(el traceql.PipelineElement) traceql.PipelineElement {
	switch e := el.(type) {
	case *traceql.SpansetFilter:
		if e == nil {
			return el
		}
		return &traceql.SpansetFilter{Expression: r.restrict(e.Expression)}
	case traceql.SpansetFilter:
		return &traceql.SpansetFilter{Expression: r.restrict(e.Expression)}
	case traceql.SpansetOperation:
		return r.spansetOperation(e)
	case *traceql.SpansetOperation:
		if e == nil {
			return el
		}
		return r.spansetOperation(*e)
	case traceql.Pipeline:
		return r.pipeline(e)
	case *traceql.Pipeline:
		if e == nil {
			return el
		}
		out := r.pipeline(*e)
		return &out
	}
	return el
}

func (r *fetchRestriction) spansetOperation(o traceql.SpansetOperation) traceql.SpansetOperation {
	lhs, lok := r.element(o.LHS).(traceql.SpansetExpression)
	rhs, rok := r.element(o.RHS).(traceql.SpansetExpression)
	if lok {
		o.LHS = lhs
	}
	if rok {
		o.RHS = rhs
	}
	return o
}

// restrict returns the filter expression e evaluated only over the spans the
// fetch layer returns: e conjoined with the restriction, less each part of it
// e already requires (requires), or false when a top-level conjunct of e
// negates an expression the restriction implies (contradicts).
func (r *fetchRestriction) restrict(e traceql.FieldExpression) traceql.FieldExpression {
	conjuncts := topLevelConjuncts(e)
	if slices.ContainsFunc(conjuncts, r.contradicts) {
		return traceql.NewStaticBool(false)
	}
	if !r.all {
		if requires(conjuncts, r.groups[0]) {
			return e
		}
		return &traceql.BinaryOperation{Op: traceql.OpAnd, LHS: orOfParts(r.groups[0]), RHS: e}
	}
	var parts []traceql.FieldExpression
	for _, g := range r.groups {
		if !requires(conjuncts, g) {
			parts = append(parts, orOfParts(g))
		}
	}
	for _, part := range slices.Backward(parts) {
		e = &traceql.BinaryOperation{Op: traceql.OpAnd, LHS: part, RHS: e}
	}
	return e
}

// contradicts reports whether the filter conjunct x is false on every span
// the fetch layer returns: x negates an expression the restriction implies.
// With AllConditions set the restriction implies each condition that is its
// field's only one, so it implies a conjunction of such conditions; cleared,
// it implies any disjunction among whose operands every condition appears.
func (r *fetchRestriction) contradicts(x traceql.FieldExpression) bool {
	operand, ok := asUnaryNot(withoutDoubleNegation(x))
	if !ok {
		return false
	}
	operand = withoutDoubleNegation(operand)
	if !r.all {
		disjuncts := orOperands(operand)
		return !slices.ContainsFunc(r.groups[0], func(p fetchPart) bool {
			return !slices.ContainsFunc(disjuncts, func(d traceql.FieldExpression) bool { return sameCondition(d, p.pred) })
		})
	}
	return !slices.ContainsFunc(topLevelConjuncts(operand), func(c traceql.FieldExpression) bool {
		return !slices.ContainsFunc(r.groups, func(g []fetchPart) bool { return len(g) == 1 && sameCondition(c, g[0].pred) })
	})
}

// withoutDoubleNegation returns e with each leading pair of negations
// removed: `!(!(x))` is x.
func withoutDoubleNegation(e traceql.FieldExpression) traceql.FieldExpression {
	for {
		inner, ok := asUnaryNot(e)
		if !ok {
			return e
		}
		innermost, ok := asUnaryNot(inner)
		if !ok {
			return e
		}
		e = innermost
	}
}

// requires reports whether a filter whose top-level conjuncts are conjuncts
// selects only spans satisfying one of group's conditions: some conjunct's
// every OR operand selects only spans satisfying one of them (selectsWithin).
func requires(conjuncts []traceql.FieldExpression, group []fetchPart) bool {
	return slices.ContainsFunc(conjuncts, func(x traceql.FieldExpression) bool {
		return !slices.ContainsFunc(orOperands(x), func(d traceql.FieldExpression) bool {
			return !slices.ContainsFunc(group, func(p fetchPart) bool { return selectsWithin(d, p) })
		})
	})
}

// selectsWithin reports whether every span the filter operand d selects
// satisfies the condition p: d is p's predicate (sameCondition), or p reads
// an attribute with no predicate and d is that attribute read as a boolean,
// or a comparison reading it. A comparison with an absent attribute is false
// in Tempo (BinaryOperation.execute answers StaticFalse for operands of
// mismatched types), so it selects only spans that carry the attribute.
func selectsWithin(d traceql.FieldExpression, p fetchPart) bool {
	d = withoutDoubleNegation(d)
	if sameCondition(d, p.pred) {
		return true
	}
	if p.cond.Op != traceql.OpNone {
		return false
	}
	if a, ok := d.(traceql.Attribute); ok {
		return a.SameField(p.cond.Attribute) && a.Scope == p.cond.Attribute.Scope
	}
	b, ok := d.(*traceql.BinaryOperation)
	if !ok || b == nil || !comparisonOperator(b.Op) {
		return false
	}
	return readsAttribute(b.LHS, p.cond.Attribute) || readsAttribute(b.RHS, p.cond.Attribute)
}

// comparisonOperator reports whether op compares two values to a boolean.
func comparisonOperator(op traceql.Operator) bool {
	switch op {
	case traceql.OpEqual, traceql.OpNotEqual, traceql.OpRegex, traceql.OpNotRegex,
		traceql.OpGreater, traceql.OpGreaterEqual, traceql.OpLess, traceql.OpLessEqual,
		traceql.OpIn, traceql.OpNotIn, traceql.OpRegexMatchAny, traceql.OpRegexMatchNone:
		return true
	}
	return false
}

// readsAttribute reports whether the value expression e reads a, as itself
// or as an operand of arithmetic: a value that is absent when a is.
func readsAttribute(e traceql.FieldExpression, a traceql.Attribute) bool {
	switch x := e.(type) {
	case traceql.Attribute:
		return x == a
	case *traceql.BinaryOperation:
		if x == nil || comparisonOperator(x.Op) || x.Op == traceql.OpAnd || x.Op == traceql.OpOr {
			return false
		}
		return readsAttribute(x.LHS, a) || readsAttribute(x.RHS, a)
	case traceql.UnaryOperation:
		return x.Op == traceql.OpSub && readsAttribute(x.Expression, a)
	}
	return false
}

// orOperands flattens the logical OR tree rooted at e into its non-OR
// operands, left to right.
func orOperands(e traceql.FieldExpression) []traceql.FieldExpression {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || b == nil || b.Op != traceql.OpOr {
		return []traceql.FieldExpression{e}
	}
	return append(orOperands(b.LHS), orOperands(b.RHS)...)
}

// orOfParts joins the predicates of parts, of which there is at least one,
// into a left-deep logical OR chain.
func orOfParts(parts []fetchPart) traceql.FieldExpression {
	pred := parts[0].pred
	for _, p := range parts[1:] {
		pred = &traceql.BinaryOperation{Op: traceql.OpOr, LHS: pred, RHS: p.pred}
	}
	return pred
}

// sameCondition reports whether the filter conjunct x selects the spans the
// fetch condition predicate c selects: x is c as written, up to pairs of
// negations, or x is c's equality or inequality with its operands swapped,
// which the fetch layer reads with the attribute first.
func sameCondition(x, c traceql.FieldExpression) bool {
	x = withoutDoubleNegation(x)
	if x.String() == c.String() {
		return true
	}
	b, ok := x.(*traceql.BinaryOperation)
	if !ok || b == nil || (b.Op != traceql.OpEqual && b.Op != traceql.OpNotEqual) {
		return false
	}
	swapped := &traceql.BinaryOperation{Op: b.Op, LHS: b.RHS, RHS: b.LHS}
	return swapped.String() == c.String()
}

// topLevelConjuncts flattens the logical AND tree rooted at e into its
// non-AND operands, left to right.
func topLevelConjuncts(e traceql.FieldExpression) []traceql.FieldExpression {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || b == nil || b.Op != traceql.OpAnd {
		return []traceql.FieldExpression{e}
	}
	return append(topLevelConjuncts(b.LHS), topLevelConjuncts(b.RHS)...)
}
