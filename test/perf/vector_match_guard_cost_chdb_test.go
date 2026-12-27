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
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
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
	// so it is held to v1.25.0's cost with room for runner noise. The
	// statements before #4925 cost 1.30-1.33x.
	guardCostWallRatioBound = 1.2
	// guardCostIncludeResidual is what an include-label group_left still
	// costs over v1.25.0's statement in the chDB substrate's wall time,
	// measured at 1.14-1.18x: the result-identity check #4811 added for it
	// (about 5%), and the duplicate-series guard's disjunctive join, about
	// a tenth more there than v1.25.0's per-side HAVING guard. Measured as
	// ClickHouse CPU on a 26.3, 26.5 or 26.8 server, the same shape costs
	// no more than v1.25.0's statement. The statement before #4925 cost
	// 1.55-1.64x.
	guardCostIncludeResidual = 1.15
	// guardCostPairs is the number of interleaved pairs each ratio is the
	// median of, the first discarded (pairedWallWarmup).
	guardCostPairs = 21
	// guardCostMemCap is the statement memory cap the settings are probed
	// under, the one v1.25.0's statements were probed under.
	guardCostMemCap = int64(1 << 30)
)

// guardCostIncludeQuery is the pinned include-label group_left, held to
// guardCostWallRatioBound times guardCostIncludeResidual.
const guardCostIncludeQuery = "perf_a * on(job) group_left(env) perf_info"

// guardCostStart is the fixture's first sample instant.
var guardCostStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// guardCostReleaseFile holds the statements v1.25.0 sent for the pinned
// queries: each query lowered by v1.25.0 over this fixture's span (an
// instant query at its last sample, a range query at the sample step), run
// through the default optimizer, emitted, and stamped with the settings
// v1.25.0's engine.ProbeQuerySettings returned under guardCostMemCap and
// the rules v1.25.0 resolved for production's default selection (auto)
// against the chDB substrate's server, 26.5.1.1. It is a frozen reference:
// the release does not change.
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
// v1.25.0's, in guardCostPairs interleaved pairs (costtest.ComparePaired) in
// one process, so machine speed and runner stalls cancel.
func TestVectorMatchGuardCost_ChDB(t *testing.T) {
	db := openScaleWallDB(t)
	seedGuardCostGauges(t, db)
	rules := substrateSettingsRules(t, db)
	stmts := loadReleaseStatements(t)
	if !slices.ContainsFunc(stmts, func(s releaseStatement) bool { return s.Query == guardCostIncludeQuery }) {
		t.Fatalf("%s pins no %s; its residual bounds nothing", guardCostReleaseFile, guardCostIncludeQuery)
	}
	for _, rel := range stmts {
		t.Run(rel.Query, func(t *testing.T) {
			current, currentArgs := guardCostCountSQL(t, rel.Query, rel.Range, rules)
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

			bound := guardCostWallRatioBound
			if rel.Query == guardCostIncludeQuery {
				bound *= guardCostIncludeResidual
			}
			walls := costtest.ComparePaired(guardCostPairs, pairedWallWarmup,
				queryWall(t, db, release, releaseArgs), queryWall(t, db, current, currentArgs))
			t.Logf("%s: %v over v1.25.0's %v (%.2fx, pairs %.2f, bound %.2fx) on %d rows",
				rel.Query, walls.After, walls.Before, walls.Ratio, walls.PairRatios, bound, currentRows)
			if walls.Ratio > bound {
				t.Errorf("%s costs %.2fx v1.25.0's statement (%v vs %v, pairs %.2f), over the %.2fx bound",
					rel.Query, walls.Ratio, walls.After, walls.Before, walls.PairRatios, bound)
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

// substrateSettingsRules resolves production's default optimization
// selection against db's ClickHouse version, as cmd/cerberus does at boot
// against its server, into the settings rules the engine stamps by.
func substrateSettingsRules(t *testing.T, db *sql.DB) engine.SettingsRules {
	t.Helper()
	var raw string
	if err := db.QueryRow("SELECT version()").Scan(&raw); err != nil {
		t.Fatalf("read the substrate's version: %v", err)
	}
	version, ok := chopt.ParseVersion(raw)
	if !ok {
		t.Fatalf("parse the substrate's version %q", raw)
	}
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Mode: chopt.Enforcing}, version)
	if err != nil {
		t.Fatalf("resolve the optimizations for %s: %v", version, err)
	}
	return choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
}

// guardCostCountSQL lowers q over the fixture's span as guardCostReleaseFile
// lowered it, runs the default optimizer, and emits the plan wrapped in a
// row count, under the settings the engine stamps on it by rules.
func guardCostCountSQL(t *testing.T, q string, rangeMode bool, rules engine.SettingsRules) (string, []any) {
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
	probe := engine.ProbeQuerySettings(plan, telemetry.QLPromQL, rules, guardCostMemCap, chsql.SchemaStrategies{})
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
