//go:build chdb

package prom_test

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chclienttest"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// The tie-order seed: series whose values tie, so topk, bottomk and limitk
// choose among equals.
//
//   - tie_flat: tieSeriesCount gauges, every sample tieFlatValue.
//   - tie_step: tieSeriesCount gauges; at each sample one series in
//     tieStepPeriod holds tieStepHigh and the rest tieStepLow, and which one
//     moves every tieStepHold samples, so every range step has its own tie.
//   - tie_nan: tieSeriesCount gauges; the label-earliest tieNaNSeries of
//     them are NaN at every sample and the rest tieFlatValue, so NaN is the
//     first value read and every K a query keeps is filled by tied numbers.
//   - tie_k: the one-sample scalar a computed K reads, tieComputedK.
//   - tie_hist: tieHistSeriesCount classic histograms whose series fall in
//     tieHistClasses classes with identical histories. The class holding the
//     largest (and the one holding the smallest) cumulative count differs per
//     bucket and moves every tieStepHold samples, so `topk by (le)` and
//     `bottomk by (le)` pick a different tied class at every bound and step.
//
// Every tie the queries below break is a tie among a group's best (or, for
// limitk, among all of its) values: no strictly better series follows the
// tied ones, so the reference heap never evicts a tied series it admitted
// and its choice is the first series it reads.
const (
	tieSeriesCount     = 40
	tieHistSeriesCount = 24
	tieHistClasses     = 3
	tieFlatValue       = 7
	tieStepPeriod      = 4
	tieStepHigh        = 9
	tieStepLow         = 5
	tieStepHold        = 2
	tieComputedK       = 3
	tieNaNSeries       = 10
	tieSamples         = 31
	// tieRuns is how many times each query runs; every run must return the
	// first run's body byte for byte.
	tieRuns = 20
	// tieInsertBatches splits the seed's rows across that many INSERTs, so
	// the table holds several parts.
	tieInsertBatches = 4
)

// tieSeedStart is the first sample instant of every tie series.
var tieSeedStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// tieHistBounds are tie_hist's explicit bucket bounds; the +Inf bucket
// follows them.
var tieHistBounds = []float64{1, 2, 4}

// tieHistIncrements are a class's per-sample bucket increments, indexed by
// the class's rank (its class number shifted by the sample's hold period)
// and then by bucket. Each rank puts its largest increment in a different
// bucket, so the classes' cumulative counts order differently at each
// bound, and the order moves as the ranks rotate.
var tieHistIncrements = [tieHistClasses][]uint64{
	{10, 5, 1, 10},
	{5, 15, 1, 0},
	{5, 5, 12, 0},
}

// tieLabelValue renders a series index as a zero-padded label value, so
// label order is index order.
func tieLabelValue(i int) string { return fmt.Sprintf("%02d", i) }

// tieAttributes renders a stored attribute Map whose FIRST key is `shard`,
// which runs opposite to `inst`. A MergeTree ordered by the stored Map
// therefore keeps the rows in the reverse of the label-set order the
// reference reads its series in, so an answer that keeps tied rows in
// storage order differs from the reference's.
func tieAttributes(i, count int, extra ...string) (string, map[string]string) {
	labels := map[string]string{
		"shard": tieLabelValue(count - 1 - i),
		"inst":  tieLabelValue(i),
		"grp":   []string{"a", "b"}[i%2],
		"job":   "tie",
	}
	pairs := []string{
		"'shard'", "'" + labels["shard"] + "'", "'inst'", "'" + labels["inst"] + "'",
		"'grp'", "'" + labels["grp"] + "'", "'job'", "'tie'",
	}
	for j := 0; j+1 < len(extra); j += 2 {
		labels[extra[j]] = extra[j+1]
		pairs = append(pairs, "'"+extra[j]+"'", "'"+extra[j+1]+"'")
	}
	return "map(" + strings.Join(pairs, ", ") + ")", labels
}

