// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
)

// The type a returned span attribute value is rendered with: reference
// Tempo returns the type its block stored (Static.AsAnyValue), and the
// OTel-ClickHouse attribute maps keep only the text, so the envelope types a
// value by what the query fixes about it, as docs/engine.md ("TraceQL search
// attribute types") states. A condition's int, float or boolean literal fixes
// the type of the values it loads because Tempo's fetch layer reads such a
// condition from that typed value column alone (createAttributeIterator).

// literalKinds are the kinds a literal operand gives the values its
// condition loads, in the order a value satisfying several takes them.
var literalKinds = []GroupValueKind{GroupValueBool, GroupValueInt, GroupValueFloat}

// literalKind is the kind a condition's literal of type t gives the value it
// loads; ok is false for a literal that leaves the value's type unknown (a
// string, a duration, nil).
func literalKind(t traceql.StaticType) (GroupValueKind, bool) {
	switch t {
	case traceql.TypeBoolean, traceql.TypeBooleanArray:
		return GroupValueBool, true
	case traceql.TypeInt, traceql.TypeIntArray:
		return GroupValueInt, true
	case traceql.TypeFloat, traceql.TypeFloatArray:
		return GroupValueFloat, true
	}
	return 0, false
}

// conditionsOfKind returns the conditions among conds whose literal gives
// the value they load kind.
func conditionsOfKind(conds []traceql.FetchCondition, kind GroupValueKind) []traceql.FetchCondition {
	var out []traceql.FetchCondition
	for _, c := range conds {
		if c.Op == traceql.OpNone || c.Op == traceql.OpExists || c.Op == traceql.OpNotExists {
			continue
		}
		if k, ok := literalKind(c.Operand.Type); ok && k == kind {
			out = append(out, c)
		}
	}
	return out
}

// entryKinds builds the kind of one entry (poolKeyParam, poolValueParam) of a
// scope's attribute map: the kind of the first arm whose predicate holds, and
// GroupValueString when none does.
type entryKinds struct {
	arms []chplan.Expr
}

// add appends an arm: kind when when holds.
func (k *entryKinds) add(when chplan.Expr, kind GroupValueKind) {
	k.arms = append(k.arms, when, kindText(kind))
}

// addLiterals appends, for each kind of literalKinds, the arm that holds on
// an entry whose key is one of names and whose value satisfies a condition
// of conds with a literal of that kind. pred lowers those conditions to the
// predicate over the entry's value.
func (k *entryKinds) addLiterals(names []string, conds []traceql.FetchCondition, pred func([]traceql.FetchCondition) (chplan.Expr, error)) error {
	for _, kind := range literalKinds {
		typed := conditionsOfKind(conds, kind)
		if len(typed) == 0 {
			continue
		}
		holds, err := pred(typed)
		if err != nil {
			return err
		}
		k.add(conjoin(keyIn(names), holds), kind)
	}
	return nil
}

// addNumbers appends the arms of a numeric read of the attributes names: an
// int when the entry's text is an integer, a double when it is another
// number.
func (k *entryKinds) addNumbers(names []string) {
	if len(names) == 0 {
		return
	}
	parses := func(fn chplan.Fn) chplan.Expr {
		return conjoin(keyIn(names), &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: fn, Args: []chplan.Expr{notNullValue()}},
		}})
	}
	k.add(parses(chplan.FnToInt64OrNull), GroupValueInt)
	k.add(parses(chplan.FnToFloat64OrNull), GroupValueFloat)
}

// expr is the entry's kind, as the one-letter text of a GroupValueKind; nil
// when every entry is a string.
func (k *entryKinds) expr() chplan.Expr {
	if len(k.arms) == 0 {
		return nil
	}
	args := append(append([]chplan.Expr(nil), k.arms...), kindText(GroupValueString))
	return &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: args}
}

// kindText is the text of kind in an AttributeLabel.
func kindText(kind GroupValueKind) chplan.Expr {
	return &chplan.LitString{V: string(kind)}
}

// numericNames returns the names of the fields of fields the query reads as
// numbers (spanAttribute.numeric).
func numericNames(fields []pooledFieldAt) []string {
	var out []string
	for _, f := range fields {
		if f.attr.numeric {
			out = append(out, f.attr.attr.Name)
		}
	}
	return out
}

// readsAsNumber reports whether one of reads, the attributes a query reads
// as numbers, is a: the same field, or an unscoped attribute of a's name
// when a is the span's or the resource's (spanAttributesOf splits an
// unscoped attribute into those two fields).
func readsAsNumber(a traceql.Attribute, reads []traceql.Attribute) bool {
	if a.Intrinsic != traceql.IntrinsicNone {
		return false
	}
	for _, r := range reads {
		if r.Intrinsic != traceql.IntrinsicNone || r.Parent != a.Parent || r.Name != a.Name {
			continue
		}
		if r.Scope == a.Scope {
			return true
		}
		if r.Scope == traceql.AttributeScopeNone && (a.Scope == traceql.AttributeScopeSpan || a.Scope == traceql.AttributeScopeResource) {
			return true
		}
	}
	return false
}

// dedicatedColumnKind is the kind of a value read through the dedicated
// column of scope that holds the attribute name, and whether one does.
func dedicatedColumnKind(name string, scope traceql.AttributeScope) (GroupValueKind, bool) {
	typ, ok := dedicatedColumns[scope][name]
	if !ok {
		return 0, false
	}
	if kind, typed := literalKind(typ); typed {
		return kind, true
	}
	return GroupValueString, true
}
