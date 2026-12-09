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

// WithTagValuesFilter returns ctx marked as lowering a tag-discovery
// request's narrowing filter. Reference Tempo narrows tag names and values by
// the query's condition groups (pkg/traceql lenient_extract.go
// ExtractConditionGroups), not by fetching spans and evaluating the query
// over them; the filter joining those groups already is what the storage
// layer reads, so the lowering leaves its spanset filters unrestricted by the
// fetch layer.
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

// DedicatedColumnAttributes returns the attributes of scope that vparquet
// stores in columns of their own (dedicatedColumnAttrs); nil for a scope with
// none.
func DedicatedColumnAttributes(scope traceql.AttributeScope) []string {
	return slices.Clone(dedicatedColumnAttrs[scope])
}

// fetchRestriction is the predicate a span satisfies when reference Tempo's
// fetch layer returns it, over the fields of one span. With all set it is the
// conjunction of groups, each the disjunction of its parts; otherwise it is
// the disjunction of the parts of its single group.
type fetchRestriction struct {
	all    bool
	groups []fetchGroup
	// sole holds the text of each group's part when it has one, built
	// where contradicts first reads it.
	sole        smallSet[string]
	soleIndexed bool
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
	// The conditions on each field: indexed once when there are many,
	// scanned for each field (SameField) when there are few.
	var byField map[fieldKey][]traceql.FetchCondition
	if len(conds) > smallSetSize {
		byField = map[fieldKey][]traceql.FetchCondition{}
		for _, c := range conds {
			k := fieldKeyOf(c.Attribute)
			byField[k] = append(byField[k], c)
		}
	}
	var groups []fetchGroup
	var fields smallSet[fieldKey]
	everySpan := false
	for _, c := range conds {
		k := fieldKeyOf(c.Attribute)
		if !ownColumn(c.Attribute) || fields.has(k) {
			continue
		}
		if !all && traceLevelIntrinsic(c.Attribute) {
			return nil
		}
		fields.add(k)
		var g uniqueExprs
		every := false
		on := conds
		if byField != nil {
			on = byField[k]
		}
		for _, o := range on {
			if !o.Attribute.SameField(c.Attribute) {
				continue
			}
			if satisfiedByEverySpan(o) {
				every = true
				break
			}
			g.add(fetchConditionPredicate(o, o.Attribute))
		}
		if every {
			everySpan = true
			continue
		}
		groups = append(groups, fetchGroup{parts: g.list})
	}
	groups = append(groups, sharedColumnGroups(conds)...)
	if !all {
		if everySpan {
			return nil
		}
		var parts uniqueExprs
		for _, g := range groups {
			for _, p := range g.parts {
				parts.add(p)
			}
		}
		if len(parts.list) == 0 {
			return nil
		}
		return &fetchRestriction{groups: []fetchGroup{{parts: parts.list}}}
	}
	if len(groups) == 0 {
		return nil
	}
	return &fetchRestriction{all: true, groups: groups}
}

// fieldKey is what Attribute.SameField compares: an intrinsic, or the name,
// scope and parent of an attribute.
type fieldKey struct {
	intrinsic traceql.Intrinsic
	name      string
	scope     traceql.AttributeScope
	parent    bool
}

func fieldKeyOf(a traceql.Attribute) fieldKey {
	if a.Intrinsic != traceql.IntrinsicNone {
		return fieldKey{intrinsic: a.Intrinsic}
	}
	return fieldKey{name: a.Name, scope: a.Scope, parent: a.Parent}
}

// uniqueExprs is a list of expressions with no two equal: no two with the
// same text. A list of one is rendered as text only once a second
// expression arrives.
type uniqueExprs struct {
	list  []traceql.FieldExpression
	texts smallSet[string]
}

// add appends e unless an equal expression is in the list.
func (u *uniqueExprs) add(e traceql.FieldExpression) {
	if len(u.list) == 0 {
		u.list = append(u.list, e)
		return
	}
	if u.texts.empty() {
		u.texts.add(u.list[0].String())
	}
	if u.texts.add(e.String()) {
		u.list = append(u.list, e)
	}
}

// filterOperandsInPlace is the number of a filter's OR operands, and of its
// top-level conjuncts, restrict holds in place before it allocates.
const filterOperandsInPlace = 8

// smallSetSize is the most elements a smallSet scans; a larger one is
// indexed in a map. Most queries read a handful of fields, for which the
// scan allocates less than the map.
const smallSetSize = 8

