package ast

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// nestingDepthError is the text the parser fails with one level past
// maxNestingDepth.
var nestingDepthError = "syntax error: expression deeper than " + strconv.Itoa(maxNestingDepth) + " levels"

// nestingShapes are the ways a query goes one level deeper: each builds a
// well-formed query whose expression is exactly `levels` deep, counting the
// levels the way maxNestingDepth's comment does.
var nestingShapes = map[string]func(levels int) string{
	// The chain's spanset expression and its right operand are two levels,
	// each parenthesis around that operand one more. (At the start of a
	// query, the parser first asks how far a run of parentheses parses, and
	// replays that parse, so the run there is bounded by the tokenizer.)
	"parenthesised spanset filter": func(levels int) string {
		n := levels - 2
		return "{ } && " + strings.Repeat("(", n) + "{ }" + strings.Repeat(")", n)
	},
	// The spanset expression and the field expression are two levels, each
	// parenthesis inside the braces one more.
	"parenthesised field expression": func(levels int) string {
		n := levels - 2
		return "{ " + strings.Repeat("(", n) + "true" + strings.Repeat(")", n) + " }"
	},
	// Each `!` opens one more field expression.
	"unary not": func(levels int) string {
		return "{ " + strings.Repeat("!", levels-2) + "true }"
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
	// Parentheses around a scalar literal open one scalar expression each,
	// with no function-call parenthesis among them.
	"parenthesised scalar literal": func(levels int) string {
		n := levels - 1
		return "{ } | " + strings.Repeat("(", n) + "1" + strings.Repeat(")", n) + " < count()"
	},
	// Each `+` between aggregates sinks the scalar chain before it one
	// node deeper.
	"scalar add chain": func(levels int) string {
		return "{ } | count()" + strings.Repeat(" + count()", levels-1) + " > 1"
	},
	// A scalar filter's left side: the pipeline stage is the first scalar
	// expression, each parenthesis one more.
	"parenthesised scalar expression": func(levels int) string {
		n := levels - 1
		return "{ } | " + strings.Repeat("(", n) + "count()" + strings.Repeat(")", n) + " > 1"
	},
}

// TestNestingDepthBound pins maxNestingDepth on every production that adds
// a level: a query exactly maxNestingDepth deep parses, and one level deeper
// is the bound's syntax error through Parse and ParseLenient.
func TestNestingDepthBound(t *testing.T) {
	t.Parallel()
	for name, build := range nestingShapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The grammar alone: a scalar filter over a chain of aggregates
			// parses, though validation then rejects it, as Tempo's does.
			if _, err := parseTree(build(maxNestingDepth)); err != nil {
				t.Errorf("parse at %d levels: %v", maxNestingDepth, err)
			}
			for entry, parse := range map[string]func(string) error{
				"Parse":        func(q string) error { _, err := Parse(q); return err },
				"ParseLenient": func(q string) error { _, err := ParseLenient(q); return err },
			} {
				err := parse(build(maxNestingDepth + 1))
				var pe *ParseError
				if !errors.As(err, &pe) || !strings.Contains(pe.Error(), nestingDepthError) {
					t.Errorf("%s at %d levels: got %v; want a ParseError carrying %q", entry, maxNestingDepth+1, err, nestingDepthError)
				}
			}
		})
	}
}

// fourMiB is the size of the deepest inputs below: the largest message the
// gRPC server accepts by default, and far past any stack the parser could
// otherwise hold.
const fourMiB = 4 << 20

// TestNestingDepthBoundSurvivesHugeInput sends 4 MiB of `(` through every
// entry point that parses a client's text. Before the bound, each overflowed
// the goroutine stack, which kills the process.
func TestNestingDepthBoundSurvivesHugeInput(t *testing.T) {
	parens := strings.Repeat("(", fourMiB)
	if _, err := Parse(parens); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("Parse: got %v; want %q", err, nestingDepthError)
	}
	if _, err := ParseLenient(parens); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("ParseLenient: got %v; want %q", err, nestingDepthError)
	}
	if _, err := ParseIdentifier(parens); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("ParseIdentifier: got %v; want %q", err, nestingDepthError)
	}
	if groups, err := ExtractConditionGroups(parens); groups != nil || err != nil {
		t.Errorf("ExtractConditionGroups: got %v, %v; want no groups and no error, as for any query that does not parse", groups, err)
	}
}

