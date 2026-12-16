// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"errors"
	"maps"
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Reference Tempo's vParquet4 fetch layer reads the attributes of one scope
// that no dedicated column holds through one iterator per scope and pass
// (createAttributeIterator, tempodb/encoding/vparquet4/block_traceql.go). The
// iterator reads every key a condition of that scope names and ORs the value
// predicates of all of them, so a key's value loads when it satisfies a
// predicate written for another key: the scope's pooled conditions. An
// `= nil` condition on such a key is an iterator of its own (NilSyncIterator)
// that loads the string "nil" for a span or element whose scope carries
// other pooled-column attributes but not this one. An attribute a dedicated
// column holds is read by that column's own iterator: its value loads under
// its own conditions of the column's type only, an `= nil` condition or a
// read with no predicate loads "nil" wherever the column is empty, and its
// key does not count as an attribute the scope carries.
//
// A span row carries the values the pooled iterator loads for one scope as
// one map projection (SpanAttributeMapAliasPrefix), so the pool's
// predicates are written once per scope and pass, not once per field.

// fetchPasses is the number of fetch passes: the first, and the second
// (FetchCondition.SecondPass).
const fetchPasses = 2

// passOf is the index of c's fetch pass.
func passOf(c traceql.FetchCondition) int {
	if c.SecondPass {
		return 1
	}
	return 0
}

// dedicatedColumns are the attributes a default-configured vParquet4 block
// keeps in dedicated columns, by scope, with each column's type: the fixed
// WellKnownColumnLookups, and the block's DedicatedColumns, which default to
// backend.DefaultDedicatedColumns (tempodb/backend/block_meta.go).
var dedicatedColumns = map[traceql.AttributeScope]map[string]traceql.StaticType{
	traceql.AttributeScopeResource: {
		"service.name":       traceql.TypeString,
		"cluster":            traceql.TypeString,
		"namespace":          traceql.TypeString,
		"pod":                traceql.TypeString,
		"container":          traceql.TypeString,
		"k8s.cluster.name":   traceql.TypeString,
		"k8s.namespace.name": traceql.TypeString,
		"k8s.pod.name":       traceql.TypeString,
		"k8s.container.name": traceql.TypeString,
	},
	traceql.AttributeScopeSpan: {
		"http.method":               traceql.TypeString,
		"http.url":                  traceql.TypeString,
		"http.status_code":          traceql.TypeInt,
		"http.route":                traceql.TypeString,
		"http.request.method":       traceql.TypeString,
		"http.response.status_code": traceql.TypeInt,
		"url.path":                  traceql.TypeString,
		"url.route":                 traceql.TypeString,
		"server.address":            traceql.TypeString,
		"server.port":               traceql.TypeInt,
	},
}

// dedicatedField reports whether a dedicated column of scope holds the
// attribute name.
func dedicatedField(name string, scope traceql.AttributeScope) bool {
	_, ok := dedicatedColumns[scope][name]
	return ok
}

// dedicatedCondition reports whether vParquet4 reads c, a condition on an
// attribute of scope, through the attribute's dedicated column: the column
// exists, and c reads it with no predicate, tests its presence, or compares
// it with a literal of the column's type (isMatchingColumnType).
func dedicatedCondition(c traceql.FetchCondition, scope traceql.AttributeScope) bool {
	typ, ok := dedicatedColumns[scope][c.Attribute.Name]
	if !ok {
		return false
	}
	switch c.Op {
	case traceql.OpNone, traceql.OpExists, traceql.OpNotExists:
		return true
	}
	switch c.Operand.Type {
	case typ:
		return true
	case traceql.TypeStringArray:
		return typ == traceql.TypeString
	case traceql.TypeIntArray:
		return typ == traceql.TypeInt
	}
	return false
}

