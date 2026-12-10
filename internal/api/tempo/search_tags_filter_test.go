package tempo_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/schema"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file pins the optional `?q=<TraceQL>` narrowing filter on the
// tag-NAME discovery routes (#1820), and the asymmetry between them:
// `q` is a V2 parameter. Grafana's autocomplete sends it as soon as the
// user has typed part of a query, and cerberus used to ignore it and
// answer the same window-wide key set every time, so the completion list
// was wider than the data it was completing against.
//
// V1 answers that window-wide key set by design. Upstream Tempo's API
// reference documents `q` under "Search tags V2" only, and its V1 route
// drops the parameter rather than rejecting it — LiveStore.SearchTags
// forwards nothing but the scope into SearchTagsV2, so the query is
// empty by the time the blocks are read. A V1 request therefore answers
// 200 with the unfiltered keys whatever `q` says, and the V1 half of the
// table below asserts exactly that.

// The two tag-NAME routes, named because the tests below split on which
// one honours `q`.
const (
	tagsRouteV1Path = "/api/search/tags"
	tagsRouteV2Path = "/api/v2/search/tags"
)

// tagsRoutes is the single enumeration of the tag-NAME routes. A third
// one added without joining this list is a missing row.
var tagsRoutes = []string{tagsRouteV1Path, tagsRouteV2Path}

// The window every case is driven over. Explicit bounds matter: a
// windowless request is clamped to a now-relative recent window, whose
// rendered timestamps differ between two calls, and the byte-identical
// SQL assertion below needs the two renders to be comparable.
var (
	tagsFilterStart = time.Date(2026, 5, 16, 14, 0, 0, 0, time.UTC)
	tagsFilterEnd   = tagsFilterStart.Add(time.Hour)
)

// tagsURL builds the request for one route. A `hasQ` of false omits the
// parameter entirely, which is the "behaviour before `q` existed" case.
func tagsURL(route, scope, q string, hasQ bool) string {
	vals := url.Values{}
	vals.Set("scope", scope)
	vals.Set("start", strconv.FormatInt(tagsFilterStart.Unix(), 10))
	vals.Set("end", strconv.FormatInt(tagsFilterEnd.Unix(), 10))
	if hasQ {
		vals.Set("q", q)
	}
	return route + "?" + vals.Encode()
}

// tagsLookup drives one route and reports the status, the response body,
// and the SQL + args of the span-scope key lookup the handler sent to
// ClickHouse. `scope=span` keeps it to that one lookup; a narrowed lookup is
// followed by an unfiltered one for the scope's dedicated columns
// (collectAttributeTagScopes), so the first statement is the narrowed one.
func tagsLookup(t *testing.T, q string, hasQ bool, route string, keys map[string][]string) (int, string, string, []any) {
	t.Helper()
	stub := &stubQuerier{strings: []string{"http.method"}, stringsBySQL: keys}
	srv := newServer(stub, "v1.0.0-test")
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + tagsURL(route, "span", q, hasQ))
	if err != nil {
		t.Fatalf("GET %s: %v", route, err)
	}
	defer resp.Body.Close()
	body := readBody(t, resp)
	if len(stub.stringsCalls) == 0 {
		return resp.StatusCode, body, "", nil
	}
	return resp.StatusCode, body, stub.stringsCalls[0].sql, stub.stringsCalls[0].args
}

