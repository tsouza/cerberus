// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// The /api/search envelope reads a search's answer off span rows
// decorateSpans projects: each span's identity, the attributes reference
// Tempo returns on the span, and the attributes it gives the spanset the span
// belongs to. Every attribute is one projection whose alias names it and
// whose value is its text (valueText), or an entry, keyed by that alias, of
// its scope's map projection (SpanAttributeMapAliasPrefix).
const (
	// SpanAttributeAliasPrefix starts the alias of a span attribute. An
	// AttributeLabel follows: the attribute's position among the span
	// attributes, its GroupValueKind and its response key (reference Tempo
	// keys a span attribute by Attribute.Name).
	SpanAttributeAliasPrefix = "__cerberus_attr:"
	// SpansetAttributeAliasPrefix starts the alias of a spanset attribute: a
	// by() stage's key (GroupOperation.evaluate) or a spanset aggregate's
	// value (Aggregate.evaluate). An AttributeLabel follows: the attribute's
	// position in stage order, its GroupValueKind and its name
	// (`by(span.rpc.method)`, `count()`). The envelope splits each trace's
	// spans into one spanset per distinct combination of these values and
	// gives each spanset the attributes in stage order.
	SpansetAttributeAliasPrefix = "__cerberus_spanset:"
	// SpanNameAlias is the alias of the span name, which reference Tempo
	// returns in tempopb.Span.Name rather than as an attribute.
	SpanNameAlias = "__cerberus_name"
	// AttributeValuePresent leads the text of every value a span or spanset
	// has (valueText); a value it does not have is the empty text.
	AttributeValuePresent = "="
)

// spansetAttrColumnPrefix starts the column a spanset aggregate's per-trace
// lookup carries its values under (aggregateAttr). It names no spans-table
// column and no other lookup's column.
const spansetAttrColumnPrefix = "_cerb_spanset_attr_"

// attributeLabelSeparator separates the parts of an AttributeLabel.
const attributeLabelSeparator = ":"

// AttributeLabel is the label of the ordinal-th span or spanset attribute,
// named name and typed by kind.
func AttributeLabel(ordinal int, kind GroupValueKind, name string) string {
	return attributeLabelHead(ordinal) + string(kind) + attributeLabelSeparator + name
}

// attributeLabelHead is the part of an AttributeLabel before its kind.
func attributeLabelHead(ordinal int) string {
	return strconv.Itoa(ordinal) + attributeLabelSeparator
}

// ParseAttributeLabel splits an AttributeLabel into its parts; ok is false
// when label is not one.
func ParseAttributeLabel(label string) (ordinal int, kind GroupValueKind, name string, ok bool) {
	pos, rest, found := strings.Cut(label, attributeLabelSeparator)
	if !found {
		return 0, 0, "", false
	}
	ordinal, err := strconv.Atoi(pos)
	if err != nil || len(rest) < len("k"+attributeLabelSeparator) || rest[1:2] != attributeLabelSeparator {
		return 0, 0, "", false
	}
	return ordinal, GroupValueKind(rest[0]), rest[2:], true
}

// valueText renders value as the text the envelope reads: AttributeValuePresent
// and the value's text — the enum intrinsics lowercase, as reference Tempo
// encodes them — or "" when value is NULL (concat of a NULL is NULL).
func valueText(value chplan.Expr, kind GroupValueKind) chplan.Expr {
	if kind == GroupValueEnum {
		value = &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{value}}
	}
	return &chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{
			&chplan.LitString{V: AttributeValuePresent},
			&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{value}},
		}},
		&chplan.LitString{V: ""},
	}}
}

// spansetAttr is one attribute reference Tempo gives every spanset a stage
// returns.
type spansetAttr struct {
	name string
	kind GroupValueKind
	// text is the attribute's value on a span row of the spanset, as
	// valueText renders it.
	text chplan.Expr
	// lookup is the per-trace relation, keyed by chplan.TraceLookupKeyColumn,
	// whose column text reads; nil when text reads the span row alone.
	lookup chplan.Node
	// kept, set beside lookup, is true on a span row whose spanset lookup
	// holds: one the aggregate passes.
	kept chplan.Expr
}

