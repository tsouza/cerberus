package ast

import (
	"errors"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
)

// nestingDepthError is the text the parser fails with one level past
// MaxNestingDepth.
var nestingDepthError = "syntax error: expression deeper than " + strconv.Itoa(MaxNestingDepth) + " levels"

// nestingShapes are the ways a query's expression goes one level deeper or
// taller without a parenthesis: each builds a well-formed query whose
// expression is exactly `levels` deep or tall, counting the levels the way
// MaxNestingDepth's comment does.
var nestingShapes = map[string]func(levels int) string{
	// Each `!` opens one more field expression.
	"unary not": func(levels int) string {
		return "{ " + strings.Repeat("!", levels-2) + "true }"
	},
	// Each `-` opens one more field expression. The product the innermost
	// one takes opens its right operand one level below it, and the
	// parenthesis there one more, which add no height. The spanset and field
	// expressions are the other two levels.
	"unary minus over a product": func(levels int) string {
		return "{ " + strings.Repeat("-", levels-4) + ".a * (2) }"
	},
	// Each `||` sinks the chain before it one node deeper.
	"or chain": func(levels int) string {
		return "{ true" + strings.Repeat(" || true", levels-2) + " }"
	},
	// Each `&&` between spanset filters does the same.
	"spanset and chain": func(levels int) string {
		return "{ }" + strings.Repeat(" && { }", levels-1)
	},
	// Each `^` nests one more right-hand field expression. The spanset
	// expression, the `=` over the power and the innermost operand are the
	// other three levels.
	"right-associative power": func(levels int) string {
		return "{ " + strings.Repeat("1 ^ ", levels-3) + "1 = 1 }"
	},
	// A `||` chain inside by() is the same field chain outside any spanset
	// filter: `levels` operands make it `levels` tall.
	"or chain in by": func(levels int) string {
		return "{ } | by(true" + strings.Repeat(" || true", levels-1) + ")"
	},
	// Each `+` between aggregates sinks the scalar chain before it one
	// node deeper.
	"scalar add chain": func(levels int) string {
		return "{ } | count()" + strings.Repeat(" + count()", levels-1) + " > 1"
	},
}

// parenShapes are the places a run of parentheses nests: each builds a
// well-formed query with exactly `open` parentheses open at its deepest.
var parenShapes = map[string]func(open int) string{
	"spanset filter": func(open int) string {
		return strings.Repeat("(", open) + "{ }" + strings.Repeat(")", open)
	},
	"spanset operand": func(open int) string {
		return "{ } && " + strings.Repeat("(", open) + "{ }" + strings.Repeat(")", open)
	},
	"field expression": func(open int) string {
		return "{ " + strings.Repeat("(", open) + "true" + strings.Repeat(")", open) + " }"
	},
	// The `count(` after the run closes the run's parentheses first.
	"scalar literal": func(open int) string {
		return "{ } | " + strings.Repeat("(", open) + "1" + strings.Repeat(")", open) + " < count()"
	},
	// The `count(` inside the run is one more open parenthesis.
	"scalar expression": func(open int) string {
		return "{ } | " + strings.Repeat("(", open-1) + "count()" + strings.Repeat(")", open-1) + " > 1"
	},
}

// parseEntries are the entry points that parse a client's query.
var parseEntries = map[string]func(string) error{
	"Parse":        func(q string) error { _, err := Parse(q); return err },
	"ParseLenient": func(q string) error { _, err := ParseLenient(q); return err },
}

// TestNestingDepthBound pins MaxNestingDepth on every production that adds
// a level: a query exactly MaxNestingDepth deep parses, and one level deeper
// is the bound's syntax error through Parse and ParseLenient. The subtests
// run one at a time, as a parse at the bound holds a deep stack.
func TestNestingDepthBound(t *testing.T) {
	for name, build := range nestingShapes {
		t.Run(name, func(t *testing.T) {
			// The grammar alone: a scalar filter over a chain of aggregates
			// parses, though validation then rejects it, as Tempo's does.
			if _, err := parseTree(build(MaxNestingDepth)); err != nil {
				t.Errorf("parse at %d levels: %v", MaxNestingDepth, err)
			}
			for entry, parse := range parseEntries {
				err := parse(build(MaxNestingDepth + 1))
				var pe *ParseError
				if !errors.As(err, &pe) || !strings.Contains(pe.Error(), nestingDepthError) {
					t.Errorf("%s at %d levels: got %v; want a ParseError carrying %q", entry, MaxNestingDepth+1, err, nestingDepthError)
				}
			}
		})
	}
}

