//go:build integration

package chserver

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// nativeQuantileRangeBuilds are the builds the range sentinel runs on: the
// oldest LTS line cerberus supports, the newest stable line without the 26.8
// aggregator, and the line its releases are measured on.
var nativeQuantileRangeBuilds = []string{classicBuild263, classicBuild266, classicBuild268}

// The seed: nativeQuantileRangeSeries series of native histograms with
// nativeQuantileRangeBuckets positive buckets, one sample every
// nativeQuantileRangeScrape over nativeQuantileRangeSpan ending at
// classicMergeEvalTime. Bucket i of series s holds
// 1 + (nativeQuantileRangeStride*i + s) % nativeQuantileRangeSpread
// observations per sample taken so far, so each series' quantile is the same
// at every step.
const (
	nativeQuantileRangeMetric  = "native_quantile_range_exp_hist"
	nativeQuantileRangeSeries  = 1000
	nativeQuantileRangeBuckets = 160
	nativeQuantileRangeScale   = 4
	nativeQuantileRangeOffset  = -20
	nativeQuantileRangeStride  = 7
	nativeQuantileRangeSpread  = 13
	nativeQuantileRangeScrape  = 30 * time.Second
	nativeQuantileRangeSpan    = 30 * time.Minute
	nativeQuantileRangeStep    = time.Minute
)

// nativeQuantileRangePoints is the number of points of each series' answer:
// every step of the range but the first, which no sample precedes.
const nativeQuantileRangePoints = int(nativeQuantileRangeSpan / nativeQuantileRangeStep)

// nativeQuantileRangeMaxRatio bounds the served statement's peak against the
// same statement with every expression run before the series-order sort. A
// quantile whose bucket arrays cross that sort fails it: the sort then holds
// every series and step at once. Over this shape such a one-level quantile
// peaked at 1.6 times its peak before the sort on 26.3, 2.4 times on 26.6 and
// 1.4 times on 26.8, and three levels passed the 1 GiB a query is given; one
// that reduces its rows first peaks at the same size either way. A fraction
// holds one copy of the bucket arrays, which can stay within the ratio, so the
// plan is read as well.
const nativeQuantileRangeMaxRatio = 1.25

// nativeQuantileRangeLow and nativeQuantileRangeHigh are the ends of the
// seeded bucket ladder: every quantile lies between them.
var (
	nativeQuantileRangeBase = math.Exp2(math.Exp2(-nativeQuantileRangeScale))
	nativeQuantileRangeLow  = math.Pow(nativeQuantileRangeBase, nativeQuantileRangeOffset)
	nativeQuantileRangeHigh = math.Pow(nativeQuantileRangeBase, nativeQuantileRangeOffset+nativeQuantileRangeBuckets)
)

// nativeQuantileRangeShapes are the range queries the sentinel serves, how
// many output series each input series answers with, and the bounds (low,
// high] every value of the answer lies in.
var nativeQuantileRangeShapes = []struct {
	name, query string
	levels      int
	low, high   float64
}{
	{"one level", "histogram_quantile(0.99, " + nativeQuantileRangeMetric + ")", 1, nativeQuantileRangeLow, nativeQuantileRangeHigh},
	{"scaled histogram", "histogram_quantile(0.99, " + nativeQuantileRangeMetric + " * 2)", 1, nativeQuantileRangeLow, nativeQuantileRangeHigh},
	{"three levels", "histogram_quantiles(" + nativeQuantileRangeMetric + `, "q", 0.5, 0.9, 0.99)`, 3, nativeQuantileRangeLow, nativeQuantileRangeHigh},
	{"fraction", "histogram_fraction(0.1, 2, " + nativeQuantileRangeMetric + ")", 1, 0, 1},
}

// TestNativeQuantileRange_PeakBelowTheSort serves range quantiles and a
// fraction over many wide native histograms through the production handler,
// under the memory cap a query is given by default, and requires the answer.
// It then runs each dispatched statement again with nothing lifted above the
// series-order sort: the served statement must peak at no more than
// nativeQuantileRangeMaxRatio times that, and its plan must sort no bucket
// array, so the sort carries the answer's rows and not the histograms.
func TestNativeQuantileRange_PeakBelowTheSort(t *testing.T) {
	for _, image := range nativeQuantileRangeBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", s.image, err)
			}
			seedNativeQuantileRange(ctx, t, s)
			mux := classicMergeMux(ctx, t, s, "auto")
			for _, shape := range nativeQuantileRangeShapes {
				t.Run(shape.name, func(t *testing.T) {
					qid := fmt.Sprintf("native-quantile-range-%s-%s-%d", strings.ReplaceAll(shape.name, " ", "-"), s.version, time.Now().UnixNano())
					code, body := serveNativeQuantileRange(chclient.WithQueryID(ctx, qid), mux, shape.query)
					series := shape.levels * nativeQuantileRangeSeries
					assertNativeQuantileRangeAnswer(t, s, code, body, series, shape.low, shape.high)
					served := s.classicKernelBlockRecord(ctx, t, qid)

					s.assertSortCarriesNoBucketArray(ctx, t, served)

					replayed, belowSort := s.classicReplay(ctx, t, served, qid+"-below-sort", classicKernelSortSetting, classicKernelBelowSort)
					if want := series * nativeQuantileRangePoints; replayed != want {
						t.Fatalf("%s: the statement run before the sort returned %d rows; want %d", s.version, replayed, want)
					}
					t.Logf("%s: peak %d bytes served, %d run before the sort", s.version, served.peak, belowSort.peak)
					if float64(served.peak) > nativeQuantileRangeMaxRatio*float64(belowSort.peak) {
						t.Fatalf("%s: the served statement peaked at %d bytes against %d run before the sort; want at most %vx",
							s.version, served.peak, belowSort.peak, nativeQuantileRangeMaxRatio)
					}
				})
			}
		})
	}
}

