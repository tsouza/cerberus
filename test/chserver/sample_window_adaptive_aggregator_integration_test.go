//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The seed: windowSeries series per metric with a sample every
// windowSampleGap, windowSamples of them, each series carrying labels of a
// pod's usual width. The series outnumber the 16384 keys at which ClickHouse's
// adaptive aggregator freezes a thread's table, so most rows belong to a key
// the frozen tables do not hold.
const (
	windowSeries    = 40_000
	windowSamples   = 40
	windowSampleGap = 15 * time.Second
	windowRoutes    = 20
)

// windowEnd is the seed's last sample and the end of every request.
var windowEnd = time.Date(2026, time.May, 14, 11, 0, 0, 0, time.UTC)

// windowRequests are the requests whose per-series windows ClickHouse
// reduces: a counter rate, a gauge lookback, a classic histogram's quantile
// and an over-time window over a range, and a gauge lookback at an instant.
var windowRequests = map[string]windowRequest{
	"rate":                   {query: `sum by (route) (rate(window_requests_total[5m]))`},
	"gauge lookback":         {query: `sum by (route) (window_gauge)`, keyedByName: true},
	"avg_over_time":          {query: `sum by (route) (avg_over_time(window_gauge[5m]))`},
	"classic quantile":       {query: `histogram_quantile(0.95, sum by (route, le) (rate(window_duration_bucket[5m])))`},
	"instant gauge lookback": {query: `sum by (route) (window_gauge)`, instant: true, keyedByName: true},
}

// windowRequest is one PromQL request ending at windowEnd: a query_range of
// windowRangeSteps minutes at a one-minute step, or an instant query.
type windowRequest struct {
	query   string
	instant bool
	// keyedByName: the window groups by the metric name as a LowCardinality,
	// a key the adaptive aggregator does not take, so it stages nothing with
	// the aggregator on.
	keyedByName bool
}

const windowRangeSteps = 4

// path is the request's path and parameters.
func (r windowRequest) path() string {
	end := strconv.FormatInt(windowEnd.Unix(), 10)
	if r.instant {
		return "/api/v1/query?" + url.Values{"query": {r.query}, "time": {end}}.Encode()
	}
	return "/api/v1/query_range?" + url.Values{
		"query": {r.query},
		"start": {strconv.FormatInt(windowEnd.Add(-windowRangeSteps*time.Minute).Unix(), 10)},
		"end":   {end},
		"step":  {"60"},
	}.Encode()
}

// TestSampleWindowsSkipTheAdaptiveAggregator serves each windowRequests query
// on a server whose adaptive aggregator is on by default, as cerberus does
// and with the histogram_adaptive_aggregator_off rule switched off. The
// adaptive aggregator stages a copy of every row, labels included, whose
// series a thread's frozen table does not hold, and keeps it until the merge;
// the request cerberus sends stages none, and answers the same. A window keyed
// by the name ([windowRequest.keyedByName]) stages none in either: a statement
// that keeps the aggregator for the groups above one relies on that.
//
// The staged bytes are asserted and the peak memory is not, because the peak
// also depends on how ClickHouse splits the rows between its two threads. The
// samples a window collects fill an arena per thread that grows by doubling,
// so on a busy host the thread that reads more rows can take one more 128 MiB
// chunk: avg_over_time then peaks at about 437 MB instead of 304 MB, against
// 455 MB with the adaptive aggregator on.
//
// ClickHouse remembers the group count of a statement it has run and skips
// the adaptive path the next time. A dashboard refresh moves the window, so
// its statement is new each time; the runs switch those statistics off to
// measure that request.
//
// The stock collector exporter stores the metric name as a String, where
// cerberus's own tables store a LowCardinality. stringNamedRequests serves the
// lookbacks over such a table.
func TestSampleWindowsSkipTheAdaptiveAggregator(t *testing.T) {
	ctx := context.Background()
	s := startServer(ctx, t, classicBuild268)
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Capability: chopt.CapabilityAvailable}, s.version)
	if err != nil {
		t.Fatalf("resolve auto on %s: %v", s.version, err)
	}
	seedSampleWindows(ctx, t, s)

	rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
	mux := func(adaptiveOff bool) http.Handler {
		armRules := rules
		armRules.HistogramAdaptiveAggregatorOff = adaptiveOff
		h := prom.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelMetrics(), nil)
		h.Lowerers = choptwire.RangeLowerers(set)
		h.Engine.SetSettings(armRules)
		m := http.NewServeMux()
		h.Mount(m)
		return m
	}
	served, adaptive := mux(rules.HistogramAdaptiveAggregatorOff), mux(false)

	serve := func(t *testing.T, request windowRequest) {
		t.Helper()
		query := request.query
		got, want := s.runSampleWindow(ctx, t, served, request), s.runSampleWindow(ctx, t, adaptive, request)
		t.Logf("%s: %s stages %d bytes; with the adaptive aggregator %d", s.version, query, got.staged, want.staged)
		if request.keyedByName {
			if want.staged != 0 {
				t.Errorf("with the adaptive aggregator %s staged %d bytes; want none", query, want.staged)
			}
		} else if want.staged == 0 {
			t.Fatalf("the adaptive aggregator staged nothing for %s, so the comparison measures nothing", query)
		}
		if got.staged != 0 {
			t.Errorf("%s staged %d bytes in the adaptive aggregator; want none", query, got.staged)
		}
		if len(want.answer) != windowRoutes || !reflect.DeepEqual(got.answer, want.answer) {
			t.Errorf("%s answers %v; with the adaptive aggregator %v; want the same %d routes", query, got.answer, want.answer, windowRoutes)
		}
	}
	for name, request := range windowRequests {
		t.Run(name, func(t *testing.T) { serve(t, request) })
	}

	storeStringNamedGauge(ctx, t, s)
	for name, request := range stringNamedRequests {
		t.Run(name, func(t *testing.T) { serve(t, request) })
	}
}

