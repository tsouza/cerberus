//go:build chdb

package promql_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"golang.org/x/tools/txtar"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/spec"
)

// oneInstantBucketSeed is a classic histogram `x` with one finite bound, two
// jobs, sampled every two minutes: x_bucket{le="1"} and x_bucket{le="+Inf"}
// per job.
const oneInstantBucketSeed = `CREATE TABLE otel_metrics_histogram (
    MetricName String,
    Attributes Map(String, String),
    TimeUnix DateTime64(9),
    BucketCounts Array(UInt64),
    ExplicitBounds Array(Float64)
) ENGINE = MergeTree ORDER BY (MetricName, Attributes, TimeUnix);
INSERT INTO otel_metrics_histogram VALUES
    ('x', map('job', 'a'), toDateTime64('2026-01-01 00:00:00', 9), [0, 0], [1.0]),
    ('x', map('job', 'a'), toDateTime64('2026-01-01 00:02:00', 9), [10, 10], [1.0]),
    ('x', map('job', 'a'), toDateTime64('2026-01-01 00:04:00', 9), [30, 20], [1.0]),
    ('x', map('job', 'b'), toDateTime64('2026-01-01 00:00:00', 9), [0, 0], [1.0]),
    ('x', map('job', 'b'), toDateTime64('2026-01-01 00:02:00', 9), [1, 3], [1.0]),
    ('x', map('job', 'b'), toDateTime64('2026-01-01 00:04:00', 9), [2, 6], [1.0]);
`

// oneInstantRangeAt is the one instant of the range every case lowers, and
// oneInstantRangeStep its step.
var oneInstantRangeAt = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

const (
	oneInstantRangeStep  = time.Minute
	oneInstantRangeStamp = "2026-01-01T00:05:00Z"
)

// TestRangeOfOneInstant_ShapingAggregations_ReferenceParity_ChDB lowers each
// shaping aggregation over a range function — topk, bottomk, limitk and
// count_values, bare and under histogram_quantile — as a query_range whose
// start is its end, runs it in ClickHouse, and grades the rows twice: against
// the one-step matrix below and against the Prometheus engine.
func TestRangeOfOneInstant_ShapingAggregations_ReferenceParity_ChDB(t *testing.T) {
	at := oneInstantRangeStamp
	series := func(job, le string) map[string]string { return map[string]string{"job": job, "le": le} }
	job := func(name string) map[string]string { return map[string]string{"job": name} }
	value := func(v string) map[string]string { return map[string]string{"v": v} }
	const rateAInf, rateA1, rateBInf, rateB1 = 0.21666666666666665, 0.13333333333333333, 0.03333333333333333, 0.008333333333333333
	for _, tc := range []struct {
		query string
		rows  [][]any
	}{
		{`topk(1, rate(x_bucket[5m]))`, [][]any{{series("a", "+Inf"), rateAInf, at, at}}},
		{`bottomk(1, rate(x_bucket[5m]))`, [][]any{{series("b", "1"), rateB1, at, at}}},
		{`limitk(4, rate(x_bucket[5m]))`, [][]any{
			{series("a", "+Inf"), rateAInf, at, at},
			{series("a", "1"), rateA1, at, at},
			{series("b", "+Inf"), rateBInf, at, at},
			{series("b", "1"), rateB1, at, at},
		}},
		{`count_values("v", rate(x_bucket[5m]))`, [][]any{
			{"", value("0.008333333333333333"), at, 1, at},
			{"", value("0.03333333333333333"), at, 1, at},
			{"", value("0.13333333333333333"), at, 1, at},
			{"", value("0.21666666666666665"), at, 1, at},
		}},
		{`histogram_quantile(0.5, topk by (le) (1, rate(x_bucket[5m])))`, [][]any{{"", job("a"), at, 0.8124999999999999, at}}},
		{`histogram_quantile(0.5, bottomk by (le) (1, rate(x_bucket[5m])))`, [][]any{{"", job("b"), at, 1, at}}},
		{`histogram_quantile(0.5, limitk by (le) (2, rate(x_bucket[5m])))`, [][]any{
			{"", job("a"), at, 0.8124999999999999, at}, {"", job("b"), at, 1, at},
		}},
		{`histogram_quantile(0.5, count_values by (le) ("v", rate(x_bucket[5m])))`, [][]any{
			{"", value("0.008333333333333333"), at, "NaN", at},
			{"", value("0.03333333333333333"), at, "NaN", at},
			{"", value("0.13333333333333333"), at, "NaN", at},
			{"", value("0.21666666666666665"), at, "NaN", at},
		}},
		{`topk(2, sum_over_time(x_bucket[5m]))`, [][]any{{series("a", "+Inf"), 70, at, at}, {series("a", "1"), 40, at, at}}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			runOneInstantRangeCase(t, tc.query, tc.rows)
		})
	}
}

func runOneInstantRangeCase(t *testing.T, query string, rows [][]any) {
	t.Helper()
	const fixturePermissions = 0o600
	expected, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	files := []txtar.File{
		{Name: "query.promql", Data: []byte(query + "\n")},
		{Name: "parity", Data: []byte("oracle: prometheus\nendpoint: /api/v1/query_range\nscope: full\n")},
		{Name: "range_step", Data: []byte(oneInstantRangeStep.String() + "\n")},
		{Name: "seed", Data: []byte(oneInstantBucketSeed)},
		{Name: "expected_rows", Data: expected},
	}
	path := filepath.Join(t.TempDir(), "one_instant.txtar")
	if err := os.WriteFile(path, txtar.Format(&txtar.Archive{Files: files}), fixturePermissions); err != nil {
		t.Fatal(err)
	}
	fixture, err := spec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(query)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), oneInstantRangeAt, oneInstantRangeAt, oneInstantRangeStep)
	if err != nil {
		t.Fatal(err)
	}
	optimized := spec.AssertScanTimeBoundAccepts(t, plan)
	sql, params, err := chsql.Emit(context.Background(), optimized)
	if err != nil {
		t.Fatal(err)
	}
	result := spec.RunRoundTripSQL(t, fixture, sql, params)
	spec.RunParity(t, fixture, spec.ParityEval{Start: oneInstantRangeAt, End: oneInstantRangeAt, Step: oneInstantRangeStep}, result)
}
