//go:build chdb

// chDB proof, against the Prometheus reference engine, that predict_linear
// forecasts from the evaluation instant whatever `@` and `offset` do to its
// window, that the regression x-axis keeps a sample's or a pin's fractional
// second, and that predict_linear over an `@`-pinned subquery fits the pinned
// window and forecasts from each evaluation instant, in instant and range
// mode. Every expected answer is the in-process Prometheus engine's own,
// compared bit for bit.
package promql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/kahansum"
	"golang.org/x/tools/txtar"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/spec"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// predictEvalLineOrigin is the instant at which both seeded series cross
// zero. Every sample sits on the line `value = seconds since origin`, so the
// regression is exact and a forecast is that line read at the forecast
// instant.
var predictEvalLineOrigin = time.Date(2026, 1, 1, 0, 40, 0, 0, time.UTC)

// predictEvalSeries are three series on the line through
// predictEvalLineOrigin with slope one: `line` at whole seconds, and
// `subsecond` and `refit` at fractional ones. Each sample's value is its
// seconds since the origin.
var predictEvalSeries = []struct {
	name    string
	offsets []time.Duration
}{
	{"line", []time.Duration{0, 4*time.Minute + 16*time.Second}},
	{"subsecond", []time.Duration{
		500 * time.Millisecond, 4*time.Minute + 16250*time.Millisecond, 5*time.Minute + 750*time.Millisecond,
	}},
	{"refit", []time.Duration{
		time.Minute + 45750*time.Millisecond, 2*time.Minute + 43500*time.Millisecond, 5*time.Minute + 29500*time.Millisecond,
	}},
}

// predictEvalJob is the job label every seeded series carries.
const predictEvalJob = "a"

// predictEvalSeed renders predictEvalSeries as the fixture's seed.
func predictEvalSeed() string {
	var rows []string
	for _, series := range predictEvalSeries {
		for _, offset := range series.offsets {
			rows = append(rows, fmt.Sprintf("    ('%s', map('job', '%s'), toDateTime64('%s', 9), %s)",
				series.name, predictEvalJob, predictEvalLineOrigin.Add(offset).Format("2006-01-02 15:04:05.999999999"),
				strconv.FormatFloat(offset.Seconds(), 'f', -1, 64)))
		}
	}
	return "CREATE TABLE otel_metrics_gauge (MetricName String, Attributes Map(String, String), TimeUnix DateTime64(9), Value Float64) " +
		"ENGINE = MergeTree ORDER BY (MetricName, Attributes, TimeUnix);\n" +
		"INSERT INTO otel_metrics_gauge VALUES\n" + strings.Join(rows, ",\n") + ";\n"
}

// predictEvalOracleSeries renders predictEvalSeries as the Prometheus
// engine's input.
func predictEvalOracleSeries() []oracle.Series {
	out := make([]oracle.Series, 0, len(predictEvalSeries))
	for _, series := range predictEvalSeries {
		points := make([]oracle.Point, 0, len(series.offsets))
		for _, offset := range series.offsets {
			points = append(points, oracle.Point{
				TMillis: predictEvalLineOrigin.Add(offset).UnixMilli(), Value: offset.Seconds(),
			})
		}
		out = append(out, oracle.Series{
			Labels: map[string]string{"__name__": series.name, "job": predictEvalJob}, Points: points,
		})
	}
	return out
}

// predictEvalInstant is the instant query's evaluation instant and the
// range query's last step. The range query starts predictEvalRangeSteps
// one-minute steps earlier.
var predictEvalInstant = time.Date(2026, 1, 1, 0, 46, 10, 0, time.UTC)

const predictEvalRangeSteps = 2

// predictEvalHorizon is the forecast horizon, in seconds, every case asks.
const predictEvalHorizon = 60

// predictEvalAnswer is a case's answer at one evaluation instant, and
// whether the case answers there at all.
type predictEvalAnswer func(at time.Time) (float64, bool)

