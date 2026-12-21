//go:build integration

package chserver

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/internal/traceql"
	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// structuralMetricsBuilds are the builds the sentinel runs on: the oldest LTS
// line cerberus supports and the line its releases are measured on.
var structuralMetricsBuilds = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// structuralMetricsQuery is the metrics request the sentinel measures, over
// the window structuralMetricsStartUnix to structuralMetricsEndUnix at step
// structuralMetricsStep: the latency gate's
// metrics_window_structural_child_before_start fixture.
const (
	structuralMetricsQuery     = `{ } > { } | count_over_time()`
	structuralMetricsStartUnix = 1704067260
	structuralMetricsEndUnix   = 1704067320
	structuralMetricsStep      = time.Minute
)

// structuralMetricsReference is cerberus v1.25.0's statement for the request,
// its arguments written in.
const structuralMetricsReference = "testdata/structural_metrics_window_v1.25.0.sql"

// structuralMetricsSeed is the fixture's four traces, each a root and its
// child: trace 01 wholly before the window's input span (00:00:00, 00:02:00],
// trace 02 inside it, trace 03 a root before it and a child inside, and
// trace 04 a root on the span's exclusive lower bound.
const structuralMetricsSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, Timestamp, Duration, SpanName) VALUES
    ('a0000000000000000000000000000001', '0000000000000001', '',                 '2024-01-01 00:00:20', 1000000, 'r'),
    ('a0000000000000000000000000000001', '0000000000000002', '0000000000000001', '2024-01-01 00:00:30', 1000000, 'c'),
    ('a0000000000000000000000000000002', '0000000000000010', '',                 '2024-01-01 00:01:20', 1000000, 'r'),
    ('a0000000000000000000000000000002', '0000000000000011', '0000000000000010', '2024-01-01 00:01:30', 1000000, 'c'),
    ('a0000000000000000000000000000003', '0000000000000020', '',                 '2024-01-01 00:00:50', 1000000, 'r'),
    ('a0000000000000000000000000000003', '0000000000000021', '0000000000000020', '2024-01-01 00:01:30', 1000000, 'c'),
    ('a0000000000000000000000000000004', '0000000000000030', '',                 '2024-01-01 00:00:00', 1000000, 'r'),
    ('a0000000000000000000000000000004', '0000000000000031', '0000000000000030', '2024-01-01 00:00:10', 1000000, 'c')`

// structuralMetricsAnswer is the request's answer, each bucket's anchor and
// count: reference Tempo evaluates the relation over every span of each
// trace, so root 0030, on the span's exclusive lower bound, still parents
// 0031 in the first bucket.
const structuralMetricsAnswer = "2024-01-01 00:01:00=2,2024-01-01 00:02:00=2"

// The measurement: each statement runs structuralMetricsRuns times, and its
// peak memory is the median memory_usage the query log records (medianPeak).
// Measured so on 26.3 and 26.8, today's statement allocates 0.86 to 1.10
// times v1.25.0's, the rooted climb that finds a parent before the window
// included; keeping the R spans by R LEFT SEMI JOIN L, which ClickHouse runs
// as a parallel hash join for a subquery operand, allocates 2.6 to 3.0 times.
// The bound sits between.
const (
	structuralMetricsRuns  = 5
	structuralMetricsBound = 1.5
)

// TestStructuralMetricsWindowMemory pins how a metrics statement over a
// direct structural relation keeps the R spans the relation relates: by
// set membership in the admitted L spans, which ClickHouse builds as one set,
// rather than by a join, which it runs as a parallel hash join that sizes a
// hash table per thread before it reads a row. It holds the statement's peak
// memory to structuralMetricsBound times v1.25.0's statement for the same
// request. Peak memory is the measure because a statement's few
// milliseconds of CPU at this size sit below the noise of any runner.
func TestStructuralMetricsWindowMemory(t *testing.T) {
	reference, err := os.ReadFile(structuralMetricsReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := boundStatement{sql: strings.TrimSpace(string(reference))}
	after := structuralMetricsStatement(t)
	for _, image := range structuralMetricsBuilds {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), serverBootBudget)
			defer cancel()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Traces}); err != nil {
				t.Fatalf("%s: apply DDL: %v", image, err)
			}
			s.exec(ctx, t, structuralMetricsSeed)

			if got := s.structuralMetricsBuckets(ctx, t, after); got != structuralMetricsAnswer {
				t.Fatalf("%s: the statement answers %s, want %s", image, got, structuralMetricsAnswer)
			}
			beforePeak := s.medianPeak(ctx, t, before, "structural-metrics-before", structuralMetricsRuns)
			afterPeak := s.medianPeak(ctx, t, after, "structural-metrics-after", structuralMetricsRuns)
			ratio := float64(afterPeak) / float64(beforePeak)
			t.Logf("%s: peak memory v1.25.0 %d bytes, now %d bytes, %.3fx", image, beforePeak, afterPeak, ratio)
			if ratio > structuralMetricsBound {
				t.Errorf("%s: the statement allocates %.3fx v1.25.0's peak memory (%d against %d bytes), past %.2fx: it keeps the related R spans by a join",
					image, ratio, afterPeak, beforePeak, structuralMetricsBound)
			}
		})
	}
}

// structuralMetricsStatement is the statement /api/metrics/query_range sends
// for the request: the metrics pipeline lowered over the request window and
// wrapped in the step-sized RangeWindow the handler builds around it.
func structuralMetricsStatement(t *testing.T) boundStatement {
	t.Helper()
	s := schema.DefaultOTelTraces()
	start, end := time.Unix(structuralMetricsStartUnix, 0).UTC(), time.Unix(structuralMetricsEndUnix, 0).UTC()
	expr, err := tempo.Parse(structuralMetricsQuery)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	plan, err := traceql.Lower(traceql.WithSearchWindow(context.Background(), start, end), expr, s)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	plan = &chplan.RangeWindow{
		Input:           plan,
		Range:           structuralMetricsStep,
		Step:            structuralMetricsStep,
		Start:           start,
		End:             end,
		TimestampColumn: s.TimestampColumn,
	}
	ctx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	sql, args, err := chsql.Emit(ctx, optimizer.Default().Run(ctx, plan))
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	return boundStatement{sql: sql, args: args}
}

// structuralMetricsBuckets is statement's answer as its buckets' anchors and
// values, in anchor order.
func (s *server) structuralMetricsBuckets(ctx context.Context, t *testing.T, statement boundStatement) string {
	t.Helper()
	var buckets []string
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT arraySort(groupArray(concat(formatDateTime(anchor_ts, '%Y-%m-%d %H:%i:%S'), '=', toString(Value)))) FROM ("+statement.sql+")",
		statement.args...).
		Scan(&buckets); err != nil {
		t.Fatalf("%s: answer: %v", s.image, err)
	}
	return strings.Join(buckets, ",")
}
