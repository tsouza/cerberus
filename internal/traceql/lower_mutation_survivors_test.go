package traceql

import (
	"slices"
	"testing"

	tempoql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Mutation-coverage tests for the five `CONDITIONALS_NEGATION` survivors
// tracked by #1524: gremlins-phase4-traceql-lower run 30695961440 recorded
// nine LIVED mutants on lower.go, two of which (inside the now-deleted
// spansetArmExposesSpanID) no longer exist — #1413 removed that function
// when it folded span-identity tracking into mapSetOp's own
// alignUnionArms call. The remaining five all still exist, unchanged in
// substance:
//
//	isNarrowSpanProjection  lower.go:`len(p.Replacements) != 0`
//	isNarrowSpanProjection  lower.go:`len(p.Projections) != len(want)`
//	lowerInOperation        lower.go:lowerInOperation:`absentAttributePredicate(attr, s); absent`
//	attributeHasNoBacking   lower.go:`attr.Scope == traceql.AttributeScopeInstrumentation && s.ScopeAttributesColumn == ""`
//	coerceBoolFieldAccess   lower.go:coerceBoolFieldAccess:`op != chplan.OpEq && op != chplan.OpNe`
//
// Each test below calls the mutated function/call-site directly and asserts
// the CONCRETE result on both sides of the guard, so a CONDITIONALS_NEGATION
// mutant (which wraps the whole guard condition in `!(...)`) flips at least
// one assertion's expected outcome.

// TestIsNarrowSpanProjection_ReplacementsGuard pins the
// lower.go:`len(p.Replacements) != 0` guard. The mutant flips it to
// `== 0`, which:
//   - on the canonical envelope (Replacements empty) short-circuits false
//     instead of falling through to the (matching) shape check;
//   - on a Project WITH Replacements set skips the short-circuit and falls
//     through to the shape check, wrongly accepting it.
func TestIsNarrowSpanProjection_ReplacementsGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	canonical := narrowSpanProjection(nil, s).(*chplan.Project)
	if !isNarrowSpanProjection(canonical, s) {
		t.Fatalf("isNarrowSpanProjection rejected the canonical narrow envelope (empty Replacements)")
	}

	withReplacements := narrowSpanProjection(nil, s).(*chplan.Project)
	withReplacements.Replacements = []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "SpanName"}}}
	if isNarrowSpanProjection(withReplacements, s) {
		t.Errorf("isNarrowSpanProjection accepted a Project with non-empty Replacements; want rejected")
	}
}

// TestIsNarrowSpanProjection_ProjectionCountGuard pins the
// lower.go:`len(p.Projections) != len(want)` guard. The mutant flips it
// to `==`, which:
//   - on the exact-length canonical envelope short-circuits false instead of
//     running the per-column check that confirms it;
//   - on a Project with an EXTRA projection skips the short-circuit and lets
//     the per-column loop index past `want`'s bounds.
func TestIsNarrowSpanProjection_ProjectionCountGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	canonical := narrowSpanProjection(nil, s).(*chplan.Project)
	if !isNarrowSpanProjection(canonical, s) {
		t.Fatalf("isNarrowSpanProjection rejected an exact-length narrow envelope")
	}

	extra := narrowSpanProjection(nil, s).(*chplan.Project)
	extra.Projections = append(extra.Projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: "Extra"}})
	if isNarrowSpanProjection(extra, s) {
		t.Errorf("isNarrowSpanProjection accepted a Project with an extra projection column; want rejected (length mismatch)")
	}
}

// TestIsNarrowSpanProjection_PerColumnGuard pins the per-column rejection
// guard lower.go:`!ok || projection.Alias != "" || column.Name != want[i]`.
// This guard was previously NOT_COVERED — nothing exercised
// isNarrowSpanProjection's loop body at all — so the two length guards above
// were the only ones gremlins could even attempt to kill. Reaching the loop
// (as the two tests above now do) makes this three-way OR live too; each arm
// gets its own discriminating negative case here so none of them regress to
// a fresh LIVED survivor.
func TestIsNarrowSpanProjection_PerColumnGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	// Not a *chplan.ColumnRef: `!ok` must reject.
	notColumnRef := narrowSpanProjection(nil, s).(*chplan.Project)
	notColumnRef.Projections[0].Expr = &chplan.LitString{V: "not-a-column"}
	if isNarrowSpanProjection(notColumnRef, s) {
		t.Errorf("isNarrowSpanProjection accepted a non-ColumnRef projection; want rejected")
	}

	// A non-empty Alias: `projection.Alias != \"\"` must reject.
	aliased := narrowSpanProjection(nil, s).(*chplan.Project)
	aliased.Projections[0].Alias = "aliased"
	if isNarrowSpanProjection(aliased, s) {
		t.Errorf("isNarrowSpanProjection accepted an aliased projection; want rejected")
	}

	// Right position, wrong column name: `column.Name != want[i]` must reject.
	wrongName := narrowSpanProjection(nil, s).(*chplan.Project)
	wrongName.Projections[0].Expr = &chplan.ColumnRef{Name: "NotTheKeyColumn"}
	if isNarrowSpanProjection(wrongName, s) {
		t.Errorf("isNarrowSpanProjection accepted a projection with the wrong column name; want rejected")
	}
}

