package ast

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// TestParseLenientCleansAsTempo pins the lenient parse on reference Tempo's
// own cases (pkg/traceql/lenient_parser_test.go): the operator of a matcher
// with no value is removed, a connector left with nothing to join and an
// emptied pair of parentheses go with it, unclosed braces are closed, a filter
// left with its attribute alone becomes `true`, and the pipeline after the
// first `|` is kept as written.
func TestParseLenientCleansAsTempo(t *testing.T) {
	t.Parallel()

	for _, tc := range parseLenientCases {
		if _, err := Parse(tc.query); (err == nil) != tc.strictParses {
			t.Fatalf("strict Parse(%q) error = %v, want an error: %v", tc.query, err, !tc.strictParses)
		}
		expr, err := ParseLenient(tc.query)
		if err != nil {
			t.Fatalf("ParseLenient(%q): %v", tc.query, err)
		}
		if got := expr.String(); got != tc.want {
			t.Errorf("ParseLenient(%q) = %s, want %s", tc.query, got, tc.want)
		}
	}
}

// parseLenientCases are the queries TestParseLenientCleansAsTempo parses
// leniently, each with the expression it parses to.
var parseLenientCases = []struct {
	query, want string
	// strictParses marks a query the strict parse accepts; the lenient
	// parse returns it as written, with none of Parse's rewrites.
	strictParses bool
}{
	{query: `{ resource.cluster = }`, want: `{ true }`},
	{query: `{ span.http.method = "GET" && resource.cluster = }`, want: "{ (span.http.method = `GET`) && resource.cluster }"},
	{query: `{ span.partial = || resource.cluster = }`, want: `{ span.partial || resource.cluster }`},
	{query: `{ .a = && .b = && .c = 1 }`, want: `{ (.a && .b) && (.c = 1) }`},
	{query: `{ .a > && .b < }`, want: `{ .a && .b }`},
	{query: `{ !.foo = }`, want: `{ !.foo }`},
	{query: `{ parent.span.foo = }`, want: `{ true }`},
	{query: `{ event:name = }`, want: `{ true }`},
	{query: `{ (.a = ) && .b = 1 }`, want: `{ .a && (.b = 1) }`},
	{query: `{ ((.a = ) && .b = 1) || .c = 2 }`, want: `{ (.a && (.b = 1)) || (.c = 2) }`},
	{query: `{ 200 = .status_code && .method = }`, want: `{ (200 = .status_code) && .method }`},
	{query: `{ span."foo bar" = "baz" && resource."service name" = }`, want: "{ (span.\"foo bar\" = `baz`) && resource.\"service name\" }"},
	// A connector with nothing on one side, and parentheses left empty.
	{query: `{ resource.service.name = "checkout" && }`, want: "{ resource.service.name = `checkout` }"},
	{query: `{ ( .a = "x" || ) }`, want: "{ .a = `x` }"},
	{query: `{ && }`, want: `{ true }`},
	// Unclosed braces are closed.
	{query: `{ .a = 1 && .b =`, want: `{ (.a = 1) && .b }`},
	{query: `{ 2 = .b `, want: `{ 2 = .b }`},
	{query: `{resource.service_name = "foo" && span.http.target=`, want: "{ (resource.service_name = `foo`) && span.http.target }"},
	// Spanset operations and the pipeline.
	{query: `{ span.a = } && { span.b = "x" }`, want: "({ true }) && ({ span.b = `x` })"},
	{query: `{ .a = } >> { .b = } >> { .c = "foo" }`, want: "(({ true }) >> ({ true })) >> ({ .c = `foo` })"},
	{query: `{ .foo = "bar" && .baz = } | rate() by (.qux)`, want: "{ (.foo = `bar`) && .baz } | rate() by(.qux)"},
	{query: `{ .foo = } | count() > 5`, want: `{ true } | (count()) > 5`},
	{query: `{ span.a = "x" || span.a = "y" }`, want: "{ (span.a = `x`) || (span.a = `y`) }", strictParses: true},
}

