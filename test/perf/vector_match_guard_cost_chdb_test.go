//go:build chdb

package perf

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// The vector-match fixture: guardCostSeries series of each of two gauges,
// one per (job, instance) pair, and one info series per job carrying an env
// label, one sample every guardCostSampleStepS over guardCostSamples
// samples. It is small on purpose: what the duplicate-series guard costs is
// the statement's fixed planning cost, which a large fixture's row work
// would hide.
const (
	guardCostSeries      = 20
	guardCostJobs        = 4
	guardCostSamples     = 21
	guardCostSampleStepS = 15
	guardCostQueryStep   = guardCostSampleStepS * time.Second
	// guardCostWallRatioBound is the most a vector match may cost over the
	// statement v1.25.0 sent for it. The guard answers the duplicates
	// v1.25.0 answered wrongly, and its statement is otherwise v1.25.0's,
	// so it is held to v1.25.0's cost with room for runner noise.
	guardCostWallRatioBound = 1.1
	// guardCostMemCap is the statement memory cap the settings are probed
	// under, the one v1.25.0's statements were probed under.
	guardCostMemCap = int64(1 << 30)
)

// guardCostStart is the fixture's first sample instant.
var guardCostStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// guardCostReleaseFile holds the statements v1.25.0 sent for the pinned
// queries: each query lowered by v1.25.0 over this fixture's span (an
// instant query at its last sample, a range query at the sample step), run
// through the default optimizer, emitted, and stamped with the settings
// v1.25.0's engine.ProbeQuerySettings returned for production's default
// rules and guardCostMemCap. It is a frozen reference: the release does not
// change.
const guardCostReleaseFile = "testdata/vector_match_v1.25.0.json"

// releaseStatement is one statement of guardCostReleaseFile.
type releaseStatement struct {
	Query    string            `json:"query"`
	Range    bool              `json:"range"`
	SQL      string            `json:"sql"`
	Args     []any             `json:"args"`
	Settings map[string]string `json:"settings"`
}

// TestVectorMatchGuardCost_ChDB pins what a vector match costs against the
// statement v1.25.0 sent for it, before the duplicate-series guard that
// fails a duplicate only where the other operand pairs with it: each
// pinned query's statement as this build sends it, settings included, over
// v1.25.0's, in interleaved pairs (compareQueryWalls) in one process, so
// machine speed and runner stalls cancel.
func TestVectorMatchGuardCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedGuardCostGauges(t, db)
	for _, rel := range loadReleaseStatements(t) {
		t.Run(rel.Query, func(t *testing.T) {
			current, currentArgs := guardCostCountSQL(t, rel.Query, rel.Range)
			if !strings.Contains(current, "throwIf") {
				t.Fatalf("this build's statement carries no duplicate-series guard; the pin measures nothing:\n%s", current)
			}
			release, releaseArgs := releaseCountSQL(rel)
			var currentRows, releaseRows int64
			if err := db.QueryRow(current, currentArgs...).Scan(&currentRows); err != nil {
				t.Fatalf("run this build's statement: %v\nSQL: %s", err, current)
			}
			if err := db.QueryRow(release, releaseArgs...).Scan(&releaseRows); err != nil {
				t.Fatalf("run v1.25.0's statement: %v\nSQL: %s", err, release)
			}
			if currentRows == 0 || currentRows != releaseRows {
				t.Fatalf("this build answers %d rows and v1.25.0 %d; want the same nonzero count", currentRows, releaseRows)
			}

			walls := compareQueryWalls(t, db, release, releaseArgs, current, currentArgs)
			t.Logf("%s: %v over v1.25.0's %v (%.2fx, pairs %.2f, bound %.2fx) on %d rows",
				rel.Query, walls.After, walls.Before, walls.Ratio, walls.PairRatios, guardCostWallRatioBound, currentRows)
			if walls.Ratio > guardCostWallRatioBound {
				t.Errorf("%s costs %.2fx v1.25.0's statement (%v vs %v, pairs %.2f), over the %.2fx bound",
					rel.Query, walls.Ratio, walls.After, walls.Before, walls.PairRatios, guardCostWallRatioBound)
			}
		})
	}
}