// readsScope reports whether c reads an attribute of scope: one of that
// scope, or an unscoped one for the span and resource scopes, which
// vParquet4 reads at both (categorizeConditions).
func readsScope(c traceql.FetchCondition, scope traceql.AttributeScope) bool {
	a := c.Attribute
	if a.Intrinsic != traceql.IntrinsicNone || a.Parent {
		return false
	}
	if a.Scope == scope {
		return true
	}
	return a.Scope == traceql.AttributeScopeNone && (scope == traceql.AttributeScopeSpan || scope == traceql.AttributeScopeResource)
}

// pooledCondition reports whether c is one of scope's pooled conditions: a
// condition on an attribute of scope that no dedicated column and no nil
// iterator reads.
func pooledCondition(c traceql.FetchCondition, scope traceql.AttributeScope) bool {
	return readsScope(c, scope) && c.Op != traceql.OpNotExists && !dedicatedCondition(c, scope)
}

// pooledScope reports the scope whose pooled conditions load a's value: the
// scope of a, an attribute of the span, its resource, its instrumentation
// scope, its events or its links. ok is false for an intrinsic and for an
// unscoped attribute, which spanAttributesOf splits into one per scope.
func pooledScope(a traceql.Attribute) (traceql.AttributeScope, bool) {
	if a.Intrinsic != traceql.IntrinsicNone || a.Parent {
		return traceql.AttributeScopeNone, false
	}
	switch a.Scope {
	case traceql.AttributeScopeSpan, traceql.AttributeScopeResource, traceql.AttributeScopeInstrumentation,
		traceql.AttributeScopeEvent, traceql.AttributeScopeLink:
		return a.Scope, true
	}
	return traceql.AttributeScopeNone, false
}

// pooledField reports the scope whose pooled iterator loads a's value: the
// scope of a, an attribute (pooledScope) no dedicated column holds. A number
// dedicated column holds the attribute only where the stored value is a
// number, and the OTel-ClickHouse attribute maps keep no type: an
// attribute of such a column that one of its own conditions compares with a
// literal of another type is read as the text the pooled iterator finds, so
// it is pooled too. A string column holds every text the attribute carries.
func pooledField(a spanAttribute) (traceql.AttributeScope, bool) {
	scope, ok := pooledScope(a.attr)
	if !ok {
		return traceql.AttributeScopeNone, false
	}
	typ, dedicated := dedicatedColumns[scope][a.attr.Name]
	if !dedicated {
		return scope, true
	}
	if typ != traceql.TypeString && slices.ContainsFunc(a.conds, func(c traceql.FetchCondition) bool { return pooledCondition(c, scope) }) {
		return scope, true
	}
	return traceql.AttributeScopeNone, false
}

// poolsOf returns, for each fetch pass, the pooled conditions that load a's
// value in that pass: every pooled condition of a's scope in the pass when
// one of a's own conditions of the pass is pooled, none otherwise. conds are
// all of the search's fetch conditions. An attribute a dedicated column
// holds takes none (pooledField): its own condition with a literal of another
// type joins the pool, but the pooled iterator never finds its key.
//
// A pool depends on the scope and the pass alone, so the fields of one scope
// share it: cache holds each pool built, keyed by both.
func poolsOf(a spanAttribute, conds []traceql.FetchCondition, cache map[scopePass][]traceql.FetchCondition) [fetchPasses][]traceql.FetchCondition {
	var pools [fetchPasses][]traceql.FetchCondition
	scope, ok := pooledField(a)
	if !ok {
		return pools
	}
	for _, own := range a.conds {
		pass := passOf(own)
		if pools[pass] != nil || !pooledCondition(own, scope) {
			continue
		}
		key := scopePass{scope: scope, pass: pass}
		pool, built := cache[key]
		if !built {
			for _, c := range conds {
				if passOf(c) == pass && pooledCondition(c, scope) {
					pool = append(pool, c)
				}
			}
			cache[key] = pool
		}
		pools[pass] = pool
	}
	return pools
}

// scopePass keys a pool by its attribute scope and fetch pass.
type scopePass struct {
	scope traceql.AttributeScope
	pass  int
}