// groupAttr is the spanset attribute a `by(g)` stage adds, whose group key
// key lowers to: named `by(<expr>)`, typed as Tempo types the key's value. A
// key that lowers to a boolean constant is a boolean whatever its
// expression: arithmetic over an attribute with no carrier is Tempo's
// StaticFalse (lowerAbsentFieldBinary).
//
// An integer kind is the type of an expression over integers: Tempo
// computes arithmetic over an attribute on its integer path only on a span
// whose attribute holds an integer, and on its float path, a double even
// when it is a whole number, on any other (integerKeyText).
func groupAttr(g traceql.GroupOperation, key chplan.Expr, s schema.Traces) (spansetAttr, error) {
	kind := groupValueKind(g.Expression)
	if _, constant := key.(*chplan.LitBool); constant {
		kind = GroupValueBool
	}
	value := chplan.CloneExpr(key)
	if kind == GroupValueInt {
		integers, err := integerReads(g.Expression, s)
		if err != nil {
			return spansetAttr{}, err
		}
		if integers != nil {
			value = integerKeyText(value, integers)
		}
	}
	return spansetAttr{name: g.String(), kind: kind, text: valueText(value, kind)}, nil
}

// integerKeyText is the text of the value of a by() key of integer kind,
// which is an integer on a span where integers holds and a double otherwise.
// A double's text that would read as an integer, a whole number, is written
// with a fractional part, so that groupValue reads it as the double Tempo
// returns (Static.AsAnyValue).
func integerKeyText(value, integers chplan.Expr) chplan.Expr {
	scope := newArithmeticScope(&arithmeticNames{})
	v, integer := scope.bind("", value), scope.bind("", integers)
	text := func() chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{chplan.CloneExpr(v)}}
	}
	// A whole double written in digits alone; ClickHouse writes one of 1e21
	// or more with an exponent, which already reads as a double.
	whole := conjoinAll([]chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnIsInfinite, Args: []chplan.Expr{chplan.CloneExpr(v)}},
		}},
		&chplan.Binary{Op: chplan.OpEq, Left: chplan.CloneExpr(v), Right: &chplan.FuncCall{Fn: chplan.FnTrunc, Args: []chplan.Expr{chplan.CloneExpr(v)}}},
		&chplan.Binary{Op: chplan.OpEq, Left: &chplan.FuncCall{Fn: chplan.FnCountSubstrings, Args: []chplan.Expr{text(), &chplan.LitString{V: doubleExponentMark}}}, Right: &chplan.LitInt{V: 0}},
	})
	double := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		whole,
		&chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{text(), &chplan.LitString{V: wholeDoubleFraction}}},
		text(),
	}}
	return scope.close(&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{integer, text(), double}})
}

// doubleExponentMark marks the exponent of a double's text.
const doubleExponentMark = "e"

// wholeDoubleFraction is the fractional part integerKeyText writes after a
// whole double.
const wholeDoubleFraction = ".0"

// integerReads is the predicate under which the arithmetic expression e
// computes on Tempo's integer path: every attribute it reads holds an
// integer. It is nil when e reads no attribute, and so is always an integer
// over integers, or reads one whose value is not a number read
// (numericAttributeValue).
func integerReads(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
	var preds []chplan.Expr
	seen := map[fieldKey]bool{}
	var err error
	ok := true
	var walk func(traceql.FieldExpression)
	walk = func(e traceql.FieldExpression) {
		if b, isBinary := e.(*traceql.BinaryOperation); isBinary && isArithmeticTraceQLOp(b.Op) {
			walk(b.LHS)
			walk(b.RHS)
			return
		}
		if u, isUnary := asUnaryOperation(e); isUnary && u.Op == traceql.OpSub {
			walk(u.Expression)
			return
		}
		a, isAttr := fieldExprAttribute(e)
		if !isAttr || a.Intrinsic != traceql.IntrinsicNone || seen[fieldKeyOf(a)] || err != nil {
			return
		}
		seen[fieldKeyOf(a)] = true
		read, lerr := lowerAttributeValue(a, s)
		if lerr != nil {
			err = lerr
			return
		}
		integer, numeric := numericAttributeValue(read, chplan.FnToInt64OrNull)
		if !numeric {
			ok = false
			return
		}
		preds = append(preds, &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{integer}})
	}
	walk(e)
	if err != nil || !ok || len(preds) == 0 {
		return nil, err
	}
	return conjoinAll(preds), nil
}

