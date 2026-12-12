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
