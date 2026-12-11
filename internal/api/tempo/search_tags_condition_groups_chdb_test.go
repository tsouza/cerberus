//go:build chdb

// chDB-backed pins for the `q` narrowing of the V2 tag-discovery routes,
// which reference Tempo derives from the query's condition groups
// (pkg/traceql/lenient_extract.go ExtractConditionGroups, then
// Engine.ExecuteTagValues / ExecuteTagNames): one group per combination of
// the first spanset filter's OR branches, each the conditions its
// comparisons hand the fetch layer, a span qualifying when it satisfies
// every condition of one group.
package tempo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// conditionGroupsSeed is two traces. Trace `…a1` (service checkout) is a
// root `GET /checkout` with children carrying child.index "0" and "1".
// Trace `…a2` (service payments) is a root `GET /payments` with a child
// carrying child.index "2".
const conditionGroupsSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('a0000000000000000000000000000aa1', '0000000000000001', '', 'GET /checkout', 'Server', 3000000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Unset', map(), map('service.name', 'checkout')),
    ('a0000000000000000000000000000aa1', '0000000000000002', '0000000000000001', 'charge', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Unset', map('child.index', '0'), map('service.name', 'checkout')),
    ('a0000000000000000000000000000aa1', '0000000000000003', '0000000000000001', 'render', 'Internal', 1000, toDateTime64('2026-05-01 11:00:00.000000003', 9), 'Unset', map('child.index', '1'), map('service.name', 'checkout')),
    ('a0000000000000000000000000000aa2', '0000000000000004', '', 'GET /payments', 'Server', 3000000, toDateTime64('2026-05-01 11:00:01.000000001', 9), 'Unset', map(), map('service.name', 'payments')),
    ('a0000000000000000000000000000aa2', '0000000000000005', '0000000000000004', 'settle', 'Client', 1000, toDateTime64('2026-05-01 11:00:01.000000002', 9), 'Unset', map('child.index', '2'), map('service.name', 'payments'));`

// conditionGroupsWindow is the request window around conditionGroupsSeed.
const conditionGroupsWindow = "start=1777593600&end=1777680000"

// conditionGroupValueCases are tag-values requests on conditionGroupsSeed
// and the values reference Tempo answers.
var conditionGroupValueCases = []struct{ tag, q, want string }{
	{"span.child.index", ``, "0 1 2"},
	{"span.child.index", `{ resource.service.name = "checkout" }`, "0 1"},
	// A Static contributes no condition, so its OR branch is dropped and the
	// other branch's condition narrows alone (#4409).
	{"span.child.index", `{ trace:rootName = "nonexistent" || true }`, ""},
	{"span.child.index", `{ resource.service.name = "checkout" || true }`, "0 1"},
	// A trace-scoped condition narrows to the traces it holds for.
	{"span.child.index", `{ trace:rootName = "GET /payments" }`, "2"},
	// Only the first spanset filter narrows: a later stage, a metrics
	// function, adds nothing; a structural operator narrows nothing.
	{"span.child.index", `{ resource.service.name = "checkout" } | count() > 1`, "0 1"},
	{"span.child.index", `{ resource.service.name = "payments" } | rate()`, "2"},
	{"span.child.index", `{ resource.service.name = "checkout" } >> { span.child.index = "0" }`, "0 1 2"},
	// A negation hands over its operand's condition un-negated.
	{"span.child.index", `{ !(resource.service.name = "checkout") }`, "0 1"},
	// A group comparing the requested tag with a literal answers the literal.
	{"span.child.index", `{ span.child.index = "9" }`, "9"},
	{"span.child.index", `{ span.child.index = "9" || resource.service.name = "payments" }`, "2 9"},
	{"name", `{ name = "zzz" }`, "zzz"},
	// A condition on an unscoped attribute, and a group left with no
	// condition by an incomplete matcher, narrow nothing.
	{"span.child.index", `{ .service.name = "checkout" }`, "0 1 2"},
	{"span.child.index", `{ resource.service.name = "checkout" || span.x = }`, "0 1 2"},
	// An incomplete matcher beside a complete one leaves the complete one,
	// with the dangling connector and unclosed brace cleaned as Tempo cleans
	// them; the pipeline after the first `|` is not cleaned, so an
	// incomplete matcher there leaves the query unparsed.
	{"span.child.index", `{ resource.service.name = "payments" && span.x = }`, "2"},
	{"span.child.index", `{ resource.service.name = "checkout" && span.x = `, "0 1"},
	{"span.child.index", `{ resource.service.name = "checkout" && }`, "0 1"},
	{"span.child.index", `{ resource.service.name = "checkout" } | { span.x = }`, "0 1 2"},
	// ID and start-time conditions are not read when tag discovery narrows.
	{"span.child.index", `{ span:id = "0000000000000002" }`, "0 1 2"},
	{"span.child.index", `{ trace:id = "a0000000000000000000000000000aa1" && resource.service.name = "payments" }`, "2"},
}

// conditionGroupNameCases are span-scope tag-name requests on
// conditionGroupsSeed and the names reference Tempo answers.
var conditionGroupNameCases = []struct{ q, want string }{
	{``, "child.index"},
	{`{ trace:rootName = "nonexistent" || true }`, ""},
	{`{ resource.service.name = "nonexistent" } | rate()`, ""},
}

func TestTagDiscoveryConditionGroups_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	for _, tc := range conditionGroupValueCases {
		t.Run("values/"+tc.tag+"/"+tc.q, func(t *testing.T) {
			if got := conditionGroupTagValues(t, srv, tc.tag, tc.q); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
	for _, tc := range conditionGroupNameCases {
		t.Run("names/"+tc.q, func(t *testing.T) {
			if got := conditionGroupSpanTagNames(t, srv, tc.q); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTagDiscoveryConditionGroupsCap pins that a `q` whose OR branches
// expand past the condition-group cap is a client error.
func TestTagDiscoveryConditionGroupsCap(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	branches := make([]string, traceql.MaxConditionGroups+1)
	for i := range branches {
		branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
	}
	q := "{ " + strings.Join(branches, " || ") + " }"
	resp, err := http.Get(srv.URL + "/api/v2/search/tag/span.child.index/values?q=" + url.QueryEscape(q) + "&" + conditionGroupsWindow)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "maximum condition groups reached") {
		t.Errorf("status=%d body=%s; want 400 naming the condition-group cap", resp.StatusCode, body)
	}
}

// TestTagDiscoveryConditionGroupsUnscopedTagCap pins that an unscoped
// requested tag counts each condition group twice, once per scope, against
// the cap: 50 groups answer, and 51 fail as reference Tempo's querier fails
// them (Engine.ExecuteTagValues), whose frontend answers the error it
// passes up as an internal error: 500 with the cap's message.
func TestTagDiscoveryConditionGroupsUnscopedTagCap(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	for _, tc := range []struct {
		groups  int
		want    int
		message string
	}{
		{traceql.MaxConditionGroups / 2, http.StatusOK, ""},
		{traceql.MaxConditionGroups/2 + 1, http.StatusInternalServerError, traceql.TooManyConditionGroupsError().Error()},
	} {
		branches := make([]string, tc.groups)
		for i := range branches {
			branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
		}
		q := "{ " + strings.Join(branches, " || ") + " }"
		resp, err := http.Get(srv.URL + "/api/v2/search/tag/.child.index/values?q=" + url.QueryEscape(q) + "&" + conditionGroupsWindow)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		body := readBody(t, resp)
		if resp.StatusCode != tc.want || !strings.Contains(body, tc.message) {
			t.Errorf("%d groups: status=%d body=%s; want %d carrying %q", tc.groups, resp.StatusCode, body, tc.want, tc.message)
		}
	}
}

// TestTagDiscoveryEmptyWindow pins that a window holding no spans answers no
// value, as reference Tempo does: it answers a literal, and fails an
// unscoped tag's lookup past the condition-group cap, only from a block the
// request searches (Engine.ExecuteTagValues).
func TestTagDiscoveryEmptyWindow(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	const emptyWindow = "start=1&end=100"
	// One-sided windows hold no span either: the seed lies after the only
	// end bound, and before the only start bound.
	const endBeforeSpans, startAfterSpans = "end=1777593600", "start=1777680000"
	branches := make([]string, traceql.MaxConditionGroups/2+1)
	for i := range branches {
		branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
	}
	pastCap := "{ " + strings.Join(branches, " || ") + " }"
	for _, tc := range []struct{ tag, q, window, want string }{
		{"span.child.index", `{ span.child.index = "7" }`, emptyWindow, ""},
		{"span.child.index", `{ span.child.index = "7" || resource.service.name = "payments" }`, emptyWindow, ""},
		{".child.index", pastCap, emptyWindow, ""},
		{"span.child.index", `{ span.child.index = "7" }`, endBeforeSpans, ""},
		{"span.child.index", `{ span.child.index = "7" }`, startAfterSpans, ""},
		{".child.index", pastCap, endBeforeSpans, ""},
		{".child.index", pastCap, startAfterSpans, ""},
		{"span.child.index", `{ span.child.index = "7" }`, conditionGroupsWindow, "7"},
		{"span.child.index", `{ span.child.index = "7" || resource.service.name = "nonexistent" }`, conditionGroupsWindow, "7"},
	} {
		resp, err := http.Get(srv.URL + "/api/v2/search/tag/" + url.PathEscape(tc.tag) + "/values?q=" + url.QueryEscape(tc.q) + "&" + tc.window)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s over %s: status=%d body=%s; want 200", tc.q, tc.window, resp.StatusCode, body)
		}
		var sr tempo.SearchTagValuesResponseV2
		if err := json.Unmarshal([]byte(body), &sr); err != nil {
			t.Fatalf("decode: %v\nbody: %s", err, body)
		}
		values := make([]string, 0, len(sr.TagValues))
		for _, v := range sr.TagValues {
			values = append(values, v.Value)
		}
		if got := strings.Join(values, " "); got != tc.want {
			t.Errorf("%s over %s: values %q, want %q", tc.q, tc.window, got, tc.want)
		}
	}
}

// TestTagDiscoveryLiteralReads pins how many statements a tag-values request
// whose `q` holds a literal reads: a literal-only `q` reads one, the check
// that the window holds spans; a `q` that also holds other groups reads the
// lookup, and the check only when the lookup reads no value, since a value
// already proves the window holds spans.
func TestTagDiscoveryLiteralReads(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, materializedSelectDDL)
	c.Seed(t, conditionGroupsSeed)
	rc := &spansStatementClient{Client: c}
	mux := http.NewServeMux()
	tempo.New(rc, linklessTraces(), "v-test", nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		q          string
		want       string
		statements int
	}{
		{`{ span.child.index = "7" }`, "7", 1},
		{`{ span.child.index = "7" || resource.service.name = "payments" }`, "2 7", 1},
		{`{ span.child.index = "7" || resource.service.name = "nonexistent" }`, "7", 2},
	} {
		rc.take()
		if got := conditionGroupTagValues(t, srv, "span.child.index", tc.q); got != tc.want {
			t.Errorf("%s: values %q, want %q", tc.q, got, tc.want)
		}
		if got := len(rc.take()); got != tc.statements {
			t.Errorf("%s: read %d statements, want %d", tc.q, got, tc.statements)
		}
	}
}

// TestTagDiscoveryLiteralKeepsOneSpelling pins that a literal compared with a
// kind, status or duration narrows the lookup rather than answering itself:
// the literal's spelling (`server`, `error`, `5s`) is not the stored one
// (`Server`, `Error`, nanoseconds), and answering both would list one value
// twice.
func TestTagDiscoveryLiteralKeepsOneSpelling(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	for _, tc := range []struct{ tag, q string }{
		{"kind", `{ kind = server || resource.service.name = "payments" }`},
		{"status", `{ status = unset || resource.service.name = "checkout" }`},
		{"duration", `{ duration = 1000ns || resource.service.name = "payments" }`},
	} {
		values := strings.Fields(conditionGroupTagValues(t, srv, tc.tag, tc.q))
		if len(values) == 0 {
			t.Errorf("%s %s: no values; want the lookup's", tc.tag, tc.q)
		}
		seen := map[string]bool{}
		for _, v := range values {
			if seen[strings.ToLower(v)] {
				t.Errorf("%s %s: %q listed twice: %v", tc.tag, tc.q, v, values)
			}
			seen[strings.ToLower(v)] = true
		}
	}
}

// conditionGroupTagValues issues GET /api/v2/search/tag/<tag>/values with q
// and returns the values, sorted and space-separated.
func conditionGroupTagValues(t *testing.T, srv *httptest.Server, tag, q string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/v2/search/tag/" + url.PathEscape(tag) + "/values?q=" + url.QueryEscape(q) + "&" + conditionGroupsWindow)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	var sr tempo.SearchTagValuesResponseV2
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	values := make([]string, 0, len(sr.TagValues))
	for _, v := range sr.TagValues {
		values = append(values, v.Value)
	}
	sort.Strings(values)
	return strings.Join(values, " ")
}

// TestTagDiscoveryNarrowedNamesKeepDedicatedColumns pins that a narrowed
// tag-name lookup also lists the scope's dedicated and well-known attributes
// carrying a value in the window, whatever the narrowing matched, as
// reference Tempo's FetchTagNames does (tagNamesForSpecialColumns):
// service.name is a dedicated resource column, child.index is no column of
// its own.
func TestTagDiscoveryNarrowedNamesKeepDedicatedColumns(t *testing.T) {
	srv := newMaterializedServer(t, false, conditionGroupsSeed)
	for _, tc := range []struct{ scope, q, want string }{
		{"resource", `{ trace:rootName = "nonexistent" || true }`, "service.name"},
		{"resource", `{ span.child.index = "2" }`, "service.name"},
		{"span", `{ trace:rootName = "nonexistent" || true }`, ""},
	} {
		if got := conditionGroupTagNames(t, srv, tc.scope, tc.q); got != tc.want {
			t.Errorf("scope=%s q=%s: got %q, want %q", tc.scope, tc.q, got, tc.want)
		}
	}
}

// conditionGroupSpanTagNames issues GET /api/v2/search/tags?scope=span with
// q and returns the span-scope names, sorted and space-separated.
func conditionGroupSpanTagNames(t *testing.T, srv *httptest.Server, q string) string {
	t.Helper()
	return conditionGroupTagNames(t, srv, "span", q)
}

// conditionGroupTagNames issues GET /api/v2/search/tags?scope=<scope> with q
// and returns that scope's names, sorted and space-separated.
func conditionGroupTagNames(t *testing.T, srv *httptest.Server, scope, q string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/v2/search/tags?scope=" + scope + "&q=" + url.QueryEscape(q) + "&" + conditionGroupsWindow)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	var sr tempo.SearchTagsResponseV2
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	var names []string
	for _, s := range sr.Scopes {
		if s.Name == scope {
			names = append(names, s.Tags...)
		}
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// windowInsideTraceWindow is the request window 11:02-11:03 of
// TestTagDiscoveryWindowInsideATrace, which holds no span start of
// windowInsideTraceSeed or windowBetweenTracesSeed.
const windowInsideTraceWindow = "start=1777633320&end=1777633380"

// windowInsideTraceSeed is one trace of two spans, `…001` with child.index
// "0" at 11:00 and `…002` with child.index "1" at 11:10: the trace spans
// 11:00-11:10.
const windowInsideTraceSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('f0000000000000000000000000000001', '0000000000000001', '',                 'root',  'Server', 1000, toDateTime64('2026-05-01 11:00:00', 9), 'Unset', map('child.index', '0'), map('service.name', 'checkout')),
    ('f0000000000000000000000000000001', '0000000000000002', '0000000000000001', 'child', 'Client', 1000, toDateTime64('2026-05-01 11:10:00', 9), 'Unset', map('child.index', '1'), map('service.name', 'checkout'));`

// windowBetweenTracesSeed is the same two spans as two single-span traces.
const windowBetweenTracesSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('f0000000000000000000000000000001', '0000000000000001', '', 'root', 'Server', 1000, toDateTime64('2026-05-01 11:00:00', 9), 'Unset', map('child.index', '0'), map('service.name', 'checkout')),
    ('f0000000000000000000000000000002', '0000000000000002', '', 'root', 'Server', 1000, toDateTime64('2026-05-01 11:10:00', 9), 'Unset', map('child.index', '1'), map('service.name', 'checkout'));`

// TestTagDiscoveryWindowInsideATrace pins how a tag-values literal, and an
// unscoped tag's lookup past the condition-group cap, answer over a window
// that holds no span start (#4682). Reference Tempo answers both in
// Engine.ExecuteTagValues, once per block whose time range overlaps the
// window. Cerberus asks whether a trace overlaps the window, the question a
// search asks before it evaluates a trace: a window inside one trace's extent
// answers as Tempo answers it from the block holding that trace — the
// literal, and the cap's 500 — while a window between two traces holds none,
// whatever block Tempo cut them into.
func TestTagDiscoveryWindowInsideATrace(t *testing.T) {
	branches := make([]string, traceql.MaxConditionGroups/2+1)
	for i := range branches {
		branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
	}
	pastCap := "{ " + strings.Join(branches, " || ") + " }"
	for _, tc := range []struct {
		name, seed, tag, q string
		status             int
		want               string
	}{
		{"inside a trace", windowInsideTraceSeed, "span.child.index", `{ span.child.index = "7" }`, http.StatusOK, "7"},
		{"inside a trace", windowInsideTraceSeed, ".child.index", pastCap, http.StatusInternalServerError, traceql.TooManyConditionGroupsError().Error()},
		{"between traces", windowBetweenTracesSeed, "span.child.index", `{ span.child.index = "7" }`, http.StatusOK, ""},
		{"between traces", windowBetweenTracesSeed, ".child.index", pastCap, http.StatusOK, ""},
	} {
		t.Run(tc.name+"/"+tc.tag, func(t *testing.T) {
			srv := newMaterializedServer(t, false, tc.seed)
			resp, err := http.Get(srv.URL + "/api/v2/search/tag/" + url.PathEscape(tc.tag) + "/values?q=" + url.QueryEscape(tc.q) + "&" + windowInsideTraceWindow)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d body=%s; want %d", resp.StatusCode, body, tc.status)
			}
			if tc.status != http.StatusOK {
				if !strings.Contains(body, tc.want) {
					t.Errorf("body %s; want it to carry %q", body, tc.want)
				}
				return
			}
			var sr tempo.SearchTagValuesResponseV2
			if err := json.Unmarshal([]byte(body), &sr); err != nil {
				t.Fatalf("decode: %v\nbody: %s", err, body)
			}
			values := make([]string, 0, len(sr.TagValues))
			for _, v := range sr.TagValues {
				values = append(values, v.Value)
			}
			if got := strings.Join(values, " "); got != tc.want {
				t.Errorf("values %q, want %q", got, tc.want)
			}
		})
	}
}

// longLenientTagQuery is a tag-discovery query past the lexer's first 1 KiB
// chunk and the span.child.index values and span-scope names the tag routes
// answer for it on conditionGroupsSeed.
type longLenientTagQuery struct {
	query, values, names string
}

// longLenientTagQueries are #4735's three queries and scoped forms of the
// first two, which narrow when they parse: reference Tempo's lenient parse
// recovers none of the first two, and the third with a branch whose matcher
// lost its value at a chunk boundary (pinned against the reference in
// test/agpl_oracle), so the tag routes narrow by none of them. Two queries
// that end in an incomplete matcher, written with one space between tokens
// and with three, are recovered and narrow by the span name they repeat.
func longLenientTagQueries() map[string]longLenientTagQuery {
	branches := func(attr string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = attr + " = " + strconv.Itoa(i)
		}
		return "{ " + strings.Join(parts, " || ") + " }"
	}
	const allValues, allNames = "0 1 2", "child.index"
	return map[string]longLenientTagQuery{
		"85 && before an integer":        {"{ " + strings.Repeat(`.a = "x" && `, 85) + ".a = 1 }", allValues, allNames},
		"1,819 || branches":              {branches(".a", 1_819), allValues, allNames},
		"2,001 || branches":              {branches(".a", 2_001), allValues, allNames},
		"85 scoped && before an integer": {"{ " + strings.Repeat(`span.a = "xxxxxxxxx" && `, 85) + "span.a = 1 }", allValues, allNames},
		"1,400 scoped || branches":       {branches("span.a", 1_400), allValues, allNames},
		"recovered, one space":           {"{ " + strings.Repeat(`name = "charge" && `, 60) + "span.child.index = }", "0", allNames},
		"recovered, three spaces":        {"{   " + strings.Repeat(`name   =   "charge"   &&   `, 40) + "span.child.index = }", "0", allNames},
	}
}

// TestTagDiscoveryLongLenientQueries_ChDB pins #4735 on the tag routes: each
// of longLenientTagQueries narrows both V2 tag routes, over HTTP and gRPC,
// as reference Tempo narrows them.
func TestTagDiscoveryLongLenientQueries_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, materializedSelectDDL)
	c.Seed(t, conditionGroupsSeed)
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	start, end := time.Unix(1777593600, 0).UTC(), time.Unix(1777680000, 0).UTC()
	for name, tc := range longLenientTagQueries() {
		t.Run(name, func(t *testing.T) {
			if got := conditionGroupTagValues(t, srv, "span.child.index", tc.query); got != tc.values {
				t.Errorf("http values %q, want %q", got, tc.values)
			}
			if got := conditionGroupSpanTagNames(t, srv, tc.query); got != tc.names {
				t.Errorf("http names %q, want %q", got, tc.names)
			}
			r, err := h.ResolveTagName("span.child.index")
			if err != nil {
				t.Fatal(err)
			}
			values, _, err := h.FetchTagValues(context.Background(), r, tempo.TagValuesRouteV2, tc.query, start, end)
			if got := strings.Join(values, " "); err != nil || got != tc.values {
				t.Errorf("grpc values %q, %v; want %q", got, err, tc.values)
			}
			scopes, err := h.CollectAttributeTagScopes(context.Background(), "span", tempo.TagsRouteV2, tc.query, start, end)
			var names []string
			for _, s := range scopes {
				if s.Name == "span" {
					names = append(names, s.Tags...)
				}
			}
			sort.Strings(names)
			if got := strings.Join(names, " "); err != nil || got != tc.names {
				t.Errorf("grpc names %q, %v; want %q", got, err, tc.names)
			}
		})
	}
}

// intrinsicSpellingGroupBranches is the count of OR branches beside the
// two spellings of one intrinsic in intrinsicSpellingTagQueries: their
// groups reach the condition-group cap's half plus one, past the cap when
// each spelling is a branch of its own.
const intrinsicSpellingGroupBranches = traceql.MaxConditionGroups/2 + 1

// intrinsicSpellingTagQuery is a tag-discovery query whose OR branches
// spell one intrinsic two ways, the query spelling it one way, which
// reference Tempo reads as the same condition groups, and the
// span.child.index values and span-scope names both answer on
// conditionGroupsSeed.
type intrinsicSpellingTagQuery struct {
	twoWays, oneWay, values, names string
}

// intrinsicSpellingTagQueries are #4755's query, whose groups narrow
// nothing, as a group holding an unscoped attribute's condition narrows
// nothing in reference Tempo, and the same shape over the requested tag:
// each group answers the literal it compares span.child.index with, and
// the one whose literal the `charge` span carries, child.index "0", names
// child.index.
func intrinsicSpellingTagQueries() map[string]intrinsicSpellingTagQuery {
	or := func(format string) string {
		parts := make([]string, intrinsicSpellingGroupBranches)
		for i := range parts {
			parts[i] = strings.ReplaceAll(format, "N", strconv.Itoa(i))
		}
		return "(" + strings.Join(parts, " || ") + ")"
	}
	literals := make([]string, intrinsicSpellingGroupBranches)
	for i := range literals {
		literals[i] = strconv.Itoa(i)
	}
	sort.Strings(literals)
	everyLiteral := strings.Join(literals, " ")
	return map[string]intrinsicSpellingTagQuery{
		"name, unscoped branches": {
			`{ (name = "x" || span:name = "x") && ` + or(".b = N") + ` }`,
			`{ name = "x" && ` + or(".b = N") + ` }`,
			"0 1 2", "child.index",
		},
		"name, span branches": {
			`{ (name = "charge" || span:name = "charge") && ` + or(`span.child.index = "N"`) + ` }`,
			`{ name = "charge" && ` + or(`span.child.index = "N"`) + ` }`,
			everyLiteral, "child.index",
		},
		"status, span branches": {
			`{ (status = unset || span:status = unset) && ` + or(`span.child.index = "N"`) + ` }`,
			`{ status = unset && ` + or(`span.child.index = "N"`) + ` }`,
			everyLiteral, "child.index",
		},
		"rootName, span branches": {
			`{ (trace:rootName = "GET /checkout" || rootName = "GET /checkout") && ` + or(`span.child.index = "N"`) + ` }`,
			`{ rootName = "GET /checkout" && ` + or(`span.child.index = "N"`) + ` }`,
			everyLiteral, "child.index",
		},
	}
}

// TestTagDiscoveryIntrinsicSpellings_ChDB pins #4755: OR branches that
// differ only in how an intrinsic is spelled are one branch, as in reference
// Tempo, so each of intrinsicSpellingTagQueries answers both V2 tag routes,
// over HTTP and gRPC, with its 51 groups, exactly as the query spelling the
// intrinsic one way does, where it expanded to 102 groups and was refused
// with the condition-group cap's error.
func TestTagDiscoveryIntrinsicSpellings_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, materializedSelectDDL)
	c.Seed(t, conditionGroupsSeed)
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	start, end := time.Unix(1777593600, 0).UTC(), time.Unix(1777680000, 0).UTC()
	answers := func(t *testing.T, q string) (httpValues, httpNames, grpcValues, grpcNames string) {
		t.Helper()
		groups, err := traceql.ExtractConditionGroups(q)
		if err != nil || groups.Len() != intrinsicSpellingGroupBranches {
			t.Fatalf("%d condition groups, %v; want %d", groups.Len(), err, intrinsicSpellingGroupBranches)
		}
		r, err := h.ResolveTagName("span.child.index")
		if err != nil {
			t.Fatal(err)
		}
		values, _, err := h.FetchTagValues(context.Background(), r, tempo.TagValuesRouteV2, q, start, end)
		if err != nil {
			t.Fatalf("grpc values: %v", err)
		}
		sort.Strings(values)
		scopes, err := h.CollectAttributeTagScopes(context.Background(), "span", tempo.TagsRouteV2, q, start, end)
		if err != nil {
			t.Fatalf("grpc names: %v", err)
		}
		var names []string
		for _, s := range scopes {
			if s.Name == "span" {
				names = append(names, s.Tags...)
			}
		}
		sort.Strings(names)
		return conditionGroupTagValues(t, srv, "span.child.index", q), conditionGroupSpanTagNames(t, srv, q),
			strings.Join(values, " "), strings.Join(names, " ")
	}
	for name, tc := range intrinsicSpellingTagQueries() {
		t.Run(name, func(t *testing.T) {
			hv, hn, gv, gn := answers(t, tc.twoWays)
			wv, wn, _, _ := answers(t, tc.oneWay)
			for _, got := range []struct{ surface, got, want string }{
				{"http values", hv, tc.values},
				{"http names", hn, tc.names},
				{"grpc values", gv, tc.values},
				{"grpc names", gn, tc.names},
				{"one way's http values", wv, tc.values},
				{"one way's http names", wn, tc.names},
			} {
				if got.got != got.want {
					t.Errorf("%s %q, want %q", got.surface, got.got, got.want)
				}
			}
		})
	}
}
