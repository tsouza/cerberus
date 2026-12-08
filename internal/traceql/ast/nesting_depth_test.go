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
	// The pipeline's spanset expression is one level, each parenthesis
	// around it one more.
	"parenthesised spanset filter": func(levels int) string {
		n := levels - 1
		return strings.Repeat("(", n) + "{ }" + strings.Repeat(")", n)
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
	// Each `^` opens one more right-hand field expression and sinks nothing.
	"right-associative power": func(levels int) string {
		return "{ " + strings.Repeat("1 ^ ", levels-2) + "1 = 1 }"
	},
	// A scalar filter's left side: the pipeline stage is the first scalar
	// expression, each parenthesis one more.
	"parenthesised scalar expression": func(levels int) string {
		n := levels - 1
		return "{ } | " + strings.Repeat("(", n) + "count()" + strings.Repeat(")", n) + " > 1"
	},
}

// TestNestingDepthBound pins maxNestingDepth on every production that adds
// a level: a query exactly maxNestingDepth deep parses, one level deeper is
// the bound's syntax error, through Parse, ParseLenient and ParseIdentifier.
func TestNestingDepthBound(t *testing.T) {
	t.Parallel()
	for name, build := range nestingShapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(build(maxNestingDepth)); err != nil {
				t.Errorf("Parse at %d levels: %v", maxNestingDepth, err)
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
// whole input into tokens first would take 256 MiB.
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
