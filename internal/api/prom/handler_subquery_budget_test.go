package prom_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
)

// newServerWithAnchorBudget mounts a prom handler with the engine-level
// subquery anchor budget wired — the same value cmd/cerberus copies from
// client.MaxQuerySamples() into engine.MaxQuerySamples.
func newServerWithAnchorBudget(q prom.Querier, maxSamples int64) *httptest.Server {
	h := prom.New(q, schema.DefaultOTelMetrics(), nil)
	h.Engine.MaxQuerySamples = maxSamples
	mux := http.NewServeMux()
	h.Mount(mux)
	return httptest.NewServer(mux)
}

// TestQuery_SubqueryAnchorBudget422 — GAP-2 regression pin. An instant
// subquery whose anchor grid alone (OuterRange/Step) exceeds the per-query
// sample budget is rejected with the SAME Prometheus "too many samples" 422 as
// a result-drain overage — and crucially BEFORE any SQL is sent, so the
// millions of intermediate anchor rows never reach ClickHouse to OOM it. This
// is the layer that the original audit found missing: nothing asserted the
// query-of-death is rejected rather than executed.
//
// max_over_time(rate(m[1m])[90d:1s]) = 7,776,001 anchors > the 1M budget here.
func TestQuery_SubqueryAnchorBudget422(t *testing.T) {
	t.Parallel()

	q := &stubQuerier{} // returns nothing; the gate must reject before reaching it
	srv := newServerWithAnchorBudget(q, 1_000_000)
	t.Cleanup(srv.Close)

	q1 := url.QueryEscape("max_over_time(rate(http_requests_total[1m])[90d:1s])")
	resp, err := http.Get(srv.URL + "/api/v1/query?query=" + q1)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	assertBudget422(t, resp)

	if q.lastSQL != "" {
		t.Fatalf("anchor gate must reject before emitting SQL; querier saw SQL: %q", q.lastSQL)
	}
}

// TestQuery_SubqueryWithinBudget_NotGated — the gate must NOT over-reject: a
// normal subquery (5m:30s = 11 anchors) sails under the budget and reaches
// execution (the querier is consulted).
func TestQuery_SubqueryWithinBudget_NotGated(t *testing.T) {
	t.Parallel()

	q := &stubQuerier{samples: []chclient.Sample{
		{MetricName: "http_requests_total", Labels: map[string]string{"job": "api"}, Value: 1},
	}}
	srv := newServerWithAnchorBudget(q, 1_000_000)
	t.Cleanup(srv.Close)

	q1 := url.QueryEscape("max_over_time(rate(http_requests_total[1m])[5m:30s])")
	resp, err := http.Get(srv.URL + "/api/v1/query?query=" + q1)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnprocessableEntity {
		t.Fatalf("within-budget subquery wrongly gated (422); the anchor budget over-rejected")
	}
	if q.lastSQL == "" {
		t.Fatal("within-budget subquery never reached execution; the anchor gate over-rejected")
	}
}

// TestQuery_HistogramSubqueryAnchorBudget422 — #2408 regression pin. A
// classic-histogram `histogram_quantile(...)` used as a SUBQUERY INNER
// materialises its own [chplan.RangeBucketFanout] directly off the
// subquery's [OuterRange:Step] grid, rather than through an
// OuterRange-bearing [chplan.RangeWindow] the way a bare-selector subquery
// does (see subquery_inner_histogram_quantile.txtar for the shape). Before
// RangeBucketFanout.NumAnchors was wired into subqueryAnchorLoad, that grid
// was invisible to this gate: the scalar sibling
// TestQuery_SubqueryAnchorBudget422 already rejected the identical
// [90d:1s] shape, but the histogram-valued analogue sailed straight
// through to execution with the same 7,776,001-anchor-per-series
// intermediate. This pins that the two now reject identically.
func TestQuery_HistogramSubqueryAnchorBudget422(t *testing.T) {
	t.Parallel()

	q := &stubQuerier{} // returns nothing; the gate must reject before reaching it
	srv := newServerWithAnchorBudget(q, 1_000_000)
	t.Cleanup(srv.Close)

	q1 := url.QueryEscape("max_over_time(histogram_quantile(0.9, http_requests_bucket)[90d:1s])")
	resp, err := http.Get(srv.URL + "/api/v1/query?query=" + q1)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	assertBudget422(t, resp)

	if q.lastSQL != "" {
		t.Fatalf("anchor gate must reject before emitting SQL; querier saw SQL: %q", q.lastSQL)
	}
}

// TestQuery_HistogramSubqueryWithinBudget_NotGated — the histogram-inner
// counterpart of TestQuery_SubqueryWithinBudget_NotGated: a normal
// histogram_quantile subquery (5m:1m, matching
// subquery_inner_histogram_quantile.txtar's own shape) must still reach
// execution rather than being over-rejected by the new RangeBucketFanout
// charge.
func TestQuery_HistogramSubqueryWithinBudget_NotGated(t *testing.T) {
	t.Parallel()

	q := &stubQuerier{samples: []chclient.Sample{
		{MetricName: "http_requests_bucket", Labels: map[string]string{"job": "api"}, Value: 1},
	}}
	srv := newServerWithAnchorBudget(q, 1_000_000)
	t.Cleanup(srv.Close)

	q1 := url.QueryEscape("max_over_time(histogram_quantile(0.9, http_requests_bucket)[5m:1m])")
	resp, err := http.Get(srv.URL + "/api/v1/query?query=" + q1)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnprocessableEntity {
		t.Fatalf("within-budget histogram subquery wrongly gated (422); the anchor budget over-rejected")
	}
	if q.lastSQL == "" {
		t.Fatal("within-budget histogram subquery never reached execution; the anchor gate over-rejected")
	}
}

