package prom_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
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

// postQueryForm sends form to path on srv as a form-encoded POST body, the way
// Grafana and the Prometheus client library send a query, and returns the
// status and the body.
func postQueryForm(t *testing.T, srv *httptest.Server, path string, form url.Values) (int, string) {
	t.Helper()
	resp, err := http.PostForm(srv.URL+path, form)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp.StatusCode, readBody(t, resp)
}

// canonicalAnswer re-encodes a query response with its result series sorted
// by their labels: a vector's or matrix's series order is unspecified, on
// cerberus as on Prometheus.
func canonicalAnswer(t *testing.T, body string) string {
	t.Helper()
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string            `json:"resultType"`
			Result     []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	slices.SortFunc(resp.Data.Result, func(a, b json.RawMessage) int { return strings.Compare(string(a), string(b)) })
	out, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// requireDeepNestingAnswersAsShallow sends inner nested levels parentheses
// deep to /api/v1/query and /api/v1/query_range and requires each to answer
// 200 with the body inner alone answers. Prometheus answers 200 at every depth
// its own engine survives, with the answer of the expression inside the
// parentheses: a ParenExpr evaluates to what it wraps.
func requireDeepNestingAnswersAsShallow(t *testing.T, srv *httptest.Server, inner string, levels int, at time.Time) {
	t.Helper()
	for _, tc := range []struct {
		path   string
		params url.Values
	}{
		{"/api/v1/query", url.Values{"time": {at.Format(time.RFC3339)}}},
		{"/api/v1/query_range", url.Values{
			"start": {at.Add(-4 * time.Minute).Format(time.RFC3339)},
			"end":   {at.Format(time.RFC3339)},
			"step":  {"60"},
		}},
	} {
		form := func(q string) url.Values {
			f := url.Values{"query": {q}}
			for k, v := range tc.params {
				f[k] = v
			}
			return f
		}
		wantStatus, want := postQueryForm(t, srv, tc.path, form(inner))
		if wantStatus != http.StatusOK {
			t.Fatalf("%s %s: status %d, body %s", tc.path, inner, wantStatus, want)
		}
		status, got := postQueryForm(t, srv, tc.path, form(nestedParens(levels, inner)))
		if status != http.StatusOK {
			t.Fatalf("%s: %s nested %d parentheses deep answered %d, want 200: %s", tc.path, inner, levels, status, got)
		}
		if got, want := canonicalAnswer(t, got), canonicalAnswer(t, want); got != want {
			t.Errorf("%s: %s nested %d parentheses deep answered\n%s\nwant the answer of %s alone\n%s", tc.path, inner, levels, got, inner, want)
		}
	}
}

// TestQuery_DeepParenNesting drives a query nested deepNestingUnitLevels
// parentheses deep through /api/v1/query and /api/v1/query_range as a form
// body (#4670).
func TestQuery_DeepParenNesting(t *testing.T) {
	at := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	srv := newServer(&stubQuerier{samples: []chclient.Sample{
		{MetricName: "up", Labels: map[string]string{"job": "api"}, Timestamp: at, Value: 1},
	}})
	t.Cleanup(srv.Close)
	capStack(t)
	requireDeepNestingAnswersAsShallow(t, srv, "up", deepNestingUnitLevels, at)
}