// poolUnfiltered reports whether one of pool's conditions reads its
// attribute with no value predicate: no predicate, or a presence test. The
// iterator then loads every value of every key it reads.
func poolUnfiltered(pool []traceql.FetchCondition) bool {
	return slices.ContainsFunc(pool, func(c traceql.FetchCondition) bool {
		return c.Op == traceql.OpNone || c.Op == traceql.OpExists
	})
}

// loadsNil reports whether one of a's own conditions loads the string "nil"
// for a span or element without the field: an `= nil`, or a read with no
// predicate of the dedicated column of scope, a's scope, that holds a.
// vParquet4 reads such a column with no predicate on every span, and its span
// and resource collectors record a null cell as the string "nil"
// (block_traceql.go).
func loadsNil(a spanAttribute, scope traceql.AttributeScope) bool {
	return slices.ContainsFunc(a.conds, func(c traceql.FetchCondition) bool {
		return c.Op == traceql.OpNotExists || (c.Op == traceql.OpNone && dedicatedCondition(c, scope))
	})
}

// scopeAttributeMap is the attribute map column of scope on a span row, ""
// when the schema has none.
func scopeAttributeMap(scope traceql.AttributeScope, s schema.Traces) string {
	switch scope {
	case traceql.AttributeScopeSpan:
		return s.AttributesColumn
	case traceql.AttributeScopeResource:
		return s.ResourceAttributesColumn
	case traceql.AttributeScopeInstrumentation:
		return s.ScopeAttributesColumn
	}
	return ""
}

// nilLoaded is the condition under which a span row returns the string
// "nil" for a, a field of scope one of whose conditions loads it (loadsNil):
// the span's map lacks the key and, unless a dedicated column holds a, holds
// a key no dedicated column holds. nil when the schema has no map for scope.
func nilLoaded(a traceql.Attribute, scope traceql.AttributeScope, s schema.Traces) chplan.Expr {
	column := scopeAttributeMap(scope, s)
	if column == "" {
		return nil
	}
	absent := &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{&chplan.FuncCall{
		Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}, &chplan.LitString{V: a.Name}},
	}}}
	if dedicatedField(a.Name, scope) {
		return absent
	}
	return conjoin(absent, carriesPooledKey(column, scope))
}

// carriesPooledKey holds on a span row whose map column, of scope, holds a
// key no dedicated column of scope holds:
//
//	arrayExists(k -> NOT has([<dedicated keys>], k), mapKeys(<column>))
func carriesPooledKey(column string, scope traceql.AttributeScope) chplan.Expr {
	keys := &chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}}
	dedicated := slices.Sorted(maps.Keys(dedicatedColumns[scope]))
	if len(dedicated) == 0 {
		return &chplan.Binary{Op: chplan.OpGt, Left: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{keys}}, Right: &chplan.LitInt{V: 0}}
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayExists, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{poolKeyParam}, Body: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{stringArray(dedicated), &chplan.BareIdent{Name: poolKeyParam}}},
		}}},
		keys,
	}}
}

// stringArray is the array literal of texts.
func stringArray(texts []string) chplan.Expr {
	out := &chplan.FuncCall{Fn: chplan.FnArray}
	for _, t := range texts {
		out.Args = append(out.Args, &chplan.LitString{V: t})
	}
	return out
}

// SpanAttributeMapAliasPrefix starts the alias of a projection that carries
// the span attributes of one scope as a map from each attribute's alias
// (SpanAttributeAliasPrefix and its AttributeLabel) to its value text
// (valueText); the scope's name follows the prefix. The envelope reads the
// map's entries as it reads the span attribute projections.
const SpanAttributeMapAliasPrefix = "__cerberus_attrs:"

