//go:build chdb

// The fan-out linear-regression cost sentinel (#4965).
//
// deriv and predict_linear fit Prometheus's Kahan-compensated
// linearRegression over each window's samples. This pins what that fit costs
// over the window itself: each shape's wall over irate's on the same windows,
// which gathers the same window_pairs array (emitWindowedArrayPairs) and
// reads its last two samples. Both run in the same process, so machine speed
// cancels, in interleaved pairs (compareQueryWalls), so a stall on the runner
// does too.
//
// Build-tagged chdb; rides `just perf-chdb`.
package perf

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// The regression fixture: regressionCostSeries gauges, one sample every
// regressionCostSampleStepS over regressionCostSamples samples, queried as a
// range over the whole span at regressionCostQueryStep, so every
// (series, step) row fits a five-minute window of twenty samples.
const (
	regressionCostSeries      = 400
	regressionCostSamples     = 241
	regressionCostSampleStepS = 15
	regressionCostQueryStep   = time.Minute
	// regressionCostWallRatioBound is the most a fitted shape may cost over
	// irate on the same windows. The one-fold regression measures about
	// 1.1x for both shapes in chDB; the nested one-element bindings it
	// replaced measured about 1.8x for deriv and 2.5x for predict_linear,
	// which fitted every window twice. The bound sits between the two, with
	// room for runner noise over the first.
	regressionCostWallRatioBound = 1.4
)

// regressionCostStart is the fixture's first sample instant.
var regressionCostStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// regressionCostShapes are the fitted shapes, each measured over
// regressionCostReference.
var regressionCostShapes = []string{
	`deriv(perf_gauge[5m])`,
	`predict_linear(perf_gauge[5m], 600)`,
}

// regressionCostReference reads the same windows as every fitted shape and
// answers from the last two samples of each.
const regressionCostReference = `irate(perf_gauge[5m])`

func TestLinearRegressionCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedRegressionCostGauges(t, db)
	reference, referenceArgs := regressionCostCountSQL(t, regressionCostReference)
	var referenceRows int64
	if err := db.QueryRow(reference, referenceArgs...).Scan(&referenceRows); err != nil {
		t.Fatalf("run %s: %v\nSQL: %s", regressionCostReference, err, reference)
	}
	if referenceRows == 0 {
		t.Fatalf("%s answers no rows; the pin measures nothing", regressionCostReference)
	}
	for _, shape := range regressionCostShapes {
		fitted, fittedArgs := regressionCostCountSQL(t, shape)
		var rows int64
		if err := db.QueryRow(fitted, fittedArgs...).Scan(&rows); err != nil {
			t.Fatalf("run %s: %v\nSQL: %s", shape, err, fitted)
		}
		if rows != referenceRows {
			t.Fatalf("%s answers %d rows and %s %d; want the same windows", shape, rows, regressionCostReference, referenceRows)
		}
		walls := compareQueryWalls(t, db, reference, referenceArgs, fitted, fittedArgs)
		t.Logf("%s: %v over %v for %s (%.2fx, pairs %.2f, bound %.2fx) on %d rows",
			shape, walls.After, walls.Before, regressionCostReference, walls.Ratio, walls.PairRatios, regressionCostWallRatioBound, rows)
		if walls.Ratio > regressionCostWallRatioBound {
			t.Errorf("%s costs %.2fx %s on the same windows (%v vs %v, pairs %.2f), over the %.2fx bound",
				shape, walls.Ratio, regressionCostReference, walls.After, walls.Before, walls.PairRatios, regressionCostWallRatioBound)
		}
	}
}

// seedRegressionCostGauges creates the gauge table and fills it with the
// fixture: every series a line with a per-series slope and a small
// alternating wobble, so no window is constant and every fit runs.
func seedRegressionCostGauges(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`DROP TABLE IF EXISTS otel_metrics_gauge`,
		`CREATE TABLE otel_metrics_gauge (
		  MetricName String, Attributes Map(String,String),
		  ResourceAttributes Map(String,String) DEFAULT map(), ServiceName LowCardinality(String) DEFAULT '',
		  TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0
		) ENGINE = MergeTree() ORDER BY (MetricName, Attributes, TimeUnix)`,
		`INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value)
		SELECT 'perf_gauge', map('instance', concat('p-', leftPad(toString(s), 4, '0')), 'job', concat('j', toString(s % 10))),
		  toDateTime64('` + regressionCostStart.Format(time.DateTime) + `', 9) + toIntervalSecond(` + strconv.Itoa(regressionCostSampleStepS) + ` * t),
		  toFloat64(s + 1) * t + if(t % 2 = 0, 0.25, -0.25)
		FROM (SELECT number AS s FROM numbers(` + strconv.Itoa(regressionCostSeries) + `)) AS a
		CROSS JOIN (SELECT number AS t FROM numbers(` + strconv.Itoa(regressionCostSamples) + `)) AS b`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
}

// regressionCostCountSQL lowers q as a range query over the fixture's span
// with the default (fan-out) lowerers, runs the default optimizer, and emits
// it wrapped in a row count.
func regressionCostCountSQL(t *testing.T, q string) (string, []any) {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	end := regressionCostStart.Add(time.Duration(regressionCostSamples-1) * regressionCostSampleStepS * time.Second)
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(),
		regressionCostStart, end, regressionCostQueryStep, promql.LowerOpts{})
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	plan = optimizer.Default().Run(context.Background(), plan)
	if !regressionCostFansOut(plan) {
		t.Fatalf("%s does not lower to a fan-out RangeWindow; the pin measures nothing", q)
	}
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	return "SELECT count() FROM (" + text + ")", args
}

// regressionCostFansOut reports whether plan reaches a RangeWindow, the node
// the fan-out windowed-array emit renders.
func regressionCostFansOut(plan chplan.Node) bool {
	found := false
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		_, ok := n.(*chplan.RangeWindow)
		found = found || ok
		return !found
	})
	return found
}