// TestParenthesesBound pins MaxNestingDepth on parentheses: a query with
// exactly MaxNestingDepth open at once parses, and one more is the bound's
// syntax error through Parse and ParseLenient.
func TestParenthesesBound(t *testing.T) {
	t.Parallel()
	for name, build := range parenShapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseTree(build(MaxNestingDepth)); err != nil {
				t.Errorf("parse with %d open: %v", MaxNestingDepth, err)
			}
			for entry, parse := range parseEntries {
				err := parse(build(MaxNestingDepth + 1))
				var pe *ParseError
				if !errors.As(err, &pe) || !strings.Contains(pe.Error(), nestingDepthError) {
					t.Errorf("%s with %d open: got %v; want a ParseError carrying %q", entry, MaxNestingDepth+1, err, nestingDepthError)
				}
			}
		})
	}
}

// fourMiB is the size of the deepest inputs below: the largest message the
// gRPC server accepts by default, and far past any stack the parser could
// otherwise hold.
const fourMiB = 4 << 20

// deepInputs returns fourMiB-long inputs nested far past MaxNestingDepth, each
// the way the parser could otherwise only find out by reading all of it,
// with the same nesting as a tag name, which ParseIdentifier wraps in a
// spanset filter.
func deepInputs() map[string]struct{ query, identifier string } {
	return map[string]struct{ query, identifier string }{
		"run of (": {strings.Repeat("(", fourMiB), strings.Repeat("(", fourMiB)},
		"run of !": {"{ " + strings.Repeat("!", fourMiB) + "true }", strings.Repeat("!", fourMiB) + "true"},
	}
}

// TestNestingDepthBoundSurvivesHugeInput sends the deep inputs through every
// entry point that parses a client's text. Before the bound, each overflowed
// the goroutine stack, which kills the process.
func TestNestingDepthBoundSurvivesHugeInput(t *testing.T) {
	t.Parallel()
	for name, in := range deepInputs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for entry, parse := range parseEntries {
				if err := parse(in.query); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
					t.Errorf("%s: got %v; want %q", entry, err, nestingDepthError)
				}
			}
			if _, err := ParseIdentifier(in.identifier); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
				t.Errorf("ParseIdentifier: got %v; want %q", err, nestingDepthError)
			}
			if groups, err := ExtractConditionGroups(in.query); groups.Len() != 0 || err != nil {
				t.Errorf("ExtractConditionGroups: got %s, %v; want no groups and no error, as for any query that does not parse", renderGroups(groups), err)
			}
		})
	}
}

// TestNestingDepthBoundIgnoresTheRest pins that a query is refused at the
// token where it goes past MaxNestingDepth, and the rest of it is never
// read: a lexical error after that point is not the answer.
func TestNestingDepthBoundIgnoresTheRest(t *testing.T) {
	t.Parallel()
	for name, in := range deepInputs() {
		q := in.query + " `unterminated"
		for entry, parse := range parseEntries {
			if err := parse(q); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
				t.Errorf("%s %s with a lexical error after it: got %v; want %q", entry, name, err, nestingDepthError)
			}
		}
	}
}

// maxCapLexicalErrorParseTime bounds how long a query within the default
// size cap that nests deeply and ends in a lexical error takes to parse:
// well under a second, a few seconds under the race detector. Carrying the
// lexical error out of every open production one at a time took time
// quadratic in the nesting: 67 s for `({ } && ` repeated to the cap.
const maxCapLexicalErrorParseTime = 15 * time.Second