// Lambda parameters of the pooled-attribute maps.
const (
	// poolKeyParam and poolValueParam bind one entry of an attribute map.
	poolKeyParam   = "k"
	poolValueParam = "v"
	// poolAccParam and poolElemParam bind arrayFold's accumulator and the
	// element map it folds in.
	poolAccParam  = "acc"
	poolElemParam = "e"
	// poolValueMapParam binds the one-entry map poolPredicate reads a
	// value through, under the key poolValueKey.
	poolValueMapParam = "m"
	poolValueKey      = "value"
	// poolValueMapColumn names, while poolPredicate lowers the pool, the
	// attribute map it then rebinds to poolValueMapParam. It names no
	// column of any table.
	poolValueMapColumn = "__cerberus_pool_value"
)

// notNullValue is the map entry's value poolValueParam, which a span-scope
// map holds as Nullable(String) (scopeAttributeMapText), as a String.
func notNullValue() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnAssumeNotNull, Args: []chplan.Expr{&chplan.BareIdent{Name: poolValueParam}}}
}

// textMapType is the type of a map from an attribute's alias or key to its
// text.
const textMapType = "Map(String,String)"

// pooledFieldAt is one field a scope's attribute map carries, at its ordinal
// among the span attributes.
type pooledFieldAt struct {
	ordinal int
	attr    spanAttribute
}

// pooledFieldsOf returns, by scope, the fields of attrs whose values the
// pooled iterator and the nil iterators of their scope load: the attributes
// no dedicated column holds (pooledField).
func pooledFieldsOf(attrs []spanAttribute) map[traceql.AttributeScope][]pooledFieldAt {
	out := map[traceql.AttributeScope][]pooledFieldAt{}
	for i, a := range attrs {
		if scope, ok := pooledField(a); ok {
			out[scope] = append(out[scope], pooledFieldAt{ordinal: i, attr: a})
		}
	}
	return out
}

// labelledTexts maps each entry of loaded, a map from an attribute name of
// fields to its value, to the field's alias and the value's valueText. kind,
// an expression over the entry (entryKinds), types the alias; every entry is
// a string when it is nil:
//
//	mapApply((k, v) -> (transform(k, [<names>], [<aliases>], ''), concat('=', v)), loaded)
//	mapApply((k, v) -> (concat(transform(k, [<names>], [<alias heads>], ''), <kind>, ':', k), concat('=', v)), loaded)
func labelledTexts(fields []pooledFieldAt, loaded, kind chplan.Expr) chplan.Expr {
	aliases := make([]string, 0, len(fields))
	for _, f := range fields {
		if kind == nil {
			aliases = append(aliases, SpanAttributeAliasPrefix+AttributeLabel(f.ordinal, GroupValueString, f.attr.attr.Name))
			continue
		}
		aliases = append(aliases, SpanAttributeAliasPrefix+attributeLabelHead(f.ordinal))
	}
	alias := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnTransform, Args: []chplan.Expr{
		&chplan.BareIdent{Name: poolKeyParam}, stringArray(namesOf(fields)), stringArray(aliases), &chplan.LitString{V: ""},
	}})
	if kind != nil {
		alias = &chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{
			alias, kind, &chplan.LitString{V: attributeLabelSeparator}, &chplan.BareIdent{Name: poolKeyParam},
		}}
	}
	return &chplan.FuncCall{Fn: chplan.FnMapApply, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{poolKeyParam, poolValueParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			alias,
			&chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{
				&chplan.LitString{V: AttributeValuePresent}, notNullValue(),
			}},
		}}},
		loaded,
	}}
}

// namesOf returns the attribute names of fields.
func namesOf(fields []pooledFieldAt) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.attr.attr.Name)
	}
	return out
}

// keyIn holds on an entry (poolKeyParam, poolValueParam) of an attribute map
// whose key is one of names.
func keyIn(names []string) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{stringArray(names), &chplan.BareIdent{Name: poolKeyParam}}}
}