// bucketArray matches the type of a histogram's bucket array in a sort's
// header: the table's own counts, or the Float64 ones of a histogram the query
// computed. bucketArrayWindows matches a fraction's fixed-size windows of them,
// which a sort may carry.
var (
	bucketArray        = regexp.MustCompile(`Array\((UInt64|Float64)\)`)
	bucketArrayWindows = regexp.MustCompile(`Array\(Array\((UInt64|Float64)\)\)`)
)

// assertSortCarriesNoBucketArray plans run's statement under its own settings
// and fails if a sort's input holds a histogram's bucket array, on its own or
// inside a tuple.
func (s *server) assertSortCarriesNoBucketArray(ctx context.Context, t *testing.T, run classicKernelBlockRun) {
	t.Helper()
	settings := clickhouse.Settings{}
	for name, v := range run.settings {
		settings[name] = v
	}
	var plan string
	if err := s.admin.Conn().QueryRow(clickhouse.Context(ctx, clickhouse.WithSettings(settings)),
		"EXPLAIN PLAN json = 1, header = 1 "+run.statement).Scan(&plan); err != nil {
		t.Fatalf("%s: explain the served statement: %v", s.version, err)
	}
	type step struct {
		Node   string `json:"Node Type"`
		Header []struct{ Name, Type string }
		Plans  []step
	}
	var roots []struct{ Plan step }
	decodeJSON(t, plan, &roots)
	sorts := 0
	var walk func(step)
	walk = func(n step) {
		if n.Node == "Sorting" {
			sorts++
			for _, column := range n.Header {
				if bucketArray.MatchString(bucketArrayWindows.ReplaceAllString(column.Type, "")) {
					t.Errorf("%s: the sort carries %s %s; want no bucket array above the value", s.version, column.Name, column.Type)
				}
			}
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	for _, root := range roots {
		walk(root.Plan)
	}
	if sorts == 0 {
		t.Fatalf("%s: the served statement's plan has no sort", s.version)
	}
}

// seedNativeQuantileRange inserts the seed.
func seedNativeQuantileRange(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	samples := int(nativeQuantileRangeSpan / nativeQuantileRangeScrape)
	s.exec(ctx, t, fmt.Sprintf(`INSERT INTO otel_metrics_exponential_histogram
    (MetricName, Attributes, TimeUnix, Count, Sum, Scale, ZeroCount, PositiveOffset, PositiveBucketCounts, NegativeOffset, NegativeBucketCounts, AggregationTemporality)
SELECT '%s', map('svc', toString(series)), toDateTime64('%s', 9) - toIntervalSecond((%d - sample) * %d),
  arraySum(buckets), arraySum(buckets), %d, 0, %d, buckets, 0, [], 2
FROM (
  SELECT intDiv(number, %d) AS series, number %% %d + 1 AS sample,
    arrayMap(i -> toUInt64(sample * (1 + (i * %d + series) %% %d)), range(%d)) AS buckets
  FROM numbers(%d))`,
		nativeQuantileRangeMetric, classicMergeEvalTime.Format("2006-01-02 15:04:05"), samples, int(nativeQuantileRangeScrape/time.Second),
		nativeQuantileRangeScale, nativeQuantileRangeOffset,
		samples, samples,
		nativeQuantileRangeStride, nativeQuantileRangeSpread, nativeQuantileRangeBuckets,
		nativeQuantileRangeSeries*samples))
}

// serveNativeQuantileRange issues query across nativeQuantileRangeSpan ending
// at classicMergeEvalTime and returns the status and body.
func serveNativeQuantileRange(ctx context.Context, mux http.Handler, query string) (int, string) {
	params := url.Values{
		"query": {query},
		"start": {strconv.FormatInt(classicMergeEvalTime.Add(-nativeQuantileRangeSpan).Unix(), 10)},
		"end":   {strconv.FormatInt(classicMergeEvalTime.Unix(), 10)},
		"step":  {strconv.Itoa(int(nativeQuantileRangeStep / time.Second))},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?"+params.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// assertNativeQuantileRangeAnswer checks the answer holds series series of
// nativeQuantileRangePoints points, each series at one value inside
// (low, high]: the seed grows every bucket of a series in proportion.
func assertNativeQuantileRangeAnswer(t *testing.T, s *server, code int, body string, series int, low, high float64) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("%s: HTTP %d: %s; want it answered", s.version, code, body)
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
	if len(resp.Data.Result) != series {
		t.Fatalf("%s: %d series in the answer; want %d", s.version, len(resp.Data.Result), series)
	}
	for _, r := range resp.Data.Result {
		if len(r.Values) != nativeQuantileRangePoints {
			t.Fatalf("%s: series %v answered %d points; want %d", s.version, r.Metric, len(r.Values), nativeQuantileRangePoints)
		}
		first, _ := r.Values[0][1].(string)
		got, err := strconv.ParseFloat(first, 64)
		if err != nil || got <= low || got > high {
			t.Fatalf("%s: series %v answered %q; want a value in (%v, %v]", s.version, r.Metric, first, low, high)
		}
		for _, v := range r.Values {
			raw, _ := v[1].(string)
			at, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.Abs(at-got) > classicWindowMedianTolerance*got {
				t.Fatalf("%s: series %v answered %q at %v and %q at its first step; want one value", s.version, r.Metric, raw, v[0], first)
			}
		}
	}
}
