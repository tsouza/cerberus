package loki_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestQueryRange_Quota429: a ClickHouse quota refusing the query (code
// 201) answers 429 errorType=unavailable — reference Loki answers its own
// per-tenant limits that reset over time with 429 — with Retry-After at the
// quota interval's end, naming the resource and never the ClickHouse user
// (#4789).
func TestQueryRange_Quota429(t *testing.T) {
	t.Parallel()
	const ahead = 90 * time.Second
	q := &stubQuerier{err: &chclient.QuotaError{
		Resource: "read_bytes = 1046544/100",
		Interval: "3600s",
		End:      time.Now().Add(ahead),
		Cause:    &clickhouse.Exception{Code: 201, Name: "QUOTA_EXCEEDED", Message: "Quota for user `qtest` for 3600s has been exceeded: read_bytes = 1046544/100."},
	}}
	srv := newServer(q)
	t.Cleanup(srv.Close)

	end := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	resp, err := http.Get(fmt.Sprintf("%s/loki/api/v1/query_range?query=%s&start=%d&end=%d",
		srv.URL, url.QueryEscape(`{job="api"}`), end.Add(-time.Hour).UnixNano(), end.UnixNano()))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status: got %d, want 429", resp.StatusCode)
	}
	if retry, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || retry <= 0 || time.Duration(retry)*time.Second > ahead+time.Second {
		t.Fatalf("Retry-After = %q, want the seconds until the quota interval ends (about %s)", resp.Header.Get("Retry-After"), ahead)
	}
	var body struct {
		ErrorType string `json:"errorType"`
		Error     string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	want := "query processing exceeded a quota: ClickHouse refused the query: read_bytes = 1046544/100 in an interval of 3600s"
	if body.ErrorType != "unavailable" || body.Error != want {
		t.Fatalf("body: got %s %q, want unavailable %q", body.ErrorType, body.Error, want)
	}
}
