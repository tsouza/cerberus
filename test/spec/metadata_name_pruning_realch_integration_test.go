//go:build integration

// metadata_name_pruning_realch_integration_test.go — real-ClickHouse perf
// sentinel for the Prometheus metadata endpoints' `__name__` matchers.
//
// /api/v1/labels, /api/v1/series and /api/v1/label/<name>/values with
// `start`/`end` and `match[]`, as Grafana Metrics Drilldown sends them, must
// read only the rows of the metric names their matchers select: the
// MetricName primary key prunes the scan by a pinned name's candidate list,
// and by the set of stored names a regex `__name__` matcher accepts, which
// ClickHouse resolves first from the max(TimeUnix) aggregating projections.
// A regex tested row by row prunes nothing and reads the window's every row.
//
// The sentinel seeds the cerberus metrics schema (the curated projections
// included) with many metric names, issues each endpoint and matcher shape
// through a real prom.Handler, and reads each request's own rows read,
// peak memory and projections back from system.query_log. The statement
// that enumerates the histogram base names a bare name or a regex is
// classified against is counted apart (histogramEnumerationMarker). It runs on the
// minimum supported ClickHouse line, the line the issue reporting the
// unpruned scan ran.
//
// Run locally with:
//
//	go test -tags=integration -count=1 -run TestMetadataEndpoints_RealClickHouse ./test/spec/...
package spec_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// namePruningCHImage is the minimum supported ClickHouse line's pinned build
// (the Justfile's CH_MIN_SUPPORTED_IMAGE).
const namePruningCHImage = "clickhouse/clickhouse-server:26.3.17.56-alpine"

// The seed: namePruningNames filler names per table, namePruningRowsPerName
// rows each, and the target families the matchers select, which hold
// namePruningRowsPerName rows per name too. The targets are under 1% of the
// window's rows.
const (
	namePruningNames       = 600
	namePruningRowsPerName = 500
	namePruningTargetJob   = "target"
)

// minNamePruneFactor is how many times fewer rows than the window holds a
// request whose matchers select the target families must read. The targets
// and the per-part projection rows the resolution reads come to a few
// percent of the window; a matcher tested row by row reads all of it.
const minNamePruneFactor = 10

// namePruningProjections are the aggregating projections a regex `__name__`
// resolution reads the stored names from.
var namePruningProjections = []string{"proj_metric_metadata", "proj_series"}

// namePruningCase is one endpoint and matcher shape.
type namePruningCase struct {
	name     string
	matchers []string
	// regex is true when a matcher is a regex `__name__` matcher, whose
	// names are resolved from a projection.
	regex bool
	// jobs are the `job` values of the selected series.
	jobs []string
}

var namePruningCases = []namePruningCase{
	{name: "exact", matchers: []string{`{__name__="fleeting_provisioner_instances"}`}, jobs: []string{namePruningTargetJob}},
	{name: "regex", matchers: []string{`{__name__=~".*fleeting_provisioner_instances.*"}`}, regex: true, jobs: []string{namePruningTargetJob, "target_sum"}},
	{name: "regex_dotted", matchers: []string{`{__name__=~"fleeting_provisioner_capacity"}`}, regex: true, jobs: []string{"target_dotted"}},
	{name: "regex_literal_set", matchers: []string{`{__name__=~"fleeting_provisioner_instances|fleeting_provisioner_capacity"}`}, regex: true, jobs: []string{namePruningTargetJob, "target_dotted"}},
	{name: "regex_with_label", matchers: []string{`{__name__=~"fleeting.*", job="target_sum"}`}, regex: true, jobs: []string{"target_sum"}},
	{name: "regex_histogram", matchers: []string{`{__name__=~"fleeting_latency_seconds_.*"}`}, regex: true, jobs: []string{"target_histogram"}},
	{
		name:     "several",
		matchers: []string{`{__name__="fleeting_provisioner_instances"}`, `{__name__=~"fleeting_latency.*"}`},
		regex:    true,
		jobs:     []string{namePruningTargetJob, "target_histogram"},
	},
}

// namePruningEndpoints are the matched metadata endpoints.
var namePruningEndpoints = []string{"/api/v1/labels", "/api/v1/series", "/api/v1/label/job/values"}

// histogramEnumerationMarker is in the text of the statement that
// enumerates the histogram base names a matcher fan-out classifies names
// against, and in no other statement a request issues. That statement
// answers which families have a sample in the window exactly, reading the
// histogram table's MetricName and TimeUnix within the window's parts, and
// is held apart from the matched scans.
const histogramEnumerationMarker = "`MetricName` AS `value` FROM `otel_metrics_histogram`"