// shippedQueryMaxSamples is CERBERUS_QUERY_MAX_SAMPLES's shipped default,
// the budget a deployment that never sets it runs with.
const shippedQueryMaxSamples = 5_000_000

// stackedSubqueryQuery is a nested subquery whose two grids are laid once
// across the whole query range: over a 1 h query_range at step 60 s the
// rate level holds 61 windows of at most 6 points (50s / 10s + 1) of the
// sum_over_time grid, and the sum_over_time level holds 365 windows
// ((3600s + 50s) / 10s + 1) of at most 4 points (30s / 10s + 1) of the
// selector grid — 1,460 rows per series at its heaviest level.
const stackedSubqueryQuery = "rate(sum_over_time(metric1_total[30s:10s])[50s:10s])"

// stackedSubqueryLoad is stackedSubqueryQuery's heaviest per-series level
// over stackedSubqueryRange, derived in stackedSubqueryQuery's doc.
const stackedSubqueryLoad = 365 * 4

// stackedSubqueryRange is the query_range span stackedSubqueryLoad is
// derived for, at stackedSubqueryStep.
const (
	stackedSubqueryRange = time.Hour
	stackedSubqueryStep  = time.Minute
)

// getRange issues a query_range over [end - span, end] at step against srv.
func getRange(t *testing.T, srv *httptest.Server, query string, span, step time.Duration) *http.Response {
	t.Helper()
	end := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	v := url.Values{}
	v.Set("query", query)
	v.Set("start", strconv.FormatInt(end.Add(-span).Unix(), 10))
	v.Set("end", strconv.FormatInt(end.Unix(), 10))
	v.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	resp, err := http.Get(srv.URL + "/api/v1/query_range?" + v.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	return resp
}

// requireExecuted fails unless the request reached ClickHouse instead of
// being refused by the anchor budget.
func requireExecuted(t *testing.T, q *stubQuerier, resp *http.Response) {
	t.Helper()
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnprocessableEntity {
		t.Fatalf("query refused with 422; the anchor budget over-counted its intermediate")
	}
	if q.lastSQL == "" {
		t.Fatal("query never reached execution; the anchor budget over-counted its intermediate")
	}
}

// TestQueryRange_StackedSubqueryUnderShippedBudget — a nested subquery over
// a 1 h query_range holds 1,460 rows per series at its heaviest level, far
// under the shipped budget, and is answered. The budget used to multiply the
// stacked grids' whole anchor counts (61 x 365 x 368 = 8,193,520), refusing
// it at 3,600 s while answering it at 3,000 s.
func TestQueryRange_StackedSubqueryUnderShippedBudget(t *testing.T) {
	t.Parallel()
	q := &stubQuerier{}
	srv := newServerWithAnchorBudget(q, shippedQueryMaxSamples)
	t.Cleanup(srv.Close)
	requireExecuted(t, q, getRange(t, srv, stackedSubqueryQuery, stackedSubqueryRange, stackedSubqueryStep))
}

// TestQueryRange_StackedSubqueryBudgetBoundary pins where the refusal fires
// for the nested subquery: exactly when the budget is below the rows its
// heaviest level holds per series.
func TestQueryRange_StackedSubqueryBudgetBoundary(t *testing.T) {
	t.Parallel()
	t.Run("at the load", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		srv := newServerWithAnchorBudget(q, stackedSubqueryLoad)
		t.Cleanup(srv.Close)
		requireExecuted(t, q, getRange(t, srv, stackedSubqueryQuery, stackedSubqueryRange, stackedSubqueryStep))
	})
	t.Run("one below the load", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		srv := newServerWithAnchorBudget(q, stackedSubqueryLoad-1)
		t.Cleanup(srv.Close)
		assertBudget422(t, getRange(t, srv, stackedSubqueryQuery, stackedSubqueryRange, stackedSubqueryStep))
		if q.lastSQL != "" {
			t.Fatalf("anchor gate must reject before emitting SQL; querier saw SQL: %q", q.lastSQL)
		}
	})
}

// TestQuery_FarOffsetSubqueryUnderShippedBudget — a subquery's offset moves
// its grid back; it does not stretch the grid across the offset. The
// subquery grid used to span from the earliest window it feeds to the
// unshifted evaluation end, a year of 1 m anchors for `offset 1y` and ten
// years (5,256,006 anchors, over the shipped budget) for `offset 10y`.
func TestQuery_FarOffsetSubqueryUnderShippedBudget(t *testing.T) {
	t.Parallel()
	t.Run("query_range offset 1y", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		srv := newServerWithAnchorBudget(q, shippedQueryMaxSamples)
		t.Cleanup(srv.Close)
		requireExecuted(t, q, getRange(t, srv, "max_over_time(foo[5m:1m] offset 1y)", time.Hour, time.Minute))
	})
	t.Run("instant offset 10y", func(t *testing.T) {
		t.Parallel()
		q := &stubQuerier{}
		srv := newServerWithAnchorBudget(q, shippedQueryMaxSamples)
		t.Cleanup(srv.Close)
		resp, err := http.Get(srv.URL + "/api/v1/query?" + url.Values{"query": {"max_over_time(foo[5m:1m] offset 10y)"}}.Encode())
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		requireExecuted(t, q, resp)
	})
}
