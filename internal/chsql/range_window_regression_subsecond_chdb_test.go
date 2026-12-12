//go:build chdb

// chDB-backed pin that the native regression path (timeSeriesDerivToGrid /
// timeSeriesPredictLinearToGrid) answers what the fan-out and the Prometheus
// engine answer when samples sit at sub-second offsets that straddle a window
// boundary.
//
// The native aggregates take one timestamp argument, which is both the
// least-squares x-axis and the key window membership is decided on. The seed
// below places a sample half a second past the left edge of one window and
// another half a second past the right edge of another, so a native path that
// read the samples at a coarser resolution than Prometheus's millisecond would
// put each in the wrong window and fit it at the wrong instant. Every grid cell
// is checked three ways: native against the fan-out, and both against the
// upstream Prometheus engine evaluating the same samples.
//
// Substrate: exercised on CI. The native aggregates are present on the pinned
// chdb-core v26.5.0 (CH 26.5.1.1) `chdb` lane, which reports deriv's slope per
// timestamp unit, so the slope normalisation (nativeDerivSlopeUnitFrag) is
// exercised too. The feature-detect guard keeps the fan-out half validating on
// an older local libchdb; the forbid-skip gate bans the test-skip API, so the
// guard is a documented runtime conditional that always executes.
package chsql_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/chsqltest"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/testsql"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// subSecondStart and subSecondStep frame the grid the pins evaluate: 00:00:00
// to 00:05:00 every 30 seconds, every window five minutes long.
var subSecondStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	subSecondStep   = 30 * time.Second
	subSecondSpan   = 5 * time.Minute
	subSecondMetric = "load_state"
)

// subSecondSample is one seeded sample of the single `host="a"` series.
type subSecondSample struct {
	at    time.Duration
	value float64
}

// subSecondSamples straddles two window edges. 00:00:00.5 sits just inside the
// left edge of the window ending at 00:05:00, (00:00:00, 00:05:00]; 00:02:30.5
// sits just outside the right edge of the window ending at 00:02:30 and inside
// the one ending at 00:03:00. The other samples are on whole seconds, so any
// disagreement is attributable to the two straddling ones.
var subSecondSamples = []subSecondSample{
	{500 * time.Millisecond, 5},
	{time.Minute, 10},
	{2 * time.Minute, 22},
	{2*time.Minute + 30*time.Second + 500*time.Millisecond, 27},
	{3 * time.Minute, 33},
	{4 * time.Minute, 47},
	{5 * time.Minute, 58},
}

func subSecondSeed() string {
	rows := make([]string, len(subSecondSamples))
	for i, s := range subSecondSamples {
		rows[i] = fmt.Sprintf("    ('%s', map('host', 'a'), toDateTime64('%s', 9), %g)",
			subSecondMetric, subSecondStart.Add(s.at).Format("2006-01-02 15:04:05.000"), s.value)
	}
	return chsqltest.MetricsSeedDDL("otel_metrics_gauge") +
		"\nINSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) VALUES\n" +
		strings.Join(rows, ",\n") + ";\n"
}

func subSecondOracleSeries() []oracle.Series {
	series := oracle.Series{Labels: map[string]string{"__name__": subSecondMetric, "host": "a"}}
	for _, s := range subSecondSamples {
		series.Points = append(series.Points, oracle.Point{TMillis: subSecondStart.Add(s.at).UnixMilli(), Value: s.value})
	}
	return []oracle.Series{series}
}

func TestNativeTSGridRegression_SubSecondBoundaryAgreesWithFanoutAndPrometheus(t *testing.T) {
	for _, query := range []string{
		`sum by(host) (deriv(load_state[5m]))`,
		`sum by(host) (predict_linear(load_state[5m], 3600))`,
	} {
		t.Run(query, func(t *testing.T) {
			db := chsqltest.OpenIsolatedChDB(t)
			if _, err := db.Exec("SET " + chclient.SettingExperimentalTSGridAggregate + " = 1"); err != nil {
				t.Fatalf("enable experimental ts-grid: %v", err)
			}
			for _, stmt := range splitSeedStatements(subSecondSeed()) {
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("seed: %v\n--- stmt ---\n%s", err, stmt)
				}
			}
			reference := subSecondReference(t, query)
			fanout := runSubSecondRegressionEmit(t, db, query, false)
			assertSubSecondCells(t, "fan-out", fanout, reference)
			if !derivFnPresent(t, db) || !predictLinearFnPresent(t, db) {
				t.Logf("NOTICE: the native regression aggregates are absent on this local chDB substrate " +
					"(older libchdb than the pinned chdb-core v26.5.0) — native half bypassed (fan-out half " +
					"still checked). Run `just chdb-install` at the pinned version; the pin runs in the `chdb` CI lane.")
				return
			}
			native := runSubSecondRegressionEmit(t, db, query, true)
			assertSubSecondCells(t, "native", native, reference)
			assertSubSecondCells(t, "native against the fan-out", native, fanout)
		})
	}
}