// resolutionMarker is in the text of every statement that resolves regex
// `__name__` matchers to stored names.
const resolutionMarker = "indexHint("

// queryStats is one request's record in system.query_log, summed over its
// statements.
type queryStats struct {
	// scanRows are the rows the request's statements read, the histogram
	// base enumeration aside.
	scanRows uint64
	// enumerationRows are the rows the histogram base enumeration read.
	enumerationRows uint64
	memory          int64
	// projections are the projections the name-resolving statements read.
	projections []string
}

func TestMetadataEndpoints_RealClickHouse_NameMatchersPruneOnMetricName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")

	container, err := tcclickhouse.Run(
		ctx, namePruningCHImage,
		tcclickhouse.WithUsername("cerberus"),
		tcclickhouse.WithPassword("cerberus"),
		tcclickhouse.WithDatabase("default"),
	)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(ctx) })
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	port, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	client, err := chclient.New(chclient.Config{
		Addr:     host + ":" + port.Port(),
		Database: "default",
		Username: "cerberus",
		Password: "cerberus",
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := ddl.Apply(ctx, client.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("apply metrics DDL: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	seedStart := now.Add(-time.Hour)
	seeded := seedNamePruning(ctx, t, client, seedStart, now.Add(-time.Minute))

	mux := http.NewServeMux()
	prom.New(client, schema.DefaultOTelMetrics(), nil).Mount(mux)

	// A window that ends in the past, and one ending after now, as Grafana
	// sends a relative range: the histogram enumeration that classifies a
	// pinned name takes a different shape for each.
	windows := map[string][2]time.Time{
		"past":       {seedStart.Add(-time.Minute), now.Add(-30 * time.Second)},
		"ending_now": {seedStart.Add(-time.Minute), now.Add(time.Minute)},
	}
	for windowName, w := range windows {
		for _, endpoint := range namePruningEndpoints {
			for _, c := range namePruningCases {
				t.Run(windowName+endpoint+"/"+c.name, func(t *testing.T) {
					queryID := fmt.Sprintf("name-pruning-%s-%d", c.name, time.Now().UnixNano())
					body := namePruningGet(t, mux, endpoint, c.matchers, w[0], w[1], queryID)
					assertNamePruningAnswer(t, endpoint, body, c.jobs)

					stats := namePruningStats(ctx, t, client, queryID)
					t.Logf("scan read_rows=%d of %d, enumeration read_rows=%d, memory_usage=%d, projections=%v",
						stats.scanRows, seeded, stats.enumerationRows, stats.memory, stats.projections)
					if stats.scanRows*minNamePruneFactor > seeded {
						t.Errorf("read %d rows of the window's %d: the MetricName key did not prune the scan to the matched names "+
							"(want at most 1/%d of the window)", stats.scanRows, seeded, minNamePruneFactor)
					}
					if c.regex && !slices.ContainsFunc(stats.projections, func(p string) bool {
						return slices.ContainsFunc(namePruningProjections, func(want string) bool { return strings.HasSuffix(p, "."+want) })
					}) {
						t.Errorf("the regex `__name__` resolution read no aggregating projection: %v", stats.projections)
					}
				})
			}
		}
	}
}

// seedNamePruning writes the filler families into the gauge, sum and
// histogram tables and the target families beside them, spreading each
// name's rows over [from, to], and returns the number of rows written.
func seedNamePruning(ctx context.Context, t *testing.T, client *chclient.Client, from, to time.Time) uint64 {
	t.Helper()
	span := to.Sub(from).Milliseconds()
	ts := func(numberExpr string) string {
		return fmt.Sprintf("toDateTime64('%s', 9) + toIntervalMillisecond(intDiv(%s * %d, %d))",
			from.Format("2006-01-02 15:04:05"), numberExpr, span, namePruningRowsPerName)
	}
	filler := func(table, prefix, extraCols, extraVals string) string {
		return fmt.Sprintf(`INSERT INTO %s (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix%s)
SELECT concat('%s', toString(number %% %d), '_total'), map('job', concat('j', toString(number %% 7)), 'instance', toString(number %% 50)),
       map('host.name', concat('h', toString(number %% 20))), 'svc', %s%s
FROM numbers(%d)`, table, extraCols, prefix, namePruningNames, ts(fmt.Sprintf("intDiv(number, %d)", namePruningNames)), extraVals,
			namePruningNames*namePruningRowsPerName)
	}
	target := func(table, name, job, extraCols, extraVals string) string {
		return fmt.Sprintf(`INSERT INTO %s (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix%s)
SELECT '%s', map('job', '%s', 'pool', toString(number %% 3)), map('host.name', 'h0'), 'svc', %s%s
FROM numbers(%d)`, table, extraCols, name, job, ts("number"), extraVals, namePruningRowsPerName)
	}
	const (
		sumCols  = ", Value, AggregationTemporality, IsMonotonic"
		sumVals  = ", 1, 2, true"
		histCols = ", Count, Sum, BucketCounts, ExplicitBounds, AggregationTemporality"
		histVals = ", 3, 1.5, [1, 2], [0.5], 2"
	)
	statements := []string{
		filler("otel_metrics_gauge", "filler_gauge_", ", Value", ", 1"),
		filler("otel_metrics_sum", "filler_sum_", sumCols, sumVals),
		filler("otel_metrics_histogram", "filler_histogram_", histCols, histVals),
		target("otel_metrics_gauge", "fleeting_provisioner_instances", namePruningTargetJob, ", Value", ", 1"),
		target("otel_metrics_gauge", "fleeting.provisioner.capacity", "target_dotted", ", Value", ", 1"),
		target("otel_metrics_sum", "fleeting_provisioner_instances_total", "target_sum", sumCols, sumVals),
		target("otel_metrics_histogram", "fleeting_latency_seconds", "target_histogram", histCols, histVals),
	}
	for _, s := range statements {
		if err := client.Exec(ctx, s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
	const families = 3
	const targets = 4
	return uint64(families*namePruningNames*namePruningRowsPerName + targets*namePruningRowsPerName)
}

// namePruningGet issues one metadata request through mux, stamping its
// statements with queryID, and returns the body of its 200 answer.
func namePruningGet(t *testing.T, mux *http.ServeMux, path string, matchers []string, start, end time.Time, queryID string) []byte {
	t.Helper()
	q := url.Values{"start": {fmt.Sprint(start.Unix())}, "end": {fmt.Sprint(end.Unix())}}
	for _, m := range matchers {
		q.Add("match[]", m)
	}
	req := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
	req = req.WithContext(chclient.WithQueryID(req.Context(), queryID))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s %v: status=%d body=%s", path, matchers, rec.Code, body)
	}
	return body
}

// assertNamePruningAnswer checks the selected series' `job` values: the
// label values directly, the series' own labels, and that the label names
// hold `job`.
func assertNamePruningAnswer(t *testing.T, endpoint string, body []byte, jobs []string) {
	t.Helper()
	var env struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Status != "success" {
		t.Fatalf("%s: undecodable answer (%v): %s", endpoint, err, body)
	}
	switch endpoint {
	case "/api/v1/series":
		var series []map[string]string
		if err := json.Unmarshal(env.Data, &series); err != nil {
			t.Fatalf("decode series: %v", err)
		}
		seen := map[string]bool{}
		for _, s := range series {
			seen[s["job"]] = true
		}
		got := make([]string, 0, len(seen))
		for j := range seen {
			got = append(got, j)
		}
		sort.Strings(got)
		if !slices.Equal(got, jobs) {
			t.Errorf("series jobs = %v; want %v", got, jobs)
		}
	case "/api/v1/label/job/values":
		var values []string
		if err := json.Unmarshal(env.Data, &values); err != nil {
			t.Fatalf("decode values: %v", err)
		}
		if !slices.Equal(values, jobs) {
			t.Errorf("job values = %v; want %v", values, jobs)
		}
	default:
		var names []string
		if err := json.Unmarshal(env.Data, &names); err != nil {
			t.Fatalf("decode names: %v", err)
		}
		if !slices.Contains(names, "job") || slices.Contains(names, "instance") {
			t.Errorf("label names = %v; want the target families' own, `job` and no filler `instance`", names)
		}
	}
}

// namePruningStats reads the rows read, peak memory and projections of
// every statement queryID stamped from system.query_log.
func namePruningStats(ctx context.Context, t *testing.T, client *chclient.Client, queryID string) queryStats {
	t.Helper()
	conn := client.Conn()
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	var s queryStats
	row := conn.QueryRow(ctx, `SELECT
    toUInt64(sumIf(read_rows, position(query, ?) = 0)),
    toUInt64(sumIf(read_rows, position(query, ?) > 0)),
    toInt64(max(memory_usage)),
    groupUniqArrayArrayIf(projections, position(query, ?) > 0)
FROM system.query_log WHERE query_id = ? AND type = 'QueryFinish'`,
		histogramEnumerationMarker, histogramEnumerationMarker, resolutionMarker, queryID)
	if err := row.Scan(&s.scanRows, &s.enumerationRows, &s.memory, &s.projections); err != nil {
		t.Fatalf("read query_log for %s: %v", queryID, err)
	}
	if s.scanRows == 0 {
		t.Fatalf("query_log holds no finished scan for %s", queryID)
	}
	return s
}
