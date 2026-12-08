package ast

import (
	"strings"
)

// Attribute is a reference to a span/resource/trace field or an intrinsic.
// All fields are exported because lowering reads them directly and compares
// Attribute values for the zero value, so the struct is kept comparable (no
// slice/map fields).
type Attribute struct {
	Name      string
	Scope     AttributeScope
	Parent    bool
	Intrinsic Intrinsic
	// Spelling records which ScopedIntrinsic* surface spelling produced
	// Intrinsic, for the handful of intrinsics reachable through both a
	// bare identifier and a scope-colon form (span:status vs status,
	// trace:duration vs duration, …) that lower and validate identically —
	// Intrinsic itself always holds the bare constant so every existing
	// switch over it keeps seeing one value regardless of spelling. It is
	// IntrinsicNone (the zero value) for a bare spelling and for any
	// intrinsic with only one spelling (span:id, event:name, …), whose own
	// Intrinsic.String() already renders the sole scoped form. Read only
	// by String(); see scopedIntrinsic in parser.go for where it is set.
	Spelling Intrinsic
}

func (Attribute) isFieldExpression() {}

// impliedType returns the static type an intrinsic resolves to; ordinary
// scoped attributes are query-time typed (TypeAttribute).
func (a Attribute) impliedType() StaticType {
	switch a.Intrinsic {
	case IntrinsicDuration, IntrinsicEventTimeSinceStart, IntrinsicTraceDuration:
		return TypeDuration
	case IntrinsicChildCount, IntrinsicNestedSetLeft, IntrinsicNestedSetRight, IntrinsicNestedSetParent:
		return TypeInt
	case IntrinsicName, IntrinsicStatusMessage, IntrinsicEventName,
		IntrinsicLinkTraceID, IntrinsicLinkSpanID, IntrinsicTraceRootService,
		IntrinsicTraceRootSpan, IntrinsicTraceID, IntrinsicSpanID, IntrinsicParentID:
		return TypeString
	case IntrinsicStatus:
		return TypeStatus
	case IntrinsicKind:
		return TypeKind
	case IntrinsicParent:
		return TypeNil
	default:
		return TypeAttribute
	}
}

// NewAttribute builds an unscoped, dotted-form attribute (the `.name`
// spelling). It never resolves an intrinsic: upstream Tempo only reaches
// intrinsics through their own dedicated bare-identifier grammar productions
// (NewIntrinsic) or the scoped/parent form's guarded resolution
// (NewScopedAttribute), so `.name`, `.duration`, `.status`, etc. always name
// a real span attribute, even when they collide with an intrinsic's name.
func NewAttribute(name string) Attribute {
	return Attribute{Name: name, Intrinsic: IntrinsicNone}
}

// NewScopedAttribute builds a scoped (or parent-qualified) attribute. An
// intrinsic is only resolved for the bare unscoped, non-parent form, where
// a name like `duration` is a built-in rather than a user attribute.
func NewScopedAttribute(scope AttributeScope, parent bool, name string) Attribute {
	intrinsic := IntrinsicNone
	if scope == AttributeScopeNone && !parent {
		intrinsic = intrinsicFromString(name)
	}
	return Attribute{Scope: scope, Parent: parent, Name: name, Intrinsic: intrinsic}
}

// NewIntrinsic builds an attribute that refers to the given intrinsic.
func NewIntrinsic(n Intrinsic) Attribute {
	return Attribute{Scope: AttributeScopeNone, Name: n.String(), Intrinsic: n}
}

// Unscoped reports whether a is an attribute named with no scope (`.foo`),
// which reads the span and the resource attributes alike.
func (a Attribute) Unscoped() bool {
	return a.Intrinsic == IntrinsicNone && a.Scope == AttributeScopeNone
}

// SameField reports whether a and b name the same field: the same
// intrinsic whatever its spelling, or the same attribute name in the same
// scope and parent qualification.
func (a Attribute) SameField(b Attribute) bool {
	if a.Intrinsic != IntrinsicNone || b.Intrinsic != IntrinsicNone {
		return a.Intrinsic == b.Intrinsic
	}
	return a.Name == b.Name && a.Scope == b.Scope && a.Parent == b.Parent
}

func (a Attribute) String() string {
	// The surface path is the qualifiers, `parent` then the scope, and the
	// name, joined by dots. An unqualified user attribute is written with a
	// leading dot (`.name`); an unqualified intrinsic is written bare.
	var path []string
	if a.Parent {
		path = append(path, "parent")
	}
	if a.Scope != AttributeScopeNone {
		path = append(path, a.Scope.String())
	}
	name := a.surfaceName()
	if len(path) == 0 && a.Intrinsic == IntrinsicNone && name != "" {
		path = append(path, "")
	}
	if containsNonAttributeRune(name) {
		name = "\"" + name + "\""
	}
	return strings.Join(append(path, name), ".")
}

// surfaceName is the name the query spelled: a scoped spelling of an
// intrinsic that also has a bare form (span:status, trace:duration, …) as
// written rather than the bare Intrinsic it resolves to, else the
// intrinsic's own spelling, else the attribute name.
func (a Attribute) surfaceName() string {
	if a.Spelling != IntrinsicNone {
		return a.Spelling.String()
	}
	if a.Intrinsic != IntrinsicNone {
		return a.Intrinsic.String()
	}
	return a.Name
}

// containsNonAttributeRune reports whether s holds any rune that cannot
// appear in a bare attribute name and therefore forces quoting. It is the
// exact inverse of the lexer's allowedInBareAttribute, so the disallowed set (the
// structural punctuation plus whitespace) is defined in one place only.
func containsNonAttributeRune(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return !allowedInBareAttribute(r) })
}
