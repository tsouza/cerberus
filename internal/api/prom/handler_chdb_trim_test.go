//go:build chdb

package prom_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// The native-histogram trim operators `</` and `>/` answered end to end
// over chDB and checked against the reference Prometheus engine: a
// histogram left operand is trimmed (whole buckets kept or removed, the
// bucket holding the trim point interpolated, the zero bucket trimmed,
// Count and Sum recomputed), every other operand pairing drops its
// samples, and two scalar operands fail the query.

// trimSeedTime is when every seeded sample lands, one second before the
// evaluation instant.
var trimSeedTime = histValuedEvalTime.Add(-time.Second)

// trimRangeStep is the range queries' step; the range spans two steps.
const trimRangeStep = time.Second

// trimHistogram is one seeded sample of a native-histogram series, taken age
// before trimSeedTime.
type trimHistogram struct {
	name, series string
	h            oracle.Histogram
	age          time.Duration
}

func (h trimHistogram) time() time.Time { return trimSeedTime.Add(-h.age) }

var trimHistograms = append([]trimHistogram{
	// Scale 0: positive buckets (1,2], (2,4], (4,8]; negative buckets
	// [-4,-2), [-8,-4); four zero-bucket observations.
	{name: "trim_exp_hist", series: "h", h: oracle.Histogram{
		Count: 13, Sum: 7.5, Scale: 0, ZeroCount: 4,
		PositiveOffset: 0, PositiveBuckets: []float64{1, 2, 3},
		NegativeOffset: 1, NegativeBuckets: []float64{2, 1},
	}},
	// Scale 1, an empty bucket between two populated ones, and no
	// negative buckets, so the zero bucket narrows to its positive half.
	{name: "trim_exp_hist", series: "s1", h: oracle.Histogram{
		Count: 14, Sum: 11, Scale: 1, ZeroCount: 2,
		PositiveOffset: -2, PositiveBuckets: []float64{5, 0, 7},
	}},
	// Scale 3: no bound but every eighth is a power of two, so each bound
	// reads the reference's precalculated fractions. Positive buckets span
	// (2^(6/8), 2^(14/8)], about (1.68, 3.36]; negative ones
	// [-2^(8/8), -2^(6/8)).
	{name: "trim_exp_hist", series: "s3", h: oracle.Histogram{
		Count: 40, Sum: 50, Scale: 3, ZeroCount: 1,
		PositiveOffset: 6, PositiveBuckets: []float64{1, 2, 3, 4, 5, 6, 7, 8},
		NegativeOffset: 6, NegativeBuckets: []float64{2, 1},
	}},
}, append(nativeLadderHistograms(), nativeEdgeHistograms()...)...)

// trimFloat is one seeded float series.
type trimFloat struct {
	name, series string
	value        float64
}

var trimFloats = []trimFloat{
	{"trim_float", "h", 3},
	{"trim_float", "s3", 2.5},
	{"trim_point", "p", 1.2},
	{"trim_other", "f", 5},
}

// zeroThresholdColumn is the column a stored zero threshold is seeded in; the
// OTel-CH exporter creates none.
const zeroThresholdColumn = "ZeroThreshold"

const trimSeedDDL = `
CREATE TABLE otel_metrics_exponential_histogram (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Count UInt64, Sum Float64, Scale Int32, ZeroCount UInt64,
 PositiveOffset Int32, PositiveBucketCounts Array(UInt64), NegativeOffset Int32, NegativeBucketCounts Array(UInt64)
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
CREATE TABLE otel_metrics_gauge (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Value Float64
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
CREATE TABLE otel_metrics_sum (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Value Float64
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
`

func trimSeed() string { return nativeHistogramSeed(trimHistograms) }

