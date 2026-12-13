package tempo_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestSearchRecent_Quota429: a ClickHouse quota refusing a search (code
// 201) answers 429, the status reference Tempo gives its own rate limits,
// with Retry-After at the quota interval's end and a message naming the
// resource that fired and never the ClickHouse user (#4789).
func TestSearchRecent_Quota429(t *testing.T) {
	t.Parallel()
	const ahead = 90 * time.Second
	q := &stubQuerier{err: &chclient.QuotaError{
		Resource: "read_bytes = 1046544/100",
		Interval: "3600s",
		End:      time.Now().Add(ahead),
		Cause:    &clickhouse.Exception{Code: 201, Name: "QUOTA_EXCEEDED", Message: "Quota for user `qtest` for 3600s has been exceeded: read_bytes = 1046544/100."},
	}}
	srv := newServer(q, "v-test")
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/search/recent")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status: got %d (body %q), want 429", resp.StatusCode, body)
	}
	if retry, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || retry <= 0 || time.Duration(retry)*time.Second > ahead+time.Second {
		t.Fatalf("Retry-After = %q, want the seconds until the quota interval ends (about %s)", resp.Header.Get("Retry-After"), ahead)
	}
	if !strings.Contains(body, "read_bytes = 1046544/100 in an interval of 3600s") || strings.Contains(body, "qtest") {
		t.Fatalf("body %q must name the quota resource and never the ClickHouse user", body)
	}
}
