//go:build integration

package chserver

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The seed of the range window-fold probe: classicWindowFoldSeries series of
// the classicKernelBlockBounds-bound layout at a classicRangeStep scrape over
// the hour before classicMergeEvalTime — 720,000 rows. Series s carries
// method classicWindowFoldMethods[s % len] and svc=s; bucket i of its k-th
// newest sample counts (classicRangeSamples - k) * classicKernelBlockIncrement(s, i).
const classicWindowFoldSeries = 3_000

// classicWindowFoldMethods are the method label's values, one per series in
// turn.
var classicWindowFoldMethods = []string{"GET", "POST", "PUT", "DELETE"}

// classicWindowFoldProbe is one range quantile over a windowed bucket fold
// and the number of series it answers.
type classicWindowFoldProbe struct {
	name   string
	query  string
	series int
}

// classicWindowFoldProbes are the two range shapes of #4524. Over the seed,
// every window of a series holds the same bucket proportions, so the mean and
// the maximum of each rung both leave the series' quantile at
// classicKernelBlockQuantile(s) at every step.
func classicWindowFoldProbes(metric string) []classicWindowFoldProbe {
	window := int(classicWindowRange / time.Second)
	return []classicWindowFoldProbe{
		{
			name:   "avg_over_time",
			query:  fmt.Sprintf("histogram_quantile(%v, avg_over_time(%s_bucket[%ds]))", classicRangeQuantile, metric, window),
			series: classicWindowFoldSeries,
		},
		{
			name:   "max_over_time",
			query:  fmt.Sprintf(`histogram_quantile(%v, max_over_time(%s_bucket{method="GET"}[%ds]))`, classicRangeQuantile, metric, window),
			series: classicWindowFoldSeries / len(classicWindowFoldMethods),
		},
	}
}

// TestClassicBucketRange_WindowFoldAtIssueScale serves the range quantiles
// `histogram_quantile(0.9, avg_over_time(<bucket>[5m]))` and
// `histogram_quantile(0.9, max_over_time(<bucket>{method="GET"}[5m]))` over
// one hour at a one-minute step through the production handler under the
// 1 GiB query memory cap, on 26.3 and 26.8, from a server whose default
// profile runs a statement on sixteen threads. Both must answer every series
// at every step with the quantile the seed implies (#4524).
func TestClassicBucketRange_WindowFoldAtIssueScale(t *testing.T) {
	for _, image := range classicKernelBlockBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image, classicServerThreadsConfig())
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", s.image, err)
			}
			metric := seedClassicWindowFold(ctx, t, s)
			mux := classicMergeMux(ctx, t, s, "auto")
			for _, probe := range classicWindowFoldProbes(metric) {
				t.Run(probe.name, func(t *testing.T) {
					qid := fmt.Sprintf("classic-window-fold-%s-%s-%d", s.version, probe.name, time.Now().UnixNano())
					code, body := serveClassicWindowFold(chclient.WithQueryID(ctx, qid), mux, probe.query)
					assertClassicWindowFoldAnswer(t, s, probe, code, body)
					t.Logf("%s: %s peaked at %d bytes", s.version, probe.name, s.classicKernelBlockRecord(ctx, t, qid).peak)
				})
			}
		})
	}
}

// seedClassicWindowFold inserts the seed under its own metric name and
// returns that name.
func seedClassicWindowFold(ctx context.Context, t *testing.T, s *server) string {
	t.Helper()
	metric := fmt.Sprintf("classic_window_fold_%d_%d", classicWindowFoldSeries, classicKernelBlockBounds)
	s.exec(ctx, t, fmt.Sprintf(`INSERT INTO otel_metrics_histogram (MetricName, Attributes, TimeUnix, BucketCounts, ExplicitBounds)
SELECT '%s', map('svc', toString(intDiv(number, %d)), 'method', ['%s', '%s', '%s', '%s'][1 + intDiv(number, %d) %% %d]),
  toDateTime64('%s', 9) - toIntervalMillisecond((number %% %d) * %d),
  arrayMap(i -> toUInt64((%d - (number %% %d)) * (1 + (intDiv(number, %d) + i) %% %d)), range(%d)),
  arrayMap(j -> toFloat64(j), range(1, %d))
FROM numbers(%d)`,
		metric, classicRangeSamples,
		classicWindowFoldMethods[0], classicWindowFoldMethods[1], classicWindowFoldMethods[2], classicWindowFoldMethods[3],
		classicRangeSamples, len(classicWindowFoldMethods),
		classicMergeEvalTime.Format("2006-01-02 15:04:05"), classicRangeSamples, classicRangeStep.Milliseconds(),
		classicRangeSamples, classicRangeSamples, classicRangeSamples, classicKernelBlockSpread, classicKernelBlockBounds+1,
		classicKernelBlockBounds+1,
		classicWindowFoldSeries*classicRangeSamples))
	return metric
}

// serveClassicWindowFold issues query as a range query across
// classicRangeSpan ending at classicMergeEvalTime, stepping by
// classicKernelBlockStep, and returns the status and body.
func serveClassicWindowFold(ctx context.Context, mux http.Handler, query string) (int, string) {
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatInt(classicMergeEvalTime.Add(-classicRangeSpan).Unix(), 10))
	params.Set("end", strconv.FormatInt(classicMergeEvalTime.Unix(), 10))
	params.Set("step", strconv.Itoa(int(classicKernelBlockStep/time.Second)))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?"+params.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// assertClassicWindowFoldAnswer checks probe answered probe.series series,
// each of the method the probe selects, at classicKernelBlockPoints points,
// each at the quantile classicKernelBlockQuantile gives its series.
func assertClassicWindowFoldAnswer(t *testing.T, s *server, probe classicWindowFoldProbe, code int, body string) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("%s: %s: HTTP %d: %s; want the quantile answered", s.version, probe.name, code, body)
	}
	var resp struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	decodeJSON(t, body, &resp)
	if len(resp.Data.Result) != probe.series {
		t.Fatalf("%s: %s: %d series in the answer; want %d", s.version, probe.name, len(resp.Data.Result), probe.series)
	}
	for _, series := range resp.Data.Result {
		id, err := strconv.Atoi(series.Metric["svc"])
		if err != nil {
			t.Fatalf("%s: %s: series %v carries no numeric svc label", s.version, probe.name, series.Metric)
		}
		if want := classicWindowFoldMethods[id%len(classicWindowFoldMethods)]; series.Metric["method"] != want {
			t.Fatalf("%s: %s: series %d carries method %q; want %q", s.version, probe.name, id, series.Metric["method"], want)
		}
		want := classicKernelBlockQuantile(id)
		if len(series.Values) != classicKernelBlockPoints {
			t.Fatalf("%s: %s: series %d answered %d points; want %d", s.version, probe.name, id, len(series.Values), classicKernelBlockPoints)
		}
		for _, v := range series.Values {
			raw, _ := v[1].(string)
			got, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.Abs(got-want) > classicWindowMedianTolerance {
				t.Fatalf("%s: %s: series %d answered %q at %v; want %v", s.version, probe.name, id, raw, v[0], want)
			}
		}
	}
}
