package prom_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
)

// readLimitRows / readLimitBytes are the two ClickHouse read-limit
// refusals (codes 158 and 307), in the words ClickHouse uses for them.
const (
	readLimitRows  = "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 600.00 thousand, current rows: 1.00 million"
	readLimitBytes = "Limit for rows or bytes to read exceeded, max bytes: 95.37 MiB, current bytes: 389.60 MiB"
)

// chReadLimitError builds the error chclient surfaces for a read-limit
// refusal: a *chclient.ReadLimitError over the typed exception.
func chReadLimitError(code int32, limit string) error {
	return &chclient.ReadLimitError{
		Limit: limit,
		Cause: &clickhouse.Exception{Code: code, Message: limit},
	}
}

// readLimitCursor yields its samples, then fails the drain with err: a
// read limit ClickHouse checks while it reads, crossed mid-stream.
type readLimitCursor struct {
	samples []chclient.Sample
	idx     int
	cur     chclient.Sample
	failErr error
	err     error
}

func (c *readLimitCursor) Next() bool {
	if c.err != nil {
		return false
	}
	if c.idx >= len(c.samples) {
		c.err = c.failErr
		return false
	}
	c.cur = c.samples[c.idx]
	c.idx++
	return true
}

func (c *readLimitCursor) Sample() chclient.Sample { return c.cur }
func (c *readLimitCursor) Err() error              { return c.err }
func (c *readLimitCursor) Close() error            { return nil }
func (c *readLimitCursor) Inspected() int64        { return int64(c.idx) }

type readLimitQuerier struct {
	stubQuerier
	failErr error
}

func (q *readLimitQuerier) QueryCursor(_ context.Context, _ string, _ ...any) (chclient.Cursor, error) {
	return &readLimitCursor{samples: q.samples, failErr: q.failErr}, nil
}

// assertReadLimit422 pins the Prometheus head's answer to a read-limit
// refusal: 422 errorType=execution, the shared text naming the limit.
func assertReadLimit422(t *testing.T, resp *http.Response, limit string) {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status: got %d, want 422", resp.StatusCode)
	}
	var body queryResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.ErrorType != "execution" {
		t.Fatalf("errorType: got %q, want execution", body.ErrorType)
	}
	want := "query processing would read too much data: ClickHouse refused the query: " + limit
	if body.Error != want {
		t.Fatalf("error: got %q, want %q", body.Error, want)
	}
}

// TestQuery_ReadLimit422: a read limit refusing an instant query at open
// answers 422 errorType=execution naming the limit, as a memory-limit
// abort does, never the 502 internal of an unclassified ClickHouse error.
func TestQuery_ReadLimit422(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		code  int32
		limit string
	}{{158, readLimitRows}, {307, readLimitBytes}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			t.Parallel()
			srv := newServer(&stubQuerier{err: chReadLimitError(tc.code, tc.limit)})
			t.Cleanup(srv.Close)
			resp, err := http.Get(srv.URL + "/api/v1/query?query=up")
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			assertReadLimit422(t, resp, tc.limit)
		})
	}
}

// TestQueryRange_ReadLimit422: the same refusal crossing mid-stream, on
// the query_range cursor drain.
func TestQueryRange_ReadLimit422(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		code  int32
		limit string
	}{{158, readLimitRows}, {307, readLimitBytes}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			t.Parallel()
			q := &readLimitQuerier{
				stubQuerier: stubQuerier{samples: []chclient.Sample{
					{MetricName: "up", Labels: map[string]string{"job": "api"}, Timestamp: ts, Value: 1},
				}},
				failErr: chReadLimitError(tc.code, tc.limit),
			}
			srv := newServer(q)
			t.Cleanup(srv.Close)
			resp, err := http.Get(fmt.Sprintf("%s/api/v1/query_range?query=up&start=%d&end=%d&step=15",
				srv.URL, ts.Add(-time.Hour).Unix(), ts.Unix()))
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			assertReadLimit422(t, resp, tc.limit)
		})
	}
}