// TestCapNestingWithLexicalErrorParsesInLinearTime pins that a lexical
// error at the end of a deeply nested query within the default size cap is
// the answer, found in time linear in the query.
func TestCapNestingWithLexicalErrorParsesInLinearTime(t *testing.T) {
	t.Parallel()
	for name, unit := range map[string]string{
		"spanset operands":         "({ } && ",
		"scalar pipeline operands": "(((((({ } | count()) + ",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := strings.Repeat(unit, (defaultSizeCap-1)/len(unit)) + "`"
			// The unterminated literal is the query's last byte.
			lexicalError := "parse error at line 1, col " + strconv.Itoa(len(q)) + ": literal not terminated"
			for entry, parse := range parseEntries {
				start := time.Now()
				err := parse(q)
				if elapsed := time.Since(start); elapsed > maxCapLexicalErrorParseTime {
					t.Errorf("%s took %v; want at most %v", entry, elapsed, maxCapLexicalErrorParseTime)
				}
				if err == nil || err.Error() != lexicalError {
					t.Errorf("%s: got %v; want %q", entry, err, lexicalError)
				}
			}
		})
	}
}

// maxDeepParseHeld bounds what a parse of a deep input holds: the tokens of
// about MaxNestingDepth levels, read up to the token that goes too deep.
// Reading the whole input into tokens first holds 40 bytes a token for
// every byte of it, 160 MiB.
const maxDeepParseHeld = 16 << 20

// maxDeepLenientAlloc bounds what a lenient parse of a deep input allocates
// in all. A lenient parse whose strict parse failed reads the input into
// tokens again to clean it; past the bound it does not, and allocates what
// the strict parse does. Reading the input twice allocated 1.2 GB.
const maxDeepLenientAlloc = 64 << 20

// TestNestingDepthBoundStopsReading pins that a deep input is refused
// before the rest of it is read into tokens, by the parse and by a lenient
// parse, which tag-discovery queries take with no size cap. Not parallel:
// the heap figures are process-wide.
func TestNestingDepthBoundStopsReading(t *testing.T) {
	for name, in := range deepInputs() {
		held, err := heldByParse(in.query)
		if err == nil || !strings.Contains(err.Error(), nestingDepthError) {
			t.Fatalf("parse %s: got %v; want %q", name, err, nestingDepthError)
		}
		if held > maxDeepParseHeld {
			t.Errorf("a parse of %d bytes, %s, holds %d bytes; want at most %d", fourMiB, name, held, maxDeepParseHeld)
		}
		alloc, err := allocatedBy(func() error { _, err := ParseLenient(in.query); return err })
		if err == nil || !strings.Contains(err.Error(), nestingDepthError) {
			t.Fatalf("ParseLenient %s: got %v; want %q", name, err, nestingDepthError)
		}
		if alloc > maxDeepLenientAlloc {
			t.Errorf("ParseLenient of %d bytes, %s, allocated %d bytes; want at most %d", fourMiB, name, alloc, maxDeepLenientAlloc)
		}
	}
}

// heldByParse parses q as parseTree does and returns how much of the heap
// the parser holds once it is done: its tokens, the outcome of each
// parenthesis and the tree, the most it holds at any point of the parse.
func heldByParse(q string) (uint64, error) {
	p := &parser{src: newTokenSource(q), maxToks: len(q) + 1}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := parse(p)
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(p)
	if after.HeapAlloc < before.HeapAlloc {
		return 0, err
	}
	return after.HeapAlloc - before.HeapAlloc, err
}

// allocatedBy returns how many bytes f allocated, and f's error.
func allocatedBy(f func() error) (uint64, error) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, err
}

// defaultSizeCap is Tempo's default max_query_expression_size_bytes, the
// longest query search and metrics admit by default.
const defaultSizeCap = 128 << 10

// maxCapParseStack is the stack a parse of a query within the default size
// cap may use, however it nests: a few dozen frames. Descending once per
// parenthesis took about 1.7 KB a level, 220 MB for a run of defaultSizeCap
// parentheses.
const maxCapParseStack = 1 << 20

// maxCapParseHeld bounds what a parse of a query within the default size
// cap holds, however it nests: its tokens, the outcome of each parenthesis
// and the tree. The garbage collector lets the heap grow to about twice what
// is live, so with the stack under maxCapParseStack and a test binary's few
// MiB, the parse peaks below 50 MB of resident memory.
const maxCapParseHeld = 20 << 20