// maxDeepParseAlloc bounds what parsing fourMiB of `(` may allocate. The
// tokenizer stops at the parenthesis that goes past maxNestingDepth, so the
// parse holds the tokens of ten thousand of them, about a MiB; reading the
// whole input into tokens first allocates about 1.6 GB.
const maxDeepParseAlloc = 16 << 20

// TestNestingDepthBoundStopsTokenizing pins that a run of `(` past the bound
// is refused before the rest of it is read into tokens. Not parallel: the
// allocation count is process-wide.
func TestNestingDepthBoundStopsTokenizing(t *testing.T) {
	parens := strings.Repeat("(", fourMiB)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := Parse(parens)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Fatalf("Parse: got %v; want %q", err, nestingDepthError)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > maxDeepParseAlloc {
		t.Errorf("parsing %d bytes of ( allocated %d bytes; want at most %d", fourMiB, alloc, maxDeepParseAlloc)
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
	const levels, chain = 100, 200 // 100 levels deep, about 20,100 tall
	if _, err := Parse(tallChain(levels, chain)); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a chain of chains %d tall: got %v; want %q", levels*(chain+1), err, nestingDepthError)
	}
	field := "{ " + strings.Repeat("(", levels) + "true" + strings.Repeat(strings.Repeat(" || true", chain)+")", levels) + " }"
	if _, err := Parse(field); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a field chain of chains %d tall: got %v; want %q", levels*(chain+1), err, nestingDepthError)
	}
	// A parenthesised pipeline is as tall as its tallest stage, here a later
	// one: a chain over it is as tall as both together.
	pipeline := "({ } | { }" + strings.Repeat(" && { }", maxNestingDepth*3/5) + ")" +
		strings.Repeat(" && ({ } | by(.a))", maxNestingDepth/2)
	if _, err := Parse(pipeline); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("a chain over a tall parenthesised pipeline: got %v; want %q", err, nestingDepthError)
	}
	// A scalar filter is as tall as its taller side, and a parenthesised
	// pipeline as its tallest stage, wherever it stands: a chain over either
	// is as tall as both together.
	tallStage := "{ }" + strings.Repeat(" && { }", maxNestingDepth*3/5)
	overChain := strings.Repeat(" && ({ } | by(.a))", maxNestingDepth/2)
	for name, q := range map[string]string{
		"scalar filter": "({ } | count()" + strings.Repeat(" + count()", maxNestingDepth*3/5) + " > 1)" + overChain,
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
	unary := maxNestingDepth * 3 / 5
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
	const half = maxNestingDepth / 2
	chainFirst := "{ }" + strings.Repeat(" && { }", half) + " && " + strings.Repeat("(", half) + "{ }" + strings.Repeat(")", half)
	nestingFirst := strings.Repeat("(", half) + "{ }" + strings.Repeat(")", half) + strings.Repeat(" && { }", half)
	for name, q := range map[string]string{"chain first": chainFirst, "nesting first": nestingFirst} {
		if _, err := Parse(q); err != nil {
			t.Errorf("%s, about %d tall: %v", name, half+2, err)
		}
	}
}

// TestNestingDepthBoundIgnoresUnopenedCloses pins that a `)` with nothing
// open buys no room for more `(`: the tokenizer stops at the 10,001st open
// parenthesis whatever unmatched ones precede it, rather than reading the
// whole input to report the stray `)`.
func TestNestingDepthBoundIgnoresUnopenedCloses(t *testing.T) {
	t.Parallel()
	const stray = 100
	q := strings.Repeat(")", stray) + strings.Repeat("(", maxNestingDepth+stray/2)
	if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), nestingDepthError) {
		t.Errorf("got %v; want %q", err, nestingDepthError)
	}
}
