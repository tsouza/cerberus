// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// An event or link field reads one value per element of its Nested column
// (Events, Links), and reference Tempo returns one of them on a search span.
// Its vParquet4 storage layer loads, pass by pass, the value of each element
// that satisfies one of the field's conditions of that pass, and appends the
// second pass's values after the first's; asTraceSearchMetadata returns
// span.AllAttributes(), where the last value loaded for a field wins
// (tempodb/encoding/vparquet4/block_traceql.go: eventCollector,
// linkCollector, AllAttributes). The span row computes that value with the
// array functions below, one lambda over the Nested sub-columns per pass.
const (
	// nestedParamPrefix starts the lambda parameter that binds an element's
	// value in one Nested sub-column: the prefix, then the sub-column.
	nestedParamPrefix = "x_"
	// nestedTextParam binds one element text in the filter that keeps the
	// texts of the loaded elements.
	nestedTextParam = "t"
	// lastElement is arrayElement's index of an array's last element.
	lastElement = -1
	// nestedNilText is the value reference Tempo loads for an `= nil`
	// condition on an element that carries attributes but not this one:
	// vParquet4 reads the element's missing key as the string "nil".
	nestedNilText = "nil"
	// linkTraceIDLeadingZeros matches the leading zeros reference Tempo
	// strips from a link's trace ID (util.TraceIDToHexString).
	linkTraceIDLeadingZeros = "^0+"
	// absentLinkSpanID is the span ID reference Tempo renders for a span
	// without links: util.SpanIDToHexString pads the empty ID to 16 zeros.
	absentLinkSpanID = "0000000000000000"
)

// Nested sub-columns of the OTel-ClickHouse Events and Links columns.
const (
	nestedAttributes = "Attributes"
	eventName        = "Name"
	linkTraceID      = "TraceId"
	linkSpanID       = "SpanId"
)

// nestedScopeOf reports the scope of the Nested column a field lives in: the
// event scope for an event attribute and event:name, the link scope for a
// link attribute, link:traceID and link:spanID. ok is false for any other
// field.
func nestedScopeOf(a traceql.Attribute) (traceql.AttributeScope, bool) {
	switch a.Intrinsic {
	case traceql.IntrinsicEventName:
		return traceql.AttributeScopeEvent, true
	case traceql.IntrinsicLinkTraceID, traceql.IntrinsicLinkSpanID:
		return traceql.AttributeScopeLink, true
	case traceql.IntrinsicNone:
		if !a.Parent && (a.Scope == traceql.AttributeScopeEvent || a.Scope == traceql.AttributeScopeLink) {
			return a.Scope, true
		}
	}
	return traceql.AttributeScopeNone, false
}

// mingledCondition reports whether vParquet4 reads a's condition at both the
// span and the resource level: an unscoped attribute, or an intrinsic its
// column table gives no scope. Such a condition clears the first pass's
// AllConditions (createAllIterator, categorizeConditions).
func mingledCondition(a traceql.Attribute) bool {
	if a.Scope != traceql.AttributeScopeNone {
		return false
	}
	switch a.Intrinsic {
	case traceql.IntrinsicNone, traceql.IntrinsicChildCount, traceql.IntrinsicParent:
		return true
	}
	return false
}

// sameElementConditions returns, for each Nested scope, the first-pass
// conditions on that scope's fields. Under the first pass's AllConditions
// vParquet4 joins an event's or a link's conditions at the element, so the
// first pass loads values only from elements that satisfy all of them
// (createEventIterator, createLinkIterator). The map is empty when the first
// pass does not run under AllConditions.
func sameElementConditions(expr *traceql.RootExpr, conds []traceql.FetchCondition) map[traceql.AttributeScope][]traceql.FetchCondition {
	out := map[traceql.AttributeScope][]traceql.FetchCondition{}
	if !expr.FetchAllConditions() {
		return out
	}
	for _, c := range conds {
		if !c.SecondPass && mingledCondition(c.Attribute) {
			return map[traceql.AttributeScope][]traceql.FetchCondition{}
		}
	}
	for _, c := range conds {
		if scope, ok := nestedScopeOf(c.Attribute); ok && !c.SecondPass {
			out[scope] = append(out[scope], c)
		}
	}
	return out
}

// nestedReader builds expressions over the elements of one Nested column:
// each reads its element through the lambda parameters of the sub-columns it
// names.
type nestedReader struct {
	column string
	used   []string
}

// elementOf returns the parameter that binds an element's value in sub.
func (r *nestedReader) elementOf(sub string) chplan.Expr {
	if !slices.Contains(r.used, sub) {
		r.used = append(r.used, sub)
	}
	return &chplan.BareIdent{Name: nestedParamPrefix + sub}
}

// array is the Nested sub-column sub of the span row.
func (r *nestedReader) array(sub string) chplan.Expr {
	return &chplan.ColumnRef{Name: r.column + "." + sub}
}

