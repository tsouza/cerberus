//go:build chdb

package perf

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// The range topk tie-cost fixture: tieCostSeries classic histograms, one
// sample every tieCostSampleStepS over tieCostSamples samples, with
// len(tieCostBounds)+1 buckets each, queried over the whole span at the
// sample step, so the rate grid holds a row per sample and bucket.
const (
	tieCostSeries      = 300
	tieCostSamples     = 121
	tieCostSampleStepS = 15
	tieCostQueryStep   = tieCostSampleStepS * time.Second
	// tieCostK keeps every series of each (le, step) partition, so the
	// ranking sorts the whole partition and the tie order decides nothing
	// but costs its full price.
	tieCostK = tieCostSeries
	// tieCostIters is the best-of-N count each timed query runs.
	tieCostIters = 5
	// tieCostWallRatioBound is the most a range topk may cost over its own
	// input ranked without any tie order. On the histogram fixture the
	// per-series key measures about 1.0x, sorting by the label-set columns
	// themselves 1.3-1.5x, and keeping K (value, labels, row) tuples per
	// partition about 3.8x; the bound sits between the last two, with room
	// for runner noise over the first. On the counter fixture the key
	// ranked over both temporality arms measures about 1.1x and sorting by
	// the label-set columns 2.1-2.3x.
	tieCostWallRatioBound = 1.6
)

// tieCostBounds are the fixture's explicit bucket bounds.
var tieCostBounds = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

// tieCostStart is the fixture's first sample instant.
var tieCostStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// tieCostQuery is the shape #4885 measured: a range `topk by (le)` over the
// rate of every classic bucket, the input histogram_quantile reads.
var tieCostQuery = `topk by (le) (` + strconv.Itoa(tieCostK) + `, rate(perf_bucket[5m]))`

// The counter tie-cost fixture: tieCostCounterSeries counters over the
// histogram fixture's samples. Their label sets share every pair but the
// last, so ordering two of them by labels compares every pair.
const tieCostCounterSeries = 2000

// tieCostCounterQuery is a range topk over the rate of a counter stored in
// both temporalities, which lowers to the union of a cumulative and a delta
// arm. Every series grows alike, so every step is one tie of every series,
// and K keeps them all.
var tieCostCounterQuery = `topk(` + strconv.Itoa(tieCostCounterSeries) + `, rate(perf_ctr[5m]))`

// TestRangeTopKTieOrderCost_ChDB pins what a range topk's deterministic tie
// order costs over the classic-bucket rate grid: the production plan's wall
// over the wall of the same TopK with no tie keys, over the same input
// lowered alone. Both run in the same process, so machine speed cancels.
func TestRangeTopKTieOrderCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedTieCostHistograms(t, db)
	assertTieOrderCost(t, db, tieCostQuery, `rate(perf_bucket[5m])`)
}

// TestRangeTopKUnionTieOrderCost_ChDB pins the same over the union of a
// counter's temporality arms, whose series key ranks both arms' series
// together.
func TestRangeTopKUnionTieOrderCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedTieCostCounters(t, db)
	assertTieOrderCost(t, db, tieCostCounterQuery, `rate(perf_ctr[5m])`)
}

