package ast

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// renderGroups renders condition groups as `[<cond>, ...] | [...]`, each
// condition as `<attribute> <op> <operand>`, or `<attribute> <op>` for an
// existence test.
func renderGroups(groups ConditionGroups) string {
	return renderConditionGroups(groupConditions(groups))
}

// groupConditions returns the conditions of each group of groups.
func groupConditions(groups ConditionGroups) [][]FetchCondition {
	out := make([][]FetchCondition, groups.Len())
	for i := range out {
		out[i] = groups.Group(i)
	}
	return out
}

// renderConditionGroups renders groups as renderGroups does.
func renderConditionGroups(groups [][]FetchCondition) string {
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
	if err != nil || groups.Len() != MaxConditionGroups {
		t.Errorf("%d branches: %d groups, err %v; want %d groups", MaxConditionGroups, groups.Len(), err, MaxConditionGroups)
	}
	if _, err := ExtractConditionGroups(query(MaxConditionGroups + 1)); !errors.Is(err, ErrTooManyConditionGroups) {
		t.Errorf("%d branches: err %v, want ErrTooManyConditionGroups", MaxConditionGroups+1, err)
	}
}

// copiedOperation is a condition operation with each branch's conditions
// copied out: an AND of its single branch, or an OR of its branches.
type copiedOperation struct {
	or       bool
	branches [][]FetchCondition
}

// copiedOperations returns the walk's operations ops with each branch's
// conditions copied out.
func copiedOperations(w *conditionWalk, ops []conditionOperation) []copiedOperation {
	out := make([]copiedOperation, len(ops))
	for i, op := range ops {
		out[i].or = op.or
		for _, r := range op.branches {
			out[i].branches = append(out[i].branches, slices.Clone(w.conds[r.start:r.end]))
		}
	}
	return out
}

// renderOperations renders ops, an OR as `or(<branch> | ...)` and an AND as
// its branch, each branch as renderGroups renders a group.
func renderOperations(ops []copiedOperation) string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = renderConditionGroups(op.branches)
		if op.or {
			out[i] = "or(" + out[i] + ")"
		}
	}
	return strings.Join(out, " ; ")
}

// branchKey is a branch's key as the reference's deduplication builds it
// (deduplicateConditionBranches): each condition's attribute, operator and
// quoted operand.
func branchKey(branch []FetchCondition) string {
	var sb strings.Builder
	for _, c := range branch {
		fmt.Fprintf(&sb, "%s\x00%s\x00%q\x01", c.Attribute.String(), c.Op.String(), c.Operand.String())
	}
	return sb.String()
}

// operationsByLevels is the walk into condition operations computed by
// copying, as the reference computes it (flattenExprToOperations): an AND
// inside an OR branch joins copies of the conditions of both sides, and
// every OR deduplicates its own branches by key, the ORs beneath it
// included. The reference deduplicates only at the outermost OR of a chain;
// keeping each branch's first occurrence gives the same branches either
// way.
func operationsByLevels(e FieldExpression, parent Operator) []copiedOperation {
	b, ok := e.(*BinaryOperation)
	if !ok || (b.Op != OpAnd && b.Op != OpOr) {
		c := fetchConditions{}
		c.field(e)
		return []copiedOperation{{branches: [][]FetchCondition{c.conds}}}
	}
	lhs, rhs := operationsByLevels(b.LHS, b.Op), operationsByLevels(b.RHS, b.Op)
	switch {
	case parent == OpOr && b.Op == OpAnd:
		var joined []FetchCondition
		for _, op := range append(lhs, rhs...) {
			for _, conds := range op.branches {
				joined = append(joined, conds...)
			}
		}
		return []copiedOperation{{branches: [][]FetchCondition{joined}}}
	case b.Op == OpAnd:
		return append(lhs, rhs...)
	}
	or := copiedOperation{or: true}
	var seen []string
	for _, op := range append(lhs, rhs...) {
		for _, branch := range op.branches {
			if key := branchKey(branch); !slices.Contains(seen, key) {
				seen = append(seen, key)
				or.branches = append(or.branches, branch)
			}
		}
	}
	return []copiedOperation{or}
}

// conditionGroupsByCopying expands the condition operations of e into
// groups by copying, as the reference does (splitReqConditions, then
// ExtractConditionGroups): MaxConditionGroups groups at most, each holding
// a copy of every AND operation's conditions and of the branch its position
// selects from each OR, the empty groups dropped, then the conditions with
// no predicate; a group left with none narrows nothing, and an expansion
// past the cap is refused.
func conditionGroupsByCopying(e FieldExpression) ([][]FetchCondition, error) {
	ops := operationsByLevels(e, OpNone)
	product := 1
	for _, op := range ops {
		if op.or {
			product = min(product*len(op.branches), MaxConditionGroups+1)
		}
	}
	groups := make([][]FetchCondition, min(product, MaxConditionGroups))
	for i := range groups {
		cycle := 1
		for _, op := range ops {
			if !op.or {
				groups[i] = append(groups[i], slices.Concat(op.branches...)...)
				continue
			}
			groups[i] = append(groups[i], op.branches[(i/cycle)%len(op.branches)]...)
			cycle = min(cycle*len(op.branches), MaxConditionGroups)
		}
	}
	groups = slices.DeleteFunc(groups, func(g []FetchCondition) bool { return len(g) == 0 })
	for i, g := range groups {
		if groups[i] = slices.DeleteFunc(slices.Clone(g), func(c FetchCondition) bool { return c.Op == OpNone }); len(groups[i]) == 0 {
			return nil, nil
		}
	}
	if product > MaxConditionGroups {
		return nil, TooManyConditionGroupsError()
	}
	return groups, nil
}