// TestSearchTagsQuery_NarrowsLookupSQL is the #1820 regression: a `q`
// must reach the per-scope key lookup as one more WHERE conjunct over
// the same window, with its operand values bound as parameters rather
// than spliced into the SQL text.
func TestSearchTagsQuery_NarrowsLookupSQL(t *testing.T) {
	t.Parallel()

	const query = `{ span.http.method = "GET" }`

	base, _, baseSQL, baseArgs := tagsLookup(t, "", false, tagsRouteV2Path, nil)
	if base != http.StatusOK {
		t.Fatalf("unfiltered lookup: status=%d", base)
	}
	status, body, gotSQL, gotArgs := tagsLookup(t, query, true, tagsRouteV2Path, nil)
	if status != http.StatusOK {
		t.Fatalf("filtered lookup: status=%d body=%s", status, body)
	}
	// The filter is appended to the window conjuncts, never a
	// replacement for them: the narrowed SQL is the unfiltered SQL
	// plus one trailing AND. Asserting the prefix pins both facts at
	// once — the window survives, and nothing else moved.
	if !strings.HasPrefix(gotSQL, baseSQL+" AND ") {
		t.Fatalf("narrowed SQL is not the unfiltered SQL plus one conjunct\n  base: %s\n   got: %s", baseSQL, gotSQL)
	}
	extra := strings.TrimPrefix(gotSQL, baseSQL+" AND ")
	if !strings.Contains(extra, "`SpanAttributes`") {
		t.Errorf("added conjunct does not read the span attribute map: %s", extra)
	}
	// The literal rides as a bound parameter (invariant 10: no SQL
	// text carries user values).
	if strings.Contains(gotSQL, "GET") {
		t.Errorf("query literal spliced into SQL text: %s", gotSQL)
	}
	if !argsBind(gotArgs, "http.method", "GET") {
		t.Errorf("args do not bind the attribute key and value: %v (base args %v)", gotArgs, baseArgs)
	}
}