// capNestings returns queries of the default size cap that nest at every byte or
// every few bytes, with what reference Tempo's parser answers for each: the
// error at the end of the input, or a parse.
func capNestings() []struct{ name, query, err string } {
	return []struct{ name, query, err string }{
		{"run of (", strings.Repeat("(", defaultSizeCap), "parse error at line 1, col 131073: syntax error: unexpected $end"},
		{"parenthesised spanset filter", strings.Repeat("(", defaultSizeCap/2-2) + "{ }" + strings.Repeat(")", defaultSizeCap/2-2), ""},
		{"parenthesised field expression", "{ " + strings.Repeat("(", defaultSizeCap/2-4) + "true" + strings.Repeat(")", defaultSizeCap/2-4) + " }", ""},
		{"! over parentheses", "{ " + strings.Repeat("!(", defaultSizeCap/3-3) + "true" + strings.Repeat(")", defaultSizeCap/3-3) + " }", ""},
		{"run of !", "{ " + strings.Repeat("!", defaultSizeCap-8) + "true }", ""},
	}
}

// capChains returns the tallest chains of each kind the default size cap admits.
func capChains() map[string]string {
	return map[string]string{
		"spanset ||":    "{ }" + strings.Repeat("||{ }", (defaultSizeCap-3)/5),
		"structural >>": "{ }" + strings.Repeat(">>{ }", (defaultSizeCap-3)/5),
		"field ||":      "{ true" + strings.Repeat(" || true", (defaultSizeCap-8)/8) + " }",
		"arithmetic":    "{ .a" + strings.Repeat(" + 1", (defaultSizeCap-10)/4) + " = 1 }",
	}
}

// TestCapChainsAreWithinTheBound pins that the tallest chains within the
// default size cap parse, as reference Tempo's parser parses them: none
// reaches the parser's nesting-depth bound.
func TestCapChainsAreWithinTheBound(t *testing.T) {
	t.Parallel()
	for name, q := range capChains() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if len(q) > defaultSizeCap {
				t.Fatalf("%d bytes, past the default size cap", len(q))
			}
			if _, err := parseTree(q); err != nil {
				t.Errorf("%v", err)
			}
		})
	}
}

// TestCapNestingParsesOnAShallowStack pins that a query within the default
// size cap parses however it nests, with Tempo's answer, on a stack under
// maxCapParseStack and holding at most maxCapParseHeld. The parser reads a
// run of parentheses or unary operators without descending once per level.
// Not parallel: the stack limit and the heap figures are process-wide.
func TestCapNestingParsesOnAShallowStack(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(maxCapParseStack))
	for _, n := range capNestings() {
		if len(n.query) > defaultSizeCap {
			t.Fatalf("%s: %d bytes, past the default size cap", n.name, len(n.query))
		}
		held, err := heldByParse(n.query)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != n.err {
			t.Errorf("%s: got %q; want %q", n.name, got, n.err)
		}
		if held > maxCapParseHeld {
			t.Errorf("%s holds %d bytes; want at most %d", n.name, held, maxCapParseHeld)
		}
		if _, err := Parse(n.query); (err == nil) != (n.err == "") {
			t.Errorf("%s: Parse answered %v", n.name, err)
		}
	}
}

// tallChain nests `levels` parenthesised spanset expressions, each the
// first operand of a chain of `chain` `&&` operators: few levels deep, but
// a tree about levels × chain tall, since every chain sinks the
// parenthesised one before it.
func tallChain(levels, chain int) string {
	return strings.Repeat("(", levels) + "{ }" + strings.Repeat(strings.Repeat(" && { }", chain)+")", levels)
}