// aggregateAttr is the spanset attribute the spanset aggregate a, lowered to
// node over spansets split by keys, adds: named a.String(), its value the
// aggregate's value for the span's spanset. ordinal is its position among
// the spanset attributes.
//
// The values are computed by the aggregate itself, under the scalar filter
// that admits its spansets (cohortAggregate), and carried per trace as a
// map from each spanset's key text to its value text:
//
//	SELECT TraceId AS _cerb_lookup_trace_id,
//	       mapFromArrays(groupArray(<key text>), groupArray(<value text>)) AS _cerb_spanset_attr_<ordinal>
//
// A span row reads its spanset's entry by the same key text over the span's
// own keys, so a later stage that drops spans or splits spansets further
// still reads the value of the spanset the aggregate evaluated.
func aggregateAttr(a traceql.Aggregate, node chplan.Node, keys []chplan.Expr, ordinal int, s schema.Traces) spansetAttr {
	const keysAlias, valuesAlias = "_cerb_keys", "_cerb_values"
	agg := spansetAggregate(node, s)
	cohortKey := chplan.Expr(&chplan.LitString{V: ""})
	spanKey := chplan.Expr(&chplan.LitString{V: ""})
	if len(keys) > 0 {
		cohortKey = spansetKeyText(&chplan.ColumnRef{Name: groupKeyAlias})
		spanKey = spansetKeyText(chplan.CloneExpr(spansetGroupKey(keys)))
	}
	column := spansetAttrColumnPrefix + strconv.Itoa(ordinal)
	perTrace := &chplan.Aggregate{
		Input:          cohortAggregate(node, agg, map[string]bool{aggValueAlias: true}),
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: aggTraceIDAlias}},
		GroupByAliases: []string{chplan.TraceLookupKeyColumn},
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnGroupArray, Args: []chplan.Expr{cohortKey}, Alias: keysAlias},
			{Fn: chplan.FnGroupArray, Args: []chplan.Expr{valueText(&chplan.ColumnRef{Name: aggValueAlias}, GroupValueString)}, Alias: valuesAlias},
		},
	}
	lookup := &chplan.Project{Input: perTrace, Projections: []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: chplan.TraceLookupKeyColumn}},
		{Expr: &chplan.FuncCall{Fn: chplan.FnMapFromArrays, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: keysAlias}, &chplan.ColumnRef{Name: valuesAlias},
		}}, Alias: column},
	}}
	return spansetAttr{
		name: a.String(),
		kind: aggregateValueKind(a),
		text: &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}, spanKey}},
		// The cohort shares the aggregate's input with the stage's own plan;
		// the lookup is a tree of its own so the stamping passes rewrite each
		// in its place.
		lookup: chplan.CloneNode(lookup),
		kept: &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: column}, chplan.CloneExpr(spanKey),
		}},
	}
}

// aggregateEndingSpans returns the span rows, and the spanset attributes
// they carry, of the spansets a search returns whose last stage is the
// spanset aggregate stage. The search's own plan evaluates that aggregate
// over the span rows it reads (stage.node), so the spans here are kept by
// the same aggregate over the same rows: its lookup, joined beside the
// aggregate's input and reading the rows that input reads
// (chplan.TraceLookupFilter.LookupsReadRows). A following stage reads the
// spans the per-trace cohort keeps instead (stage.spans,
// spanGranularOperand).
func aggregateEndingSpans(stage pipelineStage, s schema.Traces) (chplan.Node, []spansetAttr) {
	last := len(stage.spansetAttrs) - 1
	a := stage.spansetAttrs[last]
	attrs := append(slices.Clip(stage.spansetAttrs[:last]), spansetAttr{name: a.name, kind: a.kind, text: a.text})
	return &chplan.TraceLookupFilter{
		Input:           chplan.CloneNode(spansetAggregate(stage.node, s).Input),
		Lookups:         []chplan.Node{chplan.CloneNode(a.lookup)},
		Predicate:       chplan.CloneExpr(a.kept),
		ExposeLookups:   true,
		LookupsReadRows: true,
	}, attrs
}

// spansetKeyText is the text a spanset aggregate's lookup keys a spanset by:
// its group key in a one-element tuple, so a NULL key has a text too.
func spansetKeyText(key chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{key}},
	}}
}

