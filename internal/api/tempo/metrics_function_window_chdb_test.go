//go:build chdb

// chDB-backed end-to-end pins for the span each TraceQL metrics function reads
// under the statement-window contract: histogram_over_time,
// quantile_over_time, compare(), the exemplar statement and the instant query.
//
// metrics_statement_window_chdb_test.go pins the window for count_over_time();
// these tests drive the other entry points through the real handler over one
// seed. Every query resolves rootName through a per-trace lookup, so each
// answer depends on two windows at once: the span rows the metric counts,
// (start - step, end] on /api/metrics/query_range and (start, end] on
// /api/metrics/query, and the window the lookup reads its traces' roots in,
// that span widened by the maximum trace duration on both sides.
//
// Each answer is reference Tempo's (pkg/traceql/engine_metrics.go): a span is
// counted when its start lies in the request's (start, end] after Tempo moves
// start one step earlier for a range query (AlignRequest), it lands in the
// right-closed bucket its start falls in, and rootName is read from the whole
// trace. Every root the queries resolve lies inside the maximum trace
// duration of the spans that read it, so reading the whole trace and reading
// the widened window give the same root.
package tempo_test

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
)

// functionWindowSeed holds six traces around the statementWindow* request
// window (start 10:01:00, end 10:02:00, step 60s). A range query counts
// (10:00:00, 10:02:00], the first anchor, 10:01:00, counting
// (10:00:00, 10:01:00]; the instant query counts (10:01:00, 10:02:00]. The
// per-trace lookup reads (09:00:00, 11:02:00] on the range query and
// (09:01:00, 11:02:00] on the instant query. Durations are 2^26, 2^28 and
// 2^30 nanoseconds, each its own log2 bucket.
//
//	trace 01  root in (start - step, start)
//	  a1 root 'r' 10:00:20  2^26        matches
//	  a2 ⤷ a1 'r' 10:00:30  2^26        matches
//	  a3 ⤷ a1 'x' 10:00:40  2^30        no match: name is not the root's
//	  a4 ⤷ a1 'r' 08:30:00  2^30        before the lookback, before every window
//	trace 02  root before the statement's span, inside the lookback
//	  b1 root 'k' 09:30:00  2^30        read by the lookup only
//	  b2 ⤷ b1 'k' 10:00:50  2^30 Error  matches through b1
//	  b3 ⤷ b1 'k' 10:01:20  2^26        matches through b1
//	trace 03  root on the statement's exclusive lower bound
//	  d1 root 'w' 10:00:00  2^28        read by the lookup only
//	  d2 ⤷ d1 'w' 10:00:10  2^28        matches through d1
//	trace 04  root in (start, end]
//	  c1 root 'q' 10:01:30  2^28        matches
//	  c2 ⤷ c1 'q' 10:01:40  2^26        matches
//	  c3 ⤷ c1 'q' 10:30:00  2^26        after end, inside the lookback
//	  c4 ⤷ c1 'q' 11:30:00  2^26        after the lookback, after every window
//	trace 05  spans on start and on end
//	  e1 root 'v' 10:01:00  2^28        matches: the first anchor's, not the instant query's
//	  e2 ⤷ e1 'v' 10:02:00  2^28        matches: the second anchor's and the instant query's
//	trace 06  another deployment
//	  o1 root 'o' 10:00:35  2^30        no match: resource.env is not "prod"
//
// The first anchor's matching spans are a1, a2, b2, d2 and e1; the second's
// are b3, c1, c2 and e2. Read inside the statement's span alone, b2, b3 and
// d2 have no root and match nothing. a4 and c4 lie beyond the lookback, but
// neither is a root, so no answer depends on whether a subquery reads them:
// an answer that did would differ from reference Tempo's, which reads the
// whole trace.
const functionWindowSeed = `INSERT INTO otel_traces VALUES
    ('f1000000000000000000000000000001', '00000000000000a1', '',                 'r', 'Server',   67108864,   toDateTime64('2026-05-12 10:00:20', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000001', '00000000000000a2', '00000000000000a1', 'r', 'Internal', 67108864,   toDateTime64('2026-05-12 10:00:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000001', '00000000000000a3', '00000000000000a1', 'x', 'Internal', 1073741824, toDateTime64('2026-05-12 10:00:40', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000001', '00000000000000a4', '00000000000000a1', 'r', 'Internal', 1073741824, toDateTime64('2026-05-12 08:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000002', '00000000000000b1', '',                 'k', 'Server',   1073741824, toDateTime64('2026-05-12 09:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000002', '00000000000000b2', '00000000000000b1', 'k', 'Internal', 1073741824, toDateTime64('2026-05-12 10:00:50', 9), 'Error', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000002', '00000000000000b3', '00000000000000b1', 'k', 'Internal', 67108864,   toDateTime64('2026-05-12 10:01:20', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000003', '00000000000000d1', '',                 'w', 'Server',   268435456,  toDateTime64('2026-05-12 10:00:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000003', '00000000000000d2', '00000000000000d1', 'w', 'Internal', 268435456,  toDateTime64('2026-05-12 10:00:10', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000004', '00000000000000c1', '',                 'q', 'Server',   268435456,  toDateTime64('2026-05-12 10:01:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000004', '00000000000000c2', '00000000000000c1', 'q', 'Internal', 67108864,   toDateTime64('2026-05-12 10:01:40', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000004', '00000000000000c3', '00000000000000c1', 'q', 'Internal', 67108864,   toDateTime64('2026-05-12 10:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000004', '00000000000000c4', '00000000000000c1', 'q', 'Internal', 67108864,   toDateTime64('2026-05-12 11:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000005', '00000000000000e1', '',                 'v', 'Server',   268435456,  toDateTime64('2026-05-12 10:01:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000005', '00000000000000e2', '00000000000000e1', 'v', 'Internal', 268435456,  toDateTime64('2026-05-12 10:02:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'prod')),
    ('f1000000000000000000000000000006', '00000000000000o1', '',                 'o', 'Server',   1073741824, toDateTime64('2026-05-12 10:00:35', 9), 'Unset', '', '', '', map(), map('service.name', 'svc', 'env', 'dev'));`

