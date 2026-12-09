package ast

import (
	"slices"
	"testing"
)

// TestRegroupLeavesTraceFieldUnset pins, for each of the three trace-level
// search-summary fields, which queries reference Tempo answers with the field
// empty. Every row outside the second-pass group is a query sent to
// reference Tempo's /api/search, with the field's observed state recorded in
// want: true means every returned trace carried rootTraceName "" /
// durationMs 0 / rootServiceName "<root span not yet received>" for the field
// named, false means every returned trace carried the real value. The
// compatibility corpus replays a sample of each kind (the group_by_* /
// coalesce_* search cases). The second-pass rows follow Tempo's source:
// cerberus cannot yet answer a stage after a regrouping one (#4290), so no
// reference run compares them. The false rows matter as much as the true
// ones: an over-reporting walk would blank a field Tempo fills.
func TestRegroupLeavesTraceFieldUnset(t *testing.T) {
	t.Parallel()

	const (
		rootName = IntrinsicTraceRootSpan
		rootSvc  = IntrinsicTraceRootService
		traceDur = IntrinsicTraceDuration
	)
	cases := []struct {
		query string
		field Intrinsic
		want  bool
		why   string
	}{
		// by(...) clears AllConditions, so only a predicate-free read counts.
		{`{ } | by(rootName)`, rootName, true, "a bare by() key reads the intrinsic with no predicate"},
		{`{ } | by(rootName)`, rootSvc, false, "another trace intrinsic is still read in the second pass"},
		{`{ } | by(rootName)`, traceDur, false, "another trace intrinsic is still read in the second pass"},
		{`{ } | by(trace:rootName)`, rootName, true, "the scoped spelling is the same intrinsic"},
		{`{ } | by(rootServiceName)`, rootSvc, true, "rootServiceName behaves like rootName"},
		{`{ } | by(trace:duration)`, traceDur, true, "the scoped duration spelling"},
		{`{ } | by(traceDuration * 2)`, traceDur, true, "arithmetic is not a predicate the fetch layer can build"},
		{`{ } | by(rootName = name)`, rootName, true, "an attribute-vs-attribute comparison reads both with no predicate"},
		{`{ rootName = name } | by(kind)`, rootName, true, "the filter's predicate-free read counts too"},
		{`{ rootName =~ "GET.*" } | by(name)`, rootName, false, "a literal comparison carries a predicate"},
		{`{ rootName != nil } | by(name)`, rootName, false, "!= nil is an existence test, which carries its operator"},
		{`{ traceDuration > 1ms } | by(name)`, traceDur, false, "a literal comparison carries a predicate"},
		{`{ rootName != "x" } | by(name)`, rootName, false, "a literal inequality carries a predicate"},
		{`{ traceDuration + 1ms > 2ms } | by(name)`, traceDur, true, "arithmetic with a literal is no predicate"},
		{`{ (traceDuration + 1ms) != nil } | by(name)`, traceDur, true, "an existence test on an expression reads its operand with no predicate"},
		{`{ } | by(name) | select(rootName)`, rootName, false, "select() reads in the second pass"},
		{`{ } | select(name) | by(rootName)`, rootName, false, "every stage after select() reads in the second pass"},
		{`{ } | by(rootName) | coalesce()`, rootName, true, "a later coalesce() regroups again"},

		// coalesce() alone keeps AllConditions, so any first-pass read counts.
		{`{ } | coalesce()`, rootName, false, "nothing reads the intrinsic"},
		{`{ rootName =~ "GET.*" } | coalesce()`, rootName, true, "every condition must hold, so the predicate read suffices"},
		{`{ rootName != nil } | coalesce()`, rootName, true, "every condition must hold, so the existence read suffices"},
		{`{ traceDuration > 1ms } | coalesce()`, traceDur, true, "every condition must hold"},
		{`{ rootServiceName = "checkout" } | coalesce()`, rootSvc, true, "every condition must hold"},
		{`{ rootName =~ "GET.*" || name = "x" } | coalesce()`, rootName, false, "|| clears AllConditions and the read carries a predicate"},
		{`{ rootName = name || kind = server } | coalesce()`, rootName, true, "|| clears AllConditions but the read has no predicate"},
		{`{ rootName =~ "GET.*" } | count() > 0 | coalesce()`, rootName, false, "an aggregate clears AllConditions"},
		{`{ rootName =~ "GET.*" } && { } | coalesce()`, rootName, false, "a spanset operation clears AllConditions"},
		{`{ } | coalesce() | avg(traceDuration) > 1ms`, traceDur, true, "the aggregate reads its argument with no predicate"},

		// A spanset operation answers a clone of its input spanset, so a
		// regrouping operand leaves the trace-level fields in place.
		{`({ } | by(rootName)) && ({ })`, rootName, false, "the operation keeps its input spanset's fields"},
		{`({ } | coalesce()) || ({ kind = server })`, rootName, false, "the operation keeps its input spanset's fields"},

		// A second-pass read refills the field: select() reads its attributes
		// there, and so does every later stage whose attribute the first pass
		// does not already read with no predicate.
		{`{ } | by(rootName) | select(rootName)`, rootName, false, "select() reads rootName in the second pass"},
		{`{ rootName =~ "GET.*" } | coalesce() | select(rootName)`, rootName, false, "select() reads rootName in the second pass"},
		{`{ rootName =~ "GET.*" } | coalesce() | select(name) | by(rootName)`, rootName, false, "the later by() reads rootName in the second pass"},
		{`{ } | by(rootName) | select(name) | by(rootName)`, rootName, true, "the first pass already reads rootName with no predicate, so the later read stays out of the second pass"},

		// No regrouping stage: the pipeline returns the first pass's spansets,
		// which carry every trace-level field.
		{`{ } | select(rootName)`, rootName, false, "select() does not regroup"},
		{`{ rootName = name }`, rootName, false, "a plain filter does not regroup"},
		{`{ } | avg(traceDuration) > 100ms`, traceDur, false, "an aggregate filter does not regroup"},
	}
	for _, tc := range cases {
		expr, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		if got := expr.RegroupLeavesTraceFieldUnset(tc.field); got != tc.want {
			t.Errorf("%s: RegroupLeavesTraceFieldUnset(%s) = %v, want %v (%s)", tc.query, tc.field, got, tc.want, tc.why)
		}
	}
}

