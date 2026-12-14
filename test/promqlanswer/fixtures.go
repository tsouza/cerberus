package promqlanswer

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

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// Series is one seeded series: its metric, its labels, whether it
// lives in the sum table (a counter) rather than the gauge table, and its
// samples — one per minute from Start, or at the offsets from
// Start `at` lists.
type Series struct {
	metric  string
	labels  map[string]string
	counter bool
	values  []float64
	at      []time.Duration
}

// sampleTime is the timestamp of s's i-th sample.
func (s Series) sampleTime(i int) time.Time {
	if s.at != nil {
		return Start.Add(s.at[i])
	}
	return Start.Add(time.Duration(i) * SampleStep)
}

// Start is the first sample's timestamp.
var Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// SampleStep is the spacing of a series' samples.
const SampleStep = time.Minute

// rampMinutes is how many samples every NaN-fixture series carries:
// minutes 0 through 10.
const rampMinutes = 11

// rampWithNaN returns value(i) at each minute i, with NaN at minute nanAt.
func rampWithNaN(value func(i int) float64, nanAt int) []float64 {
	out := make([]float64, rampMinutes)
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

// NaNExtremeSeries are the series the NaN pins read. Each ramp carries one
// NaN, at the first or the last position of the window ending at 00:05;
// nan_all is NaN throughout; the nan_inst and nan_total sets hold one series
// of NaNs beside numbers, ordered first by its labels.
var NaNExtremeSeries = []Series{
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

// NaNExtremeQueries are the queries whose answer a NaN sample must not decide
// once any number is beside it: every max / min reduction PromQL has.
var NaNExtremeQueries = []string{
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

// NaNExtremeEval is the instant the instant pins evaluate at, and the start
// of the range the range pins evaluate over, to NaNExtremeRangeEnd.
var (
	NaNExtremeEval     = Start.Add(5 * time.Minute)
	NaNExtremeRangeEnd = Start.Add(10 * time.Minute)
)

// SortOrderSeries are the gauge series the sort-order pins read, one sample
// each at Start: values out of order, two pairs of equal values, one
// NaN, and per-`case` totals that order differently from the series they
// sum.
var SortOrderSeries = []Series{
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

// SortTieSeries are gauges of one value whose stored label sets order
// differently from the label sets the handler answers:
//
//   - tiewf: `x.b` and `x.y` sort before `x_a` as stored and after it as the
//     answered `x_b` and `x_y`;
//   - tiecoll: a series holding both `x.y` and `x_y` answers only `x_y`, so
//     its stored `x.y` value must not order it;
//   - tiedigit: `1abc` answers as `_1abc`, after `Zed`;
//   - a.b and aZ: the stored metric name `a.b` answers as `a_b`, after `aZ`.
//
// The reference engine returns equal values in the order its series were
// created, so each metric's series are listed in the order of their answered
// label sets.
var SortTieSeries = []Series{
	{"tiewf", map[string]string{"x_a": "1"}, false, []float64{5}, nil},
	{"tiewf", map[string]string{"x.b": "1"}, false, []float64{5}, nil},
	{"tiewf", map[string]string{"x.y": "1"}, false, []float64{5}, nil},
	{"tiecoll", map[string]string{"x_y": "5"}, false, []float64{5}, nil},
	{"tiecoll", map[string]string{"x.y": "1", "x_y": "9"}, false, []float64{5}, nil},
	{"tiedigit", map[string]string{"Zed": "1"}, false, []float64{5}, nil},
	{"tiedigit", map[string]string{"1abc": "1"}, false, []float64{5}, nil},
	{"aZ", map[string]string{"tie": "name"}, false, []float64{5}, nil},
	{"a.b", map[string]string{"tie": "name"}, false, []float64{5}, nil},
}

// SortTieQueries are the instant queries over SortTieSeries whose result
// order is the answer.
var SortTieQueries = []string{
	`sort(tiewf)`,
	`sort_desc(tiewf)`,
	`sort(tiecoll)`,
	`sort(tiedigit)`,
	`sort({__name__=~"a.b|aZ"})`,
}

// SortOrderQueries are the instant queries whose result order is the answer.
var SortOrderQueries = []string{
	`sort(edgewf)`,
	`sort_desc(edgewf)`,
	`sort(sum by (case) (edgewf))`,
	`sort_desc(sum by (case) (edgewf))`,
	`sort(edgewf * 2)`,
}

// SortOrderEval is the instant every sort pin evaluates at, inside the
// lookback of the samples.
var SortOrderEval = Start.Add(30 * time.Second)

// SortOrderRuns is how many times each sort query is asked: the order must be
// the same answer on every run, not on one lucky run.
const SortOrderRuns = 5

// cumulativeTemporality is OTel's AggregationTemporality value for a
// cumulative sum.
const cumulativeTemporality = 2

// Inserts renders the INSERTs seeding series into the OTel-CH gauge
// and sum tables, naming only the columns every fixture schema carries.
func Inserts(series []Series) []string {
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
				sampleLiteral(v))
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

// sampleLiteral renders v as a VALUES literal ClickHouse reads back as v
// exactly: the shortest round-tripping decimal, in positional notation.
// ClickHouse's text float reader can land an exponent-notation literal
// (1.0005406020027682e+06) one unit in the last place off the float64 it
// denotes, which the reference engine, reading v itself, does not.
func sampleLiteral(v float64) string {
	if math.IsNaN(v) {
		return "nan"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// OracleSeries renders series for the reference engine, under the label set
// cerberus answers them with.
func OracleSeries(series []Series) []oracle.Series {
	out := make([]oracle.Series, 0, len(series))
	for _, s := range series {
		labels := format.NormalizeLabelMap(format.WithMetricName(s.labels, s.metric))
		o := oracle.Series{Labels: labels}
		for i, v := range s.values {
			o.Points = append(o.Points, oracle.Point{TMillis: s.sampleTime(i).UnixMilli(), Value: v})
		}
		out = append(out, o)
	}
	return out
}

// chDBTables is the chDB schema the fixtures seed into: the columns
// the default OTel-CH metrics schema reads.
const chDBTables = `
CREATE TABLE otel_metrics_gauge (
    MetricName String, Attributes Map(String,String), ResourceAttributes Map(String,String) DEFAULT map(),
    ServiceName String DEFAULT '', TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
CREATE TABLE otel_metrics_sum (
    MetricName String, Attributes Map(String,String), ResourceAttributes Map(String,String) DEFAULT map(),
    ServiceName String DEFAULT '', TimeUnix DateTime64(9), Value Float64, Flags UInt32 DEFAULT 0,
    AggregationTemporality Int32 DEFAULT 2, IsMonotonic Bool DEFAULT true
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
`

// ChDBSeed is chDBTables plus the INSERTs for series.
func ChDBSeed(series []Series) string {
	return chDBTables + strings.Join(Inserts(series), ";\n") + ";\n"
}

// AssertNaNExtremesMatchPrometheus asks server every NaN-extreme query, as
// an instant query at NaNExtremeEval and as a range query to
// NaNExtremeRangeEnd, and requires the Prometheus engine's answer.
func AssertNaNExtremesMatchPrometheus(t *testing.T, server *httptest.Server) {
	t.Helper()
	reference := OracleSeries(NaNExtremeSeries)
	for _, query := range NaNExtremeQueries {
		for _, r := range []struct {
			end  time.Time
			step time.Duration
		}{{NaNExtremeEval, 0}, {NaNExtremeRangeEnd, SampleStep}} {
			t.Run(fmt.Sprintf("%s/step=%s", query, r.step), func(t *testing.T) {
				want := ReferenceAnswer(t, reference, query, NaNExtremeEval, r.end, r.step)
				if len(want) == 0 {
					t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", query)
				}
				AssertSameAnswer(t, query, HandlerAnswer(t, server, query, NaNExtremeEval, r.end, r.step), want, false)
			})
		}
	}
}

// OneInstantSeries are the series the one-instant range pins read: two jobs
// of two le-labelled counters each, and two gauges, sampled every minute.
var OneInstantSeries = []Series{
	{"xb_total", map[string]string{"job": "a", "le": "1"}, true, []float64{0, 0, 10, 10, 30, 30}, nil},
	{"xb_total", map[string]string{"job": "a", "le": "+Inf"}, true, []float64{0, 0, 20, 20, 50, 50}, nil},
	{"xb_total", map[string]string{"job": "b", "le": "1"}, true, []float64{0, 0, 1, 1, 2, 2}, nil},
	{"xb_total", map[string]string{"job": "b", "le": "+Inf"}, true, []float64{0, 0, 4, 4, 8, 8}, nil},
	{"xg", map[string]string{"job": "a"}, false, []float64{0, 10, 22, 33, 47, 58}, nil},
	{"xg", map[string]string{"job": "b"}, false, []float64{100, 97, 91, 82, 70, 55}, nil},
}

// OneInstantQueries are query_range expressions a range of one instant
// answers: shaping aggregations over range functions, and the operators
// over them that read the per-step timestamp of a range evaluation.
var OneInstantQueries = []string{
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

// OneInstantAt is the one instant of the range pins, and OneInstantStep
// their step.
var OneInstantAt = Start.Add(5 * time.Minute)

const OneInstantStep = time.Minute

// AssertOneInstantRangesMatchPrometheus asks server every one-instant query
// as a query_range whose start is its end, and requires the one-step matrix
// the Prometheus engine answers.
func AssertOneInstantRangesMatchPrometheus(t *testing.T, server *httptest.Server) {
	t.Helper()
	reference := OracleSeries(OneInstantSeries)
	for _, query := range OneInstantQueries {
		t.Run(query, func(t *testing.T) {
			want := ReferenceAnswer(t, reference, query, OneInstantAt, OneInstantAt, OneInstantStep)
			if len(want) == 0 {
				t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", query)
			}
			AssertSameAnswer(t, query, HandlerAnswer(t, server, query, OneInstantAt, OneInstantAt, OneInstantStep), want, false)
		})
	}
}

// LargeMagnitudeSeries are gauges scattered in a 1000-wide band above 1e6 and
// above 1e9, one sample a minute for minutes 0 through 10: where a
// least-squares slope loses most of its digits to cancellation, so two
// computations that round differently disagree.
var LargeMagnitudeSeries = []Series{
	{"big_gauge", map[string]string{"base": "1e+06"}, false, []float64{
		1000049.1904016049, 1000956.9483069034, 1000709.9152908812, 1000867.3165285295,
		1000577.947880737, 1000540.6020027682, 1000606.0052561346, 1000123.3854511516,
		1000338.4850827189, 1000720.3229379829, 1000713.4703534197,
	}, nil},
	{"big_gauge", map[string]string{"base": "1e+09"}, false, []float64{
		1000000225.5652463, 1000000186.835222, 1000000416.4924768, 1000000195.8317159,
		1000000436.2505567, 1000000048.7818716, 1000000730.3087183, 1000000119.6930522,
		1000000145.0067714, 1000000885.9252682, 1000000307.9453214,
	}, nil},
}

// LargeMagnitudeCase is one query over the large-magnitude gauges, asked as
// an instant query at NaNExtremeEval (Step 0) or as a range query from
// NaNExtremeEval to NaNExtremeRangeEnd every Step.
type LargeMagnitudeCase struct {
	Query string
	Step  time.Duration
}

// LargeMagnitudePredictLinear are predict_linear's large-magnitude cases.
var LargeMagnitudePredictLinear = []LargeMagnitudeCase{
	{`predict_linear(big_gauge[5m], 600)`, 0},
	{`predict_linear(big_gauge[5m], 600)`, SampleStep},
}

// LargeMagnitudeDeriv are deriv's large-magnitude cases, instant and range.
var LargeMagnitudeDeriv = []LargeMagnitudeCase{
	{`deriv(big_gauge[5m])`, 0},
	{`deriv(big_gauge[5m])`, SampleStep},
}

// end is the last evaluation instant of c.
func (c LargeMagnitudeCase) end() time.Time {
	if c.Step > 0 {
		return NaNExtremeRangeEnd
	}
	return NaNExtremeEval
}

// AssertLargeMagnitudeMatchesPrometheus asks server every case and requires
// the Prometheus engine's answer.
func AssertLargeMagnitudeMatchesPrometheus(t *testing.T, server *httptest.Server, cases []LargeMagnitudeCase) {
	t.Helper()
	reference := OracleSeries(LargeMagnitudeSeries)
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/step=%s", c.Query, c.Step), func(t *testing.T) {
			want := ReferenceAnswer(t, reference, c.Query, NaNExtremeEval, c.end(), c.Step)
			if len(want) == 0 {
				t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", c.Query)
			}
			AssertSameAnswer(t, c.Query, HandlerAnswer(t, server, c.Query, NaNExtremeEval, c.end(), c.Step), want, false)
		})
	}
}

// AssertLargeMagnitudeDrift asks server every case and requires the
// Prometheus engine's samples, each value within maxRelative of
// Prometheus's, and at least one value outside the parity oracle's
// comparison: the answer of a server whose fit is a different rounding of
// the same slope. It fails when the drift grows past maxRelative and when it
// disappears, so either change is seen.
func AssertLargeMagnitudeDrift(t *testing.T, server *httptest.Server, cases []LargeMagnitudeCase, maxRelative float64) {
	t.Helper()
	reference := OracleSeries(LargeMagnitudeSeries)
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/step=%s", c.Query, c.Step), func(t *testing.T) {
			want := sortedAnswer(ReferenceAnswer(t, reference, c.Query, NaNExtremeEval, c.end(), c.Step))
			got := sortedAnswer(HandlerAnswer(t, server, c.Query, NaNExtremeEval, c.end(), c.Step))
			if len(want) == 0 || len(got) != len(want) {
				t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", c.Query, Render(got), Render(want))
			}
			drifted := false
			for i := range want {
				if !labels.Equal(labels.FromMap(got[i].labels), labels.FromMap(want[i].labels)) || got[i].tMillis != want[i].tMillis {
					t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", c.Query, Render(got), Render(want))
				}
				if relative := math.Abs(got[i].value-want[i].value) / math.Abs(want[i].value); relative > maxRelative {
					t.Fatalf("%s: %s at %d is %.17g, %.2e relative from Prometheus's %.17g, past the measured drift %.2e",
						c.Query, Render(got[i:i+1]), got[i].tMillis, got[i].value, relative, want[i].value, maxRelative)
				}
				drifted = drifted || !oracle.EqualValues(got[i].value, want[i].value)
			}
			if !drifted {
				t.Fatalf("%s: every value agrees with Prometheus within the parity oracle's comparison; "+
					"the drift this case pins is gone, so the server now belongs with the exact ones", c.Query)
			}
		})
	}
}

// MixedPrecisionSeries are two gauges near 1e9 sampled every minute for
// minutes 0 through 10, of which a also holds one sample at 30.5 s: the
// windows of a five-minute range that end at minutes 1 through 5 hold that
// sub-second sample, and the windows ending at minutes 6 through 10 hold
// exactly b's whole-second samples.
var MixedPrecisionSeries = func() []Series {
	at := []time.Duration{0, mixedPrecisionSubSecondSample}
	for minute := 1; minute < rampMinutes; minute++ {
		at = append(at, time.Duration(minute)*SampleStep)
	}
	whole := LargeMagnitudeSeries[1].values
	withSubSecond := append([]float64{whole[0], mixedPrecisionSubSecondValue}, whole[1:]...)
	return []Series{
		{"mix_gauge", map[string]string{"series": "a"}, false, withSubSecond, at},
		{"mix_gauge", map[string]string{"series": "b"}, false, slices.Clone(whole), nil},
	}
}()

// mixedPrecisionSubSecondSample is the offset of series a's sub-second
// sample, half a second past a whole second.
const mixedPrecisionSubSecondSample = 30*time.Second + 500*time.Millisecond

// mixedPrecisionSubSecondValue is the value of series a's sub-second sample.
const mixedPrecisionSubSecondValue = 1000000512.375

// MillisecondFitDrift bounds how far, relative to Prometheus's, the slope of a
// window holding MixedPrecisionSeries' sub-second sample sits on a server
// whose timeSeriesDerivToGrid reports per millisecond: the fit there runs
// over millisecond x values, not Prometheus's seconds, and at values near 1e9
// the slope's cancellation carries that rounding to 3.5e-9 (cerberus issue
// #4820).
const MillisecondFitDrift = 1e-8

// MixedPrecisionDeriv is the query the mixed-precision pins ask.
const MixedPrecisionDeriv = `deriv(mix_gauge[5m])`

// MixedPrecisionPredictLinear is predict_linear's mixed-precision query.
const MixedPrecisionPredictLinear = `predict_linear(mix_gauge[5m], 600)`

// askMixedPrecision asks server query as a range query from NaNExtremeEval
// to NaNExtremeRangeEnd every SampleStep and as an instant query at each of
// those steps, and hands check each answer with the Prometheus engine's over
// reference.
func askMixedPrecision(t *testing.T, server *httptest.Server, reference []oracle.Series, query string, check func(t *testing.T, got, want []Sample)) {
	t.Helper()
	t.Run(query+"/range", func(t *testing.T) {
		check(t, HandlerAnswer(t, server, query, NaNExtremeEval, NaNExtremeRangeEnd, SampleStep),
			ReferenceAnswer(t, reference, query, NaNExtremeEval, NaNExtremeRangeEnd, SampleStep))
	})
	for at := NaNExtremeEval; !at.After(NaNExtremeRangeEnd); at = at.Add(SampleStep) {
		t.Run(fmt.Sprintf("%s/instant@%s", query, at.Sub(Start)), func(t *testing.T) {
			check(t, HandlerAnswer(t, server, query, at, at, 0), ReferenceAnswer(t, reference, query, at, at, 0))
		})
	}
}

// AssertMixedPrecisionExact asks server each of queries over
// MixedPrecisionSeries, range and instant ([askMixedPrecision]), and
// requires the Prometheus engine's answer in every window, the windows
// holding the sub-second sample included: the answer of a fit that runs
// Prometheus's own arithmetic.
func AssertMixedPrecisionExact(t *testing.T, server *httptest.Server, queries ...string) {
	t.Helper()
	reference := OracleSeries(MixedPrecisionSeries)
	for _, query := range queries {
		askMixedPrecision(t, server, reference, query, func(t *testing.T, got, want []Sample) {
			t.Helper()
			if len(want) == 0 {
				t.Fatalf("%s: the reference engine answers no sample — the fixture must exercise the query", query)
			}
			AssertSameAnswer(t, query, got, want, false)
		})
	}
}

// mixedPrecisionWindow is MixedPrecisionDeriv's range.
const mixedPrecisionWindow = 5 * time.Minute

// holdsSubSecondSample reports whether the window of s ending at tMillis
// holds series a's sub-second sample.
func holdsSubSecondSample(s Sample) bool {
	sample := Start.Add(mixedPrecisionSubSecondSample)
	end := time.UnixMilli(s.tMillis)
	return s.labels["series"] == "a" && sample.After(end.Add(-mixedPrecisionWindow)) && !sample.After(end)
}

// AssertMixedPrecisionMatchesPrometheus asks server MixedPrecisionDeriv as a
// range query from NaNExtremeEval to NaNExtremeRangeEnd every SampleStep and
// as an instant query at each of those steps, and compares every window with
// the Prometheus engine's slope. A window that holds only whole-second
// samples must agree within the parity oracle's comparison when
// wholeSecondExact is set, and within subSecondMaxRelative otherwise; a
// window that holds the sub-second sample must agree within
// subSecondMaxRelative, which is the measured drift of a fit that does not
// run Prometheus's arithmetic, and at least one value must drift past the
// oracle's comparison, so the pin sees the drift both grow and disappear.
func AssertMixedPrecisionMatchesPrometheus(t *testing.T, server *httptest.Server, wholeSecondExact bool, subSecondMaxRelative float64) {
	t.Helper()
	reference := OracleSeries(MixedPrecisionSeries)
	var drifted bool
	check := func(t *testing.T, got, want []Sample) {
		t.Helper()
		got, want = sortedAnswer(got), sortedAnswer(want)
		if len(want) == 0 || len(got) != len(want) {
			t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", MixedPrecisionDeriv, Render(got), Render(want))
		}
		for i := range want {
			if !labels.Equal(labels.FromMap(got[i].labels), labels.FromMap(want[i].labels)) || got[i].tMillis != want[i].tMillis {
				t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", MixedPrecisionDeriv, Render(got), Render(want))
			}
			equal := oracle.EqualValues(got[i].value, want[i].value)
			if wholeSecondExact && !holdsSubSecondSample(want[i]) {
				if !equal {
					t.Fatalf("%s: whole-second window %s answered %.17g, Prometheus %.17g",
						MixedPrecisionDeriv, Render(want[i:i+1]), got[i].value, want[i].value)
				}
				continue
			}
			if relative := math.Abs(got[i].value-want[i].value) / math.Abs(want[i].value); relative > subSecondMaxRelative {
				t.Fatalf("%s: window %s answered %.17g, %.2e relative from Prometheus's %.17g, past the measured drift %.2e",
					MixedPrecisionDeriv, Render(want[i:i+1]), got[i].value, relative, want[i].value, subSecondMaxRelative)
			}
			drifted = drifted || !equal
		}
	}
	askMixedPrecision(t, server, reference, MixedPrecisionDeriv, check)
	if !drifted {
		t.Fatalf("%s: every window agrees with Prometheus within the parity oracle's comparison; "+
			"the drift this pin bounds is gone, so the bound belongs to the exact windows", MixedPrecisionDeriv)
	}
}
