package prom

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
)

// failingCursor streams its samples and then reports err.
type failingCursor struct {
	orderTestCursor
	err    error
	closed bool
}

func (c *failingCursor) Err() error   { return c.err }
func (c *failingCursor) Close() error { c.closed = true; return nil }

// TestRespondRangeRetry_ChainsTheRetrysOwnRetry: a retry whose drain fails and
// that carries a Retry of its own is retried through it, on a live context and
// with its cursor closed first; the answer holds only the last cursor's rows,
// and the last error is the request's when no retry is left.
func TestRespondRangeRetry_ChainsTheRetrysOwnRetry(t *testing.T) {
	t.Parallel()
	at := time.Unix(1778457600, 0).UTC()
	row := func(metric string) orderTestCursor {
		return orderTestCursor{samples: []chclient.Sample{{MetricName: metric, Labels: map[string]string{}, Timestamp: at, Value: 1}}, idx: -1}
	}
	for _, tc := range []struct {
		name    string
		lastErr error
		status  int
		want    string
	}{
		{"answered", nil, http.StatusOK, `"__name__":"second"`},
		{"failed", errors.New("the second failure"), http.StatusBadGateway, "the second failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := New(nil, schema.DefaultOTelMetrics(), nil)
			firstErr := errors.New("the first failure")
			first := &failingCursor{orderTestCursor: row("first"), err: firstErr}
			retry := engine.CursorResult{Cursor: first, Retry: func(ctx context.Context, err error) (engine.CursorResult, bool) {
				if !errors.Is(err, firstErr) || !first.closed || ctx.Err() != nil {
					t.Errorf("retried after %v with the cursor closed = %v and context error %v", err, first.closed, ctx.Err())
				}
				return engine.CursorResult{Cursor: &failingCursor{orderTestCursor: row("second"), err: tc.lastErr}}, true
			}}
			rec := httptest.NewRecorder()
			queryCtx, cancel := context.WithCancel(context.Background())
			h.respondRangeRetry(context.Background(), rec, queryCtx, retry, cancel, at, at, time.Second, 0, wireAnnotations{})
			if body := rec.Body.String(); rec.Code != tc.status || !strings.Contains(body, tc.want) || strings.Contains(body, "first") {
				t.Errorf("HTTP %d %s; want %d naming %q alone", rec.Code, body, tc.status, tc.want)
			}
		})
	}
}