// passFields returns the fields of fields read by a pooled condition in
// pass, and that pass's pool.
func passFields(fields []pooledFieldAt, pass int) ([]pooledFieldAt, []traceql.FetchCondition) {
	var out []pooledFieldAt
	var pool []traceql.FetchCondition
	for _, f := range fields {
		if f.attr.pools[pass] != nil {
			out = append(out, f)
			pool = f.attr.pools[pass]
		}
	}
	return out, pool
}

// poolPredicate is the predicate a value of a span, resource or
// instrumentation-scope attribute satisfies when it satisfies one of pool's
// conditions, compared as the spanset filter compares an attribute read from
// an attribute map (lowerBooleanFieldExpr over a span attribute). It reads the value poolValueParam through
// a one-entry map:
//
//	arrayExists(m -> <conditions over m['v']>, [map('v', v)])
//
// so each condition is lowered once for every field the pool loads.
// needsPresence reports whether a span without the attribute, whose read is
// the empty string, could satisfy pred: the pool reads with no predicate, or
// a condition's lowering guards on the key (needsAbsenceGuard). The value
// is then read only where the span carries it.
func poolPredicate(pool []traceql.FetchCondition, s schema.Traces) (pred chplan.Expr, needsPresence bool, err error) {
	if poolUnfiltered(pool) {
		return &chplan.LitBool{V: true}, true, nil
	}
	lowered := s
	lowered.AttributesColumn = poolValueMapColumn
	lowered.MaterializedSpanAttributeColumns = nil
	attr := traceql.Attribute{Scope: traceql.AttributeScopeSpan, Name: poolValueKey}
	for _, c := range pool {
		cmp, err := lowerBooleanFieldExpr(&traceql.BinaryOperation{Op: c.Op, LHS: attr, RHS: c.Operand}, lowered, false)
		if err != nil {
			return nil, false, err
		}
		pred = disjoin(pred, cmp)
	}
	chplan.InspectExpr(pred, func(x chplan.Expr) bool {
		if f, ok := x.(*chplan.FuncCall); ok && f.Fn == chplan.FnMapContainsKey {
			needsPresence = true
		}
		return true
	})
	if err := rebindPoolValueMap(pred); err != nil {
		return nil, false, err
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayExists, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{poolValueMapParam}, Body: pred},
		&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
			&chplan.LitString{V: poolValueKey}, notNullValue(),
		}}}},
	}}, needsPresence, nil
}

// rebindPoolValueMap rewrites, in place, every read of poolValueMapColumn in
// e to the lambda parameter poolValueMapParam: an attribute read's map and a
// mapContains argument. It fails on any other read of the column.
func rebindPoolValueMap(e chplan.Expr) error {
	isValueMap := func(x chplan.Expr) bool {
		ref, ok := x.(*chplan.ColumnRef)
		return ok && ref.Name == poolValueMapColumn
	}
	param := func() chplan.Expr { return &chplan.BareIdent{Name: poolValueMapParam} }
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		switch v := x.(type) {
		case *chplan.FieldAccess:
			if isValueMap(v.Source) {
				v.Source = param()
			}
		case *chplan.FuncCall:
			for i, arg := range v.Args {
				if isValueMap(arg) {
					v.Args[i] = param()
				}
			}
		}
		return true
	})
	left := false
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		left = left || isValueMap(x)
		return true
	})
	if left {
		return errUnboundPoolValue
	}
	return nil
}

// errUnboundPoolValue reports a pool condition whose lowering reads the
// value some other way than rebindPoolValueMap rewrites.
var errUnboundPoolValue = errors.New("traceql: a pooled condition reads its value outside an attribute read")