// isSpansetAttrColumn reports whether name is the column of a spanset
// aggregate's lookup rather than a column of the spans table.
func isSpansetAttrColumn(name string) bool {
	return strings.HasPrefix(name, spansetAttrColumnPrefix)
}

// stageAggregate returns the spanset aggregate a pipeline stage evaluates:
// the aggregate a scalar filter compares (validation admits no other
// scalar-filter operand, lowerScalarFilter). ok is false for any other stage.
func stageAggregate(el traceql.PipelineElement) (traceql.Aggregate, bool) {
	switch v := el.(type) {
	case traceql.ScalarFilter:
		a, ok := v.LHS.(traceql.Aggregate)
		return a, ok
	case *traceql.ScalarFilter:
		a, ok := v.LHS.(traceql.Aggregate)
		return a, ok
	}
	return traceql.Aggregate{}, false
}

// aggregateValueKind types a spanset aggregate's value as reference Tempo
// does: count() is an integer; avg() of a duration is a duration and of
// anything else a float (Static.divideBy); max(), min() and sum() keep their
// operand's type.
func aggregateValueKind(a traceql.Aggregate) GroupValueKind {
	if a.Op() == traceql.AggregateCount {
		return GroupValueInt
	}
	inner := a.InnerExpr()
	if traceql.ImpliedType(inner) == traceql.TypeDuration {
		return GroupValueDuration
	}
	if a.Op() == traceql.AggregateAvg {
		return GroupValueFloat
	}
	return numberKind(inner)
}

// spanAttribute is one field reference Tempo's fetch layer reads for a search,
// with every condition it reads the field under (traceql.FetchCondition).
type spanAttribute struct {
	attr  traceql.Attribute
	conds []traceql.FetchCondition
	// sameElement, for an event or link field, holds the first-pass
	// conditions on its scope's fields that every element the first pass
	// loads it from satisfies (sameElementConditions); nil when the first
	// pass reads every element.
	sameElement []traceql.FetchCondition
	// pools holds, per fetch pass, the pooled conditions that load the
	// field's value in that pass (poolsOf).
	pools [fetchPasses][]traceql.FetchCondition
	// numeric is true when the query reads the field as a number
	// (RootExpr.NumericReads), which types its value (entryKinds.addNumbers).
	numeric bool
	// everySpan holds the conditions of conds every span the search answers
	// with satisfies (conditionsOnEverySpan).
	everySpan []traceql.FetchCondition
}

// spanAttributesOf returns the fields reference Tempo returns on the spans of
// expr's answer, in the order its fetch request first names them.
//
// Its storage layer loads an intrinsic's or a dedicated column's value for a
// span when the value satisfies one of the field's conditions or one of them
// has no predicate, any other attribute's value when it satisfies one of its
// scope's pooled conditions of a pass the field is read in (poolsOf), and the
// string "nil" for an `= nil` condition or a read with no predicate of a
// dedicated column (loadsNil). asTraceSearchMetadata
// (pkg/traceql/engine.go) returns every loaded value but the trace-level
// intrinsics, the span and trace ids and the duration. returnedOnSpans says
// which fields that leaves.
//
// An unscoped attribute is two fields, the span's and the resource's: the
// storage layer reads both for its condition, so a span returns each that
// satisfies it.
//
// An event or link field holds one value per element, and its value on a
// span is the one the last element that loads it holds (nestedFieldText).
func spanAttributesOf(expr *traceql.RootExpr) []spanAttribute {
	var out []spanAttribute
	conds := expr.FetchConditions()
	sameElement := sameElementConditions(expr, conds)
	index := map[fieldKey]int{}
	add := func(c traceql.FetchCondition) {
		i, ok := index[fieldKeyOf(c.Attribute)]
		if !ok {
			out = append(out, spanAttribute{attr: c.Attribute})
			if scope, ok := nestedScopeOf(c.Attribute); ok {
				out[len(out)-1].sameElement = sameElement[scope]
			}
			i = len(out) - 1
			index[fieldKeyOf(c.Attribute)] = i
		}
		out[i].conds = append(out[i].conds, c)
	}
	for _, c := range conds {
		if !returnedOnSpans(c.Attribute) {
			continue
		}
		if c.Attribute.Intrinsic != traceql.IntrinsicNone || c.Attribute.Scope != traceql.AttributeScopeNone {
			add(c)
			continue
		}
		for _, scope := range []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource} {
			scoped := c
			scoped.Attribute.Scope = scope
			add(scoped)
		}
	}
	pools := map[scopePass][]traceql.FetchCondition{}
	numeric := expr.NumericReads()
	onEverySpan := conditionsOnEverySpan(expr)
	for i := range out {
		out[i].pools = poolsOf(out[i], conds, pools)
		out[i].numeric = readsAsNumber(out[i].attr, numeric)
		for _, c := range out[i].conds {
			if !c.SecondPass && slices.ContainsFunc(onEverySpan, func(e traceql.FetchCondition) bool { return sameCondition(c, e) }) {
				out[i].everySpan = append(out[i].everySpan, c)
			}
		}
	}
	return out
}

