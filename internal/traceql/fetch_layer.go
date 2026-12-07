package traceql

import (
	"context"
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file reproduces which spans reference Tempo's fetch layer hands its
// engine. Tempo evaluates a query's spanset pipeline only over the spans its
// storage layer returns for the query's fetch request (Engine.ExecuteSearch,
// and the metrics engine's second pass), and that request is built from the
// whole query (RootExpr.extractConditions, mirrored by
// traceql.RootExpr.FetchRequest). The storage layer's first pass
// (vparquet4/vparquet5 block_traceql.go, createAllIterator) reads each
// condition from a column:
//
//   - an intrinsic, or an attribute kept in a dedicated column
//     (dedicatedColumnAttrs), from its own column: the conditions on one
//     such field are read together, so a span satisfies the field when it
//     satisfies any one of them;
//   - any other attribute from its scope's shared key and value columns
//     (createAttributeIterator): every attribute of the scope that the
//     request names is tested against every predicate of the scope's
//     conditions, so a span satisfies such an attribute when it carries it
//     with a value satisfying any of them.
//
// With AllConditions set, the first pass returns the spans that satisfy
// every field. Cleared (an OR, a spanset operation, a by(), an aggregate, or
// a condition on an unscoped attribute), it returns every span that
// satisfies at least one condition, or every span when a condition is on a
// trace-level intrinsic, since no span is then filtered. With no condition
// it returns every span.
//
// A condition with no predicate (OpNone) on an intrinsic or a dedicated
// column is satisfied by every span: the column is read for every row, and a
// missing value reads as the string "nil". On any other attribute it is
// satisfied by the spans that carry it, and it adds no predicate to its
// scope's shared value columns, so every attribute the scope names then
// needs only be carried.
//
// The engine then evaluates each spanset filter over those spans, so a
// filter answers only spans that satisfy both it and the fetch layer. A
// negation contributes its operand's conditions un-negated
// (UnaryOperation.extractConditions), and a comparison with a literal on the
// left keeps its operator as written, so the two can disagree:
// `{ !(kind = server) }` fetches the server spans and rejects every one, and
// `{ "2" < span.x }` fetches the spans with `span.x < "2"`.
//
// A metrics query whose first pass Tempo judges complete skips the engine
// altogether (engine_metrics.go optimize): it counts the fetched spans
// without evaluating the filter (metricsSkipsSecondPass).

type tagValuesFilterKey struct{}

// WithTagValuesFilter returns ctx marked as lowering the `q` filter of a
// tag-values request. Reference Tempo narrows tag values by the query's
// condition groups (pkg/traceql lenient_extract.go ExtractConditionGroups),
// not by fetching spans and evaluating the query over them, so the lowering
// leaves its spanset filters unrestricted by the fetch layer (#4409).
func WithTagValuesFilter(ctx context.Context) context.Context {
	return context.WithValue(ctx, tagValuesFilterKey{}, true)
}

func tagValuesFilter(ctx context.Context) bool {
	v, _ := ctx.Value(tagValuesFilterKey{}).(bool)
	return v
}

// dedicatedColumnAttrs are the attributes, by scope, that vparquet stores in
// columns of their own: WellKnownColumnLookups and DefaultDedicatedColumns
// (tempodb/backend/block_meta.go).
var dedicatedColumnAttrs = map[traceql.AttributeScope][]string{
	traceql.AttributeScopeResource: {
		"service.name", "cluster", "namespace", "pod", "container",
		"k8s.cluster.name", "k8s.namespace.name", "k8s.pod.name", "k8s.container.name",
	},
	traceql.AttributeScopeSpan: {
		"http.status_code", "http.method", "http.url",
		"http.request.method", "http.response.status_code", "http.route",
		"url.path", "url.route", "server.address", "server.port",
	},
}

// fetchRestriction is the predicate a span satisfies when reference Tempo's
// fetch layer returns it, over the fields of one span. With all set it is the
// conjunction of groups, each the disjunction of its parts; otherwise it is
// the disjunction of the parts of its single group.
type fetchRestriction struct {
	all    bool
	groups []fetchGroup
}

// fetchGroup is one field the fetch layer tests: a span satisfies it when it
// satisfies one of parts.
type fetchGroup struct {
	parts []traceql.FieldExpression
}

// fetchRestrictionOf returns the restriction reference Tempo's fetch layer
// applies to the spans of a query with request req, or nil when it returns
// every span.
func fetchRestrictionOf(req traceql.FetchRequest) *fetchRestriction {
	conds := req.Conditions
	if len(conds) == 0 {
		return nil
	}
	all := req.AllConditions && !slices.ContainsFunc(conds, func(c traceql.FetchCondition) bool { return unscopedAttribute(c.Attribute) })
	var groups []fetchGroup
	var fields []traceql.Attribute
	everySpan := false
	for _, c := range conds {
		if !ownColumn(c.Attribute) || slices.ContainsFunc(fields, c.Attribute.SameField) {
			continue
		}
		if !all && traceLevelIntrinsic(c.Attribute) {
			return nil
		}
		fields = append(fields, c.Attribute)
		var g fetchGroup
		for _, o := range conds {
			if !o.Attribute.SameField(c.Attribute) {
				continue
			}
			if satisfiedByEverySpan(o) {
				g.parts = nil
				break
			}
			g.parts = appendUnique(g.parts, fetchConditionPredicate(o, o.Attribute))
		}
		if g.parts == nil {
			everySpan = true
			continue
		}
		groups = append(groups, g)
	}
	groups = append(groups, sharedColumnGroups(conds)...)
	if !all {
		if everySpan {
			return nil
		}
		var parts []traceql.FieldExpression
		for _, g := range groups {
			for _, p := range g.parts {
				parts = appendUnique(parts, p)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return &fetchRestriction{groups: []fetchGroup{{parts: parts}}}
	}
	if len(groups) == 0 {
		return nil
	}
	return &fetchRestriction{all: true, groups: groups}
}

// sharedColumnGroups returns a group per attribute the request reads from
// its scope's shared key and value columns: the attribute carried with a
// value satisfying one of the scope's predicates, or carried at all when the
// scope reads an attribute with no predicate. An absence test reads its own
// attribute only. An unscoped attribute is read from both the span's and the
// resource's columns, as an attribute of each.
func sharedColumnGroups(conds []traceql.FetchCondition) []fetchGroup {
	type pool struct {
		scope traceql.AttributeScope
		names []string
		conds []traceql.FetchCondition
	}
	var pools []*pool
	poolOf := func(scope traceql.AttributeScope) *pool {
		for _, p := range pools {
			if p.scope == scope {
				return p
			}
		}
		p := &pool{scope: scope}
		pools = append(pools, p)
		return p
	}
	for _, c := range conds {
		if ownColumn(c.Attribute) || c.Attribute.Parent {
			continue
		}
		scopes := []traceql.AttributeScope{c.Attribute.Scope}
		if unscopedAttribute(c.Attribute) {
			scopes = []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource}
		}
		for _, scope := range scopes {
			p := poolOf(scope)
			if !slices.Contains(p.names, c.Attribute.Name) {
				p.names = append(p.names, c.Attribute.Name)
			}
			p.conds = append(p.conds, c)
		}
	}
	var groups []fetchGroup
	for _, p := range pools {
		presence := slices.ContainsFunc(p.conds, func(c traceql.FetchCondition) bool {
			return c.Op == traceql.OpNone || c.Op == traceql.OpExists
		})
		for _, name := range p.names {
			a := traceql.NewScopedAttribute(p.scope, false, name)
			var g fetchGroup
			for _, c := range p.conds {
				switch {
				case c.Op == traceql.OpNotExists:
					if c.Attribute.Name == name {
						g.parts = appendUnique(g.parts, fetchConditionPredicate(c, a))
					}
				case presence:
					g.parts = appendUnique(g.parts, traceql.UnaryOperation{Op: traceql.OpExists, Expression: a})
				default:
					g.parts = appendUnique(g.parts, fetchConditionPredicate(c, a))
				}
			}
			if len(g.parts) > 0 {
				groups = append(groups, g)
			}
		}
	}
	return groups
}

// ownColumn reports whether the storage layer reads a from a column of its
// own: an intrinsic, or an attribute kept in a dedicated column.
func ownColumn(a traceql.Attribute) bool {
	if a.Intrinsic != traceql.IntrinsicNone {
		return true
	}
	return !a.Parent && slices.Contains(dedicatedColumnAttrs[a.Scope], a.Name)
}

// appendUnique appends e to list unless an equal expression is in it.
func appendUnique(list []traceql.FieldExpression, e traceql.FieldExpression) []traceql.FieldExpression {
	if slices.ContainsFunc(list, func(x traceql.FieldExpression) bool { return x.String() == e.String() }) {
		return list
	}
	return append(list, e)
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
	switch a.Intrinsic {
	case traceql.IntrinsicNone:
		return false
	case traceql.IntrinsicTraceID, traceql.IntrinsicTraceStartTime:
		return true
	}
	return isTraceScopedIntrinsic(a.Intrinsic)
}

// satisfiedByEverySpan reports whether every span satisfies c: c reads, with
// no predicate, a field kept in a column of its own.
func satisfiedByEverySpan(c traceql.FetchCondition) bool {
	return c.Op == traceql.OpNone && ownColumn(c.Attribute)
}

// fetchConditionPredicate is the predicate a span satisfies when its field a
// satisfies c: a's presence for a condition with no predicate, the existence
// test for an existence condition, and otherwise a compared with c's operand
// by c's operator.
func fetchConditionPredicate(c traceql.FetchCondition, a traceql.Attribute) traceql.FieldExpression {
	switch c.Op {
	case traceql.OpNone:
		return traceql.UnaryOperation{Op: traceql.OpExists, Expression: a}
	case traceql.OpExists, traceql.OpNotExists:
		return traceql.UnaryOperation{Op: c.Op, Expression: a}
	}
	return &traceql.BinaryOperation{Op: c.Op, LHS: a, RHS: c.Operand}
}

// metricsSkipsSecondPass reports whether reference Tempo's metrics engine
// counts the spans the first pass of req fetches without evaluating the
// query's spanset pipeline over them (engine_metrics.go optimize): every
// condition must hold, none reads an unscoped attribute or a field another
// condition reads, the second pass reads intrinsics only and selects nothing
// else, and with the second pass moved into it the first pass holds one
// condition, or intrinsics only. The second pass always reads the span start
// time, so only a first pass of intrinsics, or none, qualifies.
func metricsSkipsSecondPass(req traceql.FetchRequest) bool {
	if !req.AllConditions || req.SecondPassSelectAll {
		return false
	}
	for i, c := range req.Conditions {
		if unscopedAttribute(c.Attribute) {
			return false
		}
		if slices.ContainsFunc(req.Conditions[:i], func(o traceql.FetchCondition) bool { return o.Attribute.SameField(c.Attribute) }) {
			return false
		}
	}
	intrinsic := func(c traceql.FetchCondition) bool { return c.Attribute.Intrinsic != traceql.IntrinsicNone }
	conds := req.Conditions
	if len(req.SecondPass) > 0 {
		if slices.ContainsFunc(req.SecondPass, func(c traceql.FetchCondition) bool { return !intrinsic(c) }) {
			return false
		}
		conds = append(slices.Clip(conds), req.SecondPass...)
	}
	return len(conds) == 1 || (len(conds) > 0 && !slices.ContainsFunc(conds, func(c traceql.FetchCondition) bool { return !intrinsic(c) }))
}

// withFetchedSpans returns p with every spanset filter of reference Tempo's
// first fetch pass, which ends at a select() stage, evaluated only over the
// spans its fetch layer returns for expr (restrict). A metrics query whose
// second pass Tempo skips answers the fetched spans themselves, so each such
// filter is the restriction alone. p is expr's spanset pipeline, possibly
// rewritten.
func withFetchedSpans(expr *traceql.RootExpr, p traceql.Pipeline) traceql.Pipeline {
	req := expr.FetchRequest()
	r := fetchRestrictionOf(req)
	if expr.MetricsPipeline != nil && metricsSkipsSecondPass(req) {
		var fetched traceql.FieldExpression = traceql.NewStaticBool(true)
		if r != nil {
			fetched = r.expression()
		}
		return mapFirstPassFilters(p, func(traceql.FieldExpression) traceql.FieldExpression { return fetched })
	}
	if r == nil {
		return p
	}
	return mapFirstPassFilters(p, r.restrict)
}

// mapFirstPassFilters returns p with the expression of each spanset filter
// before its first select() stage, at any depth, replaced by f of it.
func mapFirstPassFilters(p traceql.Pipeline, f func(traceql.FieldExpression) traceql.FieldExpression) traceql.Pipeline {
	elements := slices.Clone(p.Elements)
	for i, el := range elements {
		if _, ok := el.(traceql.SelectOperation); ok {
			break
		}
		elements[i] = mapFilters(el, f)
	}
	return traceql.Pipeline{Elements: elements}
}

func mapFilters(el traceql.PipelineElement, f func(traceql.FieldExpression) traceql.FieldExpression) traceql.PipelineElement {
	switch e := el.(type) {
	case *traceql.SpansetFilter:
		if e == nil {
			return el
		}
		return &traceql.SpansetFilter{Expression: f(e.Expression)}
	case traceql.SpansetOperation:
		if lhs, ok := mapFilters(e.LHS, f).(traceql.SpansetExpression); ok {
			e.LHS = lhs
		}
		if rhs, ok := mapFilters(e.RHS, f).(traceql.SpansetExpression); ok {
			e.RHS = rhs
		}
		return e
	case traceql.Pipeline:
		return mapFirstPassFilters(e, f)
	}
	return el
}

// expression is the restriction as a filter expression.
func (r *fetchRestriction) expression() traceql.FieldExpression {
	e := orOf(r.groups[len(r.groups)-1].parts)
	for _, g := range slices.Backward(r.groups[:len(r.groups)-1]) {
		e = &traceql.BinaryOperation{Op: traceql.OpAnd, LHS: orOf(g.parts), RHS: e}
	}
	return e
}

// restrict returns the filter expression e evaluated only over the spans the
// fetch layer returns: e conjoined with the restriction, less each group e
// already requires (requires), or false when a top-level conjunct of e is
// false on every span the restriction admits (contradicts).
func (r *fetchRestriction) restrict(e traceql.FieldExpression) traceql.FieldExpression {
	conjuncts := topLevelConjuncts(e)
	if slices.ContainsFunc(conjuncts, r.contradicts) {
		return traceql.NewStaticBool(false)
	}
	var parts []traceql.FieldExpression
	for _, g := range r.groups {
		if !requires(conjuncts, g.parts) {
			parts = append(parts, orOf(g.parts))
		}
	}
	for _, part := range slices.Backward(parts) {
		e = &traceql.BinaryOperation{Op: traceql.OpAnd, LHS: part, RHS: e}
	}
	return e
}

// contradicts reports whether the filter conjunct x is false on every span
// the restriction admits. With AllConditions set the restriction implies the
// only part of each field group that has one, so x contradicts it when x
// negates a conjunction of such parts, or when x is a strict ordering with a
// literal on the left whose condition, read with the operator as written, is
// such a part: `0 > x` against `x > 0`. Cleared, the restriction implies the disjunction of its parts,
// which x contradicts when x negates a disjunction among whose operands
// every part appears.
func (r *fetchRestriction) contradicts(x traceql.FieldExpression) bool {
	x = withoutDoubleNegation(x)
	if !r.all {
		operand, ok := asUnaryNot(x)
		if !ok {
			return false
		}
		disjuncts := orOperands(withoutDoubleNegation(operand))
		return !slices.ContainsFunc(r.groups[0].parts, func(p traceql.FieldExpression) bool {
			return !slices.ContainsFunc(disjuncts, func(d traceql.FieldExpression) bool { return sameCondition(d, p) })
		})
	}
	implied := func(c traceql.FieldExpression) bool {
		return slices.ContainsFunc(r.groups, func(g fetchGroup) bool {
			return len(g.parts) == 1 && sameCondition(c, g.parts[0])
		})
	}
	if b, ok := x.(*traceql.BinaryOperation); ok && b != nil &&
		(b.Op == traceql.OpLess || b.Op == traceql.OpGreater) && !traceql.ReferencesSpan(b.LHS) {
		return implied(&traceql.BinaryOperation{Op: b.Op, LHS: b.RHS, RHS: b.LHS})
	}
	operand, ok := asUnaryNot(x)
	if !ok {
		return false
	}
	return !slices.ContainsFunc(topLevelConjuncts(withoutDoubleNegation(operand)), func(c traceql.FieldExpression) bool {
		return !implied(c)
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
// selects only spans satisfying one of parts: some conjunct's every OR
// operand selects only spans satisfying one of them (selectsWithin).
func requires(conjuncts, parts []traceql.FieldExpression) bool {
	return slices.ContainsFunc(conjuncts, func(x traceql.FieldExpression) bool {
		return !slices.ContainsFunc(orOperands(x), func(d traceql.FieldExpression) bool {
			return !selectsWithinAny(d, parts)
		})
	})
}

// selectsWithinAny reports whether every span the filter operand d selects
// satisfies one of parts: one part holds every such span (selectsWithin), or
// d compares an unscoped attribute, which a span resolves on itself or on its
// resource, and on each of the two either its presence or the comparison
// holds within one of parts.
func selectsWithinAny(d traceql.FieldExpression, parts []traceql.FieldExpression) bool {
	within := func(d traceql.FieldExpression) bool {
		return slices.ContainsFunc(parts, func(p traceql.FieldExpression) bool { return selectsWithin(d, p) })
	}
	if within(d) {
		return true
	}
	b, ok := withoutDoubleNegation(d).(*traceql.BinaryOperation)
	if !ok || b == nil || !comparisonOperator(b.Op) {
		return false
	}
	for _, a := range unscopedReads(b) {
		if within(presenceOf(traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, a.Name))) &&
			within(presenceOf(traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, a.Name))) {
			return true
		}
	}
	scoped := func(scope traceql.AttributeScope) traceql.FieldExpression {
		c := *b
		for _, side := range []*traceql.FieldExpression{&c.LHS, &c.RHS} {
			if a, ok := (*side).(traceql.Attribute); ok && unscopedAttribute(a) {
				*side = traceql.NewScopedAttribute(scope, false, a.Name)
			}
		}
		return &c
	}
	span, resource := scoped(traceql.AttributeScopeSpan), scoped(traceql.AttributeScopeResource)
	return span.String() != b.String() && within(span) && within(resource)
}

// selectsWithin reports whether every span the filter operand d selects
// satisfies the part p: d is p (sameCondition), or p is an attribute's
// presence and d is that attribute read as a boolean, or a comparison
// reading it. A comparison with an absent attribute is false in Tempo
// (BinaryOperation.execute answers StaticFalse for operands of mismatched
// types), so it selects only spans that carry the attribute.
func selectsWithin(d, p traceql.FieldExpression) bool {
	d = withoutDoubleNegation(d)
	if sameCondition(d, p) {
		return true
	}
	u, ok := p.(traceql.UnaryOperation)
	if !ok || u.Op != traceql.OpExists {
		return false
	}
	a, ok := u.Expression.(traceql.Attribute)
	if !ok {
		return false
	}
	if attr, ok := d.(traceql.Attribute); ok {
		return attr.SameField(a)
	}
	b, ok := d.(*traceql.BinaryOperation)
	if !ok || b == nil || !comparisonOperator(b.Op) {
		return false
	}
	return readsAttribute(b.LHS, a) || readsAttribute(b.RHS, a)
}

// presenceOf is the existence test on a.
func presenceOf(a traceql.Attribute) traceql.FieldExpression {
	return traceql.UnaryOperation{Op: traceql.OpExists, Expression: a}
}

// unscopedReads returns the unscoped attributes the comparison b reads in
// its operands, as themselves or as operands of arithmetic: each absent when
// b holds only on spans that resolve it.
func unscopedReads(b *traceql.BinaryOperation) []traceql.Attribute {
	var out []traceql.Attribute
	var walk func(e traceql.FieldExpression)
	walk = func(e traceql.FieldExpression) {
		switch x := e.(type) {
		case traceql.Attribute:
			if unscopedAttribute(x) {
				out = append(out, x)
			}
		case *traceql.BinaryOperation:
			if x != nil && !comparisonOperator(x.Op) && x.Op != traceql.OpAnd && x.Op != traceql.OpOr {
				walk(x.LHS)
				walk(x.RHS)
			}
		case traceql.UnaryOperation:
			if x.Op == traceql.OpSub {
				walk(x.Expression)
			}
		}
	}
	walk(b.LHS)
	walk(b.RHS)
	return out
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
		return x.SameField(a)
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

// orOperands flattens the logical OR tree rooted at e into its non-OR
// operands, left to right.
func orOperands(e traceql.FieldExpression) []traceql.FieldExpression {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || b == nil || b.Op != traceql.OpOr {
		return []traceql.FieldExpression{e}
	}
	return append(orOperands(b.LHS), orOperands(b.RHS)...)
}

// orOf joins operands, of which there is at least one, into a left-deep
// logical OR chain.
func orOf(operands []traceql.FieldExpression) traceql.FieldExpression {
	pred := operands[0]
	for _, e := range operands[1:] {
		pred = &traceql.BinaryOperation{Op: traceql.OpOr, LHS: pred, RHS: e}
	}
	return pred
}
