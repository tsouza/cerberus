package traceql

import (
	"testing"

	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// TestWithFetchedSpans pins the spanset filters withFetchedSpans evaluates:
// each first-pass filter restricted to the spans reference Tempo's fetch
// layer returns for the whole query, rendered as TraceQL.
func TestWithFetchedSpans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, want string }{
		// Both fields are read with no predicate, an intrinsic and a
		// dedicated column, so every span is fetched and the negation is
		// evaluated (#4311).
		{`{ !(name = resource.service.name) }`, `{ !(name = resource.service.name) }`},
		{`{ !(rootName = name) }`, `{ !(rootName = name) }`},
		// A negation fetches its operand's spans and rejects each of them.
		{`{ !(name = "x") }`, `{ false }`},
		{`{ !(duration > 1ms) }`, `{ false }`},
		{`{ !(!(!(kind = server))) }`, `{ false }`},
		{`{ !(kind = server && span.foo = "x") }`, `{ false }`},
		{`{ !(kind = server || span.foo = "x") }`, `{ false }`},
		{`{ resource.service.name = "checkout" && !(kind = server) }`, `{ false }`},
		{`{ kind = client && !(status = error) }`, `{ false }`},
		// Two conditions on one field are read together: the client spans
		// satisfy the fetch layer and the filter keeps them.
		{`{ kind = client && !(kind = server) }`, `{ (kind = client) && !(kind = server) }`},
		// An OR fetches the spans of any condition; a span-free operand
		// fetches none of its own (#4402).
		{
			`{ (kind = server && status = error) || true }`,
			"{ ((kind = server) || (status = error)) && (((kind = server) && (status = error)) || true) }",
		},
		{
			`{ (kind = server && status = error) || !("a" = "b") }`,
			"{ ((kind = server) || (status = error)) && (((kind = server) && (status = error)) || !(`a` = `b`)) }",
		},
		{`{ !(kind = client) || true }`, `{ (kind = client) && (!(kind = client) || true) }`},
		{
			`{ resource.service.name = "checkout" || !("test" = "other") } && { kind = server }`,
			"{ ((resource.service.name = `checkout`) || (kind = server)) && ((resource.service.name = `checkout`) || !(`test` = `other`)) } && { kind = server }",
		},
		// A trace-level condition beside an OR filters no span.
		{`{ traceDuration > 1000s || !("a" = "b") }`, "{ (traceDuration > 16m40s) || !(`a` = `b`) }"},
		// A literal on the left keeps its operator (#4406).
		{`{ "2" < span.child.index }`, "{ (span.child.index < `2`) && (`2` < span.child.index) }"},
		{`{ "2" < span.child.index || true }`, "{ (span.child.index < `2`) && ((`2` < span.child.index) || true) }"},
		{`{ span.child.index > "2" }`, "{ span.child.index > `2` }"},
		{`{ "x" = span.foo }`, "{ `x` = span.foo }"},
		// A literal on the left of an OR leaves AllConditions set.
		{
			`{ true || (kind = server && status = error) }`,
			"{ (kind = server) && ((status = error) && (true || ((kind = server) && (status = error)))) }",
		},
		// The filter already requires what the fetch layer does.
		{`{ kind = server }`, `{ kind = server }`},
		{`{ kind = server && status = error }`, `{ (kind = server) && (status = error) }`},
		{`{ kind = server } && { status = error }`, `{ kind = server } && { status = error }`},
		{`{ span.a + span.b > 10 }`, `{ (span.a + span.b) > 10 }`},
		{`{ !(!(kind = server)) }`, `{ !!(kind = server) }`},
		// A negated comparison of two attributes fetches the spans that
		// carry both.
		{`{ !(span.a = span.b) }`, `{ span.a != nil && (span.b != nil && !(span.a = span.b)) }`},
		// An unscoped attribute clears AllConditions.
		{`{ .foo = "x" && !(kind = server) }`, "{ (.foo = `x`) && !(kind = server) }"},
		// A structural relation reads a nested-set intrinsic with no
		// predicate, so every span is fetched.
		{`{ kind = server } >> { !(status = error) }`, `{ kind = server } >> { !(status = error) }`},
		// A by() attribute is read with no predicate, beside the filter's.
		{`{ !(kind = server) } | by(span.foo)`, `{ ((kind = server) || span.foo != nil) && !(kind = server) } | by(span.foo)`},
		// A span-free filter that the parser folds to true reads the span
		// start time, which every span satisfies; one folded to false
		// reads nothing.
		{`{ true } && { kind = server }`, `{ true } && { kind = server }`},
		{`{ false } || { !(kind = server) }`, `{ (kind = server) && false } || { false }`},
		// A filter after select() is evaluated in the second pass.
		{`{ kind = server } | select(span.foo) | { !(kind = client) }`, `{ kind = server } | select(span.foo) | { !(kind = client) }`},
	} {
		expr, err := tempo.Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		if got := withFetchedSpans(expr, expr.Pipeline).String(); got != tc.want {
			t.Errorf("withFetchedSpans(%s)\n got: %s\nwant: %s", tc.query, got, tc.want)
		}
	}
}
