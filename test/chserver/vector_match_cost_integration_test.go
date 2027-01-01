//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// matchCostBuilds are the builds the sentinel runs on: the oldest LTS line
// cerberus supports and the line its releases are measured on.
var matchCostBuilds = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// The seed: matchCostPods pods of matchCostContainers containers, each
// container a series of match_memory_bytes and each pod one of
// match_pod_info, sampled every matchCostScrape. match_memory_bytes carries its
// pod's node label too, which v1.25.0 answers right because it equals the
// info series' one, and no uid. The queries range over matchCostWindow
// ending at matchCostEndUnix, a point every matchCostStep: the window v1.25.0's
// statements in testdata hold.
//
// match_instance_bytes has matchCostInstances series, one per instance and pod,
// more than the 16,384 keys at which ClickHouse's adaptive aggregator freezes a
// thread's table, in matchCostParts parts as a table still being written has.
// The queries on it range over the last matchCostInstanceWindow, and the match
// of two aggregates, whose join ClickHouse 26.3 takes about 70 s of CPU for at
// that window, over the last matchCostMatchWindow.
const (
	matchCostPods       = 1000
	matchCostContainers = 3
	matchCostScrape     = time.Minute
	matchCostStep       = time.Minute
	matchCostWindow     = 3 * time.Hour
	matchCostEndUnix    = 1778756400
	// matchCostLookback is how far before the window samples are seeded:
	// the default lookback, which the first step reads.
	matchCostLookback = 5 * time.Minute
	// matchCostSampleSpread is the prime that offsets the pods' scrapes from
	// each other within the interval.
	matchCostSampleSpread = 7919

	matchCostInstances      = 20_000
	matchCostInstanceWindow = time.Hour
	matchCostMatchWindow    = 15 * time.Minute
	matchCostParts          = 4
)

// The measurement: each statement runs matchCostRuns times on
// matchCostThreads threads, whatever the host has, and may cost at most
// matchCostMaxRatio times the CPU and the peak memory of v1.25.0's statement
// for the request. The ratio leaves room for the peak memory of a join, which
// moves by a quarter between runs with how its two inputs interleave.
const (
	matchCostRuns     = 3
	matchCostThreads  = 4
	matchCostMaxRatio = 1.5
)

// matchCostQueries are the requests, each with the window it ranges over and
// v1.25.0's statement for it.
var matchCostQueries = []struct {
	query     string
	window    time.Duration
	reference string
}{
	{
		`sum by (node) (match_memory_bytes * on(namespace, pod) group_left(node) match_pod_info)`,
		matchCostWindow,
		"testdata/group_left_carried_label_v1.25.0.sql",
	},
	{
		`sum by (uid) (match_memory_bytes * on(namespace, pod) group_left(uid) match_pod_info)`,
		matchCostWindow,
		"testdata/group_left_uncarried_label_v1.25.0.sql",
	},
	{
		`count(count by (namespace, pod, container) (match_memory_bytes))`,
		matchCostWindow,
		"testdata/count_over_count_v1.25.0.sql",
	},
	{
		`max(sum by (instance) (match_instance_bytes))`,
		matchCostInstanceWindow,
		"testdata/max_over_sum_v1.25.0.sql",
	},
	{
		`max by (instance) (match_instance_bytes) + on(instance) max by (instance) (match_instance_bytes)`,
		matchCostMatchWindow,
		"testdata/match_of_maxes_v1.25.0.sql",
	},
}

// matchCostSpillBytes is where v1.25.0 spilled an aggregation or a sort to
// disk: half the 1 GiB a query is given.
const matchCostSpillBytes = 1 << 29

// matchCostReferenceSettings are the settings v1.25.0 stamped on those
// statements that decide what they compute and how. It also let a join spill on
// 26.8, at a size these stay below.
var matchCostReferenceSettings = clickhouse.Settings{
	"allow_experimental_time_series_aggregate_functions":   1,
	"enable_producing_buckets_out_of_order_in_aggregation": 0,
	"max_bytes_before_external_group_by":                   matchCostSpillBytes,
	"max_bytes_before_external_sort":                       matchCostSpillBytes,
}

