package chsql

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// The label-rewrite renderers (exprLabelReplace, labelReplaceSubstitution,
// labelReplaceSegment, labelReplaceSource, exprLabelJoin) reach the emitter only through
// PromQL lowering, so for a long time nothing in this package rendered one and
// their mutants were reported NOT COVERED rather than killed. Coverage that
// arrives incidentally — a plan-shape test that happens to lower
// `label_replace(...)` and only asserts the outermost SELECT list — turns that
// exclusion into a survival: the mutants become COVERED and LIVED without a
// single new assertion about the SQL these functions actually produce.
//
// The tests below render each shape directly and pin the whole emitted string
// together with its bound arguments. A renderer that returns early, drops a
// recursion, or misplaces a separator changes that string, so every branch in
// these five functions is asserted rather than merely executed.

// attrsMap is the Map(String, String) input every label-rewrite expression
// takes in practice: the Attributes column of a Sample row.
func attrsMap() chplan.Expr { return &chplan.ColumnRef{Name: "Attributes"} }

// renderExpr renders e and fails the test if the builder rejects it.
func renderExpr(t *testing.T, e chplan.Expr) (string, []any) {
	t.Helper()

	b := NewBuilder()
	if err := b.Expr(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql, args, err := b.Build()
	if err != nil {
		t.Fatalf("unexpected build error: %v", err)
	}
	return sql, args
}

// assertRender compares the rendered SQL and bound arguments against the
// expected pair, reporting both halves so a failure names what moved.
func assertRender(t *testing.T, gotSQL string, gotArgs []any, wantSQL string, wantArgs []any) {
	t.Helper()

	if gotSQL != wantSQL {
		t.Errorf("SQL mismatch\n got: %s\nwant: %s", gotSQL, wantSQL)
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Errorf("args mismatch\n got: %#v\nwant: %#v", gotArgs, wantArgs)
	}
}

// TestMutation_ExprLabelReplace_TemplateForm pins the whole rendering of the
// `replaceRegexpOne` form — the shape taken when the replacement template
// carries no capture reference above CH's substitution ceiling, so
// chplan.LabelReplace describes the value with Replacement and leaves Segments
// empty.
//
// Kills labelReplaceSubstitution's `len(l.Segments) == 0` guard, which under
// negation sends an empty decomposition down the concat path and renders
// `concat()`. The regex reads no invalid UTF-8 byte, so the shape is the
// unguarded one (see labelReplaceValue).
func TestMutation_ExprLabelReplace_TemplateForm(t *testing.T) {
	t.Parallel()

	sql, args := renderExpr(t, &chplan.LabelReplace{
		Map:              attrsMap(),
		Dst:              "dst",
		Replacement:      "v-$1",
		Src:              "src",
		Regex:            "([a-z]*)",
		EmptyReplacement: "",
	})

	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', if(match(`Attributes`[?], ?), "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"replaceRegexpOne(`Attributes`[?], ?, ?)))), `Attributes`))",
		[]any{"src", "(?s)^(?:([a-z]*))$", "dst", "src", "", "src", "(?s)^(?:([a-z]*))$", "v-$1"},
	)
}

// TestExprLabelReplace_KeepsUnmatched pins that a map the regex does not match
// comes back as it is under KeepsUnmatched, and that the flag tells two
// expressions apart.
func TestExprLabelReplace_KeepsUnmatched(t *testing.T) {
	t.Parallel()

	keeps := &chplan.LabelReplace{Map: attrsMap(), Dst: "dst", Replacement: "v", Src: "src", Regex: "[a-z]+", KeepsUnmatched: true}
	sql, args := renderExpr(t, keeps)
	assertRender(
		t, sql, args,
		"if(match(`Attributes`[?], ?), mapFilter((k, v) -> v != '', "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"replaceRegexpOne(`Attributes`[?], ?, ?))))), `Attributes`)",
		[]any{"src", "(?s)^(?:[a-z]+)$", "dst", "src", "", "src", "(?s)^(?:[a-z]+)$", "v"},
	)
	drops := *keeps
	drops.KeepsUnmatched = false
	if keeps.Equal(&drops) {
		t.Error("a label_replace that keeps empty labels equals one that does not")
	}
}

