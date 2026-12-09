package ast

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// deepParenthesesDepth and deepParenthesesOperations shape
// deepParenthesesTagQuery: 900,000 bytes, about 340,000 tokens.
const deepParenthesesDepth, deepParenthesesOperations = 9_998, 80_000

// deepParenthesesTagQuery is a tag-discovery query whose strict parse fails on
// deepParenthesesDepth nested empty parentheses, followed by
// deepParenthesesOperations spanset operations.
func deepParenthesesTagQuery() string {
	return "{ " + strings.Repeat("(", deepParenthesesDepth) + strings.Repeat(")", deepParenthesesDepth) + " }" +
		strings.Repeat("&& { true }", deepParenthesesOperations)
}

// maxDeepParenthesesCleanTime bounds how long the lenient cleanup of
// deepParenthesesTagQuery's tokens takes: tens of milliseconds without the
// race detector, half a second under it on a loaded host. Removing one layer
// of parentheses per pass over the tokens took 14.9 s without it.
const maxDeepParenthesesCleanTime = 5 * time.Second

// TestDeepParenthesesTagQueryCleansInLinearTime pins that the lenient
// cleanup of a tag-discovery query is linear in its tokens however deep its
// parentheses nest. The emptied parentheses go, so the query parses
// leniently to a spanset operation, by which reference Tempo's lenient
// extraction (pkg/traceql/lenient_extract.go) narrows nothing: no condition
// groups and no error.
func TestDeepParenthesesTagQueryCleansInLinearTime(t *testing.T) {
	t.Parallel()
	q := deepParenthesesTagQuery()
	toks, err := tokenize(q)
	if err != nil {
		t.Fatalf("tokenize: %v", err)
	}
	start := time.Now()
	cleaned, ok := cleanLenient(toks)
	if elapsed := time.Since(start); elapsed > maxDeepParenthesesCleanTime {
		t.Fatalf("cleanLenient took %v; want at most %v", elapsed, maxDeepParenthesesCleanTime)
	}
	emptied, err := tokenize("{ }" + strings.Repeat("&& { true }", deepParenthesesOperations))
	if err != nil {
		t.Fatalf("tokenize: %v", err)
	}
	kinds := func(toks []token) []tokenKind {
		out := make([]tokenKind, len(toks))
		for i, tk := range toks {
			out[i] = tk.kind
		}
		return out
	}
	if !ok || !slices.Equal(kinds(cleaned), kinds(emptied)) {
		t.Errorf("cleanLenient left %v, %d tokens; want the %d of the query with its parentheses gone", ok, len(cleaned), len(emptied))
	}
	root, err := ParseLenient(q)
	if err != nil {
		t.Fatalf("ParseLenient: %v", err)
	}
	if _, isOperation := root.Pipeline.Elements[0].(SpansetOperation); !isOperation {
		t.Errorf("ParseLenient opens with %T; want a spanset operation", root.Pipeline.Elements[0])
	}
	if groups, err := ExtractConditionGroups(q); groups != nil || err != nil {
		t.Errorf("ExtractConditionGroups = %s, %v; want no groups and no error", renderGroups(groups), err)
	}
}

// manyBranchesTagQuery is `{ .a = 0 || .a = 1 || … }` with the given number
// of distinct OR branches.
func manyBranchesTagQuery(branches int) string {
	parts := make([]string, branches)
	for i := range parts {
		parts[i] = ".a = " + strconv.Itoa(i)
	}
	return "{ " + strings.Join(parts, " || ") + " }"
}

// manyBranches is the OR branch count of the tag-discovery query
// TestManyBranchesTagQueryRefusedInLinearTime refuses: 22,290 bytes.
const manyBranches = 1_800

// maxManyBranchesFlattenTime bounds how long walking the filter of
// manyBranchesTagQuery(manyBranches) into its condition operations takes: a
// millisecond or two without the race detector. Deduplicating each OR
// level's branches against a list of their keys, rebuilt at every level,
// took 2.53 s.
const maxManyBranchesFlattenTime = time.Second