// nativeHistogramSeed creates the metric tables the native-histogram tests
// read, with a zero-threshold column where a histogram has one, and inserts
// histograms and trimFloats.
func nativeHistogramSeed(histograms []trimHistogram) string {
	var b strings.Builder
	b.WriteString(trimSeedDDL)
	thresholds := slices.ContainsFunc(histograms, func(s trimHistogram) bool { return s.h.ZeroThreshold != 0 })
	if thresholds {
		b.WriteString("ALTER TABLE otel_metrics_exponential_histogram ADD COLUMN " + zeroThresholdColumn + " Float64;\n")
	}
	b.WriteString("INSERT INTO otel_metrics_exponential_histogram (MetricName,Attributes,TimeUnix,Count,Sum,Scale,ZeroCount,PositiveOffset,PositiveBucketCounts,NegativeOffset,NegativeBucketCounts")
	if thresholds {
		b.WriteString("," + zeroThresholdColumn)
	}
	b.WriteString(") VALUES\n")
	ladder := func(buckets []float64) string {
		parts := make([]string, len(buckets))
		for i, c := range buckets {
			parts[i] = strconv.FormatFloat(c, 'f', -1, 64)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	for i, s := range histograms {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "('%s', map('series','%s'), toDateTime64('%s',9), %g, %g, %d, %g, %d, %s, %d, %s",
			s.name, s.series, s.time().Format(time.DateTime), s.h.Count, s.h.Sum, s.h.Scale, s.h.ZeroCount,
			s.h.PositiveOffset, ladder(s.h.PositiveBuckets), s.h.NegativeOffset, ladder(s.h.NegativeBuckets))
		if thresholds {
			fmt.Fprintf(&b, ", %g", s.h.ZeroThreshold)
		}
		b.WriteString(")")
	}
	b.WriteString(";\nINSERT INTO otel_metrics_gauge (MetricName,Attributes,TimeUnix,Value) VALUES\n")
	for i, f := range trimFloats {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "('%s', map('series','%s'), toDateTime64('%s',9), %g)", f.name, f.series, trimSeedTime.Format(time.DateTime), f.value)
	}
	b.WriteString(";\n")
	return b.String()
}

func trimOracleSeries() []oracle.Series { return nativeHistogramSeries(trimHistograms) }

// nativeHistogramSeries is [nativeHistogramSeed] as the reference engine
// reads it.
func nativeHistogramSeries(histograms []trimHistogram) []oracle.Series {
	at := trimSeedTime.UnixMilli()
	var out []oracle.Series
	seriesAt := map[[2]string]int{}
	for _, s := range histograms {
		h, key := s.h, [2]string{s.name, s.series}
		i, seen := seriesAt[key]
		if !seen {
			i = len(out)
			seriesAt[key] = i
			out = append(out, oracle.Series{Labels: map[string]string{"__name__": s.name, "series": s.series}})
		}
		out[i].Points = append(out[i].Points, oracle.Point{TMillis: s.time().UnixMilli(), Histogram: &h})
	}
	for _, f := range trimFloats {
		out = append(out, oracle.Series{
			Labels: map[string]string{"__name__": f.name, "series": f.series},
			Points: []oracle.Point{{TMillis: at, Value: f.value}},
		})
	}
	return out
}

func TestTrimOperatorsMatchReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	queries := []string{
		// A histogram trimmed by a scalar: the bucket holding the point
		// interpolated, on each ladder, from above and from below.
		`trim_exp_hist </ 3`,
		`trim_exp_hist >/ 3`,
		`trim_exp_hist </ -3`,
		`trim_exp_hist >/ -3`,
		`trim_exp_hist </ 1.2`,
		`trim_exp_hist >/ 0.8`,
		// The zero bucket at the trim point, and the boundaries of the
		// populated range.
		`trim_exp_hist </ 0`,
		`trim_exp_hist >/ 0`,
		`trim_exp_hist </ 100`,
		`trim_exp_hist >/ 100`,
		`trim_exp_hist </ -100`,
		// A computed scalar point, and a float-vector point matched per
		// series (default matching keeps the name, on() drops it).
		`trim_exp_hist </ scalar(trim_point)`,
		`trim_exp_hist </ trim_float`,
		`trim_exp_hist >/ on(series) trim_float`,
		`trim_exp_hist </ on(series) group_left trim_float`,
		`trim_exp_hist >/ on(series) group_right trim_float`,
		// A mixed float/histogram operand: histogram rows trimmed, float
		// rows dropped.
		`(trim_exp_hist or trim_other) </ 3`,
		`sort_by_label(trim_exp_hist or trim_other, "series") >/ 3`,
		`(trim_exp_hist or trim_other) </ trim_float`,
		`sort_by_label(trim_exp_hist or trim_other, "series") >/ on(series) trim_float`,
		`trim_other </ (trim_exp_hist or trim_other)`,
		// A trimmed histogram composes under further histogram consumers.
		`sum(trim_exp_hist </ 3)`,
		`histogram_count(trim_exp_hist >/ 3)`,
		// Every other pairing drops its samples.
		`trim_float </ 3`,
		`3 </ trim_float`,
		`trim_float >/ trim_float`,
		`trim_exp_hist </ trim_exp_hist`,
		`3 >/ trim_exp_hist`,
		`trim_float >/ trim_exp_hist`,
		`vector(1) </ 1`,
	}
	for _, query := range queries {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
				assertTrimParity(t, srv, query, step)
			})
		}
	}
}

