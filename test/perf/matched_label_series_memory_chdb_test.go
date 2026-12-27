//go:build chdb

// The matched-label series memory sentinel (#5024).
//
// A stream selector that matches a label through a top-level column, such as
// `{TraceId=~".+"}`, makes each value of the column a series, and a range
// aggregation holds state per series. An aggregation around it that merges
// series must not hold them, and one that only tells them apart must not hold
// their labels: over a table with a series per record, a `sum` runs within
// matchedSumMemoryRatioBound times the peak memory of the same sum over a
// selector that matches no such label, and a `max` within
// matchedMaxMemoryRatioBound times that of the topk that answers the series
// themselves.
//
// Build-tagged chdb; rides `just perf-chdb`.
package perf

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/perf/profile"
)

const (
	matchedSumMemoryRatioBound = 2.0
	matchedMaxMemoryRatioBound = 0.5
)

// matchedSeriesRows is the records of the seed, each of a trace of its own.
const matchedSeriesRows = 300_000

const matchedSeriesDDL = `CREATE OR REPLACE TABLE otel_logs (
    Timestamp DateTime64(9), TraceId String, ServiceName LowCardinality(String),
    SeverityText LowCardinality(String), SeverityNumber UInt8, Body String,
    ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)
) ENGINE = MergeTree ORDER BY Timestamp`

// matchedSeriesEval is the instant the queries evaluate at; the records are
// spread over the five minutes before it.
var matchedSeriesEval = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

func TestMatchedLabelSeriesMemory(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	t.Cleanup(func() { _, _ = sessionQuery(sess, "DROP TABLE IF EXISTS otel_logs") })
	rows := strconv.Itoa(matchedSeriesRows)
	for _, stmt := range []string{
		matchedSeriesDDL,
		`INSERT INTO otel_logs SELECT toDateTime64('2026-01-01 00:00:01', 9) + number * 298 / ` + rows + `,
			lower(hex(MD5(toString(number)))), 'api', 'INFO', 9, 'line',
			map('job', 'api', 'k8s.namespace.name', 'default', 'k8s.pod.name', 'api-7d9f8b6c5d-x2x4z'), map() FROM numbers(` + rows + `)`,
	} {
		if _, err := sessionQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for _, tc := range []struct {
		query, twin string
		bound       float64
	}{
		{`sum(count_over_time({TraceId=~".+"}[5m]))`, `sum(count_over_time({job=~".+"}[5m]))`, matchedSumMemoryRatioBound},
		{`sum by (job) (rate({TraceId=~".+"}[5m]))`, `sum by (job) (rate({job=~".+"}[5m]))`, matchedSumMemoryRatioBound},
		{`max(count_over_time({TraceId=~".+"}[5m]))`, `topk(1, count_over_time({TraceId=~".+"}[5m]))`, matchedMaxMemoryRatioBound},
		{`count(count_over_time({TraceId=~".+"}[5m]))`, `topk(1, count_over_time({TraceId=~".+"}[5m]))`, matchedMaxMemoryRatioBound},
	} {
		peak, twinPeak := logPeakMemory(t, sess, tc.query), logPeakMemory(t, sess, tc.twin)
		ratio := float64(peak) / float64(twinPeak)
		t.Logf("%s peaks at %.1f MB, %s at %.1f MB: %.2fx", tc.query, float64(peak)/1e6, tc.twin, float64(twinPeak)/1e6, ratio)
		if ratio > tc.bound {
			t.Errorf("%s peaks at %.2fx the memory of %s, past %.1fx", tc.query, ratio, tc.twin, tc.bound)
		}
	}
}

// logPeakMemory is the least max_memory_usage, to within a
// peakMemoryPrecision-th, the LogQL query runs under.
func logPeakMemory(t *testing.T, sess *chdb.Session, query string) int64 {
	t.Helper()
	l := &logql.Lang{Schema: schema.DefaultOTelLogs(), Start: matchedSeriesEval, End: matchedSeriesEval}
	plan, meta, err := l.Parse(context.Background(), query)
	if err != nil {
		t.Fatalf("lower %s: %v", query, err)
	}
	if plan, err = l.ProjectSamples(plan, meta); err != nil {
		t.Fatalf("project %s: %v", query, err)
	}
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit %s: %v", query, err)
	}
	stmt := "SELECT count() FROM (SELECT * FROM (" + strings.TrimRight(profile.InlineArgs(text, args), "; \n") + ") WHERE NOT ignore(*))" +
		arithmeticChainSettings + ", max_threads = 2, max_untracked_memory = 0, max_memory_usage = "
	return leastPassing(t, query, func(bytes int64) error {
		_, err := sessionQuery(sess, stmt+strconv.FormatInt(bytes, 10))
		return err
	})
}
