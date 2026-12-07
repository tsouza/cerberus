package ast

import (
	"strings"
	"testing"
)

// renderFetchRequest renders a fetch request as `all=<bool> [<first pass>]
// second=[<second pass>]`, plus ` selectAll` when set, each condition as
// `<attribute> <op> <operand>` or `<attribute> none` for one with no
// predicate, a structural intrinsic by Tempo's name for it.
func renderFetchRequest(r FetchRequest) string {
	structural := map[Intrinsic]string{
		IntrinsicStructuralDescendant: "structural.descendant",
		IntrinsicStructuralChild:      "structural.child",
		IntrinsicStructuralSibling:    "structural.sibling",
	}
	name := func(a Attribute) string {
		if n, ok := structural[a.Intrinsic]; ok {
			return n
		}
		return a.String()
	}
	cond := func(list []FetchCondition) string {
		parts := make([]string, 0, len(list))
		for _, c := range list {
			if c.Op == OpNone {
				parts = append(parts, name(c.Attribute)+" none")
				continue
			}
			s := name(c.Attribute) + " " + c.Op.String()
			if c.Op != OpExists && c.Op != OpNotExists {
				s += " " + c.Operand.String()
			}
			parts = append(parts, s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	out := "all="
	if r.AllConditions {
		out += "true "
	} else {
		out += "false "
	}
	out += cond(r.Conditions) + " second=" + cond(r.SecondPass)
	if r.SecondPassSelectAll {
		out += " selectAll"
	}
	return out
}

// TestFetchRequest pins the fetch request reference Tempo builds for a query
// (RootExpr.extractConditions and the metrics engine's span start time),
// arm by arm.
func TestFetchRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, want string }{
		// An attribute compared with a literal, either side, keeps the
		// operator as written.
		{`{ span.a = "x" }`, "all=true [span.a = `x`] second=[]"},
		{`{ "x" < span.a }`, "all=true [span.a < `x`] second=[]"},
		// Two attributes are read with no predicate.
		{`{ span.a = span.b }`, "all=true [span.a none, span.b none] second=[]"},
		// An attribute beside a compound reads the attribute with no
		// predicate and the compound's own conditions.
		{`{ span.a = (span.b + 1) }`, "all=true [span.a none, span.b none] second=[]"},
		// A literal beside a compound reads the compound's conditions and
		// leaves AllConditions set, even under an OR; a compound beside a
		// literal clears it under an OR.
		{`{ true || (span.a = "x" && span.b = "y") }`, "all=true [span.a = `x`, span.b = `y`] second=[]"},
		{`{ (span.a = "x" && span.b = "y") || true }`, "all=false [span.a = `x`, span.b = `y`] second=[]"},
		// A span-free operand takes the literal's arm, folded.
		{`{ span.a = (1 = 1) }`, "all=true [span.a = true] second=[]"},
		{`{ span.a = (1 < 2) }`, "all=true [span.a = true] second=[]"},
		{`{ span.a = (1 + 1) }`, "all=true [span.a none] second=[]"},
		{`{ ("a" = "a") || span.a = "x" }`, "all=true [span.a = `x`] second=[]"},
		// Two literals read nothing.
		{`{ "a" = "b" }`, "all=true [] second=[]"},
		// A span-free filter folded to true reads the span start time,
		// unless an intrinsic is already read with no predicate; one folded
		// to false reads nothing.
		{`{ true }`, "all=true [spanStartTime none] second=[]"},
		{`{ !("a" = "b") }`, "all=true [spanStartTime none] second=[]"},
		{`{ 2 > 1 }`, "all=true [spanStartTime none] second=[]"},
		{`{ "b" >= "a" }`, "all=true [spanStartTime none] second=[]"},
		{`{ 1s <= 2s }`, "all=true [spanStartTime none] second=[]"},
		{`{ 2 < 1 }`, "all=true [] second=[]"},
		{`{ 1 > 1 }`, "all=true [] second=[]"},
		{`{ 1 >= 1 }`, "all=true [spanStartTime none] second=[]"},
		{`{ 1 < 1 }`, "all=true [] second=[]"},
		{`{ 1 <= 1 }`, "all=true [spanStartTime none] second=[]"},
		{`{ 1.5 < 2 }`, "all=true [spanStartTime none] second=[]"},
		{`{ "a" > "b" }`, "all=true [] second=[]"},
		{`{ 2s < 1s }`, "all=true [] second=[]"},
		{`{ !("a" = "a") }`, "all=true [] second=[]"},
		{`{ ("a" = "b") && (1 + 1 = 2) }`, "all=true [spanStartTime none] second=[]"},
		{`{ ("a" = "a") || (1 + 1 = 2) }`, "all=true [spanStartTime none] second=[]"},
		{`{ 1 = 1 + 0 }`, "all=true [spanStartTime none] second=[]"},
		// An existence test reads its attribute with its own operator.
		{`{ span.a = nil }`, "all=true [span.a = nil] second=[]"},
		{`{ span.a != nil }`, "all=true [span.a != nil] second=[]"},
		{`{ 1 > 2s }`, "all=true [spanStartTime none] second=[]"},
		{`{ ("a" = "b") && true }`, "all=true [] second=[]"},
		{`{ ("a" = "b") || true }`, "all=true [spanStartTime none] second=[]"},
		{`{ name = span.a } && { true }`, "all=false [name none, span.a none] second=[]"},
		{`{ span.a = span.b } && { true }`, "all=false [span.a none, span.b none, spanStartTime none] second=[]"},
		{`{ kind = server } && { true }`, "all=false [kind = server, spanStartTime none] second=[]"},
		// A structural operator reads its relation's nested-set intrinsic,
		// which, read with no predicate, stands in for the span start time.
		{`{ } >> { }`, "all=false [structural.descendant none] second=[]"},
		{`{ } < { }`, "all=false [structural.child none] second=[]"},
		{`{ } !~ { }`, "all=false [structural.sibling none] second=[]"},
		{`{ } && { }`, "all=false [spanStartTime none] second=[]"},
		// A metrics function reads its attribute and by() attributes in the
		// second pass, and the engine every span's start time.
		{`{ span.a = "x" } | rate()`, "all=true [span.a = `x`] second=[spanStartTime none]"},
		{`{ span.a = "x" } | avg_over_time(span.b) by (span.a, span.c)`, "all=true [span.a = `x`] second=[span.b none, span.c none, spanStartTime none]"},
		{`{ span.a = "x" } | quantile_over_time(duration, .9) by (span.c)`, "all=true [span.a = `x`] second=[duration none, span.c none, spanStartTime none]"},
		{`{ span.a = "x" || span.c = "y" } | rate() by (span.c)`, "all=false [span.a = `x`, span.c = `y`] second=[span.c none, spanStartTime none]"},
		{`{ } | rate()`, "all=true [spanStartTime none] second=[]"},
		{`{ } | compare({ span.a = "x" })`, "all=true [spanStartTime none] second=[] selectAll"},
	} {
		expr, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		if got := renderFetchRequest(expr.FetchRequest()); got != tc.want {
			t.Errorf("FetchRequest(%s)\n got: %s\nwant: %s", tc.query, got, tc.want)
		}
	}
}