// TestLowerInOperation_AbsentAttributeGuard pins the `; absent` guard
// lower.go:lowerInOperation:`absentAttributePredicate(attr, s); absent`. The mutant flips it
// to `; !absent`, which:
//   - on a backed attribute (absent == false) wrongly fires the early
//     return, yielding the (nil, nil) zero value instead of a membership
//     predicate;
//   - on an unbacked attribute (absent == true) wrongly SKIPS the early
//     return and falls through to generic lowering instead of the constant
//     predicate.
//
// The backed case looks for an *InList ANYWHERE in the returned tree rather
// than at its root: a Map-carried attribute now carries the existence probe
// as an enclosing `mapContains(...) AND …` conjunct (needsAbsenceGuard), so
// the root is that AND. Both polarities of the unbacked case are asserted,
// because `NOT IN` is the one the constant used to get wrong — it answered
// TRUE where reference answers false, making the folded spelling of
// `{ x != "a" && x != "b" }` match every span.
func TestLowerInOperation_AbsentAttributeGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()

	backed := &tempoql.BinaryOperation{
		Op:  tempoql.OpIn,
		LHS: tempoql.NewScopedAttribute(tempoql.AttributeScopeSpan, false, "http.status_code"),
		RHS: tempoql.NewStaticStringArray([]string{"200", "201"}),
	}
	got, err := lowerInOperation(backed, s)
	if err != nil {
		t.Fatalf("lowerInOperation(backed attribute IN [...]): unexpected error: %v", err)
	}
	if !containsInList(got) {
		t.Fatalf("lowerInOperation(backed attribute IN [...]) = %#v; want a tree carrying an *chplan.InList", got)
	}

	unbacked := &tempoql.BinaryOperation{
		// IntrinsicChildCount has no per-span OTel-CH column (see
		// attributeHasNoBacking); reference Tempo resolves it to StaticNil, so
		// `childCount IN [...]` is constant-false.
		Op:  tempoql.OpIn,
		LHS: tempoql.NewIntrinsic(tempoql.IntrinsicChildCount),
		RHS: tempoql.NewStaticIntArray([]int{1, 2}),
	}
	got, err = lowerInOperation(unbacked, s)
	if err != nil {
		t.Fatalf("lowerInOperation(unbacked attribute IN [...]): unexpected error: %v", err)
	}
	lit, ok := got.(*chplan.LitBool)
	if !ok || lit.V {
		t.Errorf("lowerInOperation(unbacked attribute IN [...]) = %#v; want LitBool{V:false}", got)
	}

	// NOT IN over the same unbacked attribute is ALSO constant-false.
	// Reference never evaluates the membership: binaryTypesValid admits a
	// TypeNil operand for `=` / `!=` only (its
	// `case TypeNil, TypeStatus, TypeKind` arm in enum_operators.go), so
	// OpNotIn fails the type check and execute returns StaticFalse
	// (ast_execute.go) rather than negating a false membership into a
	// true predicate.
	notIn := &tempoql.BinaryOperation{
		Op:  tempoql.OpNotIn,
		LHS: tempoql.NewIntrinsic(tempoql.IntrinsicChildCount),
		RHS: tempoql.NewStaticIntArray([]int{1, 2}),
	}
	got, err = lowerInOperation(notIn, s)
	if err != nil {
		t.Fatalf("lowerInOperation(unbacked attribute NOT IN [...]): unexpected error: %v", err)
	}
	lit, ok = got.(*chplan.LitBool)
	if !ok || lit.V {
		t.Errorf("lowerInOperation(unbacked attribute NOT IN [...]) = %#v; want LitBool{V:false}", got)
	}
}

