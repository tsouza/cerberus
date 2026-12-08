package tempo

import (
	"net/http"
	"strings"
	"testing"
)

// TestSpansetShapeSyntaxErrorsAre400 pins that a spanset operation mixing
// a parenthesised pipeline with an operand that is not one, an aggregate
// stage with no comparison after it, a pipeline led by coalesce(), and a
// comparison inside the parenthesised scalar expression of a later stage are
// syntax errors on every surface that parses a client's TraceQL: a 400
// carrying the reference parser's message, before any search or metrics
// routing.
func TestSpansetShapeSyntaxErrorsAre400(t *testing.T) {
	t.Parallel()

	cases := []struct{ query, want string }{
		{`({ } | count() > 1) && { }`, "parse error at line 1, col 24: syntax error: unexpected {, expecting ("},
		{`{ } && ({ } | count() > 1)`, "parse error at line 1, col 13: syntax error: unexpected |"},
		{`({ }) && ({ } | count() > 1)`, "parse error at line 1, col 15: syntax error: unexpected |"},
		{`({ .a = 1 } | count() > 1) >> { .b = 2 }`, "parse error at line 1, col 31: syntax error: unexpected {, expecting ("},
		{`({ } >> ({ } | count() > 1)) | rate()`, "parse error at line 1, col 14: syntax error: unexpected |"},
		{`{ } | count()`, "parse error at line 1, col 14: syntax error: unexpected $end"},
		{`{ } | avg(duration)`, "parse error at line 1, col 20: syntax error: unexpected $end"},
		{`{ } | count() | rate()`, "parse error at line 1, col 15: syntax error: unexpected |"},
		{`coalesce() | { }`, "parse error at line 1, col 1: syntax error: unexpected coalesce"},
		{`{ } | (count() > 1)`, "parse error at line 1, col 16: syntax error: unexpected >"},
	}
	surfaces := parseSurfaces(t)
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			t.Parallel()
			for _, ep := range surfaces {
				t.Run(ep.name, func(t *testing.T) {
					t.Parallel()
					status, msg := ep.invoke(t, newPipelineHandler(), c.query)
					if status != http.StatusBadRequest {
						t.Errorf("status: got %d want %d (msg=%s)", status, http.StatusBadRequest, msg)
					}
					if !strings.Contains(msg, c.want) {
						t.Errorf("message %q does not carry the parse error %q", msg, c.want)
					}
				})
			}
		})
	}
}

// TestScalarGrammarErrorsAre400 pins that a comparison between parenthesised
// scalar pipelines, which the reference parses and its frontend's validation
// rejects, and a scalar operand the reference's grammar rejects are a 400 on
// every surface that parses a client's TraceQL, carrying the reference's
// message. The reference spells its literal tokens in upper case
// (`unexpected STRING`), which cerberus does not until #4173 is fixed, so the
// message is compared case-insensitively.
func TestScalarGrammarErrorsAre400(t *testing.T) {
	t.Parallel()

	cases := []struct{ query, want string }{
		{`({ } | count()) > 1`, "invalid TraceQL query: scalar filter lhs of type (%v) not yet supported"},
		{`({ } | avg(duration)) > ({ } | count())`, "invalid TraceQL query: scalar filter lhs of type (%v) not yet supported"},
		{`({ } | count()) > "a"`, "invalid TraceQL query: binary operations must operate on the same type: ({ true }|count()) > `a`"},
		{`({ } | count())`, "parse error at line 1, col 16: syntax error: unexpected $end"},
		{`({ } | count()) > 1 | rate()`, "parse error at line 1, col 21: syntax error: unexpected |"},
		{`(({ } | count()) > 1)`, "parse error at line 1, col 18: syntax error: unexpected >"},
		{`{ } | server`, "parse error at line 1, col 7: syntax error: unexpected server"},
		{`{ } | true > count()`, "parse error at line 1, col 7: syntax error: unexpected true"},
		{`{ } | (count()) = ok`, "parse error at line 1, col 19: syntax error: unexpected ok"},
		{`{ } | -count() < 1`, "parse error at line 1, col 8: syntax error: unexpected count, expecting INTEGER or FLOAT or DURATION"},
		{`{ } | count() > "a"`, "parse error at line 1, col 17: syntax error: unexpected STRING"},
	}
	surfaces := parseSurfaces(t)
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			t.Parallel()
			for _, ep := range surfaces {
				t.Run(ep.name, func(t *testing.T) {
					t.Parallel()
					status, msg := ep.invoke(t, newPipelineHandler(), c.query)
					if status != http.StatusBadRequest {
						t.Errorf("status: got %d want %d (msg=%s)", status, http.StatusBadRequest, msg)
					}
					if !strings.Contains(strings.ToLower(msg), strings.ToLower(c.want)) {
						t.Errorf("message %q does not carry %q", msg, c.want)
					}
				})
			}
		})
	}
}