// TestVectorMatchCost_StaysWithTheReference serves dashboard range queries
// that keep a group per series and step, group_left joins, aggregates over an
// aggregate and a match of two aggregates, through the production handler, and requires the statement each
// dispatches to answer what v1.25.0's does within matchCostMaxRatio of its CPU
// and peak memory (#5195, #5196). It needs this many series: the hash tables
// it measures are lost in a small query's fixed costs.
func TestVectorMatchCost_StaysWithTheReference(t *testing.T) {
	for _, image := range matchCostBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", image, err)
			}
			seedMatchCost(ctx, t, s)
			mux := classicMergeMux(ctx, t, s, "auto")
			for i, q := range matchCostQueries {
				t.Run(q.query, func(t *testing.T) {
					sql, err := os.ReadFile(q.reference)
					if err != nil {
						t.Fatalf("read v1.25.0's statement: %v", err)
					}
					before := boundStatement{sql: strings.TrimSpace(string(sql)), settings: matchCostSettings(matchCostReferenceSettings)}
					after := s.matchCostStatement(ctx, t, mux, q.query, q.window, i)

					want, got := s.matchCostAnswer(ctx, t, before), s.matchCostAnswer(ctx, t, after)
					if want.rows == 0 || got != want {
						t.Fatalf("%s: the statement answers %+v; want v1.25.0's %+v, not empty", image, got, want)
					}
					reference := s.medianCost(ctx, t, before, fmt.Sprintf("match-cost-before-%d", i), matchCostRuns)
					served := s.medianCost(ctx, t, after, fmt.Sprintf("match-cost-after-%d", i), matchCostRuns)
					cpu := float64(served.cpu) / float64(reference.cpu)
					peak := float64(served.peak) / float64(reference.peak)
					t.Logf("%s: v1.25.0 %+v, now %+v: CPU %.2fx, peak memory %.2fx", image, reference, served, cpu, peak)
					if cpu > matchCostMaxRatio || peak > matchCostMaxRatio {
						t.Errorf("%s: CPU %.2fx and peak memory %.2fx v1.25.0's; want at most %.2fx", image, cpu, peak, matchCostMaxRatio)
					}
				})
			}
		})
	}
}

// matchCostSettings is settings for a measured run: on matchCostThreads
// threads, with no query cache to answer from, and with no hash table sizes
// remembered from an earlier run, which a query over a new window never has.
func matchCostSettings[V any](settings map[string]V) clickhouse.Settings {
	out := clickhouse.Settings{}
	for name, v := range settings {
		out[name] = v
	}
	out["max_threads"] = matchCostThreads
	out["use_query_cache"] = 0
	out["collect_hash_table_stats_during_aggregation"] = 0
	out["collect_hash_table_stats_during_joins"] = 0
	return out
}

// matchCostStatement serves query and returns the statement it dispatched,
// with its settings.
func (s *server) matchCostStatement(ctx context.Context, t *testing.T, mux http.Handler, query string, window time.Duration, i int) boundStatement {
	t.Helper()
	qid := fmt.Sprintf("match-cost-serve-%d-%d", i, time.Now().UnixNano())
	code, body := serveMatchCost(chclient.WithQueryID(ctx, qid), mux, query, window)
	if code != http.StatusOK {
		t.Fatalf("%s: HTTP %d: %s", s.version, code, body)
	}
	run := s.classicKernelBlockRecord(ctx, t, qid)
	return boundStatement{sql: run.statement, settings: matchCostSettings(run.settings)}
}

// matchCostRows is a statement's answer: its row count and an order-free hash
// of the rows. The seed's values are integers, so no sum depends on the order
// it adds in.
type matchCostRows struct{ rows, hash uint64 }

