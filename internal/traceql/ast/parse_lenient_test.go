package ast

import "testing"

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
