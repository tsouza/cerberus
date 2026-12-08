package tempo

import (
	"net/http"
	"strings"
	"testing"
)

// TestReferenceValidateRejectionsAre400 pins that a query reference Tempo
// parses but rejects in its Validate — a scalar filter with an operand shape
// other than an aggregate against a literal, a topk / bottomk limit that is
// not positive, or a compare() whose top-N or window is out of range or
// that carries a second stage — answers 400 with Tempo's message on every surface that
// parses a client's TraceQL, before any search or metrics routing.
func TestReferenceValidateRejectionsAre400(t *testing.T) {
	t.Parallel()

	const (
		lhs   = "invalid TraceQL query: scalar filter lhs of type (%v) not yet supported"
		rhs   = "invalid TraceQL query: scalar filter rhs of type (%v) not yet supported"
		limit = "invalid TraceQL query: limit must be greater than 0"

		compareTopN   = "invalid TraceQL query: compare() top number of values must be integer greater than 0"
		compareWindow = "invalid TraceQL query: compare() end timestamp must be greater than start timestamp"
		compareSecond = "invalid TraceQL query: `compare()` cannot be used with second stage functions"
	)
	cases := []struct{ query, want string }{
		{`{ } | count() + 1 > 2`, lhs},
		{`{ } | count() * 2 > 1`, lhs},
		{`{ } | 1 > count()`, lhs},
		{`{ } | count() > 1 + 1`, rhs},
		{`{ } | (1) = count()`, lhs},
		{`{ } | (-1) < count()`, lhs},
		{`{ } | (count() + 1) > 2`, lhs},
		{`{ } | (2s) < avg(duration)`, lhs},
		{`{ } | rate() | topk(0)`, limit},
		{`{ } | rate() | bottomk(0)`, limit},
		{`{ } | compare({ .a = 1 }, 0)`, compareTopN},
		{`{ } | compare({ .a = 1 }, 1, 5, 2)`, compareWindow},
		{`{ } | compare({ .a = 1 }) | topk(1)`, compareSecond},
		{`{ } | compare({ .a = 1 }) > 1`, compareSecond},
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
						t.Errorf("message %q does not carry the validation error %q", msg, c.want)
					}
				})
			}
		})
	}
}

// TestReferenceSyntaxErrorsAre400 pins that a query reference Tempo's parser
// rejects answers 400 with that parser's own message, line and column on
// every surface that parses a client's TraceQL: its token spelling, the
// expected tokens it lists, and the zeroed line it reports past a multi-rune
// token.
func TestReferenceSyntaxErrorsAre400(t *testing.T) {
	t.Parallel()

	cases := []struct{ query, want string }{
		{`({ } | count() > 1) && 1`, "parse error at line 1, col 24: syntax error: unexpected INTEGER, expecting ("},
		{`{ } | count() > 1 && { }`, "parse error at line 0, col 19: syntax error: unexpected &&, expecting with"},
		{`by(.a) | ( )`, "parse error at line 1, col 12: syntax error: unexpected )"},
		{`({ } | rate())`, "parse error at line 1, col 8: syntax error: unexpected rate"},
		{`{ } | >>`, "parse error at line 0, col 7: syntax error: unexpected >>"},
		{`{ } | rate() | foo`, "parse error at line 1, col 16: syntax error: unexpected IDENTIFIER, expecting topk or bottomk"},
		{`{ } | rate() with (sample = -0.5)`, "parse error at line 1, col 29: syntax error: unexpected -"},
		{`{ .a = 1 } with (a = -1)`, "parse error at line 1, col 22: syntax error: unexpected -"},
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

// TestSearchAcceptsSeveralHintClauses pins that a search query carrying
// several `with()` clauses, which reference Tempo's grammar accepts
// (`root: root hints`), is answered on HTTP /api/search. The gRPC Search
// twin runs over chDB (grpc's TestSearchHintClauses_GRPC).
func TestSearchAcceptsSeveralHintClauses(t *testing.T) {
	t.Parallel()

	const query = `{ } with (a = 1) with (b = 2)`
	for _, ep := range parseSurfaces(t) {
		if ep.name != searchSurfaceHTTP {
			continue
		}
		if status, msg := ep.invoke(t, newPipelineHandler(), query); status != http.StatusOK {
			t.Errorf("%s: status %d (msg=%s), want 200", ep.name, status, msg)
		}
		return
	}
	t.Fatalf("parseSurfaces has no %q surface", searchSurfaceHTTP)
}