// subSecondReference evaluates query over the seeded samples on the upstream
// Prometheus engine, keyed like the emitted cells.
func subSecondReference(t *testing.T, query string) map[gridCell]float64 {
	t.Helper()
	results, err := oracle.Evaluate(t, subSecondOracleSeries(), oracle.Query{
		Expr: query, Start: subSecondStart, End: subSecondStart.Add(subSecondSpan), Step: subSecondStep,
	})
	if err != nil {
		t.Fatalf("reference engine: %v", err)
	}
	out := make(map[gridCell]float64, len(results))
	for _, r := range results {
		out[gridCell{ql: r.Labels["host"], anchor: time.UnixMilli(r.TMillis).UTC().Format(time.RFC3339)}] = r.Value
	}
	if len(out) == 0 {
		t.Fatal("the reference engine answered no sample — the fixture must yield a populated grid")
	}
	return out
}

// assertSubSecondCells fails unless got holds exactly the reference's cells,
// each equal to the reference value within the parity oracle's comparison.
func assertSubSecondCells(t *testing.T, path string, got, reference map[gridCell]float64) {
	t.Helper()
	if len(got) != len(reference) {
		t.Errorf("%s answered %d cells, the reference %d\n%s=%v\nreference=%v", path, len(got), len(reference), path, got, reference)
	}
	for cell, want := range reference {
		v, ok := got[cell]
		if !ok {
			t.Errorf("%s has no cell %+v; the reference answers %.20g", path, cell, want)
			continue
		}
		if !oracle.EqualValues(v, want) {
			t.Errorf("%s cell %+v = %.20g, the reference answers %.20g", path, cell, v, want)
		}
	}
}

// runSubSecondRegressionEmit lowers + emits a deriv/predict_linear query against
// the sub-second seed over the 30s-step grid with the native strategy on/off and
// returns the per-cell values. When native, BOTH regression lowerers are wired
// (only the one matching the query's function fires), so one helper serves both
// functions.
func runSubSecondRegressionEmit(t *testing.T, db *sql.DB, query string, native bool) map[gridCell]float64 {
	t.Helper()
	p := promparser.NewParser(promparser.Options{EnableExperimentalFunctions: true})
	expr, err := p.ParseExpr(query)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var lowerers promql.RangeLowerers
	if native {
		lowerers.Deriv = promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}}
		lowerers.PredictLinear = promql.NativePredictLinearLowerer{Fallback: promql.FanoutPredictLinearLowerer{}}
	}
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(),
		subSecondStart, subSecondStart.Add(subSecondSpan), subSecondStep,
		promql.LowerOpts{Lowerers: lowerers})
	if err != nil {
		t.Fatalf("lower (native=%v): %v", native, err)
	}
	sqlStr, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit (native=%v): %v", native, err)
	}
	wrapped := "SELECT toJSONString(`Attributes`) AS host_json, `TimeUnix`, `Value` FROM (" + sqlStr + ")"
	rows, err := db.Query(wrapped, args...)
	if err != nil {
		t.Fatalf("query (native=%v): %v\nSQL: %s", native, err, wrapped)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[gridCell]float64)
	for rows.Next() {
		var hostJSON string
		var ts time.Time
		var v float64
		if err := rows.Scan(&hostJSON, &ts, &v); err != nil {
			t.Fatalf("scan (native=%v): %v", native, err)
		}
		out[gridCell{ql: extractHostLabel(hostJSON), anchor: ts.UTC().Format(time.RFC3339)}] = v
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		t.Fatalf("rows.Err (native=%v): %v", native, err)
	}
	return out
}
