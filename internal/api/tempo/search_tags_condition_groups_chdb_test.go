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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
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
	// An incomplete matcher beside a complete one leaves the complete one.
	{"span.child.index", `{ resource.service.name = "payments" && span.x = }`, "2"},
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

// conditionGroupSpanTagNames issues GET /api/v2/search/tags?scope=span with
// q and returns the span-scope names, sorted and space-separated.
func conditionGroupSpanTagNames(t *testing.T, srv *httptest.Server, q string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/v2/search/tags?scope=span&q=" + url.QueryEscape(q) + "&" + conditionGroupsWindow)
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
		if s.Name == "span" {
			names = append(names, s.Tags...)
		}
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}