// mapElements is body evaluated for each element, over every sub-column the
// reader's expressions read.
func (r *nestedReader) mapElements(body chplan.Expr) chplan.Expr {
	lambda := &chplan.Lambda{}
	args := []chplan.Expr{lambda}
	for _, sub := range r.used {
		lambda.Params = append(lambda.Params, nestedParamPrefix+sub)
		args = append(args, r.array(sub))
	}
	lambda.Body = body
	return &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: args}
}

// nestedField is one event or link field as an element holds it.
type nestedField struct {
	// sub is the sub-column the field reads.
	sub string
	// has holds on an element that carries the field; nil for an intrinsic,
	// which every element carries.
	has chplan.Expr
	// value is the element's value as a condition compares it, and text the
	// value reference Tempo returns.
	value, text chplan.Expr
	// absent, set for an intrinsic, is the value reference Tempo returns
	// for it on a span without elements, which a condition with no
	// predicate loads.
	absent *string
}

// field returns how an element of r holds a, an event or link field.
func (r *nestedReader) field(a traceql.Attribute) nestedField {
	switch a.Intrinsic {
	case traceql.IntrinsicEventName:
		empty := ""
		v := r.elementOf(eventName)
		return nestedField{sub: eventName, value: v, text: v, absent: &empty}
	case traceql.IntrinsicLinkTraceID:
		empty := ""
		v := r.elementOf(linkTraceID)
		return nestedField{sub: linkTraceID, value: v, absent: &empty, text: &chplan.FuncCall{
			Fn: chplan.FnRegexReplaceFirst, Args: []chplan.Expr{v, &chplan.LitString{V: linkTraceIDLeadingZeros}, &chplan.LitString{V: ""}},
		}}
	case traceql.IntrinsicLinkSpanID:
		zeros := absentLinkSpanID
		v := r.elementOf(linkSpanID)
		return nestedField{sub: linkSpanID, value: v, text: v, absent: &zeros}
	}
	attrs := r.elementOf(nestedAttributes)
	v := &chplan.Subscript{Container: attrs, Key: &chplan.LitString{V: a.Name}}
	return nestedField{
		sub:   nestedAttributes,
		has:   &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{chplan.CloneExpr(attrs), &chplan.LitString{V: a.Name}}},
		value: v,
		text:  chplan.CloneExpr(v),
	}
}

// loads is the predicate under which an element of r loads c's field for
// c: the element carries the field, and its value satisfies c's comparison
// when c has one. An `= nil` condition loads nestedNilText from an element
// that carries attributes but not this one.
func (r *nestedReader) loads(c traceql.FetchCondition) (chplan.Expr, error) {
	f := r.field(c.Attribute)
	switch c.Op {
	case traceql.OpNone, traceql.OpExists:
		if f.has == nil {
			return &chplan.LitBool{V: true}, nil
		}
		return f.has, nil
	case traceql.OpNotExists:
		if f.has == nil {
			return &chplan.LitBool{V: false}, nil
		}
		keys := &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{r.elementOf(nestedAttributes)}},
		}}
		return conjoin(&chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{f.has}},
			&chplan.Binary{Op: chplan.OpGt, Left: keys, Right: &chplan.LitInt{V: 0}}), nil
	}
	cmp, err := elementComparison(c.Op, f.value, c.Operand)
	if err != nil {
		return nil, err
	}
	if f.has == nil {
		return cmp, nil
	}
	return conjoin(f.has, cmp), nil
}

// elementComparison compares an element's value with operand under op, as
// the event and link spanset filters compare it (lowerNestedAttrBinary,
// lowerNestedIntrinsicBinary), with the array operators the parser folds an
// `||` of `=` or `=~`, or an `&&` of `!=` or `!~`, into.
func elementComparison(op traceql.Operator, value chplan.Expr, operand traceql.Static) (chplan.Expr, error) {
	switch op {
	case traceql.OpIn, traceql.OpNotIn, traceql.OpRegexMatchAny, traceql.OpRegexMatchNone:
		elems, err := lowerStaticArray(operand)
		if err != nil {
			return nil, err
		}
		switch op {
		case traceql.OpIn:
			return &chplan.InList{Left: value, List: elems}, nil
		case traceql.OpNotIn:
			return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{&chplan.InList{Left: value, List: elems}}}, nil
		}
		elemOp, combine := chplan.OpMatch, chplan.OpOr
		if op == traceql.OpRegexMatchNone {
			elemOp, combine = chplan.OpNotMatch, chplan.OpAnd
		}
		var tree chplan.Expr = &chplan.LitBool{V: op == traceql.OpRegexMatchNone}
		for i, e := range elems {
			cmp := &chplan.Binary{Op: elemOp, Left: chplan.CloneExpr(value), Right: e}
			if i == 0 {
				tree = cmp
				continue
			}
			tree = &chplan.Binary{Op: combine, Left: tree, Right: cmp}
		}
		return tree, nil
	}
	cop, err := mapBinaryOp(op)
	if err != nil {
		return nil, err
	}
	rhs, err := lowerStatic(operand)
	if err != nil {
		return nil, err
	}
	return &chplan.Binary{Op: cop, Left: value, Right: rhs}, nil
}

