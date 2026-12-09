package ast

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// renderGroups renders condition groups as `[<cond>, ...] | [...]`, each
// condition as `<attribute> <op> <operand>`, or `<attribute> <op>` for an
// existence test.
func renderGroups(groups [][]FetchCondition) string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		conds := make([]string, 0, len(g))
		for _, c := range g {
			s := c.Attribute.String() + " " + c.Op.String()
			if c.Op != OpExists && c.Op != OpNotExists {
				s += " " + c.Operand.String()
			}
			conds = append(conds, s)
		}
		out = append(out, "["+strings.Join(conds, ", ")+"]")
	}
	return strings.Join(out, " | ")
}

// TestExtractConditionGroups pins the condition groups reference Tempo's
// ExtractConditionGroups (pkg/traceql/lenient_extract.go) narrows tag
// discovery by, on the shapes of its own lenient_extract_test.go.
func TestExtractConditionGroups(t *testing.T) {
	t.Parallel()
	for _, tc := range conditionGroupCases {
		groups, err := ExtractConditionGroups(tc.query)
		if err != nil {
			t.Fatalf("ExtractConditionGroups(%q): %v", tc.query, err)
		}
		if got := renderGroups(groups); got != tc.want {
			t.Errorf("ExtractConditionGroups(%q)\n got: %s\nwant: %s", tc.query, got, tc.want)
		}
	}
}

// conditionGroupCases are the queries TestExtractConditionGroups extracts,
// each with the condition groups it extracts.
var conditionGroupCases = []struct{ query, want string }{
	// No narrowing: empty, match-all, unparseable, a pipeline that does
	// not open with a spanset filter, a group left with no condition.
	{"", ""},
	{" { } ", ""},
	{"{ invalid syntax }", ""},
	{`{ .foo = "bar" } >> { .bar = "baz" }`, ""},
	{`{ statusMessage = }`, ""},
	{`{ .attr || .foo }`, ""},
	{`{ kind = server || .a = }`, ""},
	// One group of AND-connected conditions, incomplete matchers dropped.
	{`{ .service_name = "foo" }`, "[.service_name = `foo`]"},
	{`{ .http.status_code = 200 && .http.method = }`, "[.http.status_code = 200]"},
	{`{ duration > 5s && .success = true && .cluster = }`, "[duration > 5s, .success = true]"},
	{`{ kind = server }`, "[kind = server]"},
	{`{ .a = 1 && .b = "two" && .c > 3 }`, "[.a = 1, .b = `two`, .c > 3]"},
	{`{ (resource.foo = "bar" && .baz = ) && .qux = "quux" }`, "[resource.foo = `bar`, .qux = `quux`]"},
	{`{ .service_name = "foo" && .foo = } | rate() by (.bar)`, "[.service_name = `foo`]"},
	// A negation hands over its operand's conditions un-negated.
	{`{ !(kind = server) }`, "[kind = server]"},
	{`{ span.a != nil && span.b = nil }`, "[span.a != nil, span.b = nil]"},
	// A Static contributes no condition, so its OR branch is dropped.
	{`{ trace:rootName = "nonexistent" || true }`, "[trace:rootName = `nonexistent`]"},
	{`{ resource.service.name = "checkout" || true }`, "[resource.service.name = `checkout`]"},
	// OR branches multiply the groups; an AND inside a branch stays in it.
	{`{ (.foo = "bar" || .baz = "qux") }`, "[.foo = `bar`] | [.baz = `qux`]"},
	// A repeated branch is kept once, and the branches after it stay.
	{`{ .a = 1 || .a = 1 || .b = 2 }`, "[.a = 1] | [.b = 2]"},
	{`{ (.a = 1 || .a = 2) || (.a = 1 || .b = 3) }`, "[.a = 1] | [.a = 2] | [.b = 3]"},
	{`{ (.foo = "bar" || .baz = "qux") && duration > 1s }`, "[.foo = `bar`, duration > 1s] | [.baz = `qux`, duration > 1s]"},
	{
		`{ name = "abc" && ((.attr = "123" && .foo = "bar") || .service = "b" || .env = "staging") }`,
		"[name = `abc`, .attr = `123`, .foo = `bar`] | [name = `abc`, .service = `b`] | [name = `abc`, .env = `staging`]",
	},
	{
		`{ (.attr = "123" || .service = "b") && (.service = "a" || .env = "staging") }`,
		"[.attr = `123`, .service = `a`] | [.service = `b`, .service = `a`] | [.attr = `123`, .env = `staging`] | [.service = `b`, .env = `staging`]",
	},
	// A repeated OR branch is one group.
	{
		`{ (.attr = "123" && .foo = "bar") || .service = "b" || (.attr = "123" && .foo = "bar") || .service = "b" }`,
		"[.attr = `123`, .foo = `bar`] | [.service = `b`]",
	},
	// The comparisons are read as written, not folded into IN.
	{`{ span.a = "x" || span.a = "y" }`, "[span.a = `x`] | [span.a = `y`]"},
}

// TestExtractConditionGroupsCapsTheExpansion pins the cap on the groups OR
// branches expand to: MaxConditionGroups groups expand, one more is refused.
func TestExtractConditionGroupsCapsTheExpansion(t *testing.T) {
	t.Parallel()
	query := func(branches int) string {
		parts := make([]string, branches)
		for i := range parts {
			parts[i] = fmt.Sprintf(`span.a = "%d"`, i)
		}
		return "{ " + strings.Join(parts, " || ") + " }"
	}
	groups, err := ExtractConditionGroups(query(MaxConditionGroups))
	if err != nil || len(groups) != MaxConditionGroups {
		t.Errorf("%d branches: %d groups, err %v; want %d groups", MaxConditionGroups, len(groups), err, MaxConditionGroups)
	}
	if _, err := ExtractConditionGroups(query(MaxConditionGroups + 1)); !errors.Is(err, ErrTooManyConditionGroups) {
		t.Errorf("%d branches: err %v, want ErrTooManyConditionGroups", MaxConditionGroups+1, err)
	}
}