func TestTrimOperatorsScalarOperandsRefused_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	for _, tc := range []struct{ query, op string }{
		{`1 </ 1`, "</"},
		{`1 >/ 2`, ">/"},
		{`time() >/ 1`, ">/"},
		{`vector(1 </ 2)`, "</"},
	} {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", tc.query, step), func(t *testing.T) {
				_, err := oracle.Evaluate(t, trimOracleSeries(), trimOracleQuery(tc.query, step))
				want := fmt.Sprintf("operator %q not allowed for Scalar operations", tc.op)
				if err == nil || !strings.HasSuffix(err.Error(), want) {
					t.Fatalf("reference: %v, want an error ending %q", err, want)
				}
				status, body := trimGet(t, srv, tc.query, step)
				var parsed struct {
					Status, ErrorType, Error string
				}
				if err := json.Unmarshal([]byte(body), &parsed); err != nil {
					t.Fatal(err)
				}
				if status != http.StatusUnprocessableEntity || parsed.Status != "error" || parsed.ErrorType != "execution" || parsed.Error != want {
					t.Fatalf("status=%d body=%s, want 422 errorType=execution error=%q", status, body, want)
				}
			})
		}
	}
}

func newTrimServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newNativeHistogramServer(t, trimHistograms, schema.DefaultOTelMetrics())
}