// tieSeed renders the tie series as the chDB seed and as the reference's
// input. The reference receives its series in label-set order, the order
// Prometheus reads series from its persisted blocks; its in-memory head
// would instead yield them in first-ingest order, which a ClickHouse table
// does not record.
func tieSeed(t *testing.T) (string, []oracle.Series) {
	t.Helper()
	var gaugeRows, histRows []string
	var series []oracle.Series
	stamp := func(n int) time.Time { return tieSeedStart.Add(time.Duration(n) * vmScrapeInterval) }
	stampSQL := func(n int) string { return "toDateTime64('" + stamp(n).Format("2006-01-02 15:04:05") + "', 9)" }

	gauge := func(name string, i, count int, value func(n int) float64) {
		attrs, lbls := tieAttributes(i, count)
		lbls["__name__"] = name
		os := oracle.Series{Labels: lbls}
		for n := range tieSamples {
			v := value(n)
			os.Points = append(os.Points, oracle.Point{TMillis: stamp(n).UnixMilli(), Value: v})
			gaugeRows = append(gaugeRows, fmt.Sprintf("('%s', %s, %s, %s)", name, attrs, stampSQL(n), strconv.FormatFloat(v, 'f', -1, 64)))
		}
		series = append(series, os)
	}
	for i := range tieSeriesCount {
		gauge("tie_flat", i, tieSeriesCount, func(int) float64 { return tieFlatValue })
		gauge("tie_step", i, tieSeriesCount, func(n int) float64 {
			if (i+n/tieStepHold)%tieStepPeriod == 0 {
				return tieStepHigh
			}
			return tieStepLow
		})
		gauge("tie_nan", i, tieSeriesCount, func(int) float64 {
			if i < tieNaNSeries {
				return math.NaN()
			}
			return tieFlatValue
		})
	}
	kSeries := oracle.Series{Labels: map[string]string{"__name__": "tie_k"}}
	for n := range tieSamples {
		kSeries.Points = append(kSeries.Points, oracle.Point{TMillis: stamp(n).UnixMilli(), Value: tieComputedK})
		gaugeRows = append(gaugeRows, fmt.Sprintf("('tie_k', map(), %s, %d)", stampSQL(n), tieComputedK))
	}
	series = append(series, kSeries)

	les := make([]string, 0, len(tieHistBounds)+1)
	for _, b := range tieHistBounds {
		les = append(les, strconv.FormatFloat(b, 'f', -1, 64))
	}
	les = append(les, "+Inf")
	bounds := make([]string, len(tieHistBounds))
	for j, b := range tieHistBounds {
		bounds[j] = strconv.FormatFloat(b, 'f', 1, 64)
	}
	for i := range tieHistSeriesCount {
		attrs, lbls := tieAttributes(i, tieHistSeriesCount)
		perLe := make([]oracle.Series, len(les))
		for j, le := range les {
			l := maps.Clone(lbls)
			l["__name__"] = "tie_hist_bucket"
			l["le"] = le
			perLe[j] = oracle.Series{Labels: l}
		}
		counts := make([]uint64, len(les))
		for n := range tieSamples {
			rank := (i + n/tieStepHold) % tieHistClasses
			cells := make([]string, len(les))
			var cumulative uint64
			for j := range les {
				counts[j] += tieHistIncrements[rank][j]
				cells[j] = strconv.FormatUint(counts[j], 10)
				cumulative += counts[j]
				perLe[j].Points = append(perLe[j].Points, oracle.Point{TMillis: stamp(n).UnixMilli(), Value: float64(cumulative)})
			}
			histRows = append(histRows, fmt.Sprintf("('tie_hist', %s, %s, %d, 0, [%s], [%s])",
				attrs, stampSQL(n), cumulative, strings.Join(cells, ", "), strings.Join(bounds, ", ")))
		}
		series = append(series, perLe...)
	}

	slices.SortFunc(series, func(a, b oracle.Series) int {
		return labels.Compare(labels.FromMap(a.Labels), labels.FromMap(b.Labels))
	})

	seed := `CREATE TABLE otel_metrics_gauge (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Value Float64
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
` + classicHistogramTableDDL
	seed += tieInserts(t, "otel_metrics_gauge (MetricName,Attributes,TimeUnix,Value)", gaugeRows)
	seed += tieInserts(t, "otel_metrics_histogram (MetricName,Attributes,TimeUnix,Count,Sum,BucketCounts,ExplicitBounds)", histRows)
	return seed, series
}

