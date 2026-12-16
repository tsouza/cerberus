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
	// input ranked without any tie order. On this fixture the per-series key
	// measures about 1.0x, sorting by the label-set columns themselves
	// 1.3-1.5x, and keeping K (value, labels, row) tuples per partition about
	// 3.8x; the bound sits between the last two, with room for runner noise
	// over the first.
	tieCostWallRatioBound = 1.6
)

// tieCostBounds are the fixture's explicit bucket bounds.
var tieCostBounds = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

// tieCostStart is the fixture's first sample instant.
var tieCostStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// tieCostQuery is the shape #4885 measured: a range `topk by (le)` over the
// rate of every classic bucket, the input histogram_quantile reads.
var tieCostQuery = `topk by (le) (` + strconv.Itoa(tieCostK) + `, rate(perf_bucket[5m]))`

// TestRangeTopKTieOrderCost_ChDB pins what a range topk's deterministic tie
// order costs over the classic-bucket rate grid: the production plan's wall
// over the wall of the same TopK with no tie keys, over the same input
// lowered alone. Both run in the same process, so machine speed cancels.
func TestRangeTopKTieOrderCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedTieCostHistograms(t, db)
	lowerers := tieCostLowerers(t, db)

	plan := tieCostLower(t, lowerers, tieCostQuery)
	topk := findTopK(t, plan)
	if len(topk.TieKeys) == 0 {
		t.Fatalf("the production topk orders no ties; the pin measures nothing")
	}
	untied := &chplan.TopK{
		Input:    tieCostLower(t, lowerers, `rate(perf_bucket[5m])`),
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