// containsInList reports whether e is, or encloses, a chplan.InList. The
// membership lowering wraps its InList in the attribute-existence conjunct
// for a Map-carried attribute, so the assertion that a membership was built
// at all cannot be a root type-assertion.
func containsInList(e chplan.Expr) bool {
	switch v := e.(type) {
	case *chplan.InList:
		return true
	case *chplan.Binary:
		return containsInList(v.Left) || containsInList(v.Right)
	case *chplan.FuncCall:
		if slices.ContainsFunc(v.Args, containsInList) {
			return true
		}
	}
	return false
}

// TestAttributeHasNoBacking_InstrumentationScopeGuard pins the predicate
// lower.go:`attr.Scope == traceql.AttributeScopeInstrumentation && s.ScopeAttributesColumn == ""`.
// The mutant negates the whole expression,
// which flips every one of the three cases below.
func TestAttributeHasNoBacking_InstrumentationScopeGuard(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces() // ScopeAttributesColumn == "" by default

	instrAttr := tempoql.NewScopedAttribute(tempoql.AttributeScopeInstrumentation, false, "some.attr")
	if !attributeHasNoBacking(instrAttr, s) {
		t.Errorf("attributeHasNoBacking(instrumentation-scoped, no ScopeAttributesColumn) = false; want true")
	}

	spanAttr := tempoql.NewScopedAttribute(tempoql.AttributeScopeSpan, false, "http.status_code")
	if attributeHasNoBacking(spanAttr, s) {
		t.Errorf("attributeHasNoBacking(span-scoped) = true; want false (span attributes have real backing)")
	}

	// Same instrumentation scope, but the schema now configures a real
	// ScopeAttributesColumn — the guard must read the schema, not just the
	// scope, so this now HAS backing.
	withScopeCol := s
	withScopeCol.ScopeAttributesColumn = "ScopeAttributes"
	if attributeHasNoBacking(instrAttr, withScopeCol) {
		t.Errorf("attributeHasNoBacking(instrumentation-scoped, WITH ScopeAttributesColumn) = true; want false")
	}
}

// TestCoerceBoolFieldAccess_OpGuard pins the guard
// lower.go:coerceBoolFieldAccess:`op != chplan.OpEq && op != chplan.OpNe`. The mutant flips it
// to `op == OpEq || op == OpNe`, which:
//   - on OpEq wrongly fires the early return, leaving the LitBool operand
//     un-coerced instead of rewritten to its OTel-CH string encoding;
//   - on a non-equality op (OpAnd) wrongly SKIPS the early return and
//     coerces an operand that must be left alone.
func TestCoerceBoolFieldAccess_OpGuard(t *testing.T) {
	t.Parallel()

	fa := &chplan.FieldAccess{Source: &chplan.ColumnRef{Name: "SpanAttributes"}, Path: "cache.hit"}
	tru := &chplan.LitBool{V: true}

	lhs, rhs := coerceBoolFieldAccess(chplan.OpEq, fa, tru)
	if lhs != chplan.Expr(fa) {
		t.Errorf("coerceBoolFieldAccess(OpEq) lhs = %#v; want the FieldAccess unchanged", lhs)
	}
	rstr, ok := rhs.(*chplan.LitString)
	if !ok || rstr.V != "true" {
		t.Errorf("coerceBoolFieldAccess(OpEq) rhs = %#v; want LitString{V:\"true\"}", rhs)
	}

	lhs2, rhs2 := coerceBoolFieldAccess(chplan.OpAnd, fa, tru)
	if lhs2 != chplan.Expr(fa) || rhs2 != chplan.Expr(tru) {
		t.Errorf("coerceBoolFieldAccess(OpAnd) = (%#v, %#v); want both operands unchanged (non-equality op must not coerce)", lhs2, rhs2)
	}
}

// TestAlignUnionArms_SameShapePairsPassThrough pins that only a mixed pair
// is reshaped: two wide arms and two narrow arms already line up column for
// column, so both come back untouched.
func TestAlignUnionArms_SameShapePairsPassThrough(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	wide := func() chplan.Node { return SpanScan(s) }
	narrow := func() chplan.Node { return narrowSpanProjection(SpanScan(s), s) }
	for _, tc := range []struct {
		name        string
		left, right chplan.Node
	}{
		{"wide pair", wide(), wide()},
		{"narrow pair", narrow(), narrow()},
	} {
		arm := func(n chplan.Node) unionArm {
			return unionArm{narrow: isNarrowSpanArm(n, s), open: n.RowType().Open}
		}
		gotL, gotR, _, _ := alignUnionArms(tc.left, tc.right, arm(tc.left), arm(tc.right), s)
		if gotL != tc.left || gotR != tc.right {
			t.Errorf("%s: alignUnionArms reshaped a same-shape pair: got %T, %T", tc.name, gotL, gotR)
		}
	}
}
