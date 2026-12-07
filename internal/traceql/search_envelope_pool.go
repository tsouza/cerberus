// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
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
// its own conditions only, an `= nil` condition loads "nil" wherever the
// column is empty, and its key does not count as an attribute the scope
// carries.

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

// dedicatedColumns are the attributes vParquet4 keeps in dedicated columns,
// by scope, with each column's type (WellKnownColumnLookups).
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
		"http.method":      traceql.TypeString,
		"http.url":         traceql.TypeString,
		"http.status_code": traceql.TypeInt,
	},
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

// poolsOf returns, for each fetch pass, the pooled conditions that load a's
// value in that pass: every pooled condition of a's scope in the pass when
// one of a's own conditions of the pass is pooled, none otherwise. conds are
// all of the search's fetch conditions.
func poolsOf(a spanAttribute, conds []traceql.FetchCondition) [fetchPasses][]traceql.FetchCondition {
	var pools [fetchPasses][]traceql.FetchCondition
	scope, ok := pooledScope(a.attr)
	if !ok {
		return pools
	}
	for _, own := range a.conds {
		pass := passOf(own)
		if pools[pass] != nil || !pooledCondition(own, scope) {
			continue
		}
		for _, c := range conds {
			if passOf(c) == pass && pooledCondition(c, scope) {
				pools[pass] = append(pools[pass], c)
			}
		}
	}
	return pools
}

// poolUnfiltered reports whether one of pool's conditions reads its
// attribute with no value predicate: no predicate, or a presence test. The
// iterator then loads every value of every key it reads.
func poolUnfiltered(pool []traceql.FetchCondition) bool {
	return slices.ContainsFunc(pool, func(c traceql.FetchCondition) bool {
		return c.Op == traceql.OpNone || c.Op == traceql.OpExists
	})
}

// loadsNil reports whether one of a's own conditions is `= nil`, which loads
// the string "nil" for a span or element without the field.
func loadsNil(a spanAttribute) bool {
	return slices.ContainsFunc(a.conds, func(c traceql.FetchCondition) bool { return c.Op == traceql.OpNotExists })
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
// "nil" for a, a field of scope one of whose conditions is `= nil`: the
// span's map lacks the key and, unless a dedicated column holds a, holds a
// key no dedicated column holds. nil when the schema has no map for scope.
func nilLoaded(a traceql.Attribute, scope traceql.AttributeScope, s schema.Traces) chplan.Expr {
	column := scopeAttributeMap(scope, s)
	if column == "" {
		return nil
	}
	absent := &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{&chplan.FuncCall{
		Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}, &chplan.LitString{V: a.Name}},
	}}}
	if _, dedicated := dedicatedColumns[scope][a.Name]; dedicated {
		return absent
	}
	return conjoin(absent, carriesPooledKey(column, scope))
}

// carriesPooledKey holds on a span row whose map column, of scope, holds a
// key no dedicated column of scope holds:
//
//	arrayExists(k -> NOT has([<dedicated keys>], k), mapKeys(<column>))
func carriesPooledKey(column string, scope traceql.AttributeScope) chplan.Expr {
	const keyParam = "k"
	keys := &chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}}
	dedicated := dedicatedColumns[scope]
	if len(dedicated) == 0 {
		return &chplan.Binary{Op: chplan.OpGt, Left: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{keys}}, Right: &chplan.LitInt{V: 0}}
	}
	names := make([]string, 0, len(dedicated))
	for name := range dedicated {
		names = append(names, name)
	}
	slices.Sort(names)
	set := &chplan.FuncCall{Fn: chplan.FnArray}
	for _, name := range names {
		set.Args = append(set.Args, &chplan.LitString{V: name})
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayExists, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{keyParam}, Body: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{set, &chplan.BareIdent{Name: keyParam}}},
		}}},
		keys,
	}}
}