// loadReleaseStatements reads guardCostReleaseFile, its integer arguments
// as int64, as the emitter binds them.
func loadReleaseStatements(t *testing.T) []releaseStatement {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(guardCostReleaseFile))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var stmts []releaseStatement
	if err := dec.Decode(&stmts); err != nil {
		t.Fatalf("%s: %v", guardCostReleaseFile, err)
	}
	if len(stmts) == 0 {
		t.Fatalf("%s holds no statement; the pin measures nothing", guardCostReleaseFile)
	}
	for i := range stmts {
		for j, a := range stmts[i].Args {
			if n, ok := a.(json.Number); ok {
				v, err := n.Int64()
				if err != nil {
					t.Fatalf("%s: %s argument %d: %v", guardCostReleaseFile, stmts[i].Query, j, err)
				}
				stmts[i].Args[j] = v
			}
		}
	}
	return stmts
}

// releaseCountSQL wraps rel's statement in a row count under its settings.
func releaseCountSQL(rel releaseStatement) (string, []any) {
	settings := make(map[string]any, len(rel.Settings))
	for name, value := range rel.Settings {
		settings[name] = value
	}
	return countUnderSettings(rel.SQL, settings), rel.Args
}

// guardCostCountSQL lowers q over the fixture's span as guardCostReleaseFile
// lowered it, runs the default optimizer, and emits the plan wrapped in a
// row count, under the settings the engine stamps on it for production's
// default rules.
func guardCostCountSQL(t *testing.T, q string, rangeMode bool) (string, []any) {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	end := guardCostStart.Add(time.Duration(guardCostSamples-1) * guardCostQueryStep)
	start, step := end, time.Duration(0)
	if rangeMode {
		start, step = guardCostStart, guardCostQueryStep
	}
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(), start, end, step, promql.LowerOpts{})
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	plan = optimizer.Default().Run(context.Background(), plan)
	text, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	probe := engine.ProbeQuerySettings(plan, engine.SettingsRules{Metrics: schema.DefaultOTelMetrics()}, guardCostMemCap, chsql.SchemaStrategies{})
	return countUnderSettings(text, probe.Settings), args
}

// countUnderSettings wraps stmt in a row count with a SETTINGS clause.
func countUnderSettings(stmt string, settings map[string]any) string {
	clauses := make([]string, 0, len(settings))
	for name, value := range settings {
		clauses = append(clauses, fmt.Sprintf("%s = %v", name, value))
	}
	sort.Strings(clauses)
	out := "SELECT count() FROM (" + stmt + ")"
	if len(clauses) > 0 {
		out += " SETTINGS " + strings.Join(clauses, ", ")
	}
	return out
}

// seedGuardCostGauges creates the gauge table and fills it with the fixture:
// perf_a and perf_b, guardCostSeries series each labelled by job and
// instance only, and perf_info, one series per job labelled by job and env.
func seedGuardCostGauges(t *testing.T, db *sql.DB) {
	t.Helper()
	window := `toDateTime64('` + guardCostStart.Format(time.DateTime) + `', 9) AS start,
		  start + toIntervalSecond(` + strconv.Itoa(guardCostSampleStepS) + ` * t) AS ts
		  FROM (SELECT number AS s FROM numbers(` + strconv.Itoa(guardCostSeries) + `)) AS a
		  CROSS JOIN (SELECT number AS t FROM numbers(` + strconv.Itoa(guardCostSamples) + `)) AS b`
	stmts := []string{
		`DROP TABLE IF EXISTS otel_metrics_gauge`,
		`CREATE TABLE otel_metrics_gauge (
		  MetricName String, Attributes Map(String,String),
		  ResourceAttributes Map(String,String) DEFAULT map(), ServiceName LowCardinality(String) DEFAULT '',
		  StartTimeUnix DateTime64(9), TimeUnix DateTime64(9), Value Float64
		) ENGINE = MergeTree() ORDER BY (MetricName, Attributes, TimeUnix)`,
		`INSERT INTO otel_metrics_gauge (MetricName, Attributes, StartTimeUnix, TimeUnix, Value)
		SELECT metric, attrs, start, ts, toFloat64(s + t + 1) * if(metric = 'perf_a', 2, 1)
		FROM (SELECT s, t, metric,
		  map('job', concat('j', toString(s % ` + strconv.Itoa(guardCostJobs) + `)), 'instance', concat('i', toString(s))) AS attrs,
		  ` + window + `
		  CROSS JOIN (SELECT arrayJoin(['perf_a', 'perf_b']) AS metric) AS c)`,
		`INSERT INTO otel_metrics_gauge (MetricName, Attributes, StartTimeUnix, TimeUnix, Value)
		SELECT 'perf_info', attrs, start, ts, 1
		FROM (SELECT s, t,
		  map('job', concat('j', toString(s)), 'env', concat('e', toString(s))) AS attrs,
		  ` + window + `
		  WHERE s < ` + strconv.Itoa(guardCostJobs) + `)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
}
