package loki_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestQueryRange_ReadLimit422: a ClickHouse read limit refusing the query
// (code 158 TOO_MANY_ROWS from max_rows_to_read, code 307 TOO_MANY_BYTES
// from max_bytes_to_read) answers 422 errorType=execution naming the
// limit, never the 502 internal of an unclassified ClickHouse error.
func TestQueryRange_ReadLimit422(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		code  int32
		limit string
	}{
		{158, "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 600.00 thousand, current rows: 1.00 million"},
		{307, "Limit for rows or bytes to read exceeded, max bytes: 95.37 MiB, current bytes: 389.60 MiB"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			t.Parallel()
			q := &stubQuerier{err: &chclient.ReadLimitError{
				Limit: tc.limit,
				Cause: &clickhouse.Exception{Code: tc.code, Message: tc.limit},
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
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status: got %d, want 422", resp.StatusCode)
			}
			var body struct {
				ErrorType string `json:"errorType"`
				Error     string `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.ErrorType != "execution" {
				t.Fatalf("errorType: got %q, want execution", body.ErrorType)
			}
			want := "query processing would read too much data: ClickHouse refused the query: " + tc.limit
			if body.Error != want {
				t.Fatalf("error: got %q, want %q", body.Error, want)
			}
		})
	}
}