// randomGroupLeaves are the leaves randomGroupFilter draws from: comparisons
// that repeat, one with no predicate, a static, and conditions on several
// scopes.
var randomGroupLeaves = []string{
	".a = 0", ".a = 1", ".a = 2", ".b = 0", ".b = 1", "span.c != nil", `resource.d = "x"`,
	`name = "n"`, "duration > 1s", ".e", "true", "kind = server",
}

// randomGroupFilter returns a random filter of ANDs and ORs over
// randomGroupLeaves, its ORs wide enough that their branch counts multiply
// to around MaxConditionGroups.
func randomGroupFilter(rng *rand.Rand, depth int) string {
	const (
		maxOperands = 4
		maxBranches = 12
		leafOdds    = 3
	)
	if depth == 0 || rng.IntN(leafOdds) == 0 {
		return randomGroupLeaves[rng.IntN(len(randomGroupLeaves))]
	}
	op, n := " && ", 1+rng.IntN(maxOperands)
	if rng.IntN(2) == 0 {
		op, n = " || ", 1+rng.IntN(maxBranches)
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = randomGroupFilter(rng, depth-1)
	}
	return "(" + strings.Join(parts, op) + ")"
}

// conditionGroupCorpus is the condition-group corpus, the random filters of
// randomConditionExpr and randomGroupFilter, and filters at and past the
// cap: ORs whose branch counts multiply to MaxConditionGroups and past it,
// ORs of one branch among them, a group left with no predicate and an empty
// group, beside thousands of AND conditions.
func conditionGroupCorpus() []string {
	var corpus []string
	for _, tc := range conditionGroupCases {
		corpus = append(corpus, tc.query)
	}
	const randomFilters, randomFilterDepth, randomGroupDepth = 1_000, 5, 4
	// groupSeed fixes the random filters, so a failure reproduces.
	const groupSeed = 4730
	rng := rand.New(rand.NewPCG(groupSeed, groupSeed))
	for range randomFilters {
		corpus = append(corpus, "{ "+randomConditionExpr(rng, randomFilterDepth)+" }", "{ "+randomGroupFilter(rng, randomGroupDepth)+" }")
	}
	or := func(attr string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = attr + " = " + strconv.Itoa(i)
		}
		return "(" + strings.Join(parts, " || ") + ")"
	}
	ands := strings.Repeat(" && .z = 1", capAndConditions)
	for _, f := range []string{
		or(".a", MaxConditionGroups) + ands,
		or(".a", MaxConditionGroups+1) + ands,
		or(".a", 10) + " && " + or(".b", 10) + ands + " && " + or(".c", 1),
		or(".a", 10) + " && " + or(".b", 11) + ands,
		or(".a", 4) + " && (.x = 1 || .x = 1) && " + or(".b", 25) + " && " + or(".c", 3) + ands,
		or(".a", 50) + " && (.y || .y = 2)" + ands,
		"(.y || .y = 2) && " + or(".a", 51),
		"(true || .y = 2) && " + or(".a", 60),
		"(.e || true) && " + or(".a", 60) + " && " + or(".b", 3),
	} {
		corpus = append(corpus, "{ "+f+" }")
	}
	return corpus
}

// capAndConditions is how many AND conditions conditionGroupCorpus puts
// beside the ORs of its filters at and past the cap.
const capAndConditions = 300

// TestConditionGroupsMatchCopying pins that the groups the condition walk
// holds as parts are, group for group and condition for condition, the
// groups expanding the condition operations by copying gives, with the same
// error, on the condition-group corpus, random filters and filters at and
// past the cap; and that the operations it walks are those deduplicating
// every OR level gives.
func TestConditionGroupsMatchCopying(t *testing.T) {
	t.Parallel()
	for _, q := range conditionGroupCorpus() {
		head := leadingSpansetFilter(q)
		if head == nil {
			continue
		}
		w := newConditionWalk()
		ops := w.operations(head.Expression, nil)
		if got, want := renderOperations(copiedOperations(w, ops)), renderOperations(operationsByLevels(head.Expression, OpNone)); got != want {
			t.Errorf("%.300s: operations %.500s; deduplicating every level gives %.500s", q, got, want)
		}
		groups, err := w.groups(ops)
		want, wantErr := conditionGroupsByCopying(head.Expression)
		if got := renderGroups(groups); got != renderConditionGroups(want) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
			t.Errorf("%.300s:\n got: %.500s, %v\nwant: %.500s, %v", q, got, err, renderConditionGroups(want), wantErr)
		}
	}
}
