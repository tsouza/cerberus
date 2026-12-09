package tempo_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/schema"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file sends 4 MiB of `(` to every route whose input reaches the
// TraceQL parser. Before the parser's nesting-depth bound each of them
// overflowed the goroutine stack, which kills the process; the tests drive
// the handler directly rather than through an HTTP server, whose 1 MiB
// default header limit would refuse the request first.

// deepInputBytes is the length of the deep inputs: 4 MiB, the largest
// message the gRPC server accepts by default.
const deepInputBytes = 4 << 20

// nestingDepthSyntaxError is the parse error a query past the parser's
// nesting-depth bound answers.
var nestingDepthSyntaxError = "syntax error: expression deeper than " + strconv.Itoa(traceql.MaxNestingDepth) + " levels"

// deepParens is deepInputBytes of `(`, nested past the parser's depth bound
// at every byte after its first traceql.MaxNestingDepth.
var deepParens = strings.Repeat("(", deepInputBytes)

// serveDirect runs one GET through the handler's routes and returns the
// recorded response.
func serveDirect(q tempo.Querier, s schema.Traces, target string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	tempo.New(q, s, "v1.0.0-test", nil).Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// TestDeepQueryPastRaisedSizeCapAnswersParseError raises the size cap to 4
// MiB and sends 4 MiB of `(` to /api/search: the process survives, and the
// query answers the depth bound's parse error with 400, so no value of
// CERBERUS_TEMPO_MAX_QUERY_EXPRESSION_SIZE_BYTES re-opens the crash.
func TestDeepQueryPastRaisedSizeCapAnswersParseError(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	s.MaxQueryExpressionSizeBytes = deepInputBytes
	rec := serveDirect(&stubQuerier{}, s, "/api/search?"+url.Values{"q": {deepParens}}.Encode())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status: got %d want %d (body=%.300s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	var body tempo.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if !strings.Contains(body.Message, nestingDepthSyntaxError) {
		t.Errorf("message %q does not carry %q", body.Message, nestingDepthSyntaxError)
	}
}

// tallChainQuery nests parenthesised spanset expressions, each the first
// operand of a chain of 10,000 `&&`: about 550 KB that recurses 14 deep and
// builds a tree taller than the parser's depth bound.
func tallChainQuery() string {
	const chain = 10_000
	const levels = traceql.MaxNestingDepth/chain + 1
	return "{}|" + strings.Repeat("(", levels) + "{}" + strings.Repeat(strings.Repeat("&&{}", chain)+")", levels)
}

// TestTallQueryAnswersParseError raises the size cap to 4 MiB and sends
// /api/search a query whose height comes from chains rather than nesting.
// The bound measures the tree the parser builds, so the query answers the
// bound's parse error with 400. Grown to the 4 MiB the gRPC transport
// admits, the same shape builds a tree about 1,000,000 tall, which no pass
// over it would survive.
func TestTallQueryAnswersParseError(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	s.MaxQueryExpressionSizeBytes = deepInputBytes
	rec := serveDirect(&stubQuerier{}, s, "/api/search?"+url.Values{"q": {tallChainQuery()}}.Encode())
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), nestingDepthSyntaxError) {
		t.Errorf("got %d %.300s; want %d carrying %q", rec.Code, rec.Body.String(), http.StatusBadRequest, nestingDepthSyntaxError)
	}
}

// tagLookup is what a tag-discovery request answered and what it asked
// ClickHouse.
type tagLookup struct {
	status int
	body   string
	sqls   []string
}

func runTagLookup(target string) tagLookup {
	stub := &stubQuerier{strings: []string{"0"}}
	rec := serveDirect(stub, schema.DefaultOTelTraces(), target)
	out := tagLookup{status: rec.Code, body: rec.Body.String()}
	for _, c := range stub.stringsCalls {
		out.sqls = append(out.sqls, c.sql)
	}
	return out
}

// TestDeepTagQueryNarrowsNothing sends 4 MiB of `(` as the `q` of the V2
// tag-discovery routes. Reference Tempo extracts a tag query's condition
// groups with ParseLenient and narrows nothing when it does not parse
// (pkg/traceql/lenient_extract.go's ExtractConditionGroups), so the
// request answers exactly what it answers with no `q`, down to the SQL.
func TestDeepTagQueryNarrowsNothing(t *testing.T) {
	t.Parallel()
	routes := map[string]string{
		"tag names":  "/api/v2/search/tags",
		"tag values": "/api/v2/search/tag/span.http.method/values",
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			window := url.Values{"start": {"1778580000"}, "end": {"1778583600"}}
			base := runTagLookup(route + "?" + window.Encode())
			window.Set("q", deepParens)
			deep := runTagLookup(route + "?" + window.Encode())
			if deep.status != http.StatusOK || base.status != http.StatusOK {
				t.Fatalf("status: deep %d, no q %d; want 200 (deep body=%.300s)", deep.status, base.status, deep.body)
			}
			if deep.body != base.body || strings.Join(deep.sqls, "\n") != strings.Join(base.sqls, "\n") {
				t.Errorf("deep q narrowed the lookup:\n  no q: %v %s\n  deep: %v %s", base.sqls, base.body, deep.sqls, deep.body)
			}
		})
	}
}

// TestDeepTagNameAnswersAsAnUnparsedName sends 4 MiB of `(` as the tag
// name of the tag-values routes. Reference Tempo's V1 route never parses
// the name: it looks the name up as it stands and answers 200
// (pkg/api/search_tags.go's parseSearchTagValuesRequest enforces TraceQL on
// V2 only). Cerberus looks a name its parser rejects up as a bare key on
// both routes, which is that answer on V1. On V2, Tempo refuses any name
// ParseIdentifier rejects, and #4677 tracks cerberus answering one there.
func TestDeepTagNameAnswersAsAnUnparsedName(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"/api/search/tag/%s/values", "/api/v2/search/tag/%s/values"} {
		t.Run(route, func(t *testing.T) {
			target := strings.Replace(route, "%s", url.PathEscape(deepParens), 1) + "?start=1778580000&end=1778583600"
			stub := &stubQuerier{strings: []string{"0"}}
			rec := serveDirect(stub, schema.DefaultOTelTraces(), target)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: got %d want 200 (body=%.300s)", rec.Code, rec.Body.String())
			}
			if !argsHold(stub.lastArgs, deepParens) {
				t.Errorf("the lookup does not read the name as a bare key: args %.200v", stub.lastArgs)
			}
		})
	}
}

// argsHold reports whether args binds want.
func argsHold(args []any, want string) bool {
	for _, a := range args {
		if s, ok := a.(string); ok && s == want {
			return true
		}
	}
	return false
}