// scopeAttributeMapText is the map projection of the values the pooled
// iterator and the nil iterators of scope load for fields on a span row of
// type row: each field's value (spanAttributeValue) that the span carries,
// when a pass reads the field with a pooled condition and the value
// satisfies the pass's pool, or one of the field's own conditions a
// dedicated number column reads holds (pooledField), and "nil" for a field
// that loads it (loadsNil) and the span lacks (nilLoaded). Each value is
// written once, and each pool's load once; the entry kinds
// (scopeEntryKinds) lower the typed conditions again:
//
//	mapApply(<aliases>, mapConcat(
//	    mapFilter((k, v) -> isNotNull(v) AND (<loads over k, v>), map('<name>', if(<present>, toString(<value>), NULL), …)),
//	    <"nil" entries>))
//
// ok is false when no field has a value on rows of type row.
func scopeAttributeMapText(scope traceql.AttributeScope, fields []pooledFieldAt, row chplan.Schema, s schema.Traces) (chplan.Expr, bool, error) {
	carried := materializedCarriedBy(row, s)
	var present []pooledFieldAt
	var reads []chplan.Expr
	for _, f := range fields {
		value, _, err := spanAttributeValue(f.attr, row, carried)
		if err != nil {
			return nil, false, err
		}
		if value != nil {
			present = append(present, f)
			reads = append(reads, value)
		}
	}
	if len(present) == 0 {
		return nil, false, nil
	}
	var loads chplan.Expr
	loaded := make([]bool, len(present))
	guarded := make([]bool, len(present))
	addLoad := func(read []pooledFieldAt, pool []traceql.FetchCondition) error {
		pred, needsPresence, err := poolPredicate(pool, s)
		if err != nil {
			return err
		}
		loads = disjoin(loads, conjoin(keyIn(namesOf(read)), pred))
		var ordinals smallSet[int]
		for _, r := range read {
			ordinals.add(r.ordinal)
		}
		for i, f := range present {
			if ordinals.has(f.ordinal) {
				loaded[i] = true
				guarded[i] = guarded[i] || needsPresence
			}
		}
		return nil
	}
	for pass := range fetchPasses {
		if read, pool := passFields(present, pass); len(read) > 0 {
			if err := addLoad(read, pool); err != nil {
				return nil, false, err
			}
		}
	}
	for _, f := range present {
		own := ownDedicatedConditions(f.attr, scope)
		if len(own) > 0 {
			if err := addLoad([]pooledFieldAt{f}, own); err != nil {
				return nil, false, err
			}
		}
	}
	var parts []chplan.Expr
	if loads != nil {
		values := &chplan.FuncCall{Fn: chplan.FnMap}
		for i, f := range present {
			if !loaded[i] {
				continue
			}
			text := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{reads[i]}})
			if carries, ok := attributeExistsPredicate(reads[i]); ok && guarded[i] {
				text = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{carries, text, &chplan.LitNull{}}}
			}
			values.Args = append(values.Args, &chplan.LitString{V: f.attr.attr.Name}, text)
		}
		notNull := &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{&chplan.BareIdent{Name: poolValueParam}}}
		parts = append(parts, &chplan.FuncCall{Fn: chplan.FnMapFilter, Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{poolKeyParam, poolValueParam}, Body: conjoin(notNull, loads)},
			values,
		}})
	}
	if nils := scopeNilEntries(scope, present, s); nils != nil {
		parts = append(parts, nils)
	}
	if len(parts) == 0 {
		return nil, false, nil
	}
	kinds, err := scopeEntryKinds(scope, present, s)
	if err != nil {
		return nil, false, err
	}
	return labelledTexts(present, mapsConcat(parts), kinds), true, nil
}

// scopeEntryKinds is the kind of an entry of the attribute map of scope that
// scopeAttributeMapText builds for fields (entryKinds): a value its own
// dedicated condition loads, through the number column that holds it, is of
// the column's type; a value a pass's pool loads takes the kind of the
// literal of a pool condition it satisfies; a field the query reads as a
// number takes its text's number kind. nil when every entry is a string.
func scopeEntryKinds(scope traceql.AttributeScope, fields []pooledFieldAt, s schema.Traces) (chplan.Expr, error) {
	var kinds entryKinds
	pred := func(conds []traceql.FetchCondition) (chplan.Expr, error) {
		p, _, err := poolPredicate(conds, s)
		return p, err
	}
	for _, f := range fields {
		columnKind, dedicated := dedicatedColumnKind(f.attr.attr.Name, scope)
		if !dedicated || columnKind == GroupValueString {
			continue
		}
		own := ownDedicatedConditions(f.attr, scope)
		if len(own) == 0 {
			continue
		}
		holds, err := pred(own)
		if err != nil {
			return nil, err
		}
		kinds.add(conjoin(keyIn([]string{f.attr.attr.Name}), holds), columnKind)
	}
	if err := kinds.addLiterals(passLoads(fields), pred); err != nil {
		return nil, err
	}
	kinds.addNumbers(numericNames(fields))
	return kinds.expr(), nil
}

