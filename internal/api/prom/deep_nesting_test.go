package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/config"
)

// deepNestingMaxStack caps the goroutine stack while a deeply nested query is
// answered. A pass that recursed once per parenthesis needs far more at the
// depths below, so it fails the test in milliseconds instead of passing on Go's
// default limit or crashing the process after minutes of quadratic work.
const deepNestingMaxStack = 8 << 20

// deepNestingUnitLevels is the depth the race-detected unit lane sends: deep
// enough that a per-parenthesis recursion overflows [deepNestingMaxStack],
// shallow enough to answer in seconds under the race detector. The issue's own
// depth, a million, runs in the chdb lane (deep_nesting_chdb_test.go).
const deepNestingUnitLevels = 1 << 16

// capStack lowers the goroutine stack limit to [deepNestingMaxStack] for the
// rest of the test. The limit is process-wide, so a test that calls it must
// not run in parallel.
func capStack(t *testing.T) {
	t.Helper()
	prev := debug.SetMaxStack(deepNestingMaxStack)
	t.Cleanup(func() { debug.SetMaxStack(prev) })
}

func nestedParens(levels int, inner string) string {
	return strings.Repeat("(", levels) + inner + strings.Repeat(")", levels)
}

// capBody applies the request-body cap cmd/cerberus's dispatcher applies,
// CERBERUS_HTTP_MAX_BODY_BYTES at its default, to srv's handler. Call it
// before srv serves a request.
func capBody(t *testing.T, srv *httptest.Server) {
	t.Helper()
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	srv.Config.Handler = http.MaxBytesHandler(srv.Config.Handler, cfg.HTTPServer.MaxBodyBytes)
}

// formBody encodes params as a form body with query first, its parentheses
// left as they are: `(` and `)` are valid form bytes, so a million-level query
// is a body of about two megabytes rather than the six its percent-encoded
// form takes.
func formBody(query string, params url.Values) string {
	q := strings.NewReplacer("%28", "(", "%29", ")").Replace(url.QueryEscape(query))
	return "query=" + q + "&" + params.Encode()
}

func postForm(t *testing.T, srv *httptest.Server, path, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+path, "application/x-www-form-urlencoded", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp.StatusCode, readBody(t, resp)
}

// canonicalAnswer re-encodes a query response with its result entries
// sorted: a vector's or matrix's series order is unspecified, on cerberus as
// on Prometheus. Any other body is returned as it is.
func canonicalAnswer(t *testing.T, body string) string {
	t.Helper()
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string            `json:"resultType"`
			Result     []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil || resp.Data.ResultType == "" {
		return body
	}
	slices.SortFunc(resp.Data.Result, func(a, b json.RawMessage) int { return strings.Compare(string(a), string(b)) })
	out, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// deepNestingEndpoint is one evaluating endpoint and the parameters it is
// sent beside the query.
type deepNestingEndpoint struct {
	path   string
	params url.Values
}

// queryEndpoints are /api/v1/query and /api/v1/query_range, evaluated at at.
func queryEndpoints(at time.Time) []deepNestingEndpoint {
	const rangeSteps = 4
	const step = time.Minute
	return []deepNestingEndpoint{
		{"/api/v1/query", url.Values{"time": {at.Format(time.RFC3339)}}},
		{"/api/v1/query_range", url.Values{
			"start": {at.Add(-rangeSteps * step).Format(time.RFC3339)},
			"end":   {at.Format(time.RFC3339)},
			"step":  {fmt.Sprint(step.Seconds())},
		}},
	}
}

// requireDeepNestingAnswersAsShallow sends inner nested levels parentheses
// deep to each endpoint, as a form body under the default body cap, and
// requires 200 with the answer inner alone gets. Prometheus answers 200 at
// every depth its own engine survives, with the answer of the expression
// inside the parentheses: a ParenExpr evaluates to what it wraps. When
// lastQuery is non-nil it returns the SQL and arguments the last query ran,
// and the deep query must run the same.
func requireDeepNestingAnswersAsShallow(t *testing.T, srv *httptest.Server, endpoints []deepNestingEndpoint, inner string, levels int, lastQuery func() (string, []any)) {
	t.Helper()
	for _, ep := range endpoints {
		wantStatus, want := postForm(t, srv, ep.path, formBody(inner, ep.params))
		if wantStatus != http.StatusOK {
			t.Fatalf("%s %s: status %d, body %s", ep.path, inner, wantStatus, want)
		}
		var wantSQL string
		var wantArgs []any
		if lastQuery != nil {
			wantSQL, wantArgs = lastQuery()
		}
		status, got := postForm(t, srv, ep.path, formBody(nestedParens(levels, inner), ep.params))
		if status != http.StatusOK {
			t.Fatalf("%s: %s nested %d parentheses deep answered %d, want 200: %s", ep.path, inner, levels, status, got)
		}
		if got, want := canonicalAnswer(t, got), canonicalAnswer(t, want); got != want {
			t.Errorf("%s: %s nested %d parentheses deep answered\n%s\nwant the answer of %s alone\n%s", ep.path, inner, levels, got, inner, want)
		}
		if lastQuery != nil {
			if sql, args := lastQuery(); sql != wantSQL || !reflect.DeepEqual(args, wantArgs) {
				t.Errorf("%s: %s nested %d parentheses deep ran\n%s %v\nwant the query of %s alone\n%s %v", ep.path, inner, levels, sql, args, inner, wantSQL, wantArgs)
			}
		}
	}
}

// TestQuery_DeepParenNesting drives a query nested deepNestingUnitLevels
// parentheses deep through /api/v1/query, /api/v1/query_range and
// /api/v1/query_exemplars as a form body (#4670).
func TestQuery_DeepParenNesting(t *testing.T) {
	at := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	q := &stubQuerier{
		samples: []chclient.Sample{{MetricName: "up", Labels: map[string]string{"job": "api"}, Timestamp: at, Value: 1}},
		exemplarRows: []chclient.ExemplarRow{{
			MetricName: "up", Attributes: map[string]string{"job": "api"},
			Timestamp: at, Value: 1, TraceID: "0af7651916cd43dd8448eb211c80319c",
		}},
	}
	srv := newServer(q)
	t.Cleanup(srv.Close)
	capBody(t, srv)
	capStack(t)
	endpoints := append(queryEndpoints(at), deepNestingEndpoint{"/api/v1/query_exemplars", url.Values{
		"start": {at.Add(-time.Hour).Format(time.RFC3339)},
		"end":   {at.Format(time.RFC3339)},
	}})
	requireDeepNestingAnswersAsShallow(t, srv, endpoints, "up", deepNestingUnitLevels, func() (string, []any) {
		return q.lastSQL, q.lastArgs
	})
}