// conditionsOnEverySpan returns the conditions every span a search answers
// with satisfies, of those it can tell: in a query that is one spanset
// filter, each conjunct of the filter that compares the span name, kind or
// status with a literal by `=` or `!=`. Either operator reads the same with
// its operands swapped, so the condition the fetch layer holds for the
// conjunct (RootExpr.FetchConditions) is the conjunct itself, and the
// filter's rows are the spans that satisfy every conjunct.
func conditionsOnEverySpan(expr *traceql.RootExpr) []traceql.FetchCondition {
	if expr == nil || expr.MetricsPipeline != nil || len(expr.Pipeline.Elements) != 1 {
		return nil
	}
	var filter traceql.FieldExpression
	switch f := expr.Pipeline.Elements[0].(type) {
	case *traceql.SpansetFilter:
		if f != nil {
			filter = f.Expression
		}
	case traceql.SpansetFilter:
		filter = f.Expression
	}
	var out []traceql.FetchCondition
	var conjuncts func(e traceql.FieldExpression)
	conjuncts = func(e traceql.FieldExpression) {
		op, ok := e.(*traceql.BinaryOperation)
		if !ok || op == nil {
			return
		}
		if op.Op == traceql.OpAnd {
			conjuncts(op.LHS)
			conjuncts(op.RHS)
			return
		}
		if op.Op != traceql.OpEqual && op.Op != traceql.OpNotEqual {
			return
		}
		attr, lit := op.LHS, op.RHS
		if _, isStatic := attr.(traceql.Static); isStatic {
			attr, lit = lit, attr
		}
		a, isAttr := attr.(traceql.Attribute)
		l, isStatic := lit.(traceql.Static)
		if !isAttr || !isStatic || a.Parent {
			return
		}
		switch a.Intrinsic {
		case traceql.IntrinsicName, traceql.IntrinsicKind, traceql.IntrinsicStatus:
			out = append(out, traceql.FetchCondition{Attribute: a, Op: op.Op, Operand: l})
		}
	}
	conjuncts(filter)
	return out
}

// sameCondition reports whether a and b compare the same field with the same
// literal by the same operator.
func sameCondition(a, b traceql.FetchCondition) bool {
	return a.Op == b.Op && a.Attribute.String() == b.Attribute.String() && a.Operand.String() == b.Operand.String()
}

// returnedOnSpans reports whether a is a field whose loaded value reference
// Tempo returns on a search span that a span row holds: an attribute of the
// span, its resource, its instrumentation scope, its events or its links,
// the span name (returned as tempopb.Span.Name), and the intrinsics kind,
// status, statusMessage, span:parentID, the nested-set positions, the
// instrumentation scope's name and version, event:name, link:traceID and
// link:spanID. span:parentID reads no column while #4601 stands, so
// spanAttributeValue leaves it out.
func returnedOnSpans(a traceql.Attribute) bool {
	if a.Parent {
		return false
	}
	switch a.Intrinsic {
	case traceql.IntrinsicNone:
		switch a.Scope {
		case traceql.AttributeScopeNone, traceql.AttributeScopeSpan, traceql.AttributeScopeResource,
			traceql.AttributeScopeInstrumentation, traceql.AttributeScopeEvent, traceql.AttributeScopeLink:
			return true
		}
		return false
	case traceql.IntrinsicName, traceql.IntrinsicKind, traceql.IntrinsicStatus, traceql.IntrinsicStatusMessage,
		traceql.IntrinsicParentID, traceql.IntrinsicNestedSetLeft, traceql.IntrinsicNestedSetRight, traceql.IntrinsicNestedSetParent,
		traceql.IntrinsicInstrumentationName, traceql.IntrinsicInstrumentationVersion,
		traceql.IntrinsicEventName, traceql.IntrinsicLinkTraceID, traceql.IntrinsicLinkSpanID:
		return true
	}
	return false
}

