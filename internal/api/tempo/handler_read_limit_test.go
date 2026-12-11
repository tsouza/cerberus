package tempo_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestSearchRecent_ReadLimit422: a ClickHouse read limit refusing a
// search (code 158 TOO_MANY_ROWS from max_rows_to_read, code 307
// TOO_MANY_BYTES from max_bytes_to_read) answers 422, the Tempo head's
// resource-exhausted class, with a message naming the limit — never the
// 502 of an unclassified ClickHouse error.
func TestSearchRecent_ReadLimit422(t *testing.T) {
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
			srv := newServer(q, "v-test")
			t.Cleanup(srv.Close)

			resp, err := http.Get(srv.URL + "/api/search/recent")
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status: got %d (body %q), want 422", resp.StatusCode, body)
			}
			if !strings.Contains(body, tc.limit) {
				t.Fatalf("body %q does not name the limit %q", body, tc.limit)
			}
		})
	}
}