// TestSearchTagsV1Query_Ignored is the parity fact the V2 tests above
// cannot state: V1 does not take `q`, so every shape of it — one that
// would narrow, one that cannot be parsed, one that lowers to something
// no row predicate describes — answers 200 with the same key set and the
// same SQL a request without `q` gets.
//
// The narrowing case is the compatibility corpus case
// tags_v1_scoped_by_query in miniature: reference Tempo answers
// `{ span.http.method = "GET" }` on V1 with the whole window's keys,
// including the ones carried only by spans that query does not select.
func TestSearchTagsV1Query_Ignored(t *testing.T) {
	t.Parallel()

	// Answered only when the lookup carries the narrowing conjunct, so a
	// V1 route that pushed `q` down would return this shorter set.
	narrowed := map[string][]string{"`SpanAttributes`[?] = ?": {"http.method"}}
	// Carried by spans `{ span.http.method = "GET" }` does not select.
	const unfiltered = "child.index"

	baseStatus, baseBody, baseSQL, _ := tagsLookup(t, "", false, tagsRouteV1Path, narrowed)
	if baseStatus != http.StatusOK {
		t.Fatalf("unfiltered lookup: status=%d body=%s", baseStatus, baseBody)
	}

	for name, query := range map[string]string{
		"narrowing":        `{ span.http.method = "GET" }`,
		"malformed":        "{{{",
		"metrics pipeline": `{} | rate()`,
		"structural":       `{ span.a = 1 } >> { span.b = 2 }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := &stubQuerier{
				strings:      []string{"http.method", unfiltered},
				stringsBySQL: narrowed,
			}
			srv := newServer(stub, "v1.0.0-test")
			t.Cleanup(srv.Close)

			resp, err := http.Get(srv.URL + tagsURL(tagsRouteV1Path, "span", query, true))
			if err != nil {
				t.Fatalf("GET %s: %v", tagsRouteV1Path, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: want 200, got %d body=%s", resp.StatusCode, readBody(t, resp))
			}
			got := decodeTagNames(t, tagsRouteV1Path, resp)
			if !contains(got, unfiltered) {
				t.Errorf("V1 narrowed its answer on q=%q: %v", query, got)
			}
			if stub.lastSQL != baseSQL {
				t.Errorf("V1 q=%q changed the SQL\n  base: %s\n   got: %s", query, baseSQL, stub.lastSQL)
			}
		})
	}
}

// TestSearchTagsQuery_AbsentRendersIdenticalSQL is the other half of the
// contract: `q` is opt-in, so a request that omits it — and a request
// that sends it empty, which is what Grafana does before the user has
// typed anything — must render byte-identical SQL to the pre-#1820
// handler. A filter that leaked a no-op `AND 1` would change part
// pruning on a table this endpoint already has to be careful with.
func TestSearchTagsQuery_AbsentRendersIdenticalSQL(t *testing.T) {
	t.Parallel()

	for _, route := range tagsRoutes {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			_, _, absentSQL, absentArgs := tagsLookup(t, "", false, route, nil)
			_, _, emptySQL, emptyArgs := tagsLookup(t, "", true, route, nil)
			if emptySQL != absentSQL {
				t.Errorf("empty q changed the SQL\n  absent: %s\n   empty: %s", absentSQL, emptySQL)
			}
			if len(emptyArgs) != len(absentArgs) {
				t.Errorf("empty q changed the bound args: %v vs %v", emptyArgs, absentArgs)
			}
		})
	}
}

// TestSearchTagsQuery_NarrowsTheAnswer drives the narrowing end to end:
// the stub answers the narrowed lookup with a strictly smaller key set
// than the unfiltered one, and the assertion is that the RESPONSE — not
// just the SQL — carries the smaller set. This is the in-process twin of
// the compatibility corpus case tags_v2_span_scoped_by_query, which pins
// the same subset relation against reference Tempo.
func TestSearchTagsQuery_NarrowsTheAnswer(t *testing.T) {
	t.Parallel()

	const query = `{ span.http.method = "GET" }`
	// Keyed on the conjunct only the filtered lookup carries.
	keys := map[string][]string{
		"`SpanAttributes`[?] = ?": {"http.method", "http.target"},
	}
	const unfiltered = "child.index"

	stub := &stubQuerier{
		strings:      []string{"http.method", "http.target", unfiltered},
		stringsBySQL: keys,
	}
	srv := newServer(stub, "v1.0.0-test")
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + tagsURL(tagsRouteV2Path, "span", query, true))
	if err != nil {
		t.Fatalf("GET %s: %v", tagsRouteV2Path, err)
	}
	defer resp.Body.Close()
	got := decodeTagNames(t, tagsRouteV2Path, resp)
	if len(got) == 0 {
		t.Fatal("no keys returned")
	}
	for _, k := range []string{"http.method", "http.target"} {
		if !contains(got, k) {
			t.Errorf("narrowed answer dropped %q: %v", k, got)
		}
	}
	if contains(got, unfiltered) {
		t.Errorf("key %q the query does not select leaked into the answer: %v", unfiltered, got)
	}
}

// TestSearchTagsQuery_UnextractableFallsBackUnfiltered pins Tempo's V2
// backwards-compatibility contract: invalid and non-row-shaped autocomplete
// queries answer 200 with the same unfiltered lookup as an absent q.
func TestSearchTagsQuery_UnextractableFallsBackUnfiltered(t *testing.T) {
	t.Parallel()

	_, _, baseSQL, baseArgs := tagsLookup(t, "", false, tagsRouteV2Path, nil)
	for name, query := range map[string]string{
		"malformed":        "{{{",
		"metrics pipeline": `{} | rate()`,
		"structural":       `{ span.a = 1 } >> { span.b = 2 }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			status, body, sql, args := tagsLookup(t, query, true, tagsRouteV2Path, nil)
			if status != http.StatusOK {
				t.Fatalf("status: want 200, got %d body=%s", status, body)
			}
			if sql != baseSQL {
				t.Errorf("fallback query changed SQL\n  base: %s\n   got: %s", baseSQL, sql)
			}
			if len(args) != len(baseArgs) {
				t.Errorf("fallback query changed bound args: %v vs %v", args, baseArgs)
			}
		})
	}
}

// TestSearchTagsQuery_IncompleteMatcherKeepsValidConjunct pins the other half
// of lenient parsing: a half-typed matcher disappears, but completed matchers
// in the same AND expression still narrow autocomplete.
func TestSearchTagsQuery_IncompleteMatcherKeepsValidConjunct(t *testing.T) {
	t.Parallel()

	query := `{ span.http.method = "GET" && resource.cluster = }`
	status, body, sql, args := tagsLookup(t, query, true, tagsRouteV2Path, nil)
	if status != http.StatusOK {
		t.Fatalf("status: want 200, got %d body=%s", status, body)
	}
	if !strings.Contains(sql, "`SpanAttributes`") || !argsBind(args, "http.method", "GET") {
		t.Fatalf("valid conjunct did not narrow the lookup: sql=%s args=%v", sql, args)
	}
	if argsBind(args, "cluster") {
		t.Errorf("incomplete matcher survived in bound args: %v", args)
	}
}

