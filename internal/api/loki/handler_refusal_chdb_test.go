//go:build chdb

package loki_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestQueryRange_VectorJoinUniquenessGuard_ChDB pins the Loki head's
// classification of the vector join's uniqueness guard on a real chDB
// round trip. `sum(count_over_time({job="api"}[5m])) * on()
// count_over_time({job="api"}[5m])` matches on no labels, so the two
// `job="api"` streams share one matching key on the right, the side that
// must carry one series per key, at every step the left side is present:
// the emitted guard raises code 395, and the head answers HTTP 500 — the
// status reference Loki's
// evaluator gives a vector-vector operation whose matching labels are not
// unique on one side — naming the guard as the Prometheus head names it,
// never the 502 internal of an unclassified ClickHouse error.
func TestQueryRange_VectorJoinUniquenessGuard_ChDB(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 5, 11, 6, 0, 0, 0, time.UTC)
	const dt64Layout = "2006-01-02 15:04:05.000000000"
	c := chclienttest.NewChDB(t)
	c.Seed(t, fmt.Sprintf(`CREATE TABLE otel_logs (
    Timestamp DateTime64(9),
    Body String,
    SeverityText String,
    SeverityNumber UInt8,
    LogAttributes Map(String, String),
    ResourceAttributes Map(String, String)
) ENGINE = MergeTree ORDER BY Timestamp;
INSERT INTO otel_logs (Timestamp, Body, LogAttributes, ResourceAttributes) VALUES
    (toDateTime64('%[1]s', 9), 'a', map(), map('job', 'api', 'env', 'prod')),
    (toDateTime64('%[1]s', 9), 'b', map(), map('job', 'api', 'env', 'dev'));`,
		base.Add(time.Minute).Format(dt64Layout)))
	h := loki.New(c, schema.DefaultOTelLogs(), nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(fmt.Sprintf("%s/loki/api/v1/query_range?query=%s&start=%d&end=%d&step=60",
		srv.URL, url.QueryEscape(`sum(count_over_time({job="api"}[5m])) * on() count_over_time({job="api"}[5m])`),
		base.UnixNano(), base.Add(10*time.Minute).UnixNano()))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status: got %d, want 500; body=%s", resp.StatusCode, raw)
	}
	var body struct {
		Status    string `json:"status"`
		ErrorType string `json:"errorType"`
		Error     string `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v; body=%s", err, raw)
	}
	if body.Error != chplan.ManyToManyMatchMessage {
		t.Fatalf("error: got %q, want %q", body.Error, chplan.ManyToManyMatchMessage)
	}
}

// TestQueryRange_VectorOperandMeetsEveryStep_ChDB pins a `vector(<scalar>)`
// operand of a vector-vector operation on query_range. Reference Loki
// evaluates `vector(5)` at every step, so it meets the range aggregation
// on each step the aggregation has a sample: one stream answers `5 ×
// count` there, and two streams sharing the `on()` key are refused as a
// one-to-one operation with two left matches. A `vector(5)` answered at
// the request end alone met no step, and both queries answered an empty
// matrix. It runs serially: its otel_logs seed would collide with the
// guard test's in the process-wide chDB session.
func TestQueryRange_VectorOperandMeetsEveryStep_ChDB(t *testing.T) {
	base := time.Date(2026, 5, 11, 6, 0, 0, 0, time.UTC)
	const dt64Layout = "2006-01-02 15:04:05.000000000"
	c := chclienttest.NewChDB(t)
	c.Seed(t, fmt.Sprintf(`CREATE TABLE otel_logs (
    Timestamp DateTime64(9),
    Body String,
    SeverityText String,
    SeverityNumber UInt8,
    LogAttributes Map(String, String),
    ResourceAttributes Map(String, String)
) ENGINE = MergeTree ORDER BY Timestamp;
INSERT INTO otel_logs (Timestamp, Body, LogAttributes, ResourceAttributes) VALUES
    (toDateTime64('%[1]s', 9), 'a', map(), map('job', 'api', 'env', 'prod')),
    (toDateTime64('%[1]s', 9), 'b', map(), map('job', 'api', 'env', 'dev'));`,
		base.Add(time.Minute).Format(dt64Layout)))
	h := loki.New(c, schema.DefaultOTelLogs(), nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fetch := func(t *testing.T, target string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(srv.URL + target)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	get := func(t *testing.T, query string) (int, []byte) {
		t.Helper()
		return fetch(t, fmt.Sprintf("/loki/api/v1/query_range?query=%s&start=%d&end=%d&step=60",
			url.QueryEscape(query), base.UnixNano(), base.Add(10*time.Minute).UnixNano()))
	}
	wantMultipleMatches := func(t *testing.T, status int, raw []byte) {
		t.Helper()
		if status != http.StatusInternalServerError {
			t.Fatalf("status: got %d, want 500; body=%s", status, raw)
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode body: %v; body=%s", err, raw)
		}
		if body.Error != chplan.MultipleMatchesMessage {
			t.Fatalf("error: got %q, want %q", body.Error, chplan.MultipleMatchesMessage)
		}
	}

	t.Run("one stream", func(t *testing.T) {
		status, raw := get(t, `vector(5) * on() count_over_time({job="api", env="prod"}[5m])`)
		if status != http.StatusOK {
			t.Fatalf("status: got %d, want 200; body=%s", status, raw)
		}
		var body struct {
			Data struct {
				Result []struct {
					Metric map[string]string `json:"metric"`
					Values [][2]any          `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode body: %v; body=%s", err, raw)
		}
		// The line at 06:01 is inside the (t-5m, t] window of the steps
		// 06:01 through 06:05.
		var want [][2]any
		for step := 1; step <= 5; step++ {
			want = append(want, [2]any{float64(base.Add(time.Duration(step) * time.Minute).Unix()), "5"})
		}
		if len(body.Data.Result) != 1 || len(body.Data.Result[0].Metric) != 0 ||
			fmt.Sprint(body.Data.Result[0].Values) != fmt.Sprint(want) {
			t.Fatalf("result: got %s, want one {} series with values %v", raw, want)
		}
	})

	// Both left streams match the one `vector(5)` series of a one-to-one
	// operation: reference Loki's evaluator refuses with its many-to-one
	// error, which it answers with HTTP 500.
	t.Run("two streams share the on() key", func(t *testing.T) {
		status, raw := get(t, `count_over_time({job="api"}[5m]) * on() vector(5)`)
		wantMultipleMatches(t, status, raw)
	})

	t.Run("two streams share the on() key, instant", func(t *testing.T) {
		status, raw := fetch(t, fmt.Sprintf("/loki/api/v1/query?query=%s&time=%d",
			url.QueryEscape(`count_over_time({job="api"}[5m]) * on() vector(5)`), base.Add(3*time.Minute).UnixNano()))
		wantMultipleMatches(t, status, raw)
	})
}