// decorateSpans projects spans, the span rows of the spansets a search
// returns, into the rows the /api/search envelope reads: the span identity
// columns (TraceId, SpanId, Timestamp), then the span name when reference
// Tempo returns it (SpanNameAlias), each span attribute
// (SpanAttributeAliasPrefix) and each spanset attribute
// (SpansetAttributeAliasPrefix), each as its valueText. The attributes the
// pooled iterator of a scope loads ride in one map per scope instead
// (SpanAttributeMapAliasPrefix: scopeAttributeMapText, nestedScopeMapText).
//
// An intrinsic's or a dedicated column's text is the field's value when the
// span carries it and the value satisfies one of the conditions that load
// it (returnedWhen), or one of them reads it with no predicate; "nil" when
// one of its conditions loads it (loadsNil) and the span lacks it
// (nilLoaded);
// otherwise "", which the envelope leaves out. An event or link intrinsic's
// text is nestedFieldText's. The rows carry the spanset aggregates'
// per-trace lookups the spanset attributes read, the nested-set numbering
// (chplan.NestedSetAnnotate) when a nested-set position is returned and the
// rows do not already carry it, and the Events and Links sub-columns an
// event or link field reads (carrySpanColumns).
func decorateSpans(spans chplan.Node, spansetAttrs []spansetAttr, attrs []spanAttribute, s schema.Traces) (chplan.Node, error) {
	pooled := pooledFieldsOf(attrs)
	nested, err := nestedProjections(attrs, pooled, s)
	if err != nil {
		return nil, err
	}
	input := spans
	if cols := uncarriedNestedColumns(nested, input.RowType()); len(cols) > 0 {
		input = carrySpanColumns(input, cols, s)
	}
	row := input.RowType()
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.TraceIDColumn}},
		{Expr: &chplan.ColumnRef{Name: s.SpanIDColumn}},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}},
	}
	for _, p := range nested {
		if carriesColumnsOf(row, p.Expr) {
			projections = append(projections, p)
		}
	}
	numbered := false
	for i, a := range attrs {
		if _, inMap := pooledField(a); inMap {
			continue
		}
		if _, isNested := nestedScopeOf(a.attr); isNested {
			continue
		}
		alias, text, ok, err := spanAttributeText(i, a, row, s)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		numbered = numbered || readsUncarriedNestedSet(text, row)
		projections = append(projections, chplan.Projection{Expr: text, Alias: alias})
	}
	for _, scope := range []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource, traceql.AttributeScopeInstrumentation} {
		if len(pooled[scope]) == 0 {
			continue
		}
		text, ok, err := scopeAttributeMapText(scope, pooled[scope], row, s)
		if err != nil {
			return nil, err
		}
		if ok {
			projections = append(projections, chplan.Projection{Expr: text, Alias: SpanAttributeMapAliasPrefix + scope.String()})
		}
	}
	if numbered {
		input = nestedSetAnnotate(input, s)
	}
	var lookups []chplan.Node
	for i, a := range spansetAttrs {
		if a.lookup != nil {
			lookups = append(lookups, a.lookup)
		}
		projections = append(projections, chplan.Projection{
			Expr:  a.text,
			Alias: SpansetAttributeAliasPrefix + AttributeLabel(i, a.kind, a.name),
		})
	}
	if len(lookups) > 0 {
		input = &chplan.TraceLookupFilter{Input: input, Lookups: lookups, ExposeLookups: true}
	}
	return &chplan.Project{Input: input, Projections: projections}, nil
}

// nestedProjections are the projections of the event and link fields of
// attrs: one per intrinsic (nestedFieldText), and one map per scope for its
// attributes, pooled (nestedScopeMapText).
func nestedProjections(attrs []spanAttribute, pooled map[traceql.AttributeScope][]pooledFieldAt, s schema.Traces) ([]chplan.Projection, error) {
	var out []chplan.Projection
	for i, a := range attrs {
		if _, isNested := nestedScopeOf(a.attr); !isNested || a.attr.Intrinsic == traceql.IntrinsicNone {
			continue
		}
		text, ok, err := nestedFieldText(a, s)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, chplan.Projection{Expr: text, Alias: SpanAttributeAliasPrefix + AttributeLabel(i, GroupValueString, a.attr.Intrinsic.String())})
		}
	}
	for _, scope := range []traceql.AttributeScope{traceql.AttributeScopeEvent, traceql.AttributeScopeLink} {
		if len(pooled[scope]) == 0 {
			continue
		}
		text, ok, err := nestedScopeMapText(scope, pooled[scope], s)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, chplan.Projection{Expr: text, Alias: SpanAttributeMapAliasPrefix + scope.String()})
		}
	}
	return out, nil
}