// assertTieOrderCost lowers query, a range topk, and its input lowered alone
// beneath the same TopK with no tie keys, checks both answer the same
// nonzero row count, and fails when the production plan's best wall exceeds
// tieCostWallRatioBound times the untied one's.
func assertTieOrderCost(t *testing.T, db *sql.DB, query, input string) {
	t.Helper()
	lowerers := tieCostLowerers(t, db)
	plan := tieCostLower(t, lowerers, query)
	topk := findTopK(t, plan)
	if len(topk.TieKeys) == 0 {
		t.Fatalf("the production topk orders no ties; the pin measures nothing")
	}
	untied := &chplan.TopK{
		Input:    tieCostLower(t, lowerers, input),
		K:        topk.K,
		By:       topk.By,
		SortExpr: topk.SortExpr,
		Desc:     topk.Desc,
		Columns:  topk.Columns,
	}

	tied, tiedArgs := tieCostCountSQL(t, plan)
	reference, referenceArgs := tieCostCountSQL(t, untied)
	var tiedRows, referenceRows int64
	if err := db.QueryRow(tied, tiedArgs...).Scan(&tiedRows); err != nil {
		t.Fatalf("run the production plan: %v\nSQL: %s", err, tied)
	}
	if err := db.QueryRow(reference, referenceArgs...).Scan(&referenceRows); err != nil {
		t.Fatalf("run the untied plan: %v\nSQL: %s", err, reference)
	}
	if tiedRows == 0 || tiedRows != referenceRows {
		t.Fatalf("the production plan answers %d rows and the untied plan %d; want the same nonzero count", tiedRows, referenceRows)
	}

	tiedWall := bestOfWall(t, db, tied, tiedArgs, tieCostIters)
	referenceWall := bestOfWall(t, db, reference, referenceArgs, tieCostIters)
	ratio := float64(tiedWall) / float64(referenceWall)
	t.Logf("range topk tie order: %v over %v untied (%.2fx, bound %.2fx) on %d rows", tiedWall, referenceWall, ratio, tieCostWallRatioBound, tiedRows)
	if ratio > tieCostWallRatioBound {
		t.Errorf("range topk tie order costs %.2fx its untied input (%v vs %v), over the %.2fx bound", ratio, tiedWall, referenceWall, tieCostWallRatioBound)
	}
}

// seedTieCostCounters creates the sum table and fills it with tieCostSeries
// counters, alternating cumulative and delta, over the histogram fixture's
// samples. A cumulative series stores its running total and a delta series
// its per-sample increment, the same for every series, so every rate ties.
func seedTieCostCounters(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`DROP TABLE IF EXISTS otel_metrics_sum`,
		`CREATE TABLE otel_metrics_sum (
		  MetricName String, Attributes Map(String,String),
		  ResourceAttributes Map(String,String) DEFAULT map(), ServiceName LowCardinality(String) DEFAULT '',
		  StartTimeUnix DateTime64(9), TimeUnix DateTime64(9), Value Float64,
		  AggregationTemporality Int32, IsMonotonic Bool DEFAULT true
		) ENGINE = MergeTree() ORDER BY (MetricName, Attributes, TimeUnix)`,
		`INSERT INTO otel_metrics_sum (MetricName, Attributes, StartTimeUnix, TimeUnix, Value, AggregationTemporality)
		SELECT 'perf_ctr', attrs, start, ts, if(delta, 1, t + 1), if(delta, ` +
			strconv.FormatInt(schema.AggregationTemporalityDelta, 10) + `, ` + strconv.FormatInt(schema.AggregationTemporalityCumulative, 10) + `)
		FROM (SELECT s, t, s % 2 = 1 AS delta,
		  map('cluster', 'production-eu-west-1', 'namespace', 'observability-platform', 'service', 'gateway-query-frontend',
		      'zinstance', concat('p-', leftPad(toString(s), 5, '0'))) AS attrs,
		  toDateTime64('` + tieCostStart.Format(time.DateTime) + `', 9) AS start,
		  start + toIntervalSecond(` + strconv.Itoa(tieCostSampleStepS) + ` * t) AS ts
		  FROM (SELECT number AS s FROM numbers(` + strconv.Itoa(tieCostCounterSeries) + `)) AS a
		  CROSS JOIN (SELECT number AS t FROM numbers(` + strconv.Itoa(tieCostSamples) + `)) AS b)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
}

// seedTieCostHistograms creates the classic histogram table and fills it
// with the fixture.
func seedTieCostHistograms(t *testing.T, db *sql.DB) {
	t.Helper()
	rendered := make([]string, len(tieCostBounds))
	for i, b := range tieCostBounds {
		rendered[i] = strconv.FormatFloat(b, 'f', -1, 64)
	}
	bounds := "[" + strings.Join(rendered, ", ") + "]"
	buckets := strconv.Itoa(len(tieCostBounds) + 1)
	stmts := []string{
		`DROP TABLE IF EXISTS otel_metrics_histogram`,
		`CREATE TABLE otel_metrics_histogram (
		  MetricName String, Attributes Map(String,String),
		  ResourceAttributes Map(String,String) DEFAULT map(), ServiceName LowCardinality(String) DEFAULT '',
		  StartTimeUnix DateTime64(9), TimeUnix DateTime64(9),
		  Count UInt64, Sum Float64, BucketCounts Array(UInt64), ExplicitBounds Array(Float64),
		  AggregationTemporality Int32 DEFAULT 2
		) ENGINE = MergeTree() ORDER BY (MetricName, Attributes, TimeUnix)`,
		`INSERT INTO otel_metrics_histogram (MetricName, Attributes, StartTimeUnix, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds)
		SELECT 'perf', attrs, start, ts, arraySum(bc), toFloat64(t), bc, ` + bounds + `
		FROM (SELECT s, t,
		  map('instance', concat('p-', leftPad(toString(s), 4, '0')), 'job', concat('j', toString(s % 10))) AS attrs,
		  toDateTime64('` + tieCostStart.Format(time.DateTime) + `', 9) AS start,
		  start + toIntervalSecond(` + strconv.Itoa(tieCostSampleStepS) + ` * t) AS ts,
		  arrayMap(i -> toUInt64(((s * 7 + i * 3) % 11 + 1) * (t + 1)), range(` + buckets + `)) AS bc
		  FROM (SELECT number AS s FROM numbers(` + strconv.Itoa(tieCostSeries) + `)) AS a
		  CROSS JOIN (SELECT number AS t FROM numbers(` + strconv.Itoa(tieCostSamples) + `)) AS b)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
}