// functionWindowFilter selects the spans named as their trace's root, through
// a per-trace rootName lookup. resource.env is not one of the conditions
// Tempo's metrics engine treats as intrinsic (engine_metrics.go
// allIntrinsics, which admits resource.service.name), so Tempo keeps the
// second pass and evaluates the filter rather than count every fetched span.
const functionWindowFilter = `{ rootName = name && resource.env = "prod" }`

// The log2 duration buckets of the seed's spans, in seconds: Tempo's
// Log2Bucketize of 2^26, 2^28 and 2^30 nanoseconds.
const (
	functionWindowBucket26 = 0.067108864
	functionWindowBucket28 = 0.268435456
	functionWindowBucket30 = 1.073741824
)

// functionWindowServer serves the Tempo handler over functionWindowSeed.
func functionWindowServer(t *testing.T) *httptest.Server {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, tracesDDL)
	c.Seed(t, functionWindowSeed)
	s := bareTraces()
	if s.MaxTraceDuration != time.Hour {
		t.Fatalf("the seed places b1, a4 and c4 around a one-hour maximum trace duration, the default is %s", s.MaxTraceDuration)
	}
	return serve(t, tempo.New(c, s, "v-test", nil))
}

// getFunctionWindowJSON GETs u, requires a 200 and decodes the body into out.
func getFunctionWindowJSON(t *testing.T, u string, out any) string {
	t.Helper()
	body := getOK(t, u)
	if err := json.Unmarshal([]byte(body), out); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	return body
}

// queryFunctionWindowRange runs q on /api/metrics/query_range over the
// statementWindow* request window and returns the decoded response.
func queryFunctionWindowRange(t *testing.T, srv *httptest.Server, q string) (tempo.MetricsQueryRangeResponse, string) {
	t.Helper()
	u := metricsQueryRangeURL(srv.URL, q, map[string]string{
		"start": strconv.FormatInt(int64(statementWindowStart/time.Second), 10),
		"end":   strconv.FormatInt(int64(statementWindowEnd/time.Second), 10),
		"step":  statementWindowStep.String(),
	})
	var out tempo.MetricsQueryRangeResponse
	body := getFunctionWindowJSON(t, u, &out)
	return out, body
}

// functionWindowAnchorsMs are the two anchors of the range request, start and
// end.
var functionWindowAnchorsMs = []int64{statementWindowStart.Milliseconds(), statementWindowEnd.Milliseconds()}