// spanAttributeText is the alias and text decorateSpans projects for the
// ordinal-th span attribute a over rows of type row: an intrinsic, or an
// attribute a dedicated column holds. ok is false for an attribute no span
// row carries a value of.
func spanAttributeText(ordinal int, a spanAttribute, row chplan.Schema, s schema.Traces) (alias string, text chplan.Expr, ok bool, err error) {
	carried := materializedCarriedBy(row, s)
	value, kind, err := spanAttributeValue(a, row, carried)
	if err != nil || value == nil {
		return "", nil, false, err
	}
	when, err := returnedWhen(a, value, carried)
	if err != nil {
		return "", nil, false, err
	}
	text = valueText(value, kind)
	if fixed, ok, err := everySpanValueText(a, value, kind, carried); err != nil {
		return "", nil, false, err
	} else if ok {
		text = fixed
	}
	if when != nil {
		text = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{when, text, &chplan.LitString{V: ""}}}
	}
	if scope, ok := pooledScope(a.attr); ok {
		if columnKind, dedicated := dedicatedColumnKind(a.attr.Name, scope); dedicated {
			kind = columnKind
		}
		if loadsNil(a, scope) {
			if absent := nilLoaded(a.attr, scope, s); absent != nil && carriesColumnsOf(row, absent) {
				text = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{absent, &chplan.LitString{V: AttributeValuePresent + nilValueText}, text}}
			}
		}
	}
	if a.attr.Intrinsic == traceql.IntrinsicName {
		return SpanNameAlias, text, true, nil
	}
	return SpanAttributeAliasPrefix + AttributeLabel(ordinal, kind, a.attr.Name), text, true, nil
}

// spanAttributeValue is the value of a's field on a span row of type row,
// read under the schema carried, and how reference Tempo types it. value is
// nil for a field no span row of that type carries.
//
// A nested-set position reads the numbering's column. nestedSetParent read
// only where its conditions admit nothing but a root span is the root's
// position, -1, which needs no numbering.
func spanAttributeValue(a spanAttribute, row chplan.Schema, carried schema.Traces) (chplan.Expr, GroupValueKind, error) {
	if col, ok := nestedSetColumn(a.attr.Intrinsic); ok {
		if _, has := row.ByName(col); !has && a.attr.Intrinsic == traceql.IntrinsicNestedSetParent && admitsRootsOnly(a.conds) {
			return &chplan.LitInt{V: rootNestedSetParent}, GroupValueInt, nil
		}
		return &chplan.ColumnRef{Name: col}, GroupValueInt, nil
	}
	kind := GroupValueString
	switch a.attr.Intrinsic {
	case traceql.IntrinsicKind, traceql.IntrinsicStatus:
		kind = GroupValueEnum
	}
	value, err := lowerAttribute(a.attr, carried)
	if err != nil {
		return nil, kind, err
	}
	if _, unbacked := value.(*chplan.LitString); unbacked || !carriesColumnsOf(row, value) {
		return nil, kind, nil
	}
	readAttributeOutputFrom(value, row)
	return value, kind, nil
}

// carriesColumnsOf reports whether rows of type row carry every column e
// reads: always on the open span row; on a closed one (the structural-join
// span envelope) only the columns it names.
func carriesColumnsOf(row chplan.Schema, e chplan.Expr) bool {
	if row.Open {
		return true
	}
	carried := true
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		if ref, ok := x.(*chplan.ColumnRef); ok {
			if _, has := row.ByName(ref.Name); !has {
				carried = false
			}
		}
		return true
	})
	return carried
}

// rootNestedSetParent is the nested-set parent position reference Tempo
// numbers a root span with.
const rootNestedSetParent = -1