// predictEvalForecast answers the line read predictEvalHorizon seconds past
// the evaluation instant, from the first evaluation instant from on.
func predictEvalForecast(from time.Time) predictEvalAnswer {
	return func(at time.Time) (float64, bool) {
		return at.Sub(predictEvalLineOrigin).Seconds() + predictEvalHorizon, !at.Before(from)
	}
}

// predictEvalSlope answers the line's slope from the evaluation instant from
// on.
func predictEvalSlope(from time.Time) predictEvalAnswer {
	return func(at time.Time) (float64, bool) { return 1, !at.Before(from) }
}

// predictEvalTimeForecast answers what predict_linear over a time()
// subquery forecasts: the evaluation instant's Unix seconds plus the
// horizon. Its series carries no label.
func predictEvalTimeForecast(at time.Time) (float64, bool) {
	return float64(at.Unix() + predictEvalHorizon), true
}

// predictEvalPoint is one sample a regression is fitted over.
type predictEvalPoint struct {
	at    time.Time
	value float64
}

// predictEvalRegression answers what Prometheus's predict_linear forecasts
// over points, predictEvalHorizon seconds past the evaluation instant, at
// every evaluation instant. It transcribes linearRegression
// (promql/functions.go:2307) and funcPredictLinear's
// `slope*duration + intercept` (promql/functions.go:2399) of
// github.com/prometheus/prometheus v0.316.0, the go.mod replace's
// tsouza/prometheus v0.316.0-cerberus-parser.2, with the evaluation instant
// as the intercept time. The test asserts it equals the engine bit for bit.
func predictEvalRegression(points ...predictEvalPoint) predictEvalAnswer {
	return func(at time.Time) (float64, bool) {
		var n, sumX, cX, sumY, cY, sumXY, cXY, sumX2, cX2 float64
		for _, p := range points {
			n++
			x := float64(p.at.UnixMilli()-at.UnixMilli()) / millisPerSecond
			sumX, cX = kahansum.Inc(x, sumX, cX)
			sumY, cY = kahansum.Inc(p.value, sumY, cY)
			sumXY, cXY = kahansum.Inc(x*p.value, sumXY, cXY)
			sumX2, cX2 = kahansum.Inc(x*x, sumX2, cX2)
		}
		sumX += cX
		sumY += cY
		sumXY += cXY
		sumX2 += cX2
		slope := (sumXY - sumX*sumY/n) / (sumX2 - sumX*sumX/n)
		intercept := sumY/n - slope*sumX/n
		return slope*predictEvalHorizon + intercept, true
	}
}

