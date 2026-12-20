//go:build chdb

// chDB round trips for `| compare({...}, topN)` on /api/metrics/query_range:
// parse → lower → emit → embedded ClickHouse → wire series.
//
// The answer they assert is Tempo's BaselineAggregator
// (pkg/traceql/engine_metrics_compare.go): per (cohort, attribute) the topN
// values by total count, one totals series counting every occurrence of the
// attribute, and a sample at every grid anchor of every series. The rows
// ClickHouse returns are recorded as well as the response, so the tests also
// pin WHERE that answer is computed: the SQL result already is the series
// set, top-N cut and zero-filled, and the handler only reshapes it.
package tempo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
)

// rowRecorder is a tempo.Querier that runs every statement on the chDB
// client and keeps the rows each Query returned.
type rowRecorder struct {
	*chclienttest.Client
	mu   sync.Mutex
	rows []chclient.Sample
}

func (r *rowRecorder) Query(ctx context.Context, query string, args ...any) ([]chclient.Sample, error) {
	rows, err := r.Client.Query(ctx, query, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, rows...)
	return rows, err
}

func (r *rowRecorder) recorded() []chclient.Sample {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chclient.Sample(nil), r.rows...)
}

// compareChDBSpan is one seeded span: its status (Error spans form the
// selection cohort of `compare({status = error})`), the value of its
// `k` span attribute, and its start time.
type compareChDBSpan struct {
	status string
	k      string
	at     string // HH:MM:SS on 2026-05-12
}

// The compare tests' window: anchors 10:00, 10:01, 10:02 and 10:03, each
// counting the spans in (anchor - 60s, anchor].
const (
	compareChDBStep    = "60s"
	compareChDBAnchors = 4
)

var compareChDBStart = time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)

// compareChDBServer seeds spans into a fresh compare-shaped table and serves
// the Tempo handler over the recording querier.
func compareChDBServer(t *testing.T, table string, spans []compareChDBSpan) (*httptest.Server, *rowRecorder) {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, compareTracesDDL(table, "Map(String, String)"))
	var insert strings.Builder
	insert.WriteString("INSERT INTO " + table + " VALUES ")
	for i, s := range spans {
		if i > 0 {
			insert.WriteString(", ")
		}
		fmt.Fprintf(&insert, "('%032x', '%016x', '', 'op', 'Server', '%s', '', '', '', 'svc', 1000, "+
			"toDateTime64('2026-05-12 %s.000000000', 9), map('k', '%s'), map())", i+1, i+1, s.status, s.at, s.k)
	}
	c.Seed(t, insert.String()+";")

	rec := &rowRecorder{Client: c}
	s := linklessTraces()
	s.SpansTable = table
	h := tempo.New(rec, s, "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, rec
}

// compareSeriesOf issues the compare() query and returns every series that
// carries the `span.k` label, keyed "<__meta_type>/<value>", with its
// samples in wire order. It fails on a series that does not carry a sample
// at every anchor of the window, in ascending anchor order.
func compareSeriesOf(t *testing.T, srv *httptest.Server, query string) (map[string][]float64, []string) {
	t.Helper()
	end := compareChDBStart.Add(time.Duration(compareChDBAnchors-1) * time.Minute)
	u := metricsQueryRangeURL(srv.URL, query, map[string]string{
		"start": fmt.Sprintf("%d", compareChDBStart.Unix()),
		"end":   fmt.Sprintf("%d", end.Unix()),
		"step":  compareChDBStep,
	})
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	var out tempo.MetricsQueryRangeResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	got := map[string][]float64{}
	var order []string
	for _, s := range out.Series {
		if len(s.Labels) != 2 || s.Labels[0].Key != "__meta_type" {
			t.Fatalf("a compare() series carries exactly {__meta_type, <attr>}; got %+v", s.Labels)
		}
		if s.Exemplars == nil {
			t.Errorf("series %+v: exemplars must be [], not null", s.Labels)
		}
		if s.Labels[1].Key != "span.k" {
			continue
		}
		if len(s.Samples) != compareChDBAnchors {
			t.Fatalf("series %+v has %d samples, want one per anchor (%d)", s.Labels, len(s.Samples), compareChDBAnchors)
		}
		vals := make([]float64, len(s.Samples))
		for i, sm := range s.Samples {
			want := compareChDBStart.Add(time.Duration(i) * time.Minute).UnixMilli()
			if sm.TimestampMs != want {
				t.Fatalf("series %+v sample[%d] at %d, want the anchor %d", s.Labels, i, sm.TimestampMs, want)
			}
			vals[i] = sm.Value
		}
		key := s.Labels[0].Value + "/" + s.Labels[1].Value
		got[key] = vals
		order = append(order, key)
	}
	return got, order
}