// TestMutation_ExprLabelReplace_SegmentForm pins the `concat` over
// `extractGroups` form, exercising all three segment kinds in one template:
// a literal run, the whole-match group read off the source value, and a
// capture group above the `\9` ceiling that the template path cannot express.
//
// Kills labelReplaceSegment's switch arms — a segment routed to the wrong arm
// renders a bound literal where an `extractGroups` subscript belongs, or vice
// versa.
func TestMutation_ExprLabelReplace_SegmentForm(t *testing.T) {
	t.Parallel()

	const groupAboveTemplateCeiling = 12

	sql, args := renderExpr(t, &chplan.LabelReplace{
		Map:              attrsMap(),
		Dst:              "dst",
		Src:              "src",
		Regex:            "([a-z]*)",
		EmptyReplacement: "empty",
		Segments: []chplan.LabelReplaceSegment{
			{Literal: "pre-", Group: chplan.NoCaptureGroup},
			{Group: chplan.WholeMatchGroup},
			{Group: groupAboveTemplateCeiling},
		},
	})

	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', if(match(`Attributes`[?], ?), "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"concat(?, `Attributes`[?], extractGroups(`Attributes`[?], ?)[?])))), `Attributes`))",
		[]any{
			"src", "(?s)^(?:([a-z]*))$", "dst", "src", "empty",
			"pre-", "src", "src", "(?s)^(?:([a-z]*))$", int64(groupAboveTemplateCeiling),
		},
	)
}

// TestMutation_ExprLabelReplace_WholeMatchAnchorsMaySplit pins the #3663
// fix: when l.Regex's anchors may split across a top-level alternation
// (labelReplaceAnchorsMaySplit reports true — see regex_pattern_test.go
// and qlcommon.TestRegexAnchorsMaySplit for why `a)|(b` is such a regex),
// the whole-match segment can no longer read `Attributes[?]` directly,
// because a match is no longer guaranteed to span the entire source
// value. It must read back the actual matched span through a dedicated
// capturing wrapper instead.
//
// Contrast with TestMutation_ExprLabelReplace_SegmentForm, whose regex
// `([a-z]*)` cannot split: there the whole-match segment renders the bare
// `Attributes[?]` subscript. Swapping in a splitting regex must change
// that rendering — this test is what would fail if
// labelReplaceAnchorsMaySplit's result were ignored (or negated) in
// labelReplaceSegment's WholeMatchGroup arm.
func TestMutation_ExprLabelReplace_WholeMatchAnchorsMaySplit(t *testing.T) {
	t.Parallel()

	sql, args := renderExpr(t, &chplan.LabelReplace{
		Map:              attrsMap(),
		Dst:              "dst",
		Src:              "src",
		Regex:            `a)|(b`,
		EmptyReplacement: "empty",
		Segments: []chplan.LabelReplaceSegment{
			{Literal: "[", Group: chplan.NoCaptureGroup},
			{Group: chplan.WholeMatchGroup},
			{Literal: "]", Group: chplan.NoCaptureGroup},
		},
	})

	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', if(match(`Attributes`[?], ?), "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"concat(?, extractGroups(`Attributes`[?], ?)[?], ?)))), `Attributes`))",
		[]any{
			"src", "^(?s:a)|(b)$", "dst", "src", "empty",
			"[", "src", "^((?s:a)|(b))$", int64(1), "]",
		},
	)
}

// TestMutation_ExprLabelReplace_SharedCaptureNameForm pins the
// `arrayFirst` selection a segment carrying Fallbacks renders — the shape
// a `$name` reference takes when several capture groups share that name
// and none of them can match the empty string (#1768).
//
// Go's ExpandString picks the first like-named group that took part in
// the match; over non-nullable groups that is the first with a non-empty
// capture, so the emitted SQL searches the carriers' `extractGroups`
// subscripts IN ORDER. Pinning the whole string is what makes the order
// an assertion: a renderer that emitted the fallbacks first, dropped one,
// or reused a single subscript changes it.
//
// Kills labelReplaceSegment's `len(seg.Fallbacks) == 0` guard, which under
// negation renders the bare subscript for a selection (silently answering
// with whichever group happens to be first) and the whole search for a
// plain reference.
func TestMutation_ExprLabelReplace_SharedCaptureNameForm(t *testing.T) {
	t.Parallel()

	sql, args := renderExpr(t, &chplan.LabelReplace{
		Map:              attrsMap(),
		Dst:              "dst",
		Src:              "src",
		Regex:            "(a)|(b)",
		EmptyReplacement: "",
		Segments: []chplan.LabelReplaceSegment{
			{Literal: "v=", Group: chplan.NoCaptureGroup},
			{Group: 1, Fallbacks: []int{2, 3}},
		},
	})

	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', if(match(`Attributes`[?], ?), "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"concat(?, arrayFirst(x -> x != ?, ["+
			"extractGroups(`Attributes`[?], ?)[?], "+
			"extractGroups(`Attributes`[?], ?)[?], "+
			"extractGroups(`Attributes`[?], ?)[?]]))))), `Attributes`))",
		[]any{
			"src", "(?s)^(?:(a)|(b))$", "dst", "src", "",
			"v=", "",
			"src", "(?s)^(?:(a)|(b))$", int64(1),
			"src", "(?s)^(?:(a)|(b))$", int64(2),
			"src", "(?s)^(?:(a)|(b))$", int64(3),
		},
	)
}