// TestManyBranchesTagQueryRefusedInLinearTime pins that the OR branches of a
// tag-discovery query are deduplicated in time linear in their number, and
// that a query past MaxConditionGroups is refused with reference Tempo's
// error.
func TestManyBranchesTagQueryRefusedInLinearTime(t *testing.T) {
	t.Parallel()
	q := manyBranchesTagQuery(manyBranches)
	head := leadingSpansetFilter(q)
	if head == nil {
		t.Fatalf("no leading spanset filter")
	}
	start := time.Now()
	ops := flattenConditions(head.Expression, OpNone)
	if elapsed := time.Since(start); elapsed > maxManyBranchesFlattenTime {
		t.Fatalf("flattenConditions took %v; want at most %v", elapsed, maxManyBranchesFlattenTime)
	}
	if len(ops) != 1 || len(ops[0].branches) != manyBranches {
		t.Errorf("flattenConditions = %d operations; want one OR of %d branches", len(ops), manyBranches)
	}
	const want = "maximum condition groups reached (limit: 100). Reduce the number of OR conditions in the query"
	if groups, err := ExtractConditionGroups(q); groups != nil || err == nil || err.Error() != want {
		t.Errorf("ExtractConditionGroups = %s, %v; want no groups and %q", renderGroups(groups), err, want)
	}
}

// cleanDanglingConnectorsByPasses is the cleanup cleanDanglingConnectors
// computes, as the reference's cleanDanglingConnectorsAndParens computes it:
// whole passes over view from left to right, each mark taking effect at
// once, until a pass marks nothing.
func cleanDanglingConnectorsByPasses(toks []token, view []int, remove []bool) {
	nearestKept := func(j, dir int) (int, tokenKind, bool) {
		for k := j + dir; k >= 0 && k < len(view); k += dir {
			if !remove[view[k]] {
				return k, toks[view[k]].kind, true
			}
		}
		return 0, tokEOF, false
	}
	for changed := true; changed; {
		changed = false
		for j, i := range view {
			if remove[i] {
				continue
			}
			switch toks[i].kind {
			case tokAnd, tokOr:
				_, prev, hasPrev := nearestKept(j, -1)
				_, next, hasNext := nearestKept(j, 1)
				if !hasPrev || !hasNext ||
					prev == tokOpenBrace || prev == tokOpenParen || prev == tokAnd || prev == tokOr ||
					next == tokCloseBrace || next == tokCloseParen || next == tokAnd || next == tokOr {
					remove[i] = true
					changed = true
				}
			case tokOpenParen:
				if k, next, ok := nearestKept(j, 1); ok && next == tokCloseParen {
					remove[i], remove[view[k]] = true, true
					changed = true
				}
			}
		}
	}
}

// assertCleansAsPasses fails t unless cleanDanglingConnectors marks, over
// toks with the marks remove already holds, exactly the tokens
// cleanDanglingConnectorsByPasses marks.
func assertCleansAsPasses(t *testing.T, toks []token, view []int, remove []bool) {
	t.Helper()
	got, want := slices.Clone(remove), slices.Clone(remove)
	cleanDanglingConnectors(toks, view, got)
	cleanDanglingConnectorsByPasses(toks, view, want)
	if !slices.Equal(got, want) {
		t.Errorf("tokens %s: marked %v; whole passes mark %v", renderTokens(toks), got, want)
	}
}

// TestCleanDanglingConnectorsMatchesWholePasses pins that the cleanup marks
// the tokens whole passes over them mark, on the lenient corpora, on every
// sequence of up to exhaustiveCleanLength tokens of the kinds the cleanup
// reads, and on longer random ones.
func TestCleanDanglingConnectorsMatchesWholePasses(t *testing.T) {
	t.Parallel()
	var corpus []string
	for _, tc := range cleanLenientCases {
		corpus = append(corpus, tc.query)
	}
	for _, tc := range parseLenientCases {
		corpus = append(corpus, tc.query)
	}
	for _, tc := range conditionGroupCases {
		corpus = append(corpus, tc.query)
	}
	corpus = append(corpus, `&&`, `|| &&`, `{ .a = 1 && ( ) || .b = 2 }`, `{ ( ( ( ) ) && ( ) ) || .a = 1 }`)
	for _, q := range corpus {
		toks, err := tokenize(q)
		if err != nil {
			t.Fatalf("tokenize(%q): %v", q, err)
		}
		remove := make([]bool, len(toks))
		head := lenientHead(toks)
		markIncompleteMatchers(toks, head, remove)
		assertCleansAsPasses(t, toks, head, remove)
	}

	// Each kind the cleanup tells apart, and an operand whose operator the
	// incomplete-matcher rule already marked.
	kinds := []tokenKind{tokOpenBrace, tokCloseBrace, tokOpenParen, tokCloseParen, tokAnd, tokOr, tokIdentifier, tokEq}
	sequence := func(digits []int) ([]token, []int, []bool) {
		toks := make([]token, len(digits))
		view := make([]int, len(digits))
		remove := make([]bool, len(digits))
		for i, d := range digits {
			toks[i] = token{kind: kinds[d]}
			view[i] = i
			remove[i] = kinds[d] == tokEq
		}
		return toks, view, remove
	}
	const exhaustiveCleanLength = 5
	for length := 1; length <= exhaustiveCleanLength; length++ {
		digits := make([]int, length)
		for {
			toks, view, remove := sequence(digits)
			assertCleansAsPasses(t, toks, view, remove)
			i := 0
			for ; i < length && digits[i] == len(kinds)-1; i++ {
				digits[i] = 0
			}
			if i == length {
				break
			}
			digits[i]++
		}
	}
	const randomCleanSequences, longestRandomCleanSequence = 5_000, 64
	// cleanSeed fixes the random sequences, so a failure reproduces.
	const cleanSeed = 4679
	rng := rand.New(rand.NewPCG(cleanSeed, cleanSeed))
	for range randomCleanSequences {
		digits := make([]int, 1+rng.IntN(longestRandomCleanSequence))
		for i := range digits {
			digits[i] = rng.IntN(len(kinds))
		}
		toks, view, remove := sequence(digits)
		assertCleansAsPasses(t, toks, view, remove)
	}
}