// TestPredictLinearEvaluationInstantParity_ChDB pins cerberus issues #3878
// and #3884 against the Prometheus reference engine. Each case's answer is
// written out by hand and asserted equal, bit for bit, to the engine's; the
// engine's answer is the row set cerberus must reproduce exactly.
func TestPredictLinearEvaluationInstantParity_ChDB(t *testing.T) {
	const fixturePermissions = 0o600
	// fractionalPin is 00:45:30.5, wholePin 00:45:30, and subqueryPin
	// 00:45:00; all three lie after every sample of `line`.
	const (
		fractionalPin = "1767228330.5"
		wholePin      = "1767228330"
		subqueryPin   = "1767228300"
	)
	first := predictEvalInstant.Add(-predictEvalRangeSteps * time.Minute)
	second := first.Add(time.Minute)
	// line[10m:1m] @ fractionalPin steps at 00:36..00:45; the first sample
	// of `line` is at 00:40, so the steps 00:40..00:44 read 0 and 00:45 reads
	// the 00:44:16 sample, 256.
	minute := func(m int) time.Time { return predictEvalLineOrigin.Add(time.Duration(m) * time.Minute) }
	pinnedSelectorSubquery := predictEvalRegression(
		predictEvalPoint{minute(0), 0}, predictEvalPoint{minute(1), 0}, predictEvalPoint{minute(2), 0},
		predictEvalPoint{minute(3), 0}, predictEvalPoint{minute(4), 0}, predictEvalPoint{minute(5), 256},
	)
	cases := []struct {
		name   string
		query  string
		answer predictEvalAnswer
		// unlabelled marks a case over vector(), whose series has no label.
		unlabelled bool
	}{
		// #3884: the pin only chooses the window; the forecast starts at
		// the evaluation instant, to the millisecond.
		{"fractional_pin", `predict_linear(line[10m] @ ` + fractionalPin + `, 60)`, predictEvalForecast(first), false},
		{"whole_pin", `predict_linear(line[10m] @ ` + wholePin + `, 60)`, predictEvalForecast(first), false},
		{"fractional_pin_offset", `predict_linear(line[10m] @ ` + fractionalPin + ` offset 30s, 60)`, predictEvalForecast(first), false},
		{"fractional_pin_computed_horizon", `predict_linear(line[10m] @ ` + fractionalPin + `, scalar(vector(60)))`, predictEvalForecast(first), false},
		{"end_pin", `predict_linear(line[10m] @ end(), 60)`, predictEvalForecast(first), false},
		// An offset moves the window, never the instant forecast from.
		{"offset", `predict_linear(line[10m] offset 30s, 60)`, predictEvalForecast(second), false},
		{"subquery_offset", `predict_linear(vector(time())[5m:1m] offset 30s, 60)`, predictEvalTimeForecast, true},
		// The regression x-axis keeps every sample's fractional second.
		{"subsecond_samples", `predict_linear(subsecond[10m], 60)`, predictEvalForecast(second), false},
		{"subsecond_samples_fractional_pin", `predict_linear(subsecond[10m] @ ` + fractionalPin + `, 60)`, predictEvalForecast(first), false},
		// The pinned window holds the same samples at every step, but
		// Prometheus fits them again with each step's evaluation instant as
		// the intercept time. On these samples that refit lands on the line
		// at every step, where one fit at the pin advanced to each step does
		// not.
		{"pinned_window_refit", `predict_linear(refit[10m] @ ` + fractionalPin + `, 60)`, predictEvalForecast(first), false},
		{"subsecond_deriv", `deriv(subsecond[10m])`, predictEvalSlope(second), false},
		{"subsecond_deriv_fractional_pin", `deriv(subsecond[10m] @ ` + fractionalPin + `)`, predictEvalSlope(first), false},
		// The pin fixes the subquery's window; the forecast starts at the
		// evaluation instant.
		{"pinned_constant_subquery", `predict_linear(vector(time())[5m:1m] @ ` + subqueryPin + `, 60)`, predictEvalTimeForecast, true},
		{"pinned_selector_subquery", `predict_linear(line[10m:1m] @ ` + fractionalPin + `, 60)`, pinnedSelectorSubquery, false},
		{"end_pinned_subquery", `predict_linear((vector(time())[5m:1m] @ end()), 60)`, predictEvalTimeForecast, true},
	}
	for _, rangeMode := range []bool{false, true} {
		for _, tc := range cases {
			mode := "instant"
			if rangeMode {
				mode = "range"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				start, step, endpoint := predictEvalInstant, time.Duration(0), "/api/v1/query"
				if rangeMode {
					start, step, endpoint = first, time.Minute, "/api/v1/query_range"
				}
				expr, err := parser.NewParser(parser.Options{}).ParseExpr(tc.query)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), start, predictEvalInstant, step)
				if err != nil {
					t.Fatalf("LowerAtRange(%q): %v", tc.query, err)
				}
				plan = spec.AssertScanTimeBoundAccepts(t, plan)
				sql, args, err := chsql.Emit(context.Background(), plan)
				if err != nil {
					t.Fatal(err)
				}
				// The answer's own columns: the reported instant only in range
				// mode, where it differs per step.
				cells := [][]any{}
				projection := "`Attributes`, `Value`"
				if rangeMode {
					projection = "`Attributes`, `TimeUnix`, `Value`"
				}
				reference, err := oracle.Evaluate(t, predictEvalOracleSeries(), oracle.Query{
					Expr: tc.query, Start: start, End: predictEvalInstant, Step: step,
				})
				if err != nil {
					t.Fatalf("reference engine: %v", err)
				}
				assertPredictEvalHandAnswer(t, reference, tc.answer, tc.unlabelled, start)
				for _, r := range reference {
					if rangeMode {
						cells = append(cells, []any{r.Labels, time.UnixMilli(r.TMillis).UTC().Format(time.RFC3339Nano), r.Value})
					} else {
						cells = append(cells, []any{r.Labels, r.Value})
					}
				}
				sql = "SELECT " + projection + " FROM (" + sql + ")"
				expected, err := json.Marshal(cells)
				if err != nil {
					t.Fatal(err)
				}
				archive := &txtar.Archive{Files: []txtar.File{
					{Name: "query.promql", Data: []byte(tc.query + "\n")},
					{Name: "parity", Data: []byte("oracle: prometheus\nendpoint: " + endpoint + "\nscope: full\n")},
					{Name: "seed", Data: []byte(predictEvalSeed())},
					{Name: "expected_rows", Data: expected},
				}}
				path := filepath.Join(t.TempDir(), "predict_linear_eval_instant.txtar")
				if err := os.WriteFile(path, txtar.Format(archive), fixturePermissions); err != nil {
					t.Fatal(err)
				}
				fixture, err := spec.Load(path)
				if err != nil {
					t.Fatal(err)
				}
				actual := spec.RunRoundTripSQL(t, fixture, sql, args)
				spec.RunParity(t, fixture, spec.ParityEval{Start: start, End: predictEvalInstant, Step: step}, actual)
			})
		}
	}
}