// TestMetricsQueryRangeCompare_BaselineAggregator_ChDB pins Tempo's
// BaselineAggregator answer: the top-N value series by total count, totals
// that count every occurrence (the value the cap dropped included), zero
// samples at the anchors a series has no span at, and the __meta_type scheme.
func TestMetricsQueryRangeCompare_BaselineAggregator_ChDB(t *testing.T) {
	srv, rec := compareChDBServer(t, "compare_baseline_aggregator", []compareChDBSpan{
		// baseline: a is seen 3 times, b twice, c once.
		{"Unset", "a", "10:00:30"},
		{"Unset", "a", "10:00:40"},
		{"Unset", "a", "10:01:30"},
		{"Unset", "b", "10:00:30"},
		{"Unset", "b", "10:00:50"},
		{"Unset", "c", "10:01:40"},
		// selection: a, 4 times.
		{"Error", "a", "10:01:10"},
		{"Error", "a", "10:01:20"},
		{"Error", "a", "10:01:30"},
		{"Error", "a", "10:01:50"},
	})

	got, order := compareSeriesOf(t, srv, "{ } | compare({ status = error }, 2)")
	want := map[string][]float64{
		// topN=2 keeps a (3) and b (2); c (1) has no value series …
		"baseline/a":  {0, 2, 1, 0},
		"baseline/b":  {0, 2, 0, 0},
		"selection/a": {0, 0, 4, 0},
		// … but is counted in its attribute's total.
		"baseline_total/nil":  {0, 4, 2, 0},
		"selection_total/nil": {0, 0, 4, 0},
	}
	assertCompareSeries(t, got, want)
	wantOrder := []string{"baseline/a", "baseline/b", "selection/a", "baseline_total/nil", "selection_total/nil"}
	if fmt.Sprint(order) != fmt.Sprint(wantOrder) {
		t.Errorf("series order = %v, want %v (value series by cohort and rank, then totals)", order, wantOrder)
	}

	// The SQL result is already the answer: no row of the value the cap
	// dropped, and a row at every anchor of every surviving series.
	spanK := 0
	for _, r := range rec.recorded() {
		if r.Labels["__attr"] != "span.k" {
			continue
		}
		spanK++
		if r.Labels["__val"] == "c" {
			t.Errorf("ClickHouse returned a row of the value topN cut: %+v", r)
		}
	}
	if wantRows := len(want) * compareChDBAnchors; spanK != wantRows {
		t.Errorf("ClickHouse returned %d span.k rows, want %d (%d series x %d anchors, zero-filled in SQL)",
			spanK, wantRows, len(want), compareChDBAnchors)
	}
}

// TestMetricsQueryRangeCompare_TieAtTopNBoundary_ChDB pins the top-N cut
// when two values tie on the boundary. Tempo sorts the values by total,
// descending, with sort.Slice over map-ordered entries, so of two values tied
// on the boundary either may survive, and only these hold for every answer
// it gives: exactly topN value series, and no excluded value with a larger
// total than a surviving one. Cerberus answers one of those answers, always
// the same one: the tie goes to the smaller value.
func TestMetricsQueryRangeCompare_TieAtTopNBoundary_ChDB(t *testing.T) {
	srv, rec := compareChDBServer(t, "compare_tie_at_boundary", []compareChDBSpan{
		{"Unset", "x", "10:00:10"},
		{"Unset", "x", "10:00:20"},
		{"Unset", "x", "10:02:10"},
		// z sorts after y and is seen first; both are seen twice.
		{"Unset", "z", "10:00:30"},
		{"Unset", "z", "10:01:30"},
		{"Unset", "y", "10:02:30"},
		{"Unset", "y", "10:02:40"},
		{"Unset", "w", "10:01:10"},
	})

	got, _ := compareSeriesOf(t, srv, "{ } | compare({ status = error }, 2)")
	totals := map[string]float64{"x": 3, "y": 2, "z": 2, "w": 1}
	var survivors []string
	for key := range got {
		if v, ok := cutBaselineValue(key); ok {
			survivors = append(survivors, v)
		}
	}
	if len(survivors) != 2 {
		t.Fatalf("baseline value series = %v, want exactly topN=2", survivors)
	}
	for _, kept := range survivors {
		for v, total := range totals {
			if _, alsoKept := got["baseline/"+v]; !alsoKept && total > totals[kept] {
				t.Errorf("kept %s (total %g) over %s (total %g) — not an answer Tempo gives", kept, totals[kept], v, total)
			}
		}
	}
	assertCompareSeries(t, got, map[string][]float64{
		"baseline/x":         {0, 2, 0, 1},
		"baseline/y":         {0, 0, 0, 2},
		"baseline_total/nil": {0, 3, 2, 3},
	})

	for _, r := range rec.recorded() {
		if r.Labels["__attr"] == "span.k" && (r.Labels["__val"] == "z" || r.Labels["__val"] == "w") {
			t.Errorf("ClickHouse returned a row of a value the top-N cut excludes: %+v", r)
		}
	}
}

// cutBaselineValue returns the value of a "baseline/<value>" series key.
func cutBaselineValue(key string) (string, bool) {
	const prefix = "baseline/"
	if len(key) <= len(prefix) || key[:len(prefix)] != prefix {
		return "", false
	}
	return key[len(prefix):], true
}

func assertCompareSeries(t *testing.T, got, want map[string][]float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("series = %v, want %v", got, want)
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("missing series %s; got %v", k, got)
			continue
		}
		if fmt.Sprint(g) != fmt.Sprint(w) {
			t.Errorf("series %s = %v, want %v", k, g, w)
		}
	}
}