// decodeTagNames flattens either envelope onto the key list, so the
// route table above can assert on both with one comparison.
func decodeTagNames(t *testing.T, route string, resp *http.Response) []string {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status=%d", route, resp.StatusCode)
	}
	if strings.Contains(route, "/v2/") {
		var body tempo.SearchTagsResponseV2
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode V2: %v", err)
		}
		var out []string
		for _, s := range body.Scopes {
			out = append(out, s.Tags...)
		}
		return out
	}
	var body tempo.SearchTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode V1: %v", err)
	}
	return body.TagNames
}

// argsBind reports whether every want appears among the bound args.
func argsBind(args []any, want ...string) bool {
	for _, w := range want {
		found := false
		for _, a := range args {
			if s, ok := a.(string); ok && s == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestSearchTagsQuery_PerTraceCohortReadsWidenedWindow pins the per-trace
// bound on the `q` filter: a trace-scoped intrinsic compared with a literal
// lowers to a membership subquery over the spans table, and that subquery
// reads the request window widened by the maximum trace duration on both
// sides, so it is bounded and resolves a root span that starts before the
// window.
func TestSearchTagsQuery_PerTraceCohortReadsWidenedWindow(t *testing.T) {
	t.Parallel()

	lookback := schema.DefaultOTelTraces().MaxTraceDuration
	if lookback <= 0 {
		t.Fatalf("default maximum trace duration %s: the two windows cannot be told apart", lookback)
	}
	status, body, gotSQL, gotArgs := tagsLookup(t, `{ rootName = "checkout" }`, true, tagsRouteV2Path, nil)
	if status != http.StatusOK {
		t.Fatalf("filtered lookup: status=%d body=%s", status, body)
	}
	if !strings.Contains(gotSQL, "`ParentSpanId`") {
		t.Fatalf("q filter carries no membership subquery over the root span: %s", gotSQL)
	}
	for _, want := range []int64{
		tagsFilterStart.Add(-lookback).UnixNano(),
		tagsFilterEnd.Add(lookback).UnixNano(),
	} {
		if !argsBindInt(gotArgs, want) {
			t.Errorf("args do not bind the widened window instant %d: %v\n--- sql ---\n%s", want, gotArgs, gotSQL)
		}
	}
}

// argsBindInt reports whether args binds want as an int64 parameter.
func argsBindInt(args []any, want int64) bool {
	for _, a := range args {
		if v, ok := a.(int64); ok && v == want {
			return true
		}
	}
	return false
}

// TestSearchTagsQuery_HoldsAndConditionsOnce pins #4730 through to the SQL:
// the narrowing of a `q` whose OR branches expand to many condition groups
// writes the conditions every group holds, its AND conditions, once, beside
// the disjunction of each group's own, where it wrote them once per group.
func TestSearchTagsQuery_HoldsAndConditionsOnce(t *testing.T) {
	t.Parallel()
	branches := make([]string, 0, traceql.MaxConditionGroups)
	for i := range traceql.MaxConditionGroups {
		branches = append(branches, `name = "a`+strconv.Itoa(i)+`"`)
	}
	q := `{ (` + strings.Join(branches, " || ") + `) && resource.service.name = "checkout" }`
	status, body, _, args := tagsLookup(t, q, true, tagsRouteV2Path, nil)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	held := 0
	for _, a := range args {
		if a == "checkout" {
			held++
		}
	}
	if held != 1 {
		t.Errorf("the lookup binds the AND condition's literal %d times; want once beside the %d branches: %v", held, traceql.MaxConditionGroups, args)
	}
}
