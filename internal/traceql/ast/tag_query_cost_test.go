package ast

import (
	"errors"
	"math/rand/v2"
	"runtime"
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
	toks := lenientTokens(q)
	start := time.Now()
	cleaned, open, ok := cleanLenient(toks)
	if elapsed := time.Since(start); elapsed > maxDeepParenthesesCleanTime {
		t.Fatalf("cleanLenient took %v; want at most %v", elapsed, maxDeepParenthesesCleanTime)
	}
	emptied, _, _ := cleanLenient(lenientTokens("{ }" + strings.Repeat("&& { true }", deepParenthesesOperations)))
	kinds := func(toks []token) []tokenKind {
		out := make([]tokenKind, len(toks))
		for i, tk := range toks {
			out[i] = tk.kind
		}
		return out
	}
	if !ok || open != 0 || !slices.Equal(kinds(cleaned), kinds(emptied)) {
		t.Errorf("cleanLenient left %v, %d tokens, %d braces open; want the %d of the query with its parentheses gone", ok, len(cleaned), open, len(emptied))
	}
	root, err := ParseLenient(q)
	if err != nil {
		t.Fatalf("ParseLenient: %v", err)
	}
	if _, isOperation := root.Pipeline.Elements[0].(SpansetOperation); !isOperation {
		t.Errorf("ParseLenient opens with %T; want a spanset operation", root.Pipeline.Elements[0])
	}
	if groups, err := ExtractConditionGroups(q); groups.Len() != 0 || err != nil {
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
	ops := newConditionWalk().operations(head.Expression, nil)
	if elapsed := time.Since(start); elapsed > maxManyBranchesFlattenTime {
		t.Fatalf("walking the filter took %v; want at most %v", elapsed, maxManyBranchesFlattenTime)
	}
	if len(ops) != 1 || len(ops[0].branches) != manyBranches {
		t.Errorf("walking the filter gave %d operations; want one OR of %d branches", len(ops), manyBranches)
	}
	const want = "maximum condition groups reached (limit: 100). Reduce the number of OR conditions in the query"
	if groups, err := ExtractConditionGroups(q); groups.Len() != 0 || err == nil || err.Error() != want {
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

// allocatedBytes is how many bytes f allocates on the heap. The process's
// allocations are counted, so a test that reads it does not run in
// parallel.
func allocatedBytes(f func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// groupCostConditions is how many conditions groupCostQuery ANDs beside its
// OR, as many as #4730 measured, each spelled with no attribute or number,
// which the lexer can read past a 1 KiB chunk boundary, so the filter parses
// whole.
const groupCostConditions = 10_000

// groupCostQuery is `{ (name = "a0" || … ) && kind = client && … }`: an OR of
// branches distinct branches beside groupCostConditions ANDed conditions.
func groupCostQuery(branches int) string {
	parts := make([]string, branches)
	for i := range parts {
		parts[i] = `name = "a` + strconv.Itoa(i) + `"`
	}
	return "{ (" + strings.Join(parts, " || ") + ")" + strings.Repeat(" && kind = client", groupCostConditions) + " }"
}

// maxGroupBytesPerQueryByte bounds the heap a tag-discovery query's
// condition groups allocate, parse included, per byte of the query: about
// 190 when each condition is held once, and about 5,800 when each of the
// 100 groups holds a copy of every AND condition (949 MiB for the issue's
// 101,104-byte query).
const maxGroupBytesPerQueryByte = 1_024

// TestConditionGroupsPastTheCapAreDecidedWithoutGroups pins #4730's first
// bound: a query whose OR branches expand past MaxConditionGroups is refused
// with the cap's error from per-branch flags, its groups never built, in
// memory linear in the query. Not parallel: it reads the process's
// allocations.
func TestConditionGroupsPastTheCapAreDecidedWithoutGroups(t *testing.T) {
	q := groupCostQuery(MaxConditionGroups + 1)
	var err error
	allocated := allocatedBytes(func() { _, err = ExtractConditionGroups(q) })
	if !errors.Is(err, ErrTooManyConditionGroups) {
		t.Fatalf("err %v, want the cap's", err)
	}
	if limit := uint64(maxGroupBytesPerQueryByte * len(q)); allocated > limit {
		t.Errorf("allocated %d bytes for a %d-byte query; want at most %d", allocated, len(q), limit)
	}
}

// TestConditionGroupsAtTheCapHoldAndConditionsOnce pins #4730's second
// bound: the MaxConditionGroups groups of a query at the cap hold each AND
// condition once, in a part every group holds, and each OR branch once, in
// memory linear in the query; every group still reads as the AND conditions
// and its branch. Not parallel: it reads the process's allocations.
func TestConditionGroupsAtTheCapHoldAndConditionsOnce(t *testing.T) {
	q := groupCostQuery(MaxConditionGroups)
	var groups ConditionGroups
	var err error
	allocated := allocatedBytes(func() { groups, err = ExtractConditionGroups(q) })
	if err != nil || groups.Len() != MaxConditionGroups {
		t.Fatalf("%d groups, err %v; want %d groups", groups.Len(), err, MaxConditionGroups)
	}
	if limit := uint64(maxGroupBytesPerQueryByte * len(q)); allocated > limit {
		t.Errorf("allocated %d bytes for a %d-byte query; want at most %d", allocated, len(q), limit)
	}
	held := 0
	for _, part := range groups.Parts() {
		for _, branch := range part.Branches {
			held += len(branch)
		}
	}
	if want := MaxConditionGroups + groupCostConditions; held != want {
		t.Errorf("the parts hold %d conditions; want each of the %d once", held, want)
	}
	for _, i := range []int{0, MaxConditionGroups - 1} {
		g := groups.Group(i)
		if len(g) != 1+groupCostConditions || g[0].Operand.EncodeToString(false) != "a"+strconv.Itoa(i) {
			t.Errorf("group %d holds %d conditions opening with %s; want its branch and the %d AND conditions",
				i, len(g), g[0].Operand.EncodeToString(false), groupCostConditions)
		}
	}
}

// alternatingNestingQuery is `{ name = "n0" || (name = "n1" && (name = "n2"
// || (… name = "end"))) }`, ORs and ANDs alternating depth levels deep.
func alternatingNestingQuery(depth int) string {
	var sb strings.Builder
	sb.WriteString("{ ")
	for i := range depth {
		op := " || ("
		if i%2 == 1 {
			op = " && ("
		}
		sb.WriteString(`name = "n` + strconv.Itoa(i) + `"` + op)
	}
	sb.WriteString(`name = "end"` + strings.Repeat(")", depth) + " }")
	return sb.String()
}

// alternatingDepth is the alternating nesting whose walk is compared with
// the walk of one alternatingGrowth times deeper.
const alternatingDepth, alternatingGrowth = 1_000, 4

// alternatingGrowthCeiling is the most the heap the walk allocates may
// grow when the nesting grows alternatingGrowth-fold: fourfold for a linear
// walk, with room for the slices' doubling, a quadratic one growing
// sixteenfold.
const alternatingGrowthCeiling = 8

// maxAlternatingWalkTime bounds how long walking the deeper nesting into its
// condition operations takes: tens of milliseconds, a few hundred under the
// race detector on a loaded host. Joining every level's conditions into a
// new slice, and building a key over it, took 2.4 s at this depth and 14.5 s
// at twice it.
const maxAlternatingWalkTime = time.Second

// TestAlternatingNestingWalksInLinearTime pins #4730's third bound: walking
// a filter whose ORs and ANDs alternate into its condition operations holds
// each condition once and keys each branch in constant time, so its cost is
// linear in the filter, where each level copied, and keyed, every condition
// beneath it. Not parallel: it reads the process's allocations.
func TestAlternatingNestingWalksInLinearTime(t *testing.T) {
	walk := func(depth int) (uint64, time.Duration) {
		head := leadingSpansetFilter(alternatingNestingQuery(depth))
		if head == nil {
			t.Fatalf("depth %d: no leading spanset filter", depth)
		}
		var ops []conditionOperation
		var elapsed time.Duration
		allocated := allocatedBytes(func() {
			start := time.Now()
			ops = newConditionWalk().operations(head.Expression, nil)
			elapsed = time.Since(start)
		})
		if len(ops) != 1 || !ops[0].or || len(ops[0].branches) != 2 {
			t.Fatalf("depth %d: %d operations; want the outermost OR of two branches", depth, len(ops))
		}
		return allocated, elapsed
	}
	shallow, _ := walk(alternatingDepth)
	deep, elapsed := walk(alternatingGrowth * alternatingDepth)
	if growth := float64(deep) / float64(shallow); growth > alternatingGrowthCeiling {
		t.Errorf("the walk allocated %d bytes at depth %d and %d at depth %d, %.1f times as much; want at most %d times",
			shallow, alternatingDepth, deep, alternatingGrowth*alternatingDepth, growth, alternatingGrowthCeiling)
	}
	if elapsed > maxAlternatingWalkTime {
		t.Errorf("the walk took %v at depth %d; want at most %v", elapsed, alternatingGrowth*alternatingDepth, maxAlternatingWalkTime)
	}
}
