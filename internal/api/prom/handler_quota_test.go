package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// quotaRefusalEnd is how far ahead of now the refused quota's interval ends
// in these tests.
const quotaRefusalEnd = 90 * time.Second

// chQuotaError builds the error chclient surfaces for a quota refusal
// (code 201): a *chclient.QuotaError over the typed exception, whose
// message names the user the client must never see.
func chQuotaError(end time.Time) error {
	return &chclient.QuotaError{
		Resource: "read_bytes = 1046544/100",
		Interval: "3600s",
		End:      end,
		Cause:    &clickhouse.Exception{Code: 201, Name: "QUOTA_EXCEEDED", Message: "Quota for user `qtest` for 3600s has been exceeded: read_bytes = 1046544/100."},
	}
}

// assertQuota429 pins the Prometheus head's answer to a quota refusal:
// 429 errorType=unavailable, Retry-After at the interval's end, the shared
// text naming the resource and never the ClickHouse user.
func assertQuota429(t *testing.T, resp *http.Response) {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status: got %d, want 429", resp.StatusCode)
	}
	retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || retry <= 0 || time.Duration(retry)*time.Second > quotaRefusalEnd+time.Second {
		t.Fatalf("Retry-After = %q, want the seconds until the quota interval ends (about %s)", resp.Header.Get("Retry-After"), quotaRefusalEnd)
	}
	var body queryResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	want := "query processing exceeded a quota: ClickHouse refused the query: read_bytes = 1046544/100 in an interval of 3600s"
	if body.ErrorType != "unavailable" || body.Error != want {
		t.Fatalf("body: got %s %q, want unavailable %q", body.ErrorType, body.Error, want)
	}
	if strings.Contains(body.Error, "qtest") {
		t.Fatalf("the body names the ClickHouse user: %q", body.Error)
	}
}

// TestQuota_429OnEveryPath: a ClickHouse quota refusing the query (code
// 201) answers 429 with Retry-After at /query's open, /query_range's
// drain and a metadata endpoint, never the 502 internal of an unclassified
// ClickHouse error (#4789).
func TestQuota_429OnEveryPath(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	t.Run("query", func(t *testing.T) {
		t.Parallel()
		srv := newServer(&stubQuerier{err: chQuotaError(time.Now().Add(quotaRefusalEnd))})
		t.Cleanup(srv.Close)
		resp, err := http.Get(srv.URL + "/api/v1/query?query=up")
		if err != nil {
			t.Fatal(err)
		}
		assertQuota429(t, resp)
	})
	t.Run("query_range drain", func(t *testing.T) {
		t.Parallel()
		q := &readLimitQuerier{
			stubQuerier: stubQuerier{samples: []chclient.Sample{
				{MetricName: "up", Labels: map[string]string{"job": "api"}, Timestamp: ts, Value: 1},
			}},
			failErr: chQuotaError(time.Now().Add(quotaRefusalEnd)),
		}
		srv := newServer(q)
		t.Cleanup(srv.Close)
		resp, err := http.Get(fmt.Sprintf("%s/api/v1/query_range?query=up&start=%d&end=%d&step=15", srv.URL, ts.Add(-time.Hour).Unix(), ts.Unix()))
		if err != nil {
			t.Fatal(err)
		}
		assertQuota429(t, resp)
	})
	t.Run("labels", func(t *testing.T) {
		t.Parallel()
		srv := newServer(&stubQuerier{err: chQuotaError(time.Now().Add(quotaRefusalEnd))})
		t.Cleanup(srv.Close)
		resp, err := http.Get(srv.URL + "/api/v1/labels")
		if err != nil {
			t.Fatal(err)
		}
		assertQuota429(t, resp)
	})
}