// assertPredictEvalHandAnswer asserts that the engine's reference answer is
// answer, bit for bit, at every evaluation instant from start on: the same
// instants, the case's labels, and the same float64 bits. The round trip
// then compares cerberus's rows to reference with ==, which is bit equality
// for any value but zero and NaN, so a reference holding either fails here.
func assertPredictEvalHandAnswer(
	t *testing.T, reference []oracle.Result, answer predictEvalAnswer, unlabelled bool, start time.Time,
) {
	t.Helper()
	labels := map[string]string{"job": predictEvalJob}
	if unlabelled {
		labels = map[string]string{}
	}
	var instants []time.Time
	for at := start; !at.After(predictEvalInstant); at = at.Add(time.Minute) {
		if _, ok := answer(at); ok {
			instants = append(instants, at)
		}
	}
	if len(reference) != len(instants) {
		t.Fatalf("reference engine answers %d samples (%+v), the hand answer %d", len(reference), reference, len(instants))
	}
	for i, r := range reference {
		at := instants[i]
		want, _ := answer(at)
		switch {
		case r.Histogram != nil:
			t.Fatalf("reference sample %d is a histogram: %+v", i, r)
		case r.TMillis != at.UnixMilli():
			t.Fatalf("reference sample %d at %d, the hand answer at %d", i, r.TMillis, at.UnixMilli())
		case !maps.Equal(r.Labels, labels):
			t.Fatalf("reference sample %d labelled %v, want %v", i, r.Labels, labels)
		case r.Value == 0 || math.IsNaN(r.Value):
			t.Fatalf("reference sample %d is %v, which == does not compare by its bits", i, r.Value)
		case math.Float64bits(r.Value) != math.Float64bits(want):
			t.Fatalf("reference sample %d at %s is %v, the hand answer %v", i, at.Format(time.RFC3339Nano), r.Value, want)
		}
	}
}
