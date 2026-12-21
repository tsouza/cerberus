//go:build integration

package chserver

import (
	"context"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/perf/latencygate"
)

// classicQuantileMemoryBuilds are the builds the sentinel runs on: the oldest
// LTS line cerberus supports and the line its releases are measured on.
var classicQuantileMemoryBuilds = []string{classicBuild263, classicBuild268}

// classicQuantileMemoryQuery is the request the sentinel measures, evaluated
// at classicQuantileMemoryAt: the per-series quantile of an irate over two
// classic histograms, the latency gate's
// histogram_quantile_classic_irate_per_series fixture. Its ladder is
// regrouped by `le` from float series, so the kernel walks it with the
// signed bisection and repairs it with the tolerance.
const (
	classicQuantileMemoryQuery = `histogram_quantile(0.8, irate(request_latency_bucket[5m]))`
	classicQuantileMemoryAt    = "2026-01-01T00:00:01Z"
)

// classicQuantileMemoryReference is cerberus v1.25.0's statement for the
// request (engine.DryRunSQL, arguments written in).
const classicQuantileMemoryReference = "testdata/classic_histogram_quantile_v1.25.0.sql"

// classicQuantileMemorySeed is the fixture's rows: two series of one classic
// layout, bounds 1 / 2 / 4, with a sample a minute at 23:58, 23:59 and 00:00.
const classicQuantileMemorySeed = `INSERT INTO otel_metrics_histogram
    (MetricName, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES
    ('request_latency', map('lb','a'), toDateTime64('2025-12-31 23:58:00', 9), 4,  6.0,  [1,1,1,1], [1.0,2.0,4.0]),
    ('request_latency', map('lb','a'), toDateTime64('2025-12-31 23:59:00', 9), 10, 15.0, [2,3,3,2], [1.0,2.0,4.0]),
    ('request_latency', map('lb','a'), toDateTime64('2026-01-01 00:00:00', 9), 16, 30.0, [3,4,6,3], [1.0,2.0,4.0]),
    ('request_latency', map('lb','b'), toDateTime64('2025-12-31 23:58:00', 9), 2,  3.0,  [1,1,0,0], [1.0,2.0,4.0]),
    ('request_latency', map('lb','b'), toDateTime64('2025-12-31 23:59:00', 9), 7,  12.0, [2,3,1,1], [1.0,2.0,4.0]),
    ('request_latency', map('lb','b'), toDateTime64('2026-01-01 00:00:00', 9), 13, 25.0, [3,4,4,2], [1.0,2.0,4.0])`

// classicQuantileMemoryRuns is how many times each statement runs; its peak
// is the median of their memory_usage.
const classicQuantileMemoryRuns = 5

// TestClassicHistogramQuantileMemory pins the peak memory of a small classic
// histogram_quantile statement. At this size the peak is the statement's
// own, not the rows': ClickHouse analyses every expression and plans every
// derived query of it, and the plan of a derived query carries its whole
// subtree, so the peak grows with the kernel's expressions times the derived
// queries above them. A kernel that stages each quantity behind an execution
// boundary of its own peaked about 60% above v1.25.0's statement for the same
// request on 26.3 and 26.8; preparing the ladder in two derived queries,
// repairing it in a third and binding the kernel's quantities in the last
// (chsql's classicLadderStages and hqLet) holds it near v1.25.0's. The test
// runs both statements over the same rows, requires the same answer, and
// holds the statement's peak memory over v1.25.0's to the latency gate's
// floor, the smallest change the gate judges.
func TestClassicHistogramQuantileMemory(t *testing.T) {
	reference, err := os.ReadFile(classicQuantileMemoryReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := boundStatement{sql: strings.TrimSpace(string(reference))}
	after := classicQuantileMemoryStatement(t)
	bound := 1 + latencygate.GateRule.Floor
	for _, image := range classicQuantileMemoryBuilds {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), serverBootBudget)
			defer cancel()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", image, err)
			}
			s.exec(ctx, t, classicQuantileMemorySeed)

			if b, a := s.classicQuantileAnswer(ctx, t, before), s.classicQuantileAnswer(ctx, t, after); a != b {
				t.Fatalf("%s: the statement answers %s, v1.25.0's %s", image, a, b)
			}
			beforePeak := s.medianPeak(ctx, t, before, classicQuantileMemoryRuns, "classic-quantile-before")
			afterPeak := s.medianPeak(ctx, t, after, classicQuantileMemoryRuns, "classic-quantile-after")
			ratio := float64(afterPeak) / float64(beforePeak)
			t.Logf("%s: peak memory v1.25.0 %d bytes, now %d bytes, %.3fx", image, beforePeak, afterPeak, ratio)
			if ratio > bound {
				t.Errorf("%s: the statement allocates %.3fx v1.25.0's peak memory (%d against %d bytes), past %.3fx",
					image, ratio, afterPeak, beforePeak, bound)
			}
		})
	}
}

// classicQuantileMemoryStatement is the statement /api/v1/query sends for
// the request.
func classicQuantileMemoryStatement(t *testing.T) boundStatement {
	t.Helper()
	at, err := time.Parse(time.RFC3339, classicQuantileMemoryAt)
	if err != nil {
		t.Fatal(err)
	}
	lang := prom.NewExplainLang(schema.DefaultOTelMetrics(), schema.MetricsTimestampNanos, at, promql.ResourceBounds{})
	dr, err := (&engine.Engine{Optimizer: optimizer.Default()}).DryRunSQL(context.Background(), lang, classicQuantileMemoryQuery)
	if err != nil {
		t.Fatalf("the statement: %v", err)
	}
	return boundStatement{sql: dr.SQL, args: dr.Args}
}

// classicQuantileAnswer is the rows statement answers with: each series'
// labels and the bits of its value, in label order.
func (s *server) classicQuantileAnswer(ctx context.Context, t *testing.T, statement boundStatement) string {
	t.Helper()
	rows, err := s.admin.Conn().Query(ctx, "SELECT toString(mapSort(Attributes)), Value FROM ("+statement.sql+")", statement.args...)
	if err != nil {
		t.Fatalf("%s: answer: %v", s.image, err)
	}
	defer func() { _ = rows.Close() }()
	var answer []string
	for rows.Next() {
		var labels string
		var value float64
		if err := rows.Scan(&labels, &value); err != nil {
			t.Fatalf("%s: answer: %v", s.image, err)
		}
		answer = append(answer, labels+"="+strconv.FormatUint(math.Float64bits(value), 16))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: answer: %v", s.image, err)
	}
	slices.Sort(answer)
	return strings.Join(answer, ",")
}
