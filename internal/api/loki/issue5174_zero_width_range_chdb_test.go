//go:build chdb

// chDB-backed reproduction for cerberus issue #5174: a LogQL range query
// with start == end must answer the single anchor for metric expressions
// over a metric query (X*2, X/X, label_replace(X)), not just the bare X.
//
// Reference Loki accepts start == end and evaluates the expression at the
// single anchor. Before the fix the bare range aggregation answered 1
// series (the instant pipeline anchors at the request End) while every
// expression wrapping it answered [] — the wrap layers synthesised a
// `now64(9)` timestamp that toMatrixStepGrid's [start, end] clip dropped.
package loki_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// issue5174Anchor is the single evaluation instant for the zero-width
// queries. Seed lines sit inside the 11m lookback window ending there.
var issue5174Anchor = time.Date(2026, 6, 1, 0, 10, 0, 0, time.UTC)

// issue5174Seed plants job=z1 log lines whose Body carries `n=<val>` so
// `| logfmt | unwrap n [11m]` extracts numeric values.
func issue5174Seed() string {
	rows := []string{
		fmt.Sprintf("    (toDateTime64('%s', 9), 'n=5 level=info', map('job', 'z1'))",
			issue5174Anchor.Add(-2*time.Minute).Format("2006-01-02 15:04:05.000000000")),
		fmt.Sprintf("    (toDateTime64('%s', 9), 'n=7 level=info', map('job', 'z1'))",
			issue5174Anchor.Add(-1*time.Minute).Format("2006-01-02 15:04:05.000000000")),
	}
	return lokiDrainLogsDDL + "\nINSERT INTO otel_logs (Timestamp, Body, ResourceAttributes) VALUES\n" +
		rows[0] + ",\n" + rows[1] + ";"
}

// issue5174RangeSeriesCount drives /loki/api/v1/query_range for query over
// [start, end] at the given step and returns the number of returned series.
func issue5174RangeSeriesCount(t *testing.T, srv *httptest.Server, query string, start, end time.Time, step time.Duration) int {
	t.Helper()

	reqURL := fmt.Sprintf("%s/loki/api/v1/query_range?query=%s&start=%d&end=%d&step=%s",
		srv.URL, url.QueryEscape(query), start.Unix(), end.Unix(), formatLogQLDuration(step))

	resp, err := http.Get(reqURL)
	if err != nil {
		t.Fatalf("GET %s: %v", query, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: status = %d, want 200: %s", query, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out lokiRangeMatrixResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s: decode: %v", query, err)
	}
	if out.Data.ResultType != "matrix" {
		t.Fatalf("%s: resultType = %q, want matrix", query, out.Data.ResultType)
	}
	return len(out.Data.Result)
}

// TestIssue5174ZeroWidthRangeMetricExpressions pins the #5174 contract:
// at start == end every metric expression form answers the single anchor.
func TestIssue5174ZeroWidthRangeMetricExpressions(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, issue5174Seed())
	h := loki.New(c, schema.DefaultOTelLogs(), nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	const x = `max_over_time({job="z1"} | logfmt | unwrap n [11m])`
	cases := []struct {
		name  string
		query string
	}{
		{name: "bare range aggregation", query: x},
		{name: "vector times scalar", query: x + " * 2"},
		{name: "vector over vector", query: x + " / " + x},
		{name: "label_replace", query: `label_replace(` + x + `, "replaced", "$1", "job", "(.*)")`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := issue5174RangeSeriesCount(t, srv, tc.query, issue5174Anchor, issue5174Anchor, 30*time.Second)
			if got != 1 {
				t.Fatalf("start==end: %s returned %d series, want 1 (issue #5174)", tc.query, got)
			}
		})
	}
}

// TestIssue5174NonZeroWidthRangeUnchanged guards against over-fixing: a
// normal start < end range query still answers a non-empty matrix for the
// same expressions.
func TestIssue5174NonZeroWidthRangeUnchanged(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, issue5174Seed())
	h := loki.New(c, schema.DefaultOTelLogs(), nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	const x = `max_over_time({job="z1"} | logfmt | unwrap n [11m])`
	start := issue5174Anchor.Add(-5 * time.Minute)
	cases := []struct {
		name  string
		query string
	}{
		{name: "bare range aggregation", query: x},
		{name: "vector times scalar", query: x + " * 2"},
		{name: "vector over vector", query: x + " / " + x},
		{name: "label_replace", query: `label_replace(` + x + `, "replaced", "$1", "job", "(.*)")`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := issue5174RangeSeriesCount(t, srv, tc.query, start, issue5174Anchor, 30*time.Second)
			if got == 0 {
				t.Fatalf("start<end: %s returned 0 series, want non-empty", tc.query)
			}
		})
	}
}