// admitsRootsOnly reports whether every condition in conds compares
// nestedSetParent with a literal that no non-root position (0 for a span the
// numbering does not reach, a positive one otherwise) satisfies.
func admitsRootsOnly(conds []traceql.FetchCondition) bool {
	for _, c := range conds {
		bound, ok := c.Operand.Int()
		if !ok {
			return false
		}
		switch c.Op {
		case traceql.OpLess:
			if bound > 0 {
				return false
			}
		case traceql.OpLessEqual, traceql.OpEqual:
			if bound >= 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// returnedWhen is the condition under which a span row returns value, a's
// field, an intrinsic or an attribute a dedicated column holds: the span
// carries the field and the value satisfies one of the conditions its own
// iterator reads (dedicatedCondition for an attribute), or one of them reads
// it with no predicate.
// Comparisons lower over a's own field, whose lowering already admits no
// span without it. It is nil when every span returns the field: one every
// span carries, read with no predicate.
func returnedWhen(a spanAttribute, value chplan.Expr, carried schema.Traces) (chplan.Expr, error) {
	if len(a.everySpan) > 0 {
		// Every span the search answers with satisfies one of the
		// conditions.
		return nil, nil
	}
	scope, attribute := pooledScope(a.attr)
	var satisfied chplan.Expr
	for _, c := range a.conds {
		if attribute && !dedicatedCondition(c, scope) {
			continue
		}
		switch c.Op {
		case traceql.OpNone, traceql.OpExists:
			present, _ := attributeExistsPredicate(value)
			return present, nil
		case traceql.OpNotExists:
			// Satisfied only by a span without the field (nilLoaded).
		default:
			cmp, err := lowerBooleanFieldExpr(&traceql.BinaryOperation{Op: c.Op, LHS: c.Attribute, RHS: c.Operand}, carried, false)
			if err != nil {
				return nil, err
			}
			satisfied = disjoin(satisfied, cmp)
		}
	}
	if satisfied == nil {
		return &chplan.LitBool{V: false}, nil
	}
	return satisfied, nil
}

// everySpanValueText is the text valueText renders for value, a's field, on
// every span the search answers with, when one of the `=` conditions every
// such span satisfies (spanAttribute.everySpan) fixes it: the condition lowers
// to value equal to a string literal, so the field holds that literal on each
// of those spans. An enum's text is lowercase, as valueText renders it, so a
// literal past ASCII, whose lowercase ClickHouse's lower() and Go might
// spell differently, is left to valueText.
func everySpanValueText(a spanAttribute, value chplan.Expr, kind GroupValueKind, carried schema.Traces) (chplan.Expr, bool, error) {
	col, ok := value.(*chplan.ColumnRef)
	if !ok {
		return nil, false, nil
	}
	for _, c := range a.everySpan {
		if c.Op != traceql.OpEqual {
			continue
		}
		cmp, err := lowerBooleanFieldExpr(&traceql.BinaryOperation{Op: c.Op, LHS: c.Attribute, RHS: c.Operand}, carried, false)
		if err != nil {
			return nil, false, err
		}
		eq, ok := cmp.(*chplan.Binary)
		if !ok || eq.Op != chplan.OpEq {
			continue
		}
		left, isCol := eq.Left.(*chplan.ColumnRef)
		lit, isLit := eq.Right.(*chplan.LitString)
		if !isCol || !isLit || left.Name != col.Name || left.Qualifier != col.Qualifier {
			continue
		}
		text := lit.V
		if kind == GroupValueEnum {
			if !isASCII(text) {
				continue
			}
			text = strings.ToLower(text)
		}
		return &chplan.LitString{V: AttributeValuePresent + text}, true, nil
	}
	return nil, false, nil
}

// isASCII reports whether s holds ASCII bytes only.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// disjoin ORs left and right, either of which may be nil.
func disjoin(left, right chplan.Expr) chplan.Expr {
	if left == nil {
		return right
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: left, Right: right}
}

// readsUncarriedNestedSet reports whether e reads a nested-set column rows of
// type row do not carry.
func readsUncarriedNestedSet(e chplan.Expr, row chplan.Schema) bool {
	uncarried := false
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		if ref, ok := x.(*chplan.ColumnRef); ok && predicateUsesNestedSetColumns(ref) {
			if _, has := row.ByName(ref.Name); !has {
				uncarried = true
			}
		}
		return true
	})
	return uncarried
}