// nestedFieldText is the text decorateSpans projects for a, an event or link
// field, on a span row: valueText of the value the last element that loads
// it holds, the second pass's elements after the first's, or "" when no
// element loads it. ok is false when the schema has no column for a's
// scope.
//
// The first pass loads from the elements that satisfy every condition in
// a.sameElement, the second from every element. A span without elements
// returns an intrinsic's absent value when a condition reads it with no
// predicate in a pass that reads every element.
func nestedFieldText(a spanAttribute, s schema.Traces) (chplan.Expr, bool, error) {
	scope, _ := nestedScopeOf(a.attr)
	column := s.EventsColumn
	if scope == traceql.AttributeScopeLink {
		column = s.LinksColumn
	}
	if column == "" {
		return nil, false, nil
	}
	r := &nestedReader{column: column}
	f := r.field(a.attr)
	var sameElement chplan.Expr
	for _, c := range a.sameElement {
		holds, err := r.loads(c)
		if err != nil {
			return nil, false, err
		}
		sameElement = conjoin(sameElement, holds)
	}
	loaded := valueText(f.text, GroupValueString)
	if f.has != nil && slices.ContainsFunc(a.conds, func(c traceql.FetchCondition) bool { return c.Op == traceql.OpNotExists }) {
		loaded = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			chplan.CloneExpr(f.has), loaded, &chplan.LitString{V: AttributeValuePresent + nestedNilText},
		}}
	}
	var bodies []chplan.Expr
	absentLoaded := false
	for _, second := range []bool{false, true} {
		// An element of the first pass's restricted set satisfies every
		// first-pass condition on a's scope, a's own among them, so the set
		// alone decides which of its elements load a.
		restricted := !second && sameElement != nil
		var when chplan.Expr
		for _, c := range a.conds {
			if c.SecondPass != second {
				continue
			}
			holds, err := r.loads(c)
			if err != nil {
				return nil, false, err
			}
			if restricted {
				holds = sameElement
			}
			when = disjoin(when, holds)
			absentLoaded = absentLoaded || (c.Op == traceql.OpNone && !restricted)
			if restricted {
				break
			}
		}
		if when == nil {
			continue
		}
		body := chplan.CloneExpr(loaded)
		if lit, always := when.(*chplan.LitBool); !always || !lit.V {
			body = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
				chplan.CloneExpr(when), body, &chplan.LitString{V: ""},
			}}
		}
		bodies = append(bodies, body)
	}
	// Every condition belongs to one of the two passes, so bodies holds one
	// or two element maps; arrayConcat appends the second pass's after the
	// first's.
	texts := make([]chplan.Expr, len(bodies))
	for i, body := range bodies {
		texts[i] = r.mapElements(body)
	}
	all := &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: texts}
	kept := &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{nestedTextParam}, Body: &chplan.Binary{
			Op: chplan.OpNe, Left: &chplan.BareIdent{Name: nestedTextParam}, Right: &chplan.LitString{V: ""},
		}},
		all,
	}}
	text := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{kept, &chplan.LitInt{V: lastElement}}})
	if f.absent != nil && absentLoaded {
		none := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{r.array(f.sub)}}, Right: &chplan.LitInt{V: 0}}
		text = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{none, &chplan.LitString{V: AttributeValuePresent + *f.absent}, text}}
	}
	return text, true, nil
}

// uncarriedNestedColumns returns the Nested sub-columns the event and link
// fields in attrs read that rows of type row do not carry: on a closed row
// type, the narrow span envelope of a structural relation or a spanset
// operation (structuralExtraProjectionColumns), which names none of them.
func uncarriedNestedColumns(attrs []spanAttribute, row chplan.Schema, s schema.Traces) []string {
	if row.Open {
		return nil
	}
	var cols []string
	for _, a := range attrs {
		if _, nested := nestedScopeOf(a.attr); !nested {
			continue
		}
		text, ok, err := nestedFieldText(a, s)
		if err != nil || !ok {
			continue
		}
		chplan.InspectExpr(text, func(e chplan.Expr) bool {
			if ref, isRef := e.(*chplan.ColumnRef); isRef && !slices.Contains(cols, ref.Name) {
				if _, has := row.ByName(ref.Name); !has {
					cols = append(cols, ref.Name)
				}
			}
			return true
		})
	}
	return cols
}

// carrySpanColumns returns a copy of spans whose narrow span envelopes, the
// structural joins' and the set-operation arms' (narrowSpanProjection),
// carry cols after their own columns, so every arm of a positional UNION
// still lines up with the others.
func carrySpanColumns(spans chplan.Node, cols []string, s schema.Traces) chplan.Node {
	out := chplan.CloneNode(spans)
	chplan.Walk(out, func(n chplan.Node) bool {
		switch v := n.(type) {
		case *chplan.StructuralJoin:
			if len(v.ExtraProjectionColumns) > 0 {
				v.ExtraProjectionColumns = append(v.ExtraProjectionColumns, cols...)
			}
		case *chplan.Project:
			if isNarrowSpanProjection(v, s) {
				for _, c := range cols {
					v.Projections = append(v.Projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: c}})
				}
			}
		}
		return true
	})
	return out
}