// TestNestingDepthBoundCountsTreeHeight pins that the bound measures the
// height of the tree the parser builds, not only how deep it recurses: a
// chain over a parenthesised chain is as tall as both together.
func TestNestingDepthBoundCountsTreeHeight(t *testing.T) {
	t.Parallel()
	// 70 levels deep, and taller than the bound.
	const chain = 2_000
	const levels = MaxNestingDepth/chain + 1
	if _, err := Parse(tallChain(levels, chain)); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a chain of chains %d tall: got %v; want %q", levels*(chain+1), err, nestingDepthError)
	}
	field := "{ " + strings.Repeat("(", levels) + "true" + strings.Repeat(strings.Repeat(" || true", chain)+")", levels) + " }"
	if _, err := Parse(field); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a field chain of chains %d tall: got %v; want %q", levels*(chain+1), err, nestingDepthError)
	}
	// A parenthesised pipeline is as tall as its tallest stage, here a later
	// one: a chain over it is as tall as both together.
	pipeline := "({ } | { }" + strings.Repeat(" && { }", MaxNestingDepth*3/5) + ")" +
		strings.Repeat(" && ({ } | by(.a))", MaxNestingDepth/2)
	if _, err := Parse(pipeline); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a chain over a tall parenthesised pipeline: got %v; want %q", err, nestingDepthError)
	}
	// A scalar filter is as tall as its taller side, and a parenthesised
	// pipeline as its tallest stage, wherever it stands: a chain over either
	// is as tall as both together.
	tallStage := "{ }" + strings.Repeat(" && { }", MaxNestingDepth*3/5)
	overChain := strings.Repeat(" && ({ } | by(.a))", MaxNestingDepth/2)
	for name, q := range map[string]string{
		"scalar filter": "({ } | count()" + strings.Repeat(" + count()", MaxNestingDepth*3/5) + " > 1)" + overChain,
		"first stage":   "(" + tallStage + " | by(.a))" + overChain,
		"middle stage":  "({ } | " + tallStage + " | by(.a))" + overChain,
	} {
		if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
			t.Errorf("a chain over a tall %s: got %v; want %q", name, err, nestingDepthError)
		}
	}
	// A unary operator is one more node over its operand: unary operators
	// over a chain are as tall as both together, though they nest only as
	// deep as the operators.
	unary := MaxNestingDepth * 3 / 5
	for name, q := range map[string]string{
		"not":   "{ " + strings.Repeat("!", unary) + "(true" + strings.Repeat(" || true", unary) + ") }",
		"minus": "{ " + strings.Repeat("-", unary) + "(1" + strings.Repeat(" + 1", unary) + ") = 1 }",
	} {
		if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
			t.Errorf("%s over a chain: got %v; want %q", name, err, nestingDepthError)
		}
	}
	// A chain whose every operand nests a few levels is as tall as the
	// chain and as deep as one operand: the levels an operand opens close
	// with it.
	const operands, nest = 3000, 3
	wrap := func(leaf string) string {
		return strings.Repeat("(", nest) + leaf + strings.Repeat(")", nest)
	}
	wide := map[string]string{
		"spanset": wrap("{ }") + strings.Repeat(" && "+wrap("{ }"), operands),
		"field":   "{ " + wrap("true") + strings.Repeat(" || "+wrap("true"), operands) + " }",
		"scalar":  "{ } | " + wrap("1") + strings.Repeat(" + "+wrap("1"), operands) + " < count()",
	}
	for name, q := range wide {
		if _, err := parseTree(q); err != nil {
			t.Errorf("a %s chain of %d operands each %d deep: %v", name, operands+1, nest, err)
		}
	}
	// Half the bound as a chain and half as nesting, in either order, is
	// within it.
	const half = MaxNestingDepth / 2
	chainFirst := "{ }" + strings.Repeat(" && { }", half) + " && " + strings.Repeat("(", half) + "{ }" + strings.Repeat(")", half)
	nestingFirst := strings.Repeat("(", half) + "{ }" + strings.Repeat(")", half) + strings.Repeat(" && { }", half)
	for name, q := range map[string]string{"chain first": chainFirst, "nesting first": nestingFirst} {
		if _, err := Parse(q); err != nil {
			t.Errorf("%s, about %d tall: %v", name, half+2, err)
		}
	}
}

// TestNestingDepthBoundIgnoresUnopenedCloses pins that a `)` with nothing
// open buys no room for more `(`: the token source stops at the parenthesis
// past MaxNestingDepth whatever unmatched ones precede it.
func TestNestingDepthBoundIgnoresUnopenedCloses(t *testing.T) {
	t.Parallel()
	const stray = 100
	q := strings.Repeat(")", stray) + strings.Repeat("(", MaxNestingDepth+stray/2)
	if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("got %v; want %q", err, nestingDepthError)
	}
}