// TestMutation_ExprLabelReplace_MapErrorPropagates pins that an unrenderable
// Map reaches the caller rather than rendering as silently truncated SQL.
// Paired with the shape assertions above so it cannot pass by rejecting every
// LabelReplace.
func TestMutation_ExprLabelReplace_MapErrorPropagates(t *testing.T) {
	t.Parallel()

	err := NewBuilder().Expr(&chplan.LabelReplace{
		Map:   errExpr(),
		Dst:   "dst",
		Src:   "src",
		Regex: ".*",
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("LabelReplace with an unrenderable Map must return ErrUnsupported, got %v", err)
	}
}

// TestMutation_ExprLabelJoin_MultiSourceSeparator pins the whole rendering of
// label_join over more than one source label. Two sources are the minimum that
// distinguishes the separator's position.
//
// Kills exprLabelJoin's `i > 0` guard under both mutators —
// CONDITIONALS_BOUNDARY (`i >= 0`) prefixes the array with a separator before
// the first element, CONDITIONALS_NEGATION (`i <= 0`) moves it there and drops
// the one between — and the CONDITIONALS_NEGATION on both `err != nil` guards,
// which return nil early on the success path and truncate the SQL.
func TestMutation_ExprLabelJoin_MultiSourceSeparator(t *testing.T) {
	t.Parallel()

	sql, args := renderExpr(t, &chplan.LabelJoin{
		Map:       attrsMap(),
		Dst:       "dst",
		Separator: "-",
		Srcs:      []string{"a", "b"},
	})

	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', mapUpdate(`Attributes`, "+
			"map(?, arrayStringConcat([`Attributes`[?], `Attributes`[?]], ?))))",
		[]any{"dst", "a", "b", "-"},
	)

	if strings.Contains(sql, "[, ") {
		t.Errorf("separator must not precede the first source: %s", sql)
	}
}

// TestMutation_ExprLabelJoin_MapErrorPropagates pins that an unrenderable Map
// reaches the caller, for the same reason as the LabelReplace sibling.
func TestMutation_ExprLabelJoin_MapErrorPropagates(t *testing.T) {
	t.Parallel()

	err := NewBuilder().Expr(&chplan.LabelJoin{
		Map:  errExpr(),
		Dst:  "dst",
		Srcs: []string{"a"},
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("LabelJoin with an unrenderable Map must return ErrUnsupported, got %v", err)
	}
}

// TestMutation_ExprLabelReplace_ProbedCarrierForm pins the shape a
// selection takes when a carrier's own capture cannot report whether it
// took part in the match: `arrayFirst` over TWO arrays, testing the
// participation array and answering from the value array, over the
// REWRITTEN regex whose synthetic groups the probes index.
//
// Both halves are assertions. Emitting the single-array form would test
// the carrier's own capture and answer with a later carrier's text on
// exactly the rows the rewrite exists for; emitting the original regex
// would index groups that the rewrite renumbered, silently reading the
// wrong ones.
//
// Kills labelReplaceSegment's `len(seg.Probes) == 0` guard and
// labelReplaceExtractRegex's `l.ProbedRegex == ""` guard.
func TestMutation_ExprLabelReplace_ProbedCarrierForm(t *testing.T) {
	t.Parallel()

	sql, args := renderExpr(t, &chplan.LabelReplace{
		Map:              attrsMap(),
		Dst:              "dst",
		Src:              "src",
		Regex:            `(?:x(?P<dup>a?))?(?P<dup>b)`,
		ProbedRegex:      `(?:(?P<cerberusprobe0>x(?P<dup>a?)))?(?P<dup>b)`,
		EmptyReplacement: "",
		Segments: []chplan.LabelReplaceSegment{
			{Group: 2, Fallbacks: []int{3}, Probes: []int{1, 3}},
		},
	})

	const probed = `(?s)^(?:(?:(?P<cerberusprobe0>x(?P<dup>a?)))?(?P<dup>b))$`
	assertRender(
		t, sql, args,
		"mapFilter((k, v) -> v != '', if(match(`Attributes`[?], ?), "+
			"mapUpdate(`Attributes`, map(?, if(empty(`Attributes`[?]), ?, "+
			"concat(arrayFirst((x, p) -> p != ?, ["+
			"extractGroups(`Attributes`[?], ?)[?], "+
			"extractGroups(`Attributes`[?], ?)[?]], ["+
			"extractGroups(`Attributes`[?], ?)[?], "+
			"extractGroups(`Attributes`[?], ?)[?]]))))), `Attributes`))",
		[]any{
			// The match() test keeps the ORIGINAL regex: it accepts the
			// same strings, and no numbering is read off it.
			"src", "(?s)^(?:(?:x(?P<dup>a?))?(?P<dup>b))$", "dst", "src", "",
			"",
			"src", probed, int64(2),
			"src", probed, int64(3),
			"src", probed, int64(1),
			"src", probed, int64(3),
		},
	)
}