// ownDedicatedConditions returns the conditions of a, a field of scope,
// that read the dedicated column holding it and load a value: all but its
// `= nil` ones.
func ownDedicatedConditions(a spanAttribute, scope traceql.AttributeScope) []traceql.FetchCondition {
	return slices.DeleteFunc(slices.Clone(a.conds), func(c traceql.FetchCondition) bool {
		return c.Op == traceql.OpNotExists || !dedicatedCondition(c, scope)
	})
}

// passLoads returns the pooled loads of fields, one per fetch pass that
// reads one of them.
func passLoads(fields []pooledFieldAt) []poolLoad {
	var out []poolLoad
	for pass := range fetchPasses {
		if read, pool := passFields(fields, pass); len(read) > 0 {
			out = append(out, poolLoad{names: namesOf(read), conds: pool})
		}
	}
	return out
}

// scopeNilEntries maps the name of each field of fields that loads "nil"
// (loadsNil) to it on a span that lacks it (nilLoaded), or is nil when no such
// field exists. A key that the scope's map lacks loads "nil" when the map
// holds another pooled key (carriesPooledKey), which is tested once for the
// pooled fields; a dedicated column's key loads it whenever it is absent.
func scopeNilEntries(scope traceql.AttributeScope, fields []pooledFieldAt, s schema.Traces) chplan.Expr {
	column := scopeAttributeMap(scope, s)
	if column == "" {
		return nil
	}
	absent := func(name string) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{&chplan.FuncCall{
				Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}, &chplan.LitString{V: name}},
			}}},
			&chplan.LitString{V: nilValueText}, &chplan.LitString{V: ""},
		}}
	}
	pooled := &chplan.FuncCall{Fn: chplan.FnMap}
	dedicated := &chplan.FuncCall{Fn: chplan.FnMap}
	for _, f := range fields {
		if !loadsNil(f.attr, scope) {
			continue
		}
		into := pooled
		if dedicatedField(f.attr.attr.Name, scope) {
			into = dedicated
		}
		into.Args = append(into.Args, &chplan.LitString{V: f.attr.attr.Name}, absent(f.attr.attr.Name))
	}
	var parts []chplan.Expr
	if len(pooled.Args) > 0 {
		parts = append(parts, &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{carriesPooledKey(column, scope), pooled, emptyTextMap()}})
	}
	if len(dedicated.Args) > 0 {
		parts = append(parts, dedicated)
	}
	if len(parts) == 0 {
		return nil
	}
	return nonEmptyTexts(mapsConcat(parts))
}

// nonEmptyTexts keeps the entries of m whose text is not "".
func nonEmptyTexts(m chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnMapFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{poolKeyParam, poolValueParam}, Body: &chplan.Binary{
			Op: chplan.OpNe, Left: &chplan.BareIdent{Name: poolValueParam}, Right: &chplan.LitString{V: ""},
		}},
		m,
	}}
}

// mapsConcat is the one map of parts, or their mapConcat.
func mapsConcat(parts []chplan.Expr) chplan.Expr {
	if len(parts) == 1 {
		return parts[0]
	}
	return &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: parts}
}

// emptyTextMap is an empty map of textMapType.
func emptyTextMap() chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnCast, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnMap}, &chplan.LitString{V: textMapType},
	}}
}