// tieInserts spreads rows, shuffled with a fixed seed, across
// tieInsertBatches INSERT statements into target.
func tieInserts(t *testing.T, target string, rows []string) string {
	t.Helper()
	shuffled := slices.Clone(rows)
	const shuffleSeed = 4511
	rand.New(rand.NewPCG(shuffleSeed, shuffleSeed)).Shuffle(len(shuffled), func(a, b int) {
		shuffled[a], shuffled[b] = shuffled[b], shuffled[a]
	})
	var out strings.Builder
	per := (len(shuffled) + tieInsertBatches - 1) / tieInsertBatches
	for start := 0; start < len(shuffled); start += per {
		end := min(start+per, len(shuffled))
		fmt.Fprintf(&out, "INSERT INTO %s VALUES\n%s;\n", target, strings.Join(shuffled[start:end], ",\n"))
	}
	return out.String()
}

// tieRoute is one way a tie-order query is served: the instant or the
// range endpoint, and for a range query the plain or the native lowerers
// (which read range queries only).
type tieRoute int

const (
	tieInstant tieRoute = iota
	tieRange
	tieRangeNative
)

// runTieOrderCases asserts [assertTieOrderParity] for every expr over route.
// The cases are split across several top-level tests so the chDB fan-out
// runs them in separate processes: every case issues tieRuns requests.
func runTieOrderCases(t *testing.T, route tieRoute, exprs []string) {
	t.Helper()
	seed, series := tieSeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, _ := newResolvedServerWith(t, client, route == tieRangeNative)

	const (
		instantAt  = 10 * time.Minute
		rangeStart = 5 * time.Minute
		rangeEnd   = 15 * time.Minute
	)
	q := vmQuery{start: tieSeedStart.Add(instantAt), end: tieSeedStart.Add(instantAt)}
	if route != tieInstant {
		q = vmQuery{start: tieSeedStart.Add(rangeStart), end: tieSeedStart.Add(rangeEnd), step: time.Minute}
	}
	for _, expr := range exprs {
		q.expr = expr
		t.Run(expr, func(t *testing.T) {
			assertTieOrderParity(t, server.URL, series, q)
		})
	}
}

// tieFloatExprs are the tie-order cases over float series: topk, bottomk
// and limitk with and without grouping, with a literal and a computed K, and
// over every input shape the lowering hands a TopK. On the range routes a
// bare selector is the instant-vector grid (RangeLWR, or the native
// staleness resample on tieRangeNative); a range function is a RangeWindow,
// and `rate` the native rate grid on tieRangeNative; a subquery is the
// subquery matrix; an arithmetic or aggregation wraps one of those in a
// Project or an Aggregate. tie_nan pins NaN ranking last for topk and for
// bottomk alike.
//
// The reference orders an aggregation's groups by their first input
// series, which cerberus does not carry through the aggregation; it orders
// tied groups by their output labels instead (#4877). The aggregation case
// groups by every label the input's label order leads with (grp, then
// inst), data chosen so the two orders agree; #4877 tracks the groupings
// where they part.
var tieFloatExprs = []string{
	`topk(2, tie_flat)`,
	`bottomk(2, tie_flat)`,
	`limitk(2, tie_flat)`,
	`topk(2, tie_step)`,
	`bottomk(2, tie_step)`,
	`topk by (grp) (2, tie_step)`,
	`bottomk without (inst, shard) (2, tie_step)`,
	`limitk by (grp) (2, tie_step)`,
	`topk(scalar(tie_k), tie_step)`,
	`limitk(scalar(tie_k), tie_flat)`,
	`topk(2, sum_over_time(tie_step[5m]))`,
	`topk(2, max_over_time(tie_flat[5m]))`,
	`bottomk(2, rate(tie_flat[5m]))`,
	`topk(2, max_over_time(tie_step[5m:1m]))`,
	`topk(2, tie_step * 2)`,
	`bottomk(2, sum by (grp, inst, shard) (tie_step))`,
	`topk(3, tie_nan)`,
	`bottomk(3, tie_nan)`,
	`topk by (grp) (2, tie_nan)`,
}

// tieHistogramExprs are the tie-order cases under histogram_quantile over
// `topk by (le)` / `bottomk by (le)` of classic buckets, where the series
// kept at each bound decide the quantile.
var tieHistogramExprs = []string{
	`histogram_quantile(0.5, topk by (le) (2, sum_over_time(tie_hist_bucket[5m])))`,
	`histogram_quantile(0.5, topk by (le) (5, tie_hist_bucket))`,
	`histogram_quantile(0.5, topk by (le) (2, rate(tie_hist_bucket[5m])))`,
	`histogram_quantile(0.5, bottomk by (le) (2, tie_hist_bucket))`,
	`histogram_quantile(0.5, bottomk by (le) (3, rate(tie_hist_bucket[5m])))`,
}