func (s *server) matchCostAnswer(ctx context.Context, t *testing.T, statement boundStatement) matchCostRows {
	t.Helper()
	var answer matchCostRows
	if err := s.admin.Conn().QueryRow(clickhouse.Context(ctx, clickhouse.WithSettings(statement.settings)),
		"SELECT count(), sum(cityHash64(toString(mapSort(Attributes)), toUnixTimestamp64Nano(toDateTime64(TimeUnix, 9)), Value)) FROM ("+statement.sql+")").
		Scan(&answer.rows, &answer.hash); err != nil {
		t.Fatalf("%s: answer: %v", s.image, err)
	}
	return answer
}

// seedMatchCost inserts the seed.
func seedMatchCost(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	const insert = `INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value)
SELECT '%s', %s,
  toDateTime64(%d, 9, 'UTC') - toIntervalSecond(sample * %d) - toIntervalMillisecond(series * %d %% %d), %s
FROM (SELECT number AS series FROM numbers(%d)) AS a CROSS JOIN (SELECT number AS sample FROM numbers(%d) WHERE number %% %d = %d) AS b`
	samples := int((matchCostWindow + matchCostLookback) / matchCostScrape)
	pod := fmt.Sprintf("intDiv(series, %d)", matchCostContainers)
	s.exec(ctx, t, fmt.Sprintf(insert, "match_memory_bytes",
		fmt.Sprintf("map('namespace', concat('ns', toString(%[1]s %% 30)), 'pod', concat('pod-', toString(%[1]s)), 'container', toString(series %% %[2]d), 'node', concat('node-', toString(%[1]s %% 50)))", pod, matchCostContainers),
		matchCostEndUnix, int(matchCostScrape/time.Second), matchCostSampleSpread, matchCostScrape.Milliseconds(),
		"toFloat64(cityHash64(series, sample) % 1000000)", matchCostPods*matchCostContainers, samples, 1, 0))
	s.exec(ctx, t, fmt.Sprintf(insert, "match_pod_info",
		"map('namespace', concat('ns', toString(series % 30)), 'pod', concat('pod-', toString(series)), 'node', concat('node-', toString(series % 50)), 'uid', concat('uid-', toString(series)))",
		matchCostEndUnix, int(matchCostScrape/time.Second), matchCostSampleSpread, matchCostScrape.Milliseconds(),
		"1", matchCostPods, samples, 1, 0))
	// The parts stay apart: a merge would leave the cost to how far it got.
	s.exec(ctx, t, "SYSTEM STOP MERGES otel_metrics_gauge")
	for part := range matchCostParts {
		s.exec(ctx, t, fmt.Sprintf(insert, "match_instance_bytes",
			"map('job', concat('job-', toString(series % 10)), 'instance', concat('10.0.', toString(intDiv(series, 250)), '.', toString(series % 250), ':9100'), 'namespace', concat('namespace-', toString(series % 30)), 'pod', concat('workload-7d9f8c6b5d-', toString(series)))",
			matchCostEndUnix, int(matchCostScrape/time.Second), matchCostSampleSpread, matchCostScrape.Milliseconds(),
			"toFloat64(cityHash64(series, sample) % 1000000)", matchCostInstances,
			int((matchCostInstanceWindow+matchCostLookback)/matchCostScrape), matchCostParts, part))
	}
}

// serveMatchCost issues query over the window ending at matchCostEndUnix and
// returns the status and body.
func serveMatchCost(ctx context.Context, mux http.Handler, query string, window time.Duration) (int, string) {
	params := url.Values{
		"query": {query},
		"start": {strconv.FormatInt(matchCostEndUnix-int64(window/time.Second), 10)},
		"end":   {strconv.Itoa(matchCostEndUnix)},
		"step":  {strconv.Itoa(int(matchCostStep / time.Second))},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?"+params.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}