// flattenConditionsByLevels is the walk flattenConditions makes, computed
// with every OR deduplicating its own branches, the ORs beneath it included.
// The reference deduplicates only at the outermost OR of a chain; keeping
// each branch's first occurrence gives the same branches either way.
func flattenConditionsByLevels(e FieldExpression, parent Operator) []conditionOperation {
	b, ok := e.(*BinaryOperation)
	if !ok || (b.Op != OpAnd && b.Op != OpOr) {
		c := fetchConditions{}
		c.field(e)
		return []conditionOperation{{branches: [][]FetchCondition{c.conds}}}
	}
	lhs, rhs := flattenConditionsByLevels(b.LHS, b.Op), flattenConditionsByLevels(b.RHS, b.Op)
	switch {
	case parent == OpOr && b.Op == OpAnd:
		var joined []FetchCondition
		for _, op := range append(lhs, rhs...) {
			for _, conds := range op.branches {
				joined = append(joined, conds...)
			}
		}
		return []conditionOperation{{branches: [][]FetchCondition{joined}}}
	case b.Op == OpAnd:
		return append(lhs, rhs...)
	}
	or := conditionOperation{or: true}
	var seen []string
	for _, op := range append(lhs, rhs...) {
		for _, branch := range op.branches {
			if key := conditionsKey(branch); !slices.Contains(seen, key) {
				seen = append(seen, key)
				or.branches = append(or.branches, branch)
			}
		}
	}
	return []conditionOperation{or}
}

// randomConditionExpr returns a random filter expression of ANDs and ORs,
// parenthesised or not, over comparisons drawn from a few, so that branches
// repeat.
func randomConditionExpr(rng *rand.Rand, depth int) string {
	const distinctOperands = 3
	// One operand in leafOdds is a comparison before the depth runs out.
	const leafOdds = 3
	if depth == 0 || rng.IntN(leafOdds) == 0 {
		return "." + string(rune('a'+rng.IntN(2))) + " = " + strconv.Itoa(rng.IntN(distinctOperands))
	}
	op := " && "
	if rng.IntN(2) == 0 {
		op = " || "
	}
	expr := randomConditionExpr(rng, depth-1) + op + randomConditionExpr(rng, depth-1)
	if rng.IntN(2) == 0 {
		return "(" + expr + ")"
	}
	return expr
}

// TestFlattenConditionsMatchesDedupByLevel pins that the condition operations
// of a filter are those deduplicating every OR level gives, on the
// condition-group corpus and on random filters.
func TestFlattenConditionsMatchesDedupByLevel(t *testing.T) {
	t.Parallel()
	var corpus []string
	for _, tc := range conditionGroupCases {
		corpus = append(corpus, tc.query)
	}
	const randomFilters, randomFilterDepth = 1_000, 5
	// flattenSeed fixes the random filters, so a failure reproduces.
	const flattenSeed = 4681
	rng := rand.New(rand.NewPCG(flattenSeed, flattenSeed))
	for range randomFilters {
		corpus = append(corpus, "{ "+randomConditionExpr(rng, randomFilterDepth)+" }")
	}
	for i, q := range corpus {
		head := leadingSpansetFilter(q)
		if head == nil {
			if i >= len(conditionGroupCases) {
				t.Fatalf("%s: no leading spanset filter", q)
			}
			continue
		}
		got := flattenConditions(head.Expression, OpNone)
		if want := flattenConditionsByLevels(head.Expression, OpNone); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: operations %v; deduplicating every level gives %v", q, got, want)
		}
	}
}