// newNativeHistogramServer serves histograms, seeded beside trimFloats, over
// chDB under s.
func newNativeHistogramServer(t *testing.T, histograms []trimHistogram, s schema.Metrics) *httptest.Server {
	t.Helper()
	client := chclienttest.NewChDB(t)
	client.Seed(t, nativeHistogramSeed(histograms))
	handler := prom.New(client, s, nil)
	mux := http.NewServeMux()
	handler.Mount(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func trimOracleQuery(query string, step time.Duration) oracle.Query {
	at := histValuedEvalTime
	end := at
	if step > 0 {
		end = at.Add(step)
	}
	return oracle.Query{Expr: query, Start: at, End: end, Step: step}
}

func trimGet(t *testing.T, srv *httptest.Server, query string, step time.Duration) (int, string) {
	t.Helper()
	at := histValuedEvalTime
	params := url.Values{"query": {query}}
	endpoint := "/api/v1/query"
	if step == 0 {
		params.Set("time", at.Format(time.RFC3339))
	} else {
		endpoint = "/api/v1/query_range"
		params.Set("start", at.Format(time.RFC3339))
		params.Set("end", at.Add(step).Format(time.RFC3339))
		params.Set("step", step.String())
	}
	response, err := http.Get(srv.URL + endpoint + "?" + params.Encode()) //nolint:noctx // test-local server
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, readBody(t, response)
}

// trimPoint is one sample in a comparable form: its series, timestamp,
// and either a float value or a histogram's count, sum and populated
// buckets.
type trimPoint struct {
	series  string
	tMillis int64
	float   *float64
	count   float64
	sum     float64
	buckets [][3]float64
}

func (p trimPoint) key() string {
	return fmt.Sprintf("%s@%d", p.series, p.tMillis)
}

func assertTrimParity(t *testing.T, srv *httptest.Server, query string, step time.Duration) {
	t.Helper()
	reference, err := oracle.Evaluate(t, trimOracleSeries(), trimOracleQuery(query, step))
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	var want []trimPoint
	for _, r := range reference {
		want = append(want, trimPointFromReference(t, r))
	}
	status, body := trimGet(t, srv, query, step)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	got := trimPointsFromWire(t, body, step > 0)
	sortTrimPoints(want)
	sortTrimPoints(got)
	if len(got) != len(want) {
		t.Fatalf("wire=%v reference=%v", got, want)
	}
	for i := range want {
		if !trimPointsEqual(got[i], want[i]) {
			t.Fatalf("point %d: wire=%+v reference=%+v\nbody=%s", i, got[i], want[i], body)
		}
	}
}

func sortTrimPoints(ps []trimPoint) {
	slices.SortFunc(ps, func(a, b trimPoint) int { return strings.Compare(a.key(), b.key()) })
}

func trimPointsEqual(a, b trimPoint) bool {
	if a.key() != b.key() || (a.float == nil) != (b.float == nil) {
		return false
	}
	if a.float != nil {
		return oracle.EqualValues(*a.float, *b.float)
	}
	if !oracle.EqualValues(a.count, b.count) || !oracle.EqualValues(a.sum, b.sum) || len(a.buckets) != len(b.buckets) {
		return false
	}
	for i := range a.buckets {
		for j := range a.buckets[i] {
			if !oracle.EqualValues(a.buckets[i][j], b.buckets[i][j]) {
				return false
			}
		}
	}
	return true
}

// trimSeriesKey identifies an output series by its full label set.
func trimSeriesKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + labels[k]
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// trimPointFromReference renders a reference sample from the reference's
// own wire rendering of its value ([oracle.Result.Wire]): a histogram's
// count, sum and bucket bounds are what the reference's encoder writes,
// so no cerberus function sits on the expected side.
func trimPointFromReference(t *testing.T, r oracle.Result) trimPoint {
	t.Helper()
	p := trimPoint{series: trimSeriesKey(r.Labels), tMillis: r.TMillis}
	if r.Histogram == nil {
		v := r.Value
		p.float = &v
		return p
	}
	p.count, p.sum, p.buckets = parseWireHistogram(t, r.Wire)
	return p
}

// parseWireHistogram reads a histogram value's wire object — `{count,
// sum, buckets}`, every number a quoted string — into its count, its sum
// and each bucket's lower bound, upper bound and count, ordered by lower
// bound.
func parseWireHistogram(t *testing.T, raw json.RawMessage) (count, sum float64, buckets [][3]float64) {
	t.Helper()
	var h struct {
		Count   string              `json:"count"`
		Sum     string              `json:"sum"`
		Buckets [][]json.RawMessage `json:"buckets"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	count, sum = parseWireNumber(t, h.Count), parseWireNumber(t, h.Sum)
	for _, bucket := range h.Buckets {
		var lower, upper, n string
		for _, field := range []struct {
			raw json.RawMessage
			out *string
		}{{bucket[1], &lower}, {bucket[2], &upper}, {bucket[3], &n}} {
			if err := json.Unmarshal(field.raw, field.out); err != nil {
				t.Fatal(err)
			}
		}
		buckets = append(buckets, [3]float64{parseWireNumber(t, lower), parseWireNumber(t, upper), parseWireNumber(t, n)})
	}
	slices.SortStableFunc(buckets, func(a, b [3]float64) int { return cmp.Compare(a[0], b[0]) })
	return count, sum, buckets
}

// parseWireNumber reads one quoted wire number.
func parseWireNumber(t *testing.T, s string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func trimPointsFromWire(t *testing.T, body string, matrix bool) []trimPoint {
	t.Helper()
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric     map[string]string   `json:"metric"`
				Value      []json.RawMessage   `json:"value"`
				Histogram  []json.RawMessage   `json:"histogram"`
				Values     [][]json.RawMessage `json:"values"`
				Histograms [][]json.RawMessage `json:"histograms"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	wantType := "vector"
	if matrix {
		wantType = "matrix"
	}
	if parsed.Status != "success" || parsed.Data.ResultType != wantType {
		t.Fatalf("invalid response: %s", body)
	}
	parseFloat := func(raw json.RawMessage) float64 {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	stampMillis := func(raw json.RawMessage) int64 {
		var stamp float64
		if err := json.Unmarshal(raw, &stamp); err != nil {
			t.Fatal(err)
		}
		const millisPerSecond = 1000
		return int64(math.Round(stamp * millisPerSecond))
	}
	var out []trimPoint
	for _, series := range parsed.Data.Result {
		key := trimSeriesKey(series.Metric)
		floats, histograms := series.Values, series.Histograms
		if !matrix {
			if len(series.Value) != 0 {
				floats = append(floats, series.Value)
			}
			if len(series.Histogram) != 0 {
				histograms = append(histograms, series.Histogram)
			}
		}
		for _, point := range floats {
			v := parseFloat(point[1])
			out = append(out, trimPoint{series: key, tMillis: stampMillis(point[0]), float: &v})
		}
		for _, point := range histograms {
			p := trimPoint{series: key, tMillis: stampMillis(point[0])}
			p.count, p.sum, p.buckets = parseWireHistogram(t, point[1])
			out = append(out, p)
		}
	}
	return out
}

// TestTrimBucketCountsAreExact_ChDB pins a trimmed histogram bit for bit
// against the reference: its count, its sum, and each bucket's bounds and
// count. Reference prints every one in full, so a value one ULP away from
// it is a wire difference. The trim point is a literal, a computed scalar
// and a float vector matched per series, over a scale-0 histogram, whose
// bounds are powers of two, a scale-3 one, whose bounds read the
// reference's precalculated fractions, and a scale-1 one with positive
// buckets only, whose zero bucket still spans both sides of zero. The
// expected side is the reference encoder's own rendering, so a wrong
// cerberus bound function fails it.
func TestTrimBucketCountsAreExact_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	for _, query := range []string{
		`trim_exp_hist{series="h"} </ 3`,
		`trim_exp_hist{series="h"} >/ 3`,
		`trim_exp_hist{series="h"} </ -3`,
		`trim_exp_hist{series="h"} >/ 2.5`,
		`trim_exp_hist{series="s3"} </ 3`,
		`trim_exp_hist{series="s3"} >/ 3`,
		`trim_exp_hist{series="s3"} </ -1.9`,
		`trim_exp_hist{series="s3"} >/ 2.5`,
		`trim_exp_hist{series="s3"}`,
		`trim_exp_hist{series="s1"} </ 1.2`,
		`trim_exp_hist{series="s1"} >/ 0.8`,
		`trim_exp_hist{series="s1"}`,
		`trim_exp_hist{series=~"h|s3"} </ scalar(trim_point)`,
		`trim_exp_hist{series=~"h|s3"} </ scalar(trim_float{series="h"})`,
		`trim_exp_hist{series=~"h|s3"} >/ scalar(trim_float{series="s3"})`,
		`trim_exp_hist </ trim_float`,
		`trim_exp_hist >/ on(series) trim_float`,
	} {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
				reference, err := oracle.Evaluate(t, trimOracleSeries(), trimOracleQuery(query, step))
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				status, body := trimGet(t, srv, query, step)
				if status != http.StatusOK {
					t.Fatalf("status=%d body=%s", status, body)
				}
				got := trimPointsFromWire(t, body, step > 0)
				var want []trimPoint
				for _, r := range reference {
					want = append(want, trimPointFromReference(t, r))
				}
				sortTrimPoints(want)
				sortTrimPoints(got)
				if len(want) == 0 || len(got) != len(want) {
					t.Fatalf("wire=%v reference=%v", got, want)
				}
				for i := range want {
					if !trimPointsIdentical(got[i], want[i]) {
						t.Fatalf("point %d: wire=%+v reference=%+v (bit for bit)\nbody=%s", i, got[i], want[i], body)
					}
				}
			})
		}
	}
}

// trimPointsIdentical reports whether two histogram points carry the same
// count, sum and buckets, bit for bit.
func trimPointsIdentical(a, b trimPoint) bool {
	same := func(x, y float64) bool { return math.Float64bits(x) == math.Float64bits(y) }
	if a.key() != b.key() || a.float != nil || b.float != nil || !same(a.count, b.count) || !same(a.sum, b.sum) || len(a.buckets) != len(b.buckets) {
		return false
	}
	for i := range a.buckets {
		for j := range a.buckets[i] {
			if !same(a.buckets[i][j], b.buckets[i][j]) {
				return false
			}
		}
	}
	return true
}