// TestRegroupLeavesTraceFieldUnset_OtherIntrinsics pins that an intrinsic
// backing no trace-level summary field is never reported, even where the
// same query blanks a trace-level one.
func TestRegroupLeavesTraceFieldUnset_OtherIntrinsics(t *testing.T) {
	t.Parallel()

	expr, err := Parse(`{ } | by(name)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []Intrinsic{IntrinsicName, IntrinsicDuration, IntrinsicNone} {
		if expr.RegroupLeavesTraceFieldUnset(in) {
			t.Errorf("RegroupLeavesTraceFieldUnset(%s) = true, want false", in)
		}
	}
	var nilExpr *RootExpr
	if nilExpr.RegroupLeavesTraceFieldUnset(IntrinsicTraceRootSpan) {
		t.Error("nil RootExpr reported a field unset")
	}
}

// TestFetchConditionsPassAndAllConditions pins which fetch pass each
// condition belongs to and when the first pass keeps AllConditions, as
// reference Tempo's Compile builds its FetchSpansRequest: select() and every
// stage after it read in the second pass, and a by(), an aggregate, a
// spanset operation or an OR clears AllConditions.
func TestFetchConditionsPassAndAllConditions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		query      string
		secondPass []bool
		all        bool
	}{
		{`{ event:name != "log" && event.exception.type = "IOError" }`, []bool{false, false}, true},
		{`{ event.exception.type = "IOError" || kind = server }`, []bool{false, false}, false},
		{`{ event.exception.type = "IOError" } | select(event:name)`, []bool{false, true}, true},
		{`{ link.relation = "parent" } | select(link:traceID) | by(name)`, []bool{false, true, true}, true},
		{`{ event:name = "exception" } | by(kind)`, []bool{false, false}, false},
		{`{ event:name = "exception" } && { kind = client }`, []bool{false, false}, false},
	}
	for _, tc := range cases {
		expr, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		conds := expr.FetchConditions()
		got := make([]bool, len(conds))
		for i, c := range conds {
			got[i] = c.SecondPass
		}
		if !slices.Equal(got, tc.secondPass) {
			t.Errorf("%s: SecondPass = %v, want %v", tc.query, got, tc.secondPass)
		}
		if all := expr.FetchAllConditions(); all != tc.all {
			t.Errorf("%s: FetchAllConditions() = %v, want %v", tc.query, all, tc.all)
		}
	}
	var nilExpr *RootExpr
	if nilExpr.FetchAllConditions() || nilExpr.FetchConditions() != nil {
		t.Error("nil RootExpr reported fetch conditions")
	}
}

// TestFetchConditionsNilComparisonOperator pins that a nil comparison hands
// the fetch layer its existence operator, which decides the "nil" value an
// event or link element loads.
func TestFetchConditionsNilComparisonOperator(t *testing.T) {
	t.Parallel()

	for query, want := range map[string]Operator{
		`{ event.level = nil }`:  OpNotExists,
		`{ event.level != nil }`: OpExists,
	} {
		expr, err := Parse(query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", query, err)
		}
		conds := expr.FetchConditions()
		if len(conds) != 1 || conds[0].Op != want {
			t.Errorf("%s: FetchConditions() = %+v, want one condition with %s", query, conds, want)
		}
	}
}

// TestAttributeSameField pins which attributes name one field: an intrinsic
// matches only the same intrinsic, whatever its spelling, and an attribute
// matches the same name in the same scope and parent qualification.
func TestAttributeSameField(t *testing.T) {
	t.Parallel()

	name := NewIntrinsic(IntrinsicName)
	spelled := name
	spelled.Spelling = IntrinsicName
	cases := []struct {
		a, b Attribute
		want bool
	}{
		{name, spelled, true},
		{name, NewIntrinsic(IntrinsicKind), false},
		{name, NewAttribute("name"), false},
		{NewAttribute("name"), name, false},
		{NewAttribute("a"), NewAttribute("a"), true},
		{NewAttribute("a"), NewAttribute("b"), false},
		{NewScopedAttribute(AttributeScopeEvent, false, "a"), NewScopedAttribute(AttributeScopeLink, false, "a"), false},
		{NewScopedAttribute(AttributeScopeSpan, true, "a"), NewScopedAttribute(AttributeScopeSpan, false, "a"), false},
	}
	for _, tc := range cases {
		if got := tc.a.SameField(tc.b); got != tc.want {
			t.Errorf("%s.SameField(%s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestReferencesSpanRemembersOnlyOperationsOverOperations pins
// fetchConditions.referencesSpan's memo: an operation whose operands are
// both leaves is answered by ReferencesSpan without allocating the memo,
// and an operation over another operation is remembered, so that the walk
// over a chain reads each operation once.
func TestReferencesSpanRemembersOnlyOperationsOverOperations(t *testing.T) {
	leaf := &BinaryOperation{Op: OpAdd, LHS: NewAttribute("a"), RHS: NewStaticInt(1)}
	var c fetchConditions
	if !c.referencesSpan(leaf) {
		t.Fatalf("referencesSpan(%s) = false, want true", leaf)
	}
	if c.spanRefs != nil {
		t.Errorf("referencesSpan(%s) allocated the memo for an operation over two leaves", leaf)
	}
	for _, chain := range []*BinaryOperation{
		{Op: OpAdd, LHS: leaf, RHS: NewStaticInt(2)},
		{Op: OpAdd, LHS: NewStaticInt(2), RHS: leaf},
	} {
		c := fetchConditions{}
		if !c.referencesSpan(chain) {
			t.Fatalf("referencesSpan(%s) = false, want true", chain)
		}
		if refs, ok := c.spanRefs[chain]; !ok || !refs {
			t.Errorf("referencesSpan(%s) remembered %t, %t; want true, true", chain, refs, ok)
		}
	}
}

// TestNumericReads pins which attribute reads type a returned value as a
// number: arithmetic, a unary minus, a spanset aggregate's operand other than
// count()'s, and an ordering comparison or a comparison with arithmetic
// whose other side reads the span. A comparison with a literal, an equality
// between two fields and a plain read are not numeric reads.
func TestNumericReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`{ span.a + 1 > 2 }`, []string{"span.a"}},
		{`{ -span.a < 0 }`, []string{"span.a"}},
		{`{ (span.a * span.b) != nil }`, []string{"span.a", "span.b"}},
		{`{ event.code > span.probe }`, []string{"event.code", "span.probe"}},
		{`{ span.a = span.b + 1 }`, []string{"span.a", "span.b"}},
		{`{ } | max(span.ratio) > 0`, []string{"span.ratio"}},
		{`{ } | by(span.a + 1)`, []string{"span.a"}},
		{`{ } | select(span.a) | avg(span.b) > 1`, []string{"span.b"}},
		{`{ span.a > 1 }`, nil},
		{`{ span.a > name }`, nil},
		{`{ rootServiceName <= span.a }`, nil},
		{`{ span.a = span.b }`, nil},
		{`{ } | count() > 1`, nil},
		{`{ } | select(span.a)`, nil},
	} {
		expr, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		var got []string
		for _, a := range expr.NumericReads() {
			got = append(got, a.String())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q: NumericReads = %q, want %q", tc.query, got, tc.want)
		}
	}
}