// The tests below pin which series topk, bottomk and limitk keep among
// series of equal value (#4511): every evaluation of a query returns the
// same body, byte for byte, and that answer is the reference engine's.

func TestTopKTieOrderInstantMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieInstant, tieFloatExprs)
}

func TestTopKTieOrderRangeMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieRange, tieFloatExprs)
}

func TestTopKTieOrderRangeNativeMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieRangeNative, tieFloatExprs)
}

func TestTopKTieOrderHistogramQuantileInstantMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieInstant, tieHistogramExprs)
}

func TestTopKTieOrderHistogramQuantileRangeMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieRange, tieHistogramExprs)
}

func TestTopKTieOrderHistogramQuantileRangeNativeMatchesReference_ChDB(t *testing.T) {
	runTieOrderCases(t, tieRangeNative, tieHistogramExprs)
}

// tieRangeReferencePerStep holds the range cases whose reference is the
// instant evaluation at each step. The reference's range evaluation of a
// binary operation assembles its output matrix by ranging over a map keyed
// by series hash (the "Assemble the output matrix" loop over `seriess` at
// the end of evaluator.rangeEval, promql/engine.go of v3.16.0), so a topk
// over it meets the tied series in a different order on every
// evaluation and the reference range answer has no defined tie order; an
// instant evaluation takes the single-step shortcut that keeps the input's
// order, so each step's instant answer is the defined one.
var tieRangeReferencePerStep = map[string]bool{
	`topk(2, tie_step * 2)`: true,
}

// tieReference evaluates q on the reference engine: once over the whole
// range, or, for a tieRangeReferencePerStep case, as an instant query at
// every step.
func tieReference(t *testing.T, series []oracle.Series, q vmQuery) []oracle.Result {
	t.Helper()
	if q.step == 0 || !tieRangeReferencePerStep[q.expr] {
		reference, err := oracle.Evaluate(t, series, oracle.Query{Expr: q.expr, Start: q.start, End: q.end, Step: q.step})
		if err != nil {
			t.Fatalf("%s: reference failed: %v", q.expr, err)
		}
		return reference
	}
	var reference []oracle.Result
	for at := q.start; !at.After(q.end); at = at.Add(q.step) {
		step, err := oracle.Evaluate(t, series, oracle.Query{Expr: q.expr, Start: at, End: at})
		if err != nil {
			t.Fatalf("%s at %s: reference failed: %v", q.expr, at, err)
		}
		reference = append(reference, step...)
	}
	return reference
}

// assertTieOrderParity runs q tieRuns times against baseURL, requires every
// run to return the first run's body byte for byte, and requires that
// answer to be the reference engine's.
func assertTieOrderParity(t *testing.T, baseURL string, series []oracle.Series, q vmQuery) {
	t.Helper()
	reference := tieReference(t, series, q)
	if len(reference) == 0 {
		t.Fatalf("%s: the reference answered no samples, so the query breaks no tie", q.expr)
	}
	want := []string{}
	for _, sample := range reference {
		want = append(want, vmRecord(t, wireLabelSpelling(sample.Labels), sample.TMillis, strconv.FormatFloat(sample.Value, 'f', -1, 64)))
	}
	slices.Sort(want)

	params := url.Values{"query": {q.expr}}
	endpoint := "/api/v1/query"
	if q.step == 0 {
		params.Set("time", q.start.Format(time.RFC3339))
	} else {
		endpoint = "/api/v1/query_range"
		params.Set("start", q.start.Format(time.RFC3339))
		params.Set("end", q.end.Format(time.RFC3339))
		params.Set("step", q.step.String())
	}
	var first string
	for run := range tieRuns {
		response, err := http.Get(baseURL + endpoint + "?" + params.Encode()) //nolint:noctx // test-local server
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, response)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s run %d: status=%d body=%s", q.expr, run, response.StatusCode, body)
		}
		if run == 0 {
			first = body
			if got := vmWireRecords(t, body, q.step > 0); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s:\n cerberus  %v\n reference %v", q.expr, got, want)
			}
			continue
		}
		if body != first {
			t.Fatalf("%s: run %d answered a different body than run 0:\n run 0  %s\n run %d  %s", q.expr, run, first, run, body)
		}
	}
}