// seriesSamples returns s's sample values, failing unless they sit on the
// request's two anchors.
func seriesSamples(t *testing.T, s tempo.MetricsSeries, body string) []float64 {
	t.Helper()
	var anchors []int64
	var values []float64
	for _, sm := range s.Samples {
		anchors = append(anchors, sm.TimestampMs)
		values = append(values, sm.Value)
	}
	if !slices.Equal(anchors, functionWindowAnchorsMs) {
		t.Fatalf("series %v: anchors = %v, want %v: %s", s.Labels, anchors, functionWindowAnchorsMs, body)
	}
	return values
}

// labelValue returns the value of labels' key, and whether it is present.
func labelValue(labels []tempo.MetricsLabel, key string) (string, bool) {
	for _, l := range labels {
		if l.Key == key {
			return l.Value, true
		}
	}
	return "", false
}

// TestMetricsFunctionWindowHistogram_ChDB pins histogram_over_time(duration):
// each anchor counts the matching spans of its bucket by log2 duration.
func TestMetricsFunctionWindowHistogram_ChDB(t *testing.T) {
	srv := functionWindowServer(t)
	out, body := queryFunctionWindowRange(t, srv, functionWindowFilter+` | histogram_over_time(duration)`)
	// First anchor: a1 and a2 (2^26), d2 and e1 (2^28), b2 (2^30). Second:
	// b3 and c2 (2^26), c1 and e2 (2^28). Read inside the statement's span
	// alone, b2, b3 and d2 lose their roots: 2^26 [2 1], 2^28 [1 2] and no
	// 2^30 series. Counting a3, whose name is not its root's, would make the
	// first anchor's 2^30 count 2.
	want := map[float64][]float64{
		functionWindowBucket26: {2, 2},
		functionWindowBucket28: {2, 2},
		functionWindowBucket30: {1, 0},
	}
	got := map[float64][]float64{}
	for _, s := range out.Series {
		v, ok := labelValue(s.Labels, "__bucket")
		if !ok {
			t.Fatalf("series %v carries no __bucket label: %s", s.Labels, body)
		}
		bucket, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("__bucket %q: %v", v, err)
		}
		got[bucket] = seriesSamples(t, s, body)
	}
	if len(got) != len(want) {
		t.Fatalf("buckets = %v, want %v: %s", got, want, body)
	}
	for bucket, w := range want {
		if !slices.Equal(got[bucket], w) {
			t.Errorf("__bucket=%g samples = %v, want %v: %s", bucket, got[bucket], w, body)
		}
	}
}

// TestMetricsFunctionWindowQuantile_ChDB pins quantile_over_time(duration,
// .9): Tempo's Log2Quantile over each anchor's log2 duration buckets.
func TestMetricsFunctionWindowQuantile_ChDB(t *testing.T) {
	srv := functionWindowServer(t)
	out, body := queryFunctionWindowRange(t, srv, functionWindowFilter+` | quantile_over_time(duration, .9)`)
	if len(out.Series) != 1 {
		t.Fatalf("want one series, got %d: %s", len(out.Series), body)
	}
	// First anchor: five samples, 2 + 2 + 1 over the 2^26, 2^28 and 2^30
	// buckets; p90 reads ceil(4.5) = 5 of them and ends on the 2^30 bucket's
	// edge. Without b2 and d2 it would read 3 of 3 (a1, a2, e1) and end on
	// the 2^28 edge. Second anchor: four samples, 2 + 2 over the 2^26 and
	// 2^28 buckets; p90 reads ceil(3.6) = 4 and ends on the 2^28 edge. A
	// quantile that ends on a bucket's edge is that edge exactly.
	want := []float64{functionWindowBucket30, functionWindowBucket28}
	if got := seriesSamples(t, out.Series[0], body); !slices.Equal(got, want) {
		t.Errorf("samples = %v, want %v: %s", got, want, body)
	}
}