// smallSet is a set that scans its elements while they are few, held in
// place, and indexes them once they are many, so that a query reading many
// fields costs each a lookup and one reading few allocates nothing.
type smallSet[K comparable] struct {
	few   [smallSetSize]K
	n     int
	index map[K]struct{}
}

func (s *smallSet[K]) empty() bool { return s.size() == 0 }

func (s *smallSet[K]) has(k K) bool {
	if s.index != nil {
		_, ok := s.index[k]
		return ok
	}
	return slices.Contains(s.few[:s.n], k)
}

// add adds k and reports whether it was not in the set already.
func (s *smallSet[K]) add(k K) bool {
	if s.has(k) {
		return false
	}
	switch {
	case s.index != nil:
		s.index[k] = struct{}{}
	case s.n < smallSetSize:
		s.few[s.n] = k
		s.n++
	default:
		s.index = make(map[K]struct{}, 2*smallSetSize)
		for _, x := range s.few {
			s.index[x] = struct{}{}
		}
		s.index[k] = struct{}{}
		s.few, s.n = [smallSetSize]K{}, 0
	}
	return true
}

// each calls f for each element until f returns true, and reports whether
// it did.
func (s *smallSet[K]) each(f func(K) bool) bool {
	if s.index != nil {
		for k := range s.index {
			if f(k) {
				return true
			}
		}
		return false
	}
	return slices.ContainsFunc(s.few[:s.n], f)
}

// size is the number of elements.
func (s *smallSet[K]) size() int { return s.n + len(s.index) }

