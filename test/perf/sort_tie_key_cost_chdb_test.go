//go:build chdb

// The sort tie-key cost sentinel (#4979).
//
// sort, sort_desc and sort_by_label order series of equal value by the
// label set the response carries (labelSetOrderKey). Over a few series what
// that key costs ClickHouse is analysing its expression, once per statement.
// This pins it: each shape's wall over the wall of its own input lowered
// alone, at an instant over sortKeyCostSeries series. Both run in the same
// process, so machine speed cancels, in interleaved pairs
// (compareQueryWalls), so a stall on the runner does too.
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

const (
	// sortKeyCostSeries is the fixture's series count, each with one
	// sample and sortKeyCostLabels labels whose names need no rewriting:
	// few enough that the statement's analysis is most of its cost.
	sortKeyCostSeries = 10
	sortKeyCostLabels = 6
	// sortKeyCostWallRatioBound is the most a sort may cost over its input
	// alone. The one-sort key with the metric name written out measures
	// about 2.6x in chDB; the two-sort key that spelled the metric name per
	// row measured about 3.6x. The bound sits between the two, with room for
	// runner noise over the first.
	sortKeyCostWallRatioBound = 3.1
)

// sortKeyCostAt is the fixture's sample instant, and the query's.
var sortKeyCostAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// sortKeyCostShapes are the measured shapes, each over sortKeyCostInput.
var sortKeyCostShapes = []string{
	`sort(perf_sorted)`,
	`sort_desc(perf_sorted)`,
}

// sortKeyCostInput is every shape's input. Every series has the same value,
// so every row is a tie the key orders.
const sortKeyCostInput = `perf_sorted`

func TestSortTieKeyCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedSortKeyCostGauges(t, db)
	input, inputArgs := sortKeyCostCountSQL(t, sortKeyCostInput)
	var inputRows int64
	if err := db.QueryRow(input, inputArgs...).Scan(&inputRows); err != nil {
		t.Fatalf("run %s: %v\nSQL: %s", sortKeyCostInput, err, input)
	}
	if inputRows != sortKeyCostSeries {
		t.Fatalf("%s answers %d rows, want %d", sortKeyCostInput, inputRows, sortKeyCostSeries)
	}
	for _, shape := range sortKeyCostShapes {
		sorted, sortedArgs := sortKeyCostCountSQL(t, shape)
		walls := compareQueryWalls(t, db, input, inputArgs, sorted, sortedArgs)
		t.Logf("%s: %v over %v for its input (%.2fx, pairs %.2f, bound %.2fx)",
			shape, walls.After, walls.Before, walls.Ratio, walls.PairRatios, sortKeyCostWallRatioBound)
		if walls.Ratio > sortKeyCostWallRatioBound {
			t.Errorf("%s costs %.2fx its input (%v vs %v, pairs %.2f), over the %.2fx bound",
				shape, walls.Ratio, walls.After, walls.Before, walls.PairRatios, sortKeyCostWallRatioBound)
		}
	}
}

// seedSortKeyCostGauges creates the gauge table and fills it with the
// fixture's series, one sample each, all of the same value.
func seedSortKeyCostGauges(t *testing.T, db *sql.DB) {
	t.Helper()
	stmts := []string{
		`DROP TABLE IF EXISTS otel_metrics_gauge`,
		`CREATE TABLE otel_metrics_gauge (
		  MetricName String, Attributes Map(String,String),
		  ResourceAttributes Map(String,String) DEFAULT map(), ServiceName LowCardinality(String) DEFAULT '',
		  TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0
		) ENGINE = MergeTree() ORDER BY (MetricName, Attributes, TimeUnix)`,
		`INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value)
		SELECT 'perf_sorted',
		  mapFromArrays(arrayMap(i -> concat('label_', toString(i)), range(` + strconv.Itoa(sortKeyCostLabels) + `)),
		    arrayMap(i -> concat('value-', toString(number % (10 + i)), '-', toString(number)), range(` + strconv.Itoa(sortKeyCostLabels) + `))),
		  toDateTime64('` + sortKeyCostAt.Format(time.DateTime) + `', 9), 1
		FROM numbers(` + strconv.Itoa(sortKeyCostSeries) + `)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
}

// sortKeyCostCountSQL lowers q at the fixture's instant, runs the default
// optimizer, and emits it wrapped in a row count that keeps its sort. A sort
// shape must carry its tie key, or the pin measures nothing.
func sortKeyCostCountSQL(t *testing.T, q string) (string, []any) {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	plan, err := promql.LowerAt(context.Background(), expr, schema.DefaultOTelMetrics(), sortKeyCostAt, sortKeyCostAt)
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	plan = optimizer.Default().Run(context.Background(), plan)
	if q != sortKeyCostInput && !sortKeyCostOrdersTies(plan) {
		t.Fatalf("%s carries no label-set tie key; the pin measures nothing", q)
	}
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	// ClickHouse drops a subquery's sort the outer count does not read
	// unless told to keep it.
	return "SELECT count() FROM (" + text + ") SETTINGS query_plan_remove_redundant_sorting = 0", args
}

// sortKeyCostOrdersTies reports whether plan holds an OrderBy with more
// than one key: the sort key, then the label-set tie key.
func sortKeyCostOrdersTies(plan chplan.Node) bool {
	found := false
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		if o, ok := n.(*chplan.OrderBy); ok && len(o.Keys) > 1 {
			found = true
		}
		return !found
	})
	return found
}