// TestMetricsFunctionWindowCompare_ChDB pins compare({ status = error }):
// the per-anchor counts of the `name` attribute among the selected and the
// baseline spans.
func TestMetricsFunctionWindowCompare_ChDB(t *testing.T) {
	srv := functionWindowServer(t)
	out, body := queryFunctionWindowRange(t, srv, functionWindowFilter+` | compare({ status = error })`)
	// The selection is b2 alone, at the first anchor. The baseline is a1 and
	// a2 ('r'), d2 ('w') and e1 ('v') at the first anchor, b3 ('k'), c1 and
	// c2 ('q') and e2 ('v') at the second. Read inside the statement's span
	// alone, b2, b3 and d2 would match nothing: no selection, and no
	// baseline 'k' or 'w'.
	type key struct{ metaType, name string }
	const totalName = "nil" // a totals series carries the attribute with the value nil
	want := map[key][]float64{
		{"selection", "k"}:             {1, 0},
		{"selection_total", totalName}: {1, 0},
		{"baseline", "r"}:              {2, 0},
		{"baseline", "w"}:              {1, 0},
		{"baseline", "v"}:              {1, 1},
		{"baseline", "k"}:              {0, 1},
		{"baseline", "q"}:              {0, 2},
		{"baseline_total", totalName}:  {4, 4},
	}
	got := map[key][]float64{}
	for _, s := range out.Series {
		metaType, _ := labelValue(s.Labels, "__meta_type")
		name, ok := labelValue(s.Labels, "name")
		if !ok {
			continue
		}
		got[key{metaType: metaType, name: name}] = seriesSamples(t, s, body)
	}
	if len(got) != len(want) {
		t.Errorf("name series = %v, want %v: %s", got, want, body)
	}
	for k, w := range want {
		if !slices.Equal(got[k], w) {
			t.Errorf("%s name=%q samples = %v, want %v: %s", k.metaType, k.name, got[k], w, body)
		}
	}
}

// TestMetricsFunctionWindowExemplars_ChDB pins the exemplar statement: the
// first anchor's one matching error span is its exemplar.
func TestMetricsFunctionWindowExemplars_ChDB(t *testing.T) {
	srv := functionWindowServer(t)
	q := `{ rootName = name && resource.env = "prod" && status = error } | count_over_time()`
	out, body := queryFunctionWindowRange(t, srv, q)
	if len(out.Series) != 1 {
		t.Fatalf("want one series, got %d: %s", len(out.Series), body)
	}
	s := out.Series[0]
	// b2 is the only error span the filter matches, and only through its
	// root b1, which lies inside the lookback.
	if got, want := seriesSamples(t, s, body), []float64{1, 0}; !slices.Equal(got, want) {
		t.Fatalf("samples = %v, want %v: %s", got, want, body)
	}
	// Tempo samples one span per trace into the exemplars, so the first
	// anchor's only matching span is its only exemplar, and the second
	// anchor, which counts no span, has none.
	if len(s.Exemplars) != 1 {
		t.Fatalf("exemplars = %+v, want b2's alone: %s", s.Exemplars, body)
	}
	ex := s.Exemplars[0]
	if ex.TraceID != "f1000000000000000000000000000002" || ex.SpanID != "00000000000000b2" {
		t.Errorf("exemplar trace %s span %s, want trace f1000000000000000000000000000002 span 00000000000000b2: %s",
			ex.TraceID, ex.SpanID, body)
	}
	// Reference Tempo stamps the exemplar with b2's start, 10:00:50; cerberus
	// stamps it with the anchor, 10:01:00 (#4651). Both lie in the first
	// anchor's bucket, which is what this window pin asserts.
	firstBucketLowerMs := (statementWindowStart - statementWindowStep).Milliseconds()
	if ex.Timestamp <= firstBucketLowerMs || ex.Timestamp > statementWindowStart.Milliseconds() {
		t.Errorf("exemplar at %d ms, want it in the first anchor's bucket (%d, %d]: %s",
			ex.Timestamp, firstBucketLowerMs, statementWindowStart.Milliseconds(), body)
	}
}

// TestMetricsFunctionWindowInstant_ChDB pins /api/metrics/query: the instant
// query counts the spans in (start, end] alone.
func TestMetricsFunctionWindowInstant_ChDB(t *testing.T) {
	srv := functionWindowServer(t)
	u := metricsQueryInstantURL(srv.URL, functionWindowFilter+` | count_over_time()`, map[string]string{
		"start": strconv.FormatInt(int64(statementWindowStart/time.Second), 10),
		"end":   strconv.FormatInt(int64(statementWindowEnd/time.Second), 10),
	})
	var out tempo.MetricsQueryInstantResponse
	body := getFunctionWindowJSON(t, u, &out)
	if len(out.Series) != 1 {
		t.Fatalf("want one series, got %d: %s", len(out.Series), body)
	}
	// b3, c1, c2 and e2 (on end). Counting e1 (on start) as well would read
	// [start, end] (5); counting (start - step, end] would add a1, a2, b2, d2
	// and e1 (9); reading the lookup inside (start, end] alone would lose b3
	// (3).
	const want = 4
	if got := out.Series[0].Value; got != want {
		t.Errorf("value = %v, want %d: %s", got, want, body)
	}
}
