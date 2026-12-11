//go:build chdb || integration

package prom_test

import (
	"fmt"
	"maps"
	"math"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// fixtureSeries is one seeded series: its metric, its labels, whether it
// lives in the sum table (a counter) rather than the gauge table, and its
// samples — one per minute from fixtureStart, or at the offsets from
// fixtureStart `at` lists.
type fixtureSeries struct {
	metric  string
	labels  map[string]string
	counter bool
	values  []float64
	at      []time.Duration
}

// sampleTime is the timestamp of s's i-th sample.
func (s fixtureSeries) sampleTime(i int) time.Time {
	if s.at != nil {
		return fixtureStart.Add(s.at[i])
	}
	return fixtureStart.Add(time.Duration(i) * fixtureSampleStep)
}

// fixtureStart is the first sample's timestamp.
var fixtureStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// fixtureSampleStep is the spacing of a series' samples.
const fixtureSampleStep = time.Minute

// fixtureMinutes is how many samples every NaN-fixture series carries:
// minutes 0 through 10.
const fixtureMinutes = 11

// rampWithNaN returns value(i) at each minute i, with NaN at minute nanAt.
func rampWithNaN(value func(i int) float64, nanAt int) []float64 {
	out := make([]float64, fixtureMinutes)
	for i := range out {
		out[i] = value(i)
	}
	if nanAt >= 0 {
		out[nanAt] = math.NaN()
	}
	return out
}

func constant(v float64) []float64 {
	return rampWithNaN(func(int) float64 { return v }, -1)
}

// nanFirstMinute / nanLastMinute place a NaN at the first and the last
// sample of the five-minute window ending at 00:05, (00:00, 00:05].
const (
	nanFirstMinute = 1
	nanLastMinute  = 5
	rampTop        = 10
)

// nanExtremeSeries are the series the NaN pins read. Each ramp carries one
// NaN, at the first or the last position of the window ending at 00:05;
// nan_all is NaN throughout; the nan_inst and nan_total sets hold one series
// of NaNs beside numbers, ordered first by its labels.
var nanExtremeSeries = []fixtureSeries{
	{"nan_up", map[string]string{"case": "first"}, false, rampWithNaN(func(i int) float64 { return float64(i) }, nanFirstMinute), nil},
	{"nan_up", map[string]string{"case": "last"}, false, rampWithNaN(func(i int) float64 { return float64(i) }, nanLastMinute), nil},
	{"nan_down", map[string]string{"case": "first"}, false, rampWithNaN(func(i int) float64 { return float64(rampTop - i) }, nanFirstMinute), nil},
	{"nan_down", map[string]string{"case": "last"}, false, rampWithNaN(func(i int) float64 { return float64(rampTop - i) }, nanLastMinute), nil},
	{"nan_all", map[string]string{"case": "all"}, false, constant(math.NaN()), nil},
	{"nan_inst", map[string]string{"shard": "a"}, false, constant(math.NaN()), nil},
	{"nan_inst", map[string]string{"shard": "b"}, false, constant(3), nil},
	{"nan_inst", map[string]string{"shard": "c"}, false, constant(1), nil},
	{"nan_total", map[string]string{"shard": "a"}, true, constant(math.NaN()), nil},
	{"nan_total", map[string]string{"shard": "b"}, true, rampWithNaN(func(i int) float64 { return float64(60 * i) }, -1), nil},
	{"nan_total", map[string]string{"shard": "c"}, true, rampWithNaN(func(i int) float64 { return float64(30 * i) }, -1), nil},
	{"subsec", map[string]string{"host": "a"}, false, []float64{5, 10, 22, 27, 33, 47, 58, 61}, []time.Duration{
		500 * time.Millisecond, time.Minute, 2 * time.Minute, 2*time.Minute + 30*time.Second + 500*time.Millisecond,
		3 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5*time.Minute + 59*time.Second + 250*time.Millisecond,
	}},
}

// nanExtremeQueries are the queries whose answer a NaN sample must not decide
// once any number is beside it: every max / min reduction PromQL has.
var nanExtremeQueries = []string{
	`max_over_time(nan_up[5m])`,
	`min_over_time(nan_up[5m])`,
	`max_over_time(nan_down[5m])`,
	`min_over_time(nan_down[5m])`,
	`max_over_time(nan_up[5m:1m])`,
	`min_over_time(nan_down[5m:1m])`,
	`max_over_time(nan_all[5m])`,
	`min_over_time(nan_all[5m])`,
	`ts_of_max_over_time(nan_up[5m])`,
	`ts_of_min_over_time(nan_down[5m])`,
	`max(nan_inst)`,
	`min(nan_inst)`,
	`max_over_time(max(nan_inst)[5m:1m])`,
	`max(rate(nan_total[5m]))`,
	`min(rate(nan_total[5m]))`,
	// Not NaN extremes: the regression pair over samples straddling window
	// edges at sub-second offsets, which the native path the connected
	// server enables answers on its own slope unit.
	`deriv(subsec[5m])`,
	`predict_linear(subsec[5m], 600)`,
}

// nanExtremeEval is the instant the instant pins evaluate at, and the start
// of the range the range pins evaluate over, to nanExtremeRangeEnd.
var (
	nanExtremeEval     = fixtureStart.Add(5 * time.Minute)
	nanExtremeRangeEnd = fixtureStart.Add(10 * time.Minute)
)

// sortOrderSeries are the gauge series the sort-order pins read, one sample
// each at fixtureStart: values out of order, two pairs of equal values, one
// NaN, and per-`case` totals that order differently from the series they
// sum.
var sortOrderSeries = []fixtureSeries{
	{"edgewf", map[string]string{"case": "a", "shard": "1"}, false, []float64{88}, nil},
	{"edgewf", map[string]string{"case": "a", "shard": "2"}, false, []float64{0}, nil},
	{"edgewf", map[string]string{"case": "b", "shard": "1"}, false, []float64{0}, nil},
	{"edgewf", map[string]string{"case": "b", "shard": "2"}, false, []float64{10}, nil},
	{"edgewf", map[string]string{"case": "c", "shard": "1"}, false, []float64{20}, nil},
	{"edgewf", map[string]string{"case": "c", "shard": "2"}, false, []float64{math.NaN()}, nil},
	{"edgewf", map[string]string{"case": "d", "shard": "1"}, false, []float64{40}, nil},
	{"edgewf", map[string]string{"case": "d", "shard": "2"}, false, []float64{40}, nil},
	{"edgewf", map[string]string{"case": "e", "shard": "1"}, false, []float64{28}, nil},
	{"edgewf", map[string]string{"case": "e", "shard": "2"}, false, []float64{10}, nil},
}

// sortOrderQueries are the instant queries whose result order is the answer.
var sortOrderQueries = []string{
	`sort(edgewf)`,
	`sort_desc(edgewf)`,
	`sort(sum by (case) (edgewf))`,
	`sort_desc(sum by (case) (edgewf))`,
	`sort(edgewf * 2)`,
}

// sortOrderEval is the instant every sort pin evaluates at, inside the
// lookback of the samples.
var sortOrderEval = fixtureStart.Add(30 * time.Second)

// sortOrderRuns is how many times each sort query is asked: the order must be
// the same answer on every run, not on one lucky run.
const sortOrderRuns = 5

// cumulativeTemporality is OTel's AggregationTemporality value for a
// cumulative sum.
const cumulativeTemporality = 2

// fixtureInserts renders the INSERTs seeding series into the OTel-CH gauge
// and sum tables, naming only the columns every fixture schema carries.
func fixtureInserts(series []fixtureSeries) []string {
	var gauge, sum []string
	for _, s := range series {
		keys := slices.Sorted(maps.Keys(s.labels))
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, fmt.Sprintf("'%s', '%s'", k, s.labels[k]))
		}
		for i, v := range s.values {
			row := fmt.Sprintf("('%s', map(%s), toDateTime64('%s', 9), %s",
				s.metric, strings.Join(pairs, ", "),
				s.sampleTime(i).Format("2006-01-02 15:04:05.000"),
				fixtureFloat(v))
			if s.counter {
				sum = append(sum, row+fmt.Sprintf(", %d, true)", cumulativeTemporality))
			} else {
				gauge = append(gauge, row+")")
			}
		}
	}
	var out []string
	if len(gauge) > 0 {
		out = append(out, "INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) VALUES "+strings.Join(gauge, ", "))
	}
	if len(sum) > 0 {
		out = append(out, "INSERT INTO otel_metrics_sum (MetricName, Attributes, TimeUnix, Value, AggregationTemporality, IsMonotonic) VALUES "+strings.Join(sum, ", "))
	}
	return out
}