// TestParseLenientKeepsUnrecoveredErrors pins the queries the cleanup does not
// rescue: a syntax error it does not touch, and an incomplete matcher after
// the first `|`, which the cleanup leaves as written.
func TestParseLenientKeepsUnrecoveredErrors(t *testing.T) {
	t.Parallel()
	for _, q := range []string{`{{{`, `{ .foo = "bar" } | { .baz = }`} {
		if _, err := ParseLenient(q); err == nil {
			t.Errorf("ParseLenient(%q) succeeded, want the original parse error", q)
		}
	}
}

// NOT KILLABLE — documented, not defended by a test.
//
// parse.go:`root == nil || len(root.Pipeline.Elements) == 0`
// (INVERT_LOGICAL, `||` -> `&&`). Both operands are always false
// together, so neither form ever enters the branch. parseTokens returns a nil
// root only alongside a non-nil error, which loneAttribute has already
// returned on; on the success path parseRoot returns the result of
// newRootExpr, newRootExprWithMetrics or newRootExprWithMetricsTwoStage,
// each of which is non-nil and sets Pipeline through asPipeline. asPipeline
// either wraps a bare element in a one-element Pipeline or passes through a
// Pipeline built from a slice seeded with a parsed first stage — non-empty in
// both cases, and inductively so for nested parenthesised pipelines. The
// guard is a post-condition check on that internal contract.

// longLenientQuery is a query past the lexer's first 1 KiB chunk whose
// lenient parse reference Tempo's ParseLenient answers, and its answer: the
// error, or "" when it parses.
type longLenientQuery struct {
	name, query, err string
}

// longLenientQueries are #4735's three queries and scoped forms of the first
// two, which the tag routes narrow by when they parse. Each holds a token
// whose lookahead reads past a chunk boundary, losing input, in the query
// and in the text the lenient parse writes back: the first two fail there
// as they fail the strict parse, and the third, whose text spaces its
// tokens elsewhere, parses. The errors are reference Tempo's
// (lenient_parser.go, pinned in test/agpl_oracle's lenient differential).
func longLenientQueries() []longLenientQuery {
	branches := func(attr string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = attr + " = " + strconv.Itoa(i)
		}
		return "{ " + strings.Join(parts, " || ") + " }"
	}
	return []longLenientQuery{
		{"85 && before an integer", "{ " + strings.Repeat(`.a = "x" && `, 85) + ".a = 1 }", "parse error at line 1, col 1025: syntax error: unexpected $end"},
		{"1,819 || branches", branches(".a", 1_819), "parse error at line 1, col 22529: syntax error: unexpected $end"},
		{"2,001 || branches", branches(".a", 2_001), ""},
		{"85 scoped && before an integer", "{ " + strings.Repeat(`span.a = "xxxxxxxxx" && `, 85) + "span.a = 1 }", "parse error at line 1, col 2049: syntax error: unexpected $end"},
		{"1,400 scoped || branches", branches("span.a", 1_400), "parse error at line 1, col 22529: syntax error: unexpected $end"},
	}
}

// TestParseLenientRecoversAsTempoPastOneChunk pins #4735: past the lexer's
// first 1 KiB chunk, the lenient parse recovers exactly the queries
// reference Tempo's recovers, because it parses the text it writes back, as
// Tempo does, where its chunk boundaries fall, and returns the original
// error for the others. None of the queries narrows tag discovery: those
// that fail yield no condition group, and the one that parses holds a
// branch, its matcher's value lost at a chunk boundary, with no predicate.
func TestParseLenientRecoversAsTempoPastOneChunk(t *testing.T) {
	t.Parallel()
	for _, tc := range longLenientQueries() {
		_, err := ParseLenient(tc.query)
		if got := fmt.Sprint(err); (tc.err == "" && err != nil) || (tc.err != "" && got != tc.err) {
			t.Errorf("%s: ParseLenient error %v; want %q", tc.name, err, tc.err)
		}
		if groups, err := ExtractConditionGroups(tc.query); groups.Len() != 0 || err != nil {
			t.Errorf("%s: ExtractConditionGroups = %s, %v; want no groups and no error", tc.name, renderGroups(groups), err)
		}
	}
}