// sampleWindowRun is the bytes one request staged in the adaptive aggregator,
// and its answer: the values of each route rounded to nine significant digits,
// since the order rows reach a float sum moves the last ones.
type sampleWindowRun struct {
	staged uint64
	answer map[string][]string
}

// runSampleWindow serves request through mux.
func (s *server) runSampleWindow(ctx context.Context, t *testing.T, mux http.Handler, request windowRequest) sampleWindowRun {
	t.Helper()
	qid := "sample-window-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	runCtx := chclient.WithQuerySetting(chclient.WithQueryID(ctx, qid), "collect_hash_table_stats_during_aggregation", 0)
	var body struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  *[2]any           `json:"value"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	serveJSON(runCtx, t, mux, request.path(), &body)
	run := sampleWindowRun{answer: map[string][]string{}}
	for _, series := range body.Data.Result {
		values := series.Values
		if series.Value != nil {
			values = append(values, *series.Value)
		}
		for _, v := range values {
			raw, _ := v[1].(string)
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				t.Fatalf("%s answered %v: %v", request.query, v, err)
			}
			run.answer[series.Metric["route"]] = append(run.answer[series.Metric["route"]], fmt.Sprintf("%v=%.9g", v[0], value))
		}
	}
	s.flushLogs(ctx, t)
	run.staged = s.profileEvent(ctx, t, qid, "AdaptiveAggregationStagedBytes")
	return run
}

// seedSampleWindows creates the metrics tables and fills one counter, one
// gauge and one classic histogram.
func seedSampleWindows(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("apply the metrics schema: %v", err)
	}
	labels := fmt.Sprintf(`map('route', concat('/route/', toString(intDiv(number, %[1]d) %% %[2]d)), `+
		`'pod', concat('checkout-7d9f8c6b5-', toString(intDiv(number, %[1]d))), `+
		`'container', 'checkout', 'k8s.namespace.name', 'production-eu-west-1', 'k8s.node.name', concat('ip-10-0-', toString(intDiv(number, %[1]d) %% 200), '.internal'))`,
		windowSamples, windowRoutes)
	at := fmt.Sprintf(`toDateTime64(%d, 9) - toIntervalSecond((number %% %d) * %d)`, windowEnd.Unix(), windowSamples, int(windowSampleGap.Seconds()))
	count := fmt.Sprintf(`(%d - number %% %d)`, windowSamples, windowSamples)
	rows := fmt.Sprintf(` FROM numbers(%d)`, windowSeries*windowSamples)
	s.exec(ctx, t, `INSERT INTO otel_metrics_sum (MetricName, Attributes, TimeUnix, Value, AggregationTemporality, IsMonotonic) `+
		`SELECT 'window_requests_total', `+labels+`, `+at+`, `+count+`, 2, true`+rows)
	s.exec(ctx, t, `INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) `+
		`SELECT 'window_gauge', `+labels+`, `+at+`, `+count+rows)
	s.exec(ctx, t, `INSERT INTO otel_metrics_histogram (MetricName, Attributes, TimeUnix, Count, BucketCounts, ExplicitBounds, AggregationTemporality) `+
		`SELECT 'window_duration', `+labels+`, `+at+`, 3 * `+count+`, [`+count+`, `+count+`, `+count+`], [1, 2], 2`+rows)
}

// stringNamedGauge is a gauge whose name has one stored spelling, so a lookback
// groups by the stored column rather than by a constant.
const stringNamedGauge = "windowgauge"

// stringNamedRequests are the lookbacks of [windowRequests] over
// stringNamedGauge. A range query's grid reads the name as a LowCardinality; an
// instant one groups by the String, and the setting keeps its rows unstaged.
var stringNamedRequests = map[string]windowRequest{
	"gauge lookback over a String name":         {query: `sum by (route) (` + stringNamedGauge + `)`, keyedByName: true},
	"instant gauge lookback over a String name": {query: `sum by (route) (` + stringNamedGauge + `)`, instant: true},
}

// storeStringNamedGauge replaces the gauge and sum tables, which one selector
// reads together, by copies whose MetricName column is a String, the type the
// stock collector exporter creates it with. The gauge's samples take the name
// stringNamedGauge.
func storeStringNamedGauge(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	for table, name := range map[string]string{
		"otel_metrics_gauge": `'` + stringNamedGauge + `'`,
		"otel_metrics_sum":   `CAST(MetricName AS String)`,
	} {
		stock := table + "_string_name"
		s.exec(ctx, t, `CREATE TABLE `+stock+` ENGINE = MergeTree ORDER BY (ServiceName, MetricName, Attributes, TimeUnix) `+
			`AS SELECT * REPLACE (`+name+` AS MetricName) FROM `+table)
		s.exec(ctx, t, `EXCHANGE TABLES `+table+` AND `+stock)
		s.exec(ctx, t, `DROP TABLE `+stock)
	}
}