// sharedColumnGroups returns a group per attribute the request reads from
// its scope's shared key and value columns: the attribute carried with a
// value satisfying one of the scope's predicates, or carried at all when the
// scope reads an attribute with no predicate. An absence test is read apart
// (a nil-value iterator of its own), as a group of its own. An unscoped
// attribute is read from both the span's and the resource's columns, as an
// attribute of each.
func sharedColumnGroups(conds []traceql.FetchCondition) []fetchGroup {
	type pool struct {
		scope traceql.AttributeScope
		names []string
		named smallSet[string]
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
	var groups []fetchGroup
	for _, c := range conds {
		if ownColumn(c.Attribute) || c.Attribute.Parent {
			continue
		}
		if c.Op == traceql.OpNotExists {
			groups = append(groups, fetchGroup{parts: []traceql.FieldExpression{fetchConditionPredicate(c, c.Attribute)}})
			continue
		}
		scopes := []traceql.AttributeScope{c.Attribute.Scope}
		if unscopedAttribute(c.Attribute) {
			scopes = []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource}
		}
		for _, scope := range scopes {
			p := poolOf(scope)
			if p.named.add(c.Attribute.Name) {
				p.names = append(p.names, c.Attribute.Name)
			}
			p.conds = append(p.conds, c)
		}
	}
	for _, p := range pools {
		presence := slices.ContainsFunc(p.conds, func(c traceql.FetchCondition) bool {
			return c.Op == traceql.OpNone || c.Op == traceql.OpExists
		})
		for _, name := range p.names {
			a := traceql.NewScopedAttribute(p.scope, false, name)
			if presence {
				groups = append(groups, fetchGroup{parts: []traceql.FieldExpression{presenceOf(a)}})
				continue
			}
			var g uniqueExprs
			for _, c := range p.conds {
				g.add(fetchConditionPredicate(c, a))
			}
			groups = append(groups, fetchGroup{parts: g.list})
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

// unscopedAttribute reports whether a is an attribute with no scope
// (`.foo`), which the storage layer matches on either the span or its
// resource and which clears AllConditions.
func unscopedAttribute(a traceql.Attribute) bool {
	return a.Unscoped() && !a.Parent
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
// condition reads, nothing is selected beyond the conditions, and both passes
// read intrinsics only. Tempo also skips a first pass of one condition of
// any kind once the second pass moves into it, but the second pass always
// reads the span start time, so a first pass of one non-intrinsic condition
// never is one condition then.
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
	conds := append(slices.Clip(req.Conditions), req.SecondPass...)
	return !slices.ContainsFunc(conds, func(c traceql.FetchCondition) bool { return c.Attribute.Intrinsic == traceql.IntrinsicNone })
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
	// Each conjunct's OR operands, in one slice, and the end of each
	// conjunct's.
	var operandsBuf [filterOperandsInPlace]filterOperand
	operands := operandsBuf[:0]
	var endsBuf [filterOperandsInPlace]int
	ends := endsBuf[:0]
	for _, x := range conjuncts {
		for _, d := range orOperands(x) {
			operands = append(operands, filterOperand{expr: d})
		}
		ends = append(ends, len(operands))
	}
	var parts []traceql.FieldExpression
	for _, g := range r.groups {
		index := indexParts(g.parts)
		if !requires(operands, ends, &index) {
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
// every part appears. It indexes the groups' sole parts (r.sole) the first
// time it needs them.
func (r *fetchRestriction) contradicts(x traceql.FieldExpression) bool {
	x = withoutDoubleNegation(x)
	if !r.all {
		operand, ok := asUnaryNot(x)
		if !ok {
			return false
		}
		var disjuncts smallSet[string]
		for _, d := range orOperands(withoutDoubleNegation(operand)) {
			t := conditionTexts(d)
			disjuncts.add(t.text)
			if t.swapped != "" {
				disjuncts.add(t.swapped)
			}
		}
		return !slices.ContainsFunc(r.groups[0].parts, func(p traceql.FieldExpression) bool {
			return !disjuncts.has(p.String())
		})
	}
	implied := func(c traceql.FieldExpression) bool {
		if !r.soleIndexed {
			for _, g := range r.groups {
				if len(g.parts) == 1 {
					r.sole.add(g.parts[0].String())
				}
			}
			r.soleIndexed = true
		}
		return conditionTexts(c).in(&r.sole)
	}
	if b, ok := x.(*traceql.BinaryOperation); ok &&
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

// requires reports whether a filter whose top-level conjuncts' OR operands
// are operands, each conjunct's ending at its entry of ends, selects only
// spans satisfying one of the indexed parts: some conjunct's every OR
// operand selects only spans satisfying one of them
// (filterOperand.selectsWithinAny).
func requires(operands []filterOperand, ends []int, index *partsIndex) bool {
	start := 0
	for _, end := range ends {
		every := true
		for j := start; j < end && every; j++ {
			every = operands[j].selectsWithinAny(index)
		}
		if every {
			return true
		}
		start = end
	}
	return false
}

// partsIndex is a restriction group's parts, indexed for selectsWithin: the
// text of each part, and the fields whose presence is a part.
type partsIndex struct {
	texts    smallSet[string]
	presence smallSet[fieldKey]
}

func indexParts(parts []traceql.FieldExpression) partsIndex {
	var index partsIndex
	for _, p := range parts {
		index.texts.add(p.String())
		if u, ok := p.(traceql.UnaryOperation); ok && u.Op == traceql.OpExists {
			if a, ok := u.Expression.(traceql.Attribute); ok {
				index.presence.add(fieldKeyOf(a))
			}
		}
	}
	return index
}

// presents reports whether the presence of one of fields is a part.
func (index *partsIndex) presents(fields *smallSet[fieldKey]) bool {
	if index.presence.size() <= fields.size() {
		return index.presence.each(fields.has)
	}
	return fields.each(index.presence.has)
}

// filterOperand is an OR operand of a filter's top-level conjunct, read once
// for every group it is tested against (selectsWithinAny), as far as the
// groups need.
type filterOperand struct {
	expr traceql.FieldExpression
	// within is the operand as itself, read once read is set.
	within filterRead
	read   bool
	// comparison is set once unscoped and scoped are: when the operand
	// compares an unscoped attribute, the name of each it reads, and the
	// comparison read on the span's attributes and on its resource's.
	comparison bool
	unscoped   smallSet[string]
	scoped     []filterRead
}

// filterRead is what selectsWithin reads of a filter operand: the texts of
// the conditions it is (conditionTexts), and the fields whose presence it
// requires: the attribute it reads as a boolean, or those a comparison
// reads.
type filterRead struct {
	texts  conditionText
	fields smallSet[fieldKey]
}

func filterReadOf(d traceql.FieldExpression) filterRead {
	d = withoutDoubleNegation(d)
	r := filterRead{texts: conditionTexts(d)}
	if attr, ok := d.(traceql.Attribute); ok {
		r.fields.add(fieldKeyOf(attr))
		return r
	}
	b, ok := d.(*traceql.BinaryOperation)
	if !ok || !comparisonOperator(b.Op) {
		return r
	}
	for _, operand := range []traceql.FieldExpression{b.LHS, b.RHS} {
		walkAttributeReads(operand, func(a traceql.Attribute) { r.fields.add(fieldKeyOf(a)) })
	}
	return r
}

// readComparison sets the operand's unscoped and scoped reads.
func (o *filterOperand) readComparison() {
	o.comparison = true
	b, ok := withoutDoubleNegation(o.expr).(*traceql.BinaryOperation)
	if !ok || !comparisonOperator(b.Op) {
		return
	}
	for _, a := range unscopedReads(b) {
		o.unscoped.add(a.Name)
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
	if span.String() != b.String() {
		o.scoped = []filterRead{filterReadOf(span), filterReadOf(resource)}
	}
}

// selectsWithinAny reports whether every span the filter operand selects
// satisfies one of the indexed parts: one part holds every such span
// (selectsWithin), or the operand compares an unscoped attribute, which a
// span resolves on itself or on its resource, and on each of the two either
// its presence or the comparison holds within one of the parts.
func (o *filterOperand) selectsWithinAny(index *partsIndex) bool {
	if !o.read {
		o.within, o.read = filterReadOf(o.expr), true
	}
	if o.within.selectsWithin(index) {
		return true
	}
	if !o.comparison {
		o.readComparison()
	}
	resolvedOnBoth := index.presence.each(func(k fieldKey) bool {
		return k.scope == traceql.AttributeScopeSpan && !k.parent && k.intrinsic == traceql.IntrinsicNone && o.unscoped.has(k.name) &&
			index.presence.has(fieldKey{name: k.name, scope: traceql.AttributeScopeResource})
	})
	if resolvedOnBoth {
		return true
	}
	return len(o.scoped) > 0 && o.scoped[0].selectsWithin(index) && o.scoped[1].selectsWithin(index)
}

// selectsWithin reports whether every span the filter operand selects
// satisfies one of the indexed parts: the operand is a part
// (conditionTexts), or a part is an attribute's presence and the operand is
// that attribute read as a boolean, or a comparison reading it. A comparison
// with an absent attribute is false in Tempo (BinaryOperation.execute
// answers StaticFalse for operands of mismatched types), so it selects only
// spans that carry the attribute.
func (r *filterRead) selectsWithin(index *partsIndex) bool {
	return r.texts.in(&index.texts) || index.presents(&r.fields)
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
			if isArithmeticTraceQLOp(x.Op) {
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

// walkAttributeReads calls read for each attribute the value expression e
// reads, as itself or as an operand of arithmetic: a value that is absent
// when the attribute is.
func walkAttributeReads(e traceql.FieldExpression, read func(traceql.Attribute)) {
	switch x := e.(type) {
	case traceql.Attribute:
		read(x)
	case *traceql.BinaryOperation:
		if isArithmeticTraceQLOp(x.Op) {
			walkAttributeReads(x.LHS, read)
			walkAttributeReads(x.RHS, read)
		}
	case traceql.UnaryOperation:
		if x.Op == traceql.OpSub {
			walkAttributeReads(x.Expression, read)
		}
	}
}

// conditionTexts are the texts of the fetch condition predicates whose
// spans the filter conjunct x selects: x as written, up to pairs of
// negations, and an equality or inequality with its operands swapped, which
// the fetch layer reads with the attribute first.
func conditionTexts(x traceql.FieldExpression) conditionText {
	x = withoutDoubleNegation(x)
	t := conditionText{text: x.String()}
	if b, ok := x.(*traceql.BinaryOperation); ok && (b.Op == traceql.OpEqual || b.Op == traceql.OpNotEqual) {
		t.swapped = (&traceql.BinaryOperation{Op: b.Op, LHS: b.RHS, RHS: b.LHS}).String()
	}
	return t
}

// conditionText is the text of a filter conjunct as written, and of an
// equality or inequality with its operands swapped, or "".
type conditionText struct {
	text, swapped string
}

// in reports whether one of the texts is in set.
func (t conditionText) in(set *smallSet[string]) bool {
	return set.has(t.text) || (t.swapped != "" && set.has(t.swapped))
}

// topLevelConjuncts flattens the logical AND tree rooted at e into its
// non-AND operands, left to right.
func topLevelConjuncts(e traceql.FieldExpression) []traceql.FieldExpression {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || b.Op != traceql.OpAnd {
		return []traceql.FieldExpression{e}
	}
	return append(topLevelConjuncts(b.LHS), topLevelConjuncts(b.RHS)...)
}

// orOperands flattens the logical OR tree rooted at e into its non-OR
// operands, left to right.
func orOperands(e traceql.FieldExpression) []traceql.FieldExpression {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || b.Op != traceql.OpOr {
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
