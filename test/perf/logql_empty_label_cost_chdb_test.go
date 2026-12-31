//go:build chdb

// The series-key cost sentinel of the labels a LogQL stage writes empty (#5023).
//
// Behind an unwrap, the key of a series holds the labels a `| json` wrote empty
// and leaves out those the stream stores empty. Which these are is one array for
// each row. A predicate that reads the stream's map for each label instead copies
// that map once per label, which took ten times as long over 1M rows. This pins
// the former: a max over an unwrap, over one of a count, which parses the same
// lines and whose key holds no empty label. The array measures about 1.3x in
// chDB, the map 4.5x. Both run in the same process, so machine speed cancels, in
// interleaved pairs (compareQueryWalls), so a stall on the runner does too.
//
// Build-tagged chdb; rides `just perf-chdb`.
package perf

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
)

const (
	emptyLabelCostRows = 30_000
	// emptyLabelCostStreamLabels is how many labels each stream stores.
	emptyLabelCostStreamLabels = 12
	// emptyLabelCostWallRatioBound is the most the key may cost.
	emptyLabelCostWallRatioBound = 3.0

	emptyLabelCostCount  = `max(count_over_time({job="perf"} | json [1h]))`
	emptyLabelCostUnwrap = `max(max_over_time({job="perf"} | json | unwrap n [1h]))`
)

// emptyLabelCostAt is the instant of the queries, at the end of the records.
var emptyLabelCostAt = time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)

func TestLogQLEmptyLabelKeyCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedEmptyLabelCostLogs(t, db)
	count, countArgs := emptyLabelCostSQL(t, emptyLabelCostCount)
	unwrap, unwrapArgs := emptyLabelCostSQL(t, emptyLabelCostUnwrap)
	walls := compareQueryWalls(t, db, count, countArgs, unwrap, unwrapArgs)
	t.Logf("%v over %v (%.2fx, pairs %.2f, bound %.2fx)", walls.After, walls.Before, walls.Ratio, walls.PairRatios, emptyLabelCostWallRatioBound)
	if walls.Ratio > emptyLabelCostWallRatioBound {
		t.Errorf("%s costs %.2fx %s (%v vs %v, pairs %.2f), over the %.2fx bound", emptyLabelCostUnwrap,
			walls.Ratio, emptyLabelCostCount, walls.After, walls.Before, walls.PairRatios, emptyLabelCostWallRatioBound)
	}
}

// seedEmptyLabelCostLogs fills the logs table with JSON lines over an hour, a
// third with an empty user and a third with none.
func seedEmptyLabelCostLogs(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS otel_logs`,
		`CREATE TABLE otel_logs (
		  Timestamp DateTime64(9), TraceId String, SpanId String, ServiceName LowCardinality(String),
		  SeverityText LowCardinality(String), SeverityNumber UInt8, Body String,
		  ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)
		) ENGINE = MergeTree() ORDER BY Timestamp`,
		`INSERT INTO otel_logs (Timestamp, SeverityText, Body, ResourceAttributes)
		SELECT toDateTime64('` + emptyLabelCostAt.Format(time.DateTime) + `', 9) - INTERVAL number % 3600 SECOND, 'INFO',
		  concat('{"n":"', toString(number % 997), '","status":"', toString(200 + number % 3), '","path":"/a","zone":"z"',
		    ['', ',"user":""', ',"user":"u"'][number % 3 + 1], '}'),
		  mapConcat(map('job', 'perf'), mapFromArrays(
		    arrayMap(i -> concat('label_', toString(i)), range(` + strconv.Itoa(emptyLabelCostStreamLabels) + `)),
		    arrayMap(i -> concat('value-', toString(number % 100)), range(` + strconv.Itoa(emptyLabelCostStreamLabels) + `))))
		FROM numbers(` + strconv.Itoa(emptyLabelCostRows) + `)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
}

// emptyLabelCostSQL is the statement of q, reduced to the one number that
// compareQueryWalls reads.
func emptyLabelCostSQL(t *testing.T, q string) (string, []any) {
	t.Helper()
	l := &logql.Lang{Schema: schema.DefaultOTelLogs(), Start: emptyLabelCostAt, End: emptyLabelCostAt}
	plan, meta, err := l.Parse(context.Background(), q)
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	if plan, err = l.ProjectSamples(plan, meta); err != nil {
		t.Fatalf("project %s: %v", q, err)
	}
	text, args, err := chsql.Emit(context.Background(), optimizer.Default().Run(context.Background(), plan))
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	return "SELECT toInt64(sum(Value)) FROM (" + text + ")", args
}
