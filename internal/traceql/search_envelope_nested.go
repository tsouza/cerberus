// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"
	"strings"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// An event or link field reads one value per element of its Nested column
// (Events, Links), and reference Tempo returns one of them on a search span.
// Its vParquet4 storage layer loads, pass by pass, the value of each element
// that satisfies one of the field's conditions of that pass, for an
// attribute one of its scope's pooled conditions of that pass (poolsOf), and
// appends the second pass's values after the first's; asTraceSearchMetadata
// returns span.AllAttributes(), where the last value loaded for a field wins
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
	// condition on a span or element that lacks the attribute (nilLoaded,
	// nestedReader.loads): vParquet4 reads the missing key as the string
	// "nil".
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
}

// field returns how an element of r holds a, an event or link field.
func (r *nestedReader) field(a traceql.Attribute) nestedField {
	switch a.Intrinsic {
	case traceql.IntrinsicEventName:
		v := r.elementOf(eventName)
		return nestedField{sub: eventName, value: v, text: v}
	case traceql.IntrinsicLinkTraceID:
		v := r.elementOf(linkTraceID)
		return nestedField{sub: linkTraceID, value: v, text: &chplan.FuncCall{
			Fn: chplan.FnRegexReplaceFirst, Args: []chplan.Expr{v, &chplan.LitString{V: linkTraceIDLeadingZeros}, &chplan.LitString{V: ""}},
		}}
	case traceql.IntrinsicLinkSpanID:
		v := r.elementOf(linkSpanID)
		return nestedField{sub: linkSpanID, value: v, text: v}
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
	if unparsedLinkID(c) {
		return &chplan.LitBool{V: true}, nil
	}
	cmp, err := elementComparison(c.Op, f.value, c.Operand, f.has != nil)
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
// lowerNestedIntrinsicBinary, lowerNestedArrayFold), with the array operators
// the parser folds an `||` of `=` or `=~`, or an `&&` of `!=` or `!~`, into.
// text is true for a value an attribute map holds, whose folded elements
// compare as text.
func elementComparison(op traceql.Operator, value chplan.Expr, operand traceql.Static, text bool) (chplan.Expr, error) {
	switch op {
	case traceql.OpIn, traceql.OpNotIn, traceql.OpRegexMatchAny, traceql.OpRegexMatchNone:
		elems, err := lowerStaticArray(operand)
		if err != nil {
			return nil, err
		}
		if text {
			elems = literalTexts(elems)
		}
		elemOp, combine := foldElementOps(op)
		var tree chplan.Expr
		for _, e := range elems {
			cmp := &chplan.Binary{Op: elemOp, Left: chplan.CloneExpr(value), Right: e}
			if tree == nil {
				tree = cmp
				continue
			}
			tree = &chplan.Binary{Op: combine, Left: tree, Right: cmp}
		}
		if tree == nil {
			// An empty set: no element is in it, every element is outside it.
			return &chplan.LitBool{V: combine == chplan.OpAnd}, nil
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

// unparsedLinkID reports whether c compares link:traceID or link:spanID with
// a literal reference Tempo cannot read as an ID. createBytesPredicate then
// builds no predicate, so the fetch loads the field from every element and
// from a span without links.
func unparsedLinkID(c traceql.FetchCondition) bool {
	span := c.Attribute.Intrinsic == traceql.IntrinsicLinkSpanID
	if !span && c.Attribute.Intrinsic != traceql.IntrinsicLinkTraceID {
		return false
	}
	switch c.Op {
	case traceql.OpNone, traceql.OpExists, traceql.OpNotExists:
		return false
	}
	ids := []string{c.Operand.EncodeToString(false)}
	if strs, ok := c.Operand.StringArray(); ok {
		ids = strs
	}
	for _, id := range ids {
		if !tempoLinkID(id, span) {
			return true
		}
	}
	return false
}

// Byte lengths of a span ID and a trace ID.
const (
	spanIDBytes  = 8
	traceIDBytes = 16
)

// tempoLinkID reports whether reference Tempo reads id as a span ID (span)
// or a trace ID: hex digits only, once a span ID's leading zeros are
// stripped, and no longer than the ID (util.HexStringToSpanID,
// util.HexStringToTraceID).
func tempoLinkID(id string, span bool) bool {
	if span {
		id = strings.TrimLeft(id, "0")
	}
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	size := (len(id) + 1) / 2
	if span {
		return size <= spanIDBytes
	}
	return size <= traceIDBytes
}

// loadsAbsent reports whether c loads its intrinsic's absent value
// (nestedField.absent) from a span without elements: a condition with no
// predicate, a not-in predicate (StringNotInPredicate, ByteNotInPredicate),
// which keeps the empty row, or a link ID literal Tempo cannot read.
func loadsAbsent(c traceql.FetchCondition) bool {
	if _, hasAbsent := nestedIntrinsicAbsent(c.Attribute); !hasAbsent {
		return false
	}
	return c.Op == traceql.OpNone || c.Op == traceql.OpNotIn || unparsedLinkID(c)
}

// nestedIntrinsicAbsent returns the value reference Tempo returns for the
// event or link intrinsic a on a span without elements: event:name and
// link:traceID render the empty ID as "", link:spanID pads it to sixteen
// zeros (util.SpanIDToHexString). ok is false for any other field.
func nestedIntrinsicAbsent(a traceql.Attribute) (string, bool) {
	switch a.Intrinsic {
	case traceql.IntrinsicEventName, traceql.IntrinsicLinkTraceID:
		return "", true
	case traceql.IntrinsicLinkSpanID:
		return absentLinkSpanID, true
	}
	return "", false
}

// sameElementPredicate is the predicate an element satisfies when vParquet4
// joins it under the first pass's AllConditions: each intrinsic condition,
// and each `= nil` condition, holds on it, and each attribute the other
// conditions name loads from it. Those conditions are the scope's pooled
// conditions of the first pass, whose iterator loads an attribute's value
// when it satisfies any of their predicates (poolLoads), and the element
// must load every attribute they name (minAttributes), while each intrinsic
// and each `= nil` condition is an iterator of its own.
func (r *nestedReader) sameElementPredicate(conds []traceql.FetchCondition) (chplan.Expr, error) {
	var out chplan.Expr
	var pool []traceql.FetchCondition
	var attrs []traceql.Attribute
	for _, c := range conds {
		if scope, ok := pooledScope(c.Attribute); ok && pooledCondition(c, scope) {
			pool = append(pool, c)
			if !slices.ContainsFunc(attrs, c.Attribute.SameField) {
				attrs = append(attrs, c.Attribute)
			}
			continue
		}
		holds, err := r.loads(c)
		if err != nil {
			return nil, err
		}
		out = conjoin(out, holds)
	}
	for _, a := range attrs {
		holds, err := r.poolLoads(a, pool)
		if err != nil {
			return nil, err
		}
		out = conjoin(out, holds)
	}
	return out, nil
}

// poolLoads is the predicate under which an element of r loads a, an event
// or link attribute, for its scope's pooled conditions pool: the element
// carries a, and its value satisfies one of their predicates, or one of
// them has none (poolUnfiltered).
func (r *nestedReader) poolLoads(a traceql.Attribute, pool []traceql.FetchCondition) (chplan.Expr, error) {
	f := r.field(a)
	if poolUnfiltered(pool) {
		return f.has, nil
	}
	var satisfied chplan.Expr
	for _, c := range pool {
		cmp, err := elementComparison(c.Op, chplan.CloneExpr(f.value), c.Operand, true)
		if err != nil {
			return nil, err
		}
		satisfied = disjoin(satisfied, cmp)
	}
	return conjoin(f.has, satisfied), nil
}

// nestedFieldText is the text decorateSpans projects for a, an event or link
// field, on a span row: valueText of the value the last element that loads
// it holds, the second pass's elements after the first's, or "" when no
// element loads it. ok is false when the schema has no column for a's
// scope.
//
// The first pass loads from the elements that satisfy a.sameElement
// (sameElementPredicate), the second from every element. A span without
// elements is one empty row to the fetch: it returns an intrinsic's absent
// value (nestedIntrinsicAbsent) when one of the field's conditions of a pass
// loads it (loadsAbsent), and the first pass's restriction keeps the empty
// row only when every condition in it loads the absent value too.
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
	sameElement, err := r.sameElementPredicate(a.sameElement)
	if err != nil {
		return nil, false, err
	}
	loaded := valueText(f.text, GroupValueString)
	if f.has != nil && loadsNil(a) {
		loaded = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			chplan.CloneExpr(f.has), loaded, &chplan.LitString{V: AttributeValuePresent + nestedNilText},
		}}
	}
	var bodies []chplan.Expr
	absentLoaded := false
	for pass, second := range []bool{false, true} {
		var when chplan.Expr
		if pool := a.pools[pass]; pool != nil {
			holds, err := r.poolLoads(a.attr, pool)
			if err != nil {
				return nil, false, err
			}
			when = holds
		}
		for _, c := range a.conds {
			if c.SecondPass != second || (a.pools[pass] != nil && pooledCondition(c, scope)) {
				continue
			}
			holds, err := r.loads(c)
			if err != nil {
				return nil, false, err
			}
			when = disjoin(when, holds)
			emptyRowKept := second || !slices.ContainsFunc(a.sameElement, func(c traceql.FetchCondition) bool { return !loadsAbsent(c) })
			absentLoaded = absentLoaded || (loadsAbsent(c) && emptyRowKept)
		}
		if when == nil {
			continue
		}
		if !second && sameElement != nil {
			when = conjoin(chplan.CloneExpr(sameElement), when)
		}
		body := chplan.CloneExpr(loaded)
		if lit, always := when.(*chplan.LitBool); !always || !lit.V {
			body = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{when, body, &chplan.LitString{V: ""}}}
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
	if absent, ok := nestedIntrinsicAbsent(a.attr); ok && absentLoaded {
		none := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{r.array(f.sub)}}, Right: &chplan.LitInt{V: 0}}
		text = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{none, &chplan.LitString{V: AttributeValuePresent + absent}, text}}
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