func fixtureFloat(v float64) string {
	if math.IsNaN(v) {
		return "nan"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// fixtureOracleSeries renders series for the reference engine.
func fixtureOracleSeries(series []fixtureSeries) []oracle.Series {
	out := make([]oracle.Series, 0, len(series))
	for _, s := range series {
		labels := map[string]string{"__name__": s.metric}
		maps.Copy(labels, s.labels)
		o := oracle.Series{Labels: labels}
		for i, v := range s.values {
			o.Points = append(o.Points, oracle.Point{TMillis: s.sampleTime(i).UnixMilli(), Value: v})
		}
		out = append(out, o)
	}
	return out
}

// fixtureChDBTables is the chDB schema the fixtures seed into: the columns
// the default OTel-CH metrics schema reads.
const fixtureChDBTables = `
CREATE TABLE otel_metrics_gauge (MetricName String, Attributes Map(String,String), ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '', TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
CREATE TABLE otel_metrics_sum (MetricName String, Attributes Map(String,String), ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '', TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0, AggregationTemporality Int32 DEFAULT 2, IsMonotonic Bool DEFAULT true) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
`

// fixtureChDBSeed is fixtureChDBTables plus the INSERTs for series.
func fixtureChDBSeed(series []fixtureSeries) string {
	return fixtureChDBTables + strings.Join(fixtureInserts(series), ";\n") + ";\n"
}

// assertNaNExtremesMatchPrometheus asks server every NaN-extreme query, as
// an instant query at nanExtremeEval and as a range query to
// nanExtremeRangeEnd, and requires the Prometheus engine's answer.
func assertNaNExtremesMatchPrometheus(t *testing.T, server *httptest.Server) {
	t.Helper()
	reference := fixtureOracleSeries(nanExtremeSeries)
	for _, query := range nanExtremeQueries {
		for _, r := range []struct {
			end  time.Time
			step time.Duration
		}{{nanExtremeEval, 0}, {nanExtremeRangeEnd, fixtureSampleStep}} {
			t.Run(fmt.Sprintf("%s/step=%s", query, r.step), func(t *testing.T) {
				want := referenceAnswer(t, reference, query, nanExtremeEval, r.end, r.step)
				if len(want) == 0 {
					t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", query)
				}
				assertSameAnswer(t, query, handlerAnswer(t, server, query, nanExtremeEval, r.end, r.step), want, false)
			})
		}
	}
}

// oneInstantSeries are the series the one-instant range pins read: two jobs
// of two le-labelled counters each, and two gauges, sampled every minute.
var oneInstantSeries = []fixtureSeries{
	{"xb_total", map[string]string{"job": "a", "le": "1"}, true, []float64{0, 0, 10, 10, 30, 30}, nil},
	{"xb_total", map[string]string{"job": "a", "le": "+Inf"}, true, []float64{0, 0, 20, 20, 50, 50}, nil},
	{"xb_total", map[string]string{"job": "b", "le": "1"}, true, []float64{0, 0, 1, 1, 2, 2}, nil},
	{"xb_total", map[string]string{"job": "b", "le": "+Inf"}, true, []float64{0, 0, 4, 4, 8, 8}, nil},
	{"xg", map[string]string{"job": "a"}, false, []float64{0, 10, 22, 33, 47, 58}, nil},
	{"xg", map[string]string{"job": "b"}, false, []float64{100, 97, 91, 82, 70, 55}, nil},
}

// oneInstantQueries are query_range expressions a range of one instant
// answers: shaping aggregations over range functions, and the operators
// over them that read the per-step timestamp of a range evaluation.
var oneInstantQueries = []string{
	`rate(xb_total[5m])`,
	`topk(1, rate(xb_total[5m]))`,
	`bottomk(1, rate(xb_total[5m]))`,
	`limitk(4, rate(xb_total[5m]))`,
	`count_values("v", rate(xb_total[5m]))`,
	`topk(2, sum_over_time(xb_total[5m]))`,
	`sum by (le) (rate(xb_total[5m]))`,
	`quantile(0.5, rate(xb_total[5m]))`,
	`rate(xb_total[5m]) * 2`,
	`rate(xb_total[5m]) + rate(xb_total[5m])`,
	`timestamp(rate(xb_total[5m]))`,
	`label_replace(rate(xb_total[5m]), "a", "b", "", "")`,
	`vector(1) + sum(rate(xb_total[5m]))`,
	`topk(2, xb_total)`,
	`count_values("v", xb_total)`,
	`deriv(xg[5m])`,
	`predict_linear(xg[5m], 60)`,
	`topk(1, deriv(xg[5m]))`,
	`sum(predict_linear(xg[5m], 60))`,
}

// oneInstantAt is the one instant of the range pins, and oneInstantStep
// their step.
var oneInstantAt = fixtureStart.Add(5 * time.Minute)

const oneInstantStep = time.Minute

// assertOneInstantRangesMatchPrometheus asks server every one-instant query
// as a query_range whose start is its end, and requires the one-step matrix
// the Prometheus engine answers.
func assertOneInstantRangesMatchPrometheus(t *testing.T, server *httptest.Server) {
	t.Helper()
	reference := fixtureOracleSeries(oneInstantSeries)
	for _, query := range oneInstantQueries {
		t.Run(query, func(t *testing.T) {
			want := referenceAnswer(t, reference, query, oneInstantAt, oneInstantAt, oneInstantStep)
			if len(want) == 0 {
				t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", query)
			}
			assertSameAnswer(t, query, handlerAnswer(t, server, query, oneInstantAt, oneInstantAt, oneInstantStep), want, false)
		})
	}
}
