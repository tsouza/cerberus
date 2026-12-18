package nightly

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/spec"
)

// standInSampleStep is the stand-in's sample interval, the real sample's
// scrape interval.
const standInSampleStep = 15 * time.Second

// standInCapture bounds the stand-in's samples: the real sample's captured
// span on 2026-08-18, which every sentinel window lies inside.
var (
	standInCaptureStart = time.Date(2026, 8, 18, 9, 0, 0, 0, time.UTC)
	standInCaptureEnd   = time.Date(2026, 8, 18, 13, 30, 0, 0, time.UTC)
)

// standInRouteShare is the share of the stand-in's histogram series on
// scrubbedHistogramRoute, one series in standInRouteShare carrying another
// route: the classic range sentinels select most of the histogram, as they
// select its busiest route in the real sample.
const standInRouteShare = 4

// standInBounds are the stand-in histogram's explicit bucket bounds, the
// Prometheus client's default ones.
var standInBounds = []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10"}

// standInMeanObservation is the stand-in histogram's Sum over its Count: every
// series' observations average this many seconds.
const standInMeanObservation = "0.1"

// SeedStandIn writes a synthetic stand-in for the real sample into the
// metrics tables conn's database holds: the same metric names, the label
// keys and the scrubbed values the sentinels select on, over the same
// captured span, with series series per metric and one sample every
// standInSampleStep. It lets a run without the LFS sample, such as the
// latency gate, issue every sentinel's request against data its selectors
// match. It returns the rows written.
func SeedStandIn(ctx context.Context, conn driver.Conn, series int) (uint64, error) {
	for _, stmt := range standInStatements(series) {
		if err := conn.Exec(ctx, stmt); err != nil {
			return 0, fmt.Errorf("seed the nightly stand-in: %w", err)
		}
	}
	var rows uint64
	if err := conn.QueryRow(ctx, standInCountSQL()).Scan(&rows); err != nil {
		return 0, fmt.Errorf("count the nightly stand-in: %w", err)
	}
	return rows, nil
}

// standInStatements are the statements SeedStandIn runs for series series
// per metric.
func standInStatements(series int) []string {
	samples := int(standInCaptureEnd.Sub(standInCaptureStart)/standInSampleStep) + 1
	start := standInCaptureStart.Format(time.DateTime)
	step := int(standInSampleStep / time.Second)
	bounds := "[" + strings.Join(standInBounds, ", ") + "]"
	// One bucket per bound, and the +Inf bucket past the last.
	buckets := len(standInBounds) + 1
	stmts := []string{
		fmt.Sprintf(`INSERT INTO otel_metrics_histogram
  (MetricName, Attributes, StartTimeUnix, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds, AggregationTemporality)
SELECT '%s',
  map('app_id', concat('app-', toString(s %% 7)),
      'http_route', if(s %% %d = 0, concat('route-', toString(s)), '%s'),
      'k8s_namespace_name', 'namespace-0', 'k8s_pod_name', concat('pod-', toString(s)),
      'method', if(s %% 9 = 0, 'method-1', 'method-0'), 'service', 'service-0'),
  toDateTime64('%s', 9), toDateTime64('%s', 9) + toIntervalSecond(%d * t),
  arraySum(bc), toFloat64(arraySum(bc)) * %s, bc, %s, %d
FROM (SELECT s, t, arrayMap(i -> toUInt64(((s * 7 + i * 3) %% 11 + 1) * (t + 1)), range(%d)) AS bc
      FROM (SELECT number AS s FROM numbers(%d)) AS a CROSS JOIN (SELECT number AS t FROM numbers(%d)) AS b)`,
			histogramMetric, standInRouteShare, scrubbedHistogramRoute, start, start, step, standInMeanObservation, bounds, schema.AggregationTemporalityCumulative, buckets, series, samples),
		fmt.Sprintf(`INSERT INTO otel_metrics_sum
  (MetricName, Attributes, StartTimeUnix, TimeUnix, Value, AggregationTemporality, IsMonotonic)
SELECT '%s',
  map('app_id', concat('app-', toString(s %% 7)), 'http_route', concat('route-', toString(s %% 13)),
      'k8s_namespace_name', concat('namespace-', toString(s %% 5)), 'k8s_pod_name', concat('pod-', toString(s)),
      'method', if(s %% 3 = 0, '%s', 'method-0'), 'service', 'service-0',
      'status_class', if(s %% 10 = 0, '%s', 'status-0')),
  toDateTime64('%s', 9), toDateTime64('%s', 9) + toIntervalSecond(%d * t),
  toFloat64((s %% 17 + 1) * (t + 1)), %d, true
FROM (SELECT number AS s FROM numbers(%d)) AS a CROSS JOIN (SELECT number AS t FROM numbers(%d)) AS b`,
			sumMetric, scrubbedMethod, scrubbedRareStatusClass, start, start, step, schema.AggregationTemporalityCumulative, series, samples),
		fmt.Sprintf(`INSERT INTO otel_metrics_gauge
  (MetricName, Attributes, StartTimeUnix, TimeUnix, Value)
SELECT '%s',
  map('k8s_namespace_name', concat('namespace-', toString(s %% 5)), 'k8s_pod_name', concat('pod-', toString(s)),
      'namespace', concat('namespace-', toString(s %% 5)), 'pod', concat('pod-', toString(s)),
      'reason', concat('reason-', toString(s %% 4)), 'uid', concat('uid-', toString(s))),
  toDateTime64('%s', 9), toDateTime64('%s', 9) + toIntervalSecond(%d * t), toFloat64((s + t) %% 2)
FROM (SELECT number AS s FROM numbers(%d)) AS a CROSS JOIN (SELECT number AS t FROM numbers(%d)) AS b`,
			gaugeMetric, start, start, step, series, samples),
		nativeHistogramDerivationSQL(),
	}
	return stmts
}

// standInCountSQL counts the rows of every stand-in metric.
func standInCountSQL() string {
	return fmt.Sprintf(`SELECT
  (SELECT count() FROM otel_metrics_histogram WHERE MetricName IN ('%s')) +
  (SELECT count() FROM otel_metrics_sum WHERE MetricName = '%s') +
  (SELECT count() FROM otel_metrics_gauge WHERE MetricName = '%s') +
  (SELECT count() FROM otel_metrics_exponential_histogram WHERE MetricName = '%s')`,
		histogramMetric, sumMetric, gaugeMetric, nativeHistogramMetric)
}

// Request is the path and the query-string parameters the sentinel's request
// carries: the sentinel's own window, or the sample's shared one, as an
// instant query at its end when the window is a single instant.
func (s Sentinel) Request() (path string, params url.Values) {
	start, end, step := sampleWindowStart, sampleWindowEnd, sentinelStep
	if !s.WindowStart.IsZero() {
		start, end, step = s.WindowStart, s.WindowEnd, s.Step
	}
	params = s.Params(start, end)
	if start.Equal(end) {
		params.Set("time", spec.FormatPromTime(end))
	} else {
		params.Set("start", spec.FormatPromTime(start))
		params.Set("end", spec.FormatPromTime(end))
		params.Set("step", step.String())
	}
	return s.Path, params
}