// tieCostLowerers resolves the range lowerers production selects on the
// chDB substrate's version, with the experimental grid family available.
func tieCostLowerers(t *testing.T, db *sql.DB) promql.RangeLowerers {
	t.Helper()
	var raw string
	if err := db.QueryRow(`SELECT version()`).Scan(&raw); err != nil {
		t.Fatalf("read the substrate's version: %v", err)
	}
	version, ok := chopt.ParseVersion(raw)
	if !ok {
		t.Fatalf("parse the substrate's version %q", raw)
	}
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Mode: chopt.Enforcing, Capability: chopt.CapabilityAvailable}, version)
	if err != nil {
		t.Fatalf("resolve the optimizations for %s: %v", version, err)
	}
	return choptwire.RangeLowerers(set)
}

// tieCostLower lowers q as a range query over the fixture's span and runs
// the default optimizer.
func tieCostLower(t *testing.T, lowerers promql.RangeLowerers, q string) chplan.Node {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	end := tieCostStart.Add(time.Duration(tieCostSamples-1) * tieCostSampleStepS * time.Second)
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(),
		tieCostStart, end, tieCostQueryStep, promql.LowerOpts{Lowerers: lowerers})
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	return optimizer.Default().Run(context.Background(), plan)
}

// findTopK returns plan's single TopK.
func findTopK(t *testing.T, plan chplan.Node) *chplan.TopK {
	t.Helper()
	var found []*chplan.TopK
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		if topk, ok := n.(*chplan.TopK); ok {
			found = append(found, topk)
		}
		return true
	})
	if len(found) != 1 {
		t.Fatalf("plan holds %d TopK nodes, want 1", len(found))
	}
	return found[0]
}

// tieCostCountSQL emits plan wrapped in a row count, with the experimental
// grid family enabled, and returns it with its arguments.
func tieCostCountSQL(t *testing.T, plan chplan.Node) (string, []any) {
	t.Helper()
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	return "SELECT count() FROM (" + text + ") SETTINGS " + chclient.SettingExperimentalTSGridAggregate + " = 1", args
}
