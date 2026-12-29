//go:build integration

package chserver

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// The seed of the computed-argument test: native histograms at
// nativeArgsScales, and at each of the nativeArgsSteps evaluation steps ending
// at classicMergeEvalTime another level and another bound, so an argument read
// at the wrong step answers another value. The names are short, for a
// statement carries every spelling a name can be stored under.
const (
	nativeArgsHistogram = "args_exp_hist"
	nativeArgsLevel     = "level"
	nativeArgsBound     = "bound"
	// nativeArgsPair is a gauge of two series, which match each other many to
	// many on no label.
	nativeArgsPair = "pair"
	// nativeArgsNaN is a native histogram with NaN observations, which its
	// Count holds and no bucket does.
	nativeArgsNaN  = "nan_exp_hist"
	nativeArgsStep = time.Minute
	// nativeArgsOctaves is how many powers of two each ladder spans either
	// side of 1.
	nativeArgsOctaves = 2
)

var (
	nativeArgsScales = []int32{1, 3}
	nativeArgsLevels = []float64{0, 0.4, 1}
	nativeArgsBounds = []float64{1, 2.82842712474619, 0.7071067811865475}
)

// nativeArgsQueries are the queries the test compares with the
// reference engine: a level or a bound the statement computes per step, over a
// bare selector and over the operands whose rows reach the quantile through
// another plan, infinite bounds, whose log2 has no integer, and bounds of
// several scalars each, whose statements are near the size ClickHouse parses.
// The last ones have a level outside [0, 1] or a reader that never reads the
// value.
var nativeArgsQueries = []string{
	`histogram_quantile(scalar(level), args_exp_hist)`,
	`histogram_quantile((time() % 180) / 150, args_exp_hist)`,
	`histogram_quantile(scalar(clamp_max(level, scalar(level) / 2)), args_exp_hist)`,
	`histogram_quantiles(args_exp_hist, "q", scalar(level), 0.5)`,
	`histogram_quantile(scalar(level), sum by (scale) (args_exp_hist))`,
	`histogram_quantile((time() % 180) / 150, args_exp_hist * 2)`,
	`histogram_fraction(scalar(bound) - 1, scalar(bound), args_exp_hist)`,
	`histogram_fraction(-scalar(bound), (time() % 180) / 40, args_exp_hist)`,
	`histogram_fraction(-scalar(bound), (time() % 180) / 40, sum by (scale) (args_exp_hist))`,
	`histogram_fraction(-Inf, 2.82842712474619, args_exp_hist)`,
	`histogram_fraction(-1, +Inf, args_exp_hist)`,
	`histogram_fraction(scalar(vector(-Inf)), scalar(bound), args_exp_hist)`,
	`histogram_fraction(scalar(bound), scalar(vector(+Inf)), args_exp_hist)`,
	`histogram_fraction(scalar(level), scalar(bound) + 1, args_exp_hist * 2)`,
	`histogram_fraction(min_of(scalar(level), 0.7) - 1, scalar(sum(level + scalar(level))) * 3, sum(args_exp_hist))`,
	`histogram_fraction(scalar(clamp_max(level, scalar(level) / 2)) - 1, scalar(nosuch) * 3, sum by (scale) (args_exp_hist * 2))`,
	// NaN observations, and a selector that matches native histograms and
	// floats.
	`histogram_fraction(-1, +Inf, nan_exp_hist)`,
	`histogram_fraction(-scalar(bound), scalar(vector(+Inf)), nan_exp_hist)`,
	`histogram_fraction(-1, +Inf, nan_exp_hist @ end())`,
	`histogram_quantile(1, nan_exp_hist)`,
	`histogram_quantile(scalar(level), nan_exp_hist)`,
	// A Count below zero, which only the rank of level 1 reaches.
	`histogram_quantile(0, nan_exp_hist * -1)`,
	`histogram_quantile(1, nan_exp_hist * -1)`,
	`histogram_quantile(scalar(level), nan_exp_hist * -1)`,
	`histogram_fraction(0, 2, {__name__=~"args_exp_hist|pair"})`,
	`histogram_fraction(0, scalar(bound), {__name__=~"args_exp_hist|nan_exp_hist|pair"})`,
	`histogram_quantile(1.5, args_exp_hist)`,
	`histogram_quantile(-1, args_exp_hist * 2)`,
	`histogram_quantiles(args_exp_hist, "q", -1, 2)`,
	`count by (scale) (histogram_quantile(scalar(level), args_exp_hist))`,
	`count(histogram_quantiles(args_exp_hist, "q", 0.5, 0.9))`,
	`timestamp(histogram_fraction(0, scalar(bound), args_exp_hist))`,
	`level and on () histogram_fraction(0, scalar(bound), args_exp_hist{scale="1"})`,
	`level unless histogram_quantile(0.5, args_exp_hist)`,
}

// nativeArgsFailing is a level or bound the reference engine fails to
// evaluate, on a many-to-many match.
const nativeArgsFailing = `scalar(pair / on () pair)`

// nativeArgsFailures are queries that fail on nativeArgsFailing, though
// nobody reads the value it is an argument of: a fraction under readers of its
// labels, its timestamp, its presence or its points, and the other values a
// scalar argument reaches, over native histograms and over an operand that
// holds none. ClickHouse's legacy analyzer, which cerberus selects for native
// histograms on some builds, drops a value nobody reads.
func nativeArgsFailures() []string {
	const fraction = `histogram_fraction(0, ` + nativeArgsFailing + `, args_exp_hist)`
	var out []string
	for _, reader := range []string{
		`timestamp(%s)`, `count(%s)`, `group by (scale) (%s)`, `absent(%s)`, `timestamp(topk(1, %s) >= bool 0)`,
		`level and on () %s`, `level unless on () %s`, `count_over_time(%s[2m:1m])`,
	} {
		out = append(out, fmt.Sprintf(reader, fraction))
	}
	for _, value := range []string{
		`histogram_fraction(0, ` + nativeArgsFailing + `, args_exp_hist * 2)`,
		`histogram_fraction(` + nativeArgsFailing + `, 2, sum by (scale) (args_exp_hist))`,
		`histogram_fraction(0, ` + nativeArgsFailing + `, {__name__=~"args_exp_hist|pair"})`,
		`histogram_fraction(0, ` + nativeArgsFailing + `, pair * 2)`,
		`histogram_quantile(` + nativeArgsFailing + `, args_exp_hist)`,
		`histogram_quantile(` + nativeArgsFailing + `, pair * 2)`,
		`clamp_max(histogram_count(args_exp_hist), ` + nativeArgsFailing + `)`,
	} {
		out = append(out, `timestamp(`+value+`)`)
	}
	return out
}

// TestNativeHistogramComputedArguments_ExactReference serves nativeArgsQueries
// through the production handler on each build, over a range and at its last
// step, and requires the reference engine's answer bit for bit, and its error
// for nativeArgsFailures. The builds select different query analyzers: a level
// or bound computed per step must resolve its step under each, and one that
// fails must fail the query.
func TestNativeHistogramComputedArguments_ExactReference(t *testing.T) {
	series := nativeArgsSeries()
	for _, image := range nativeQuantileRangeBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", s.image, err)
			}
			s.seedNativeArgs(ctx, t, series)
			strategies := chsql.NewSchemaStrategiesCell(chsql.ResolvedSchemaStrategies{})
			choptwire.SetServerStrategies(strategies, chopttest.ResolveEnabledSet(ctx, t, s.admin, "auto"))
			mux := classicMergeMux(ctx, t, s, "auto", func(h *prom.Handler) { h.Strategies = strategies })
			for _, query := range nativeArgsQueries {
				t.Run(query, func(t *testing.T) {
					assertNativeArgsAnswer(ctx, t, mux, series, query, nativeArgsStep)
					assertNativeArgsAnswer(ctx, t, mux, series, query, 0)
				})
			}
			for _, query := range nativeArgsFailures() {
				t.Run(query, func(t *testing.T) {
					assertNativeArgsFailure(ctx, t, mux, series, query, nativeArgsStep)
					assertNativeArgsFailure(ctx, t, mux, series, query, 0)
				})
			}
		})
	}
}

// nativeArgsStart is the first evaluation step.
func nativeArgsStart() time.Time {
	return classicMergeEvalTime.Add(-time.Duration(len(nativeArgsLevels)-1) * nativeArgsStep)
}

// nativeArgsSeries is the seed as the reference engine reads it.
func nativeArgsSeries() []oracle.Series {
	at := nativeArgsStart()
	var out []oracle.Series
	for _, scale := range nativeArgsScales {
		half := int32(nativeArgsOctaves) << scale
		h := oracle.Histogram{
			Sum: 1, Scale: scale, Count: 3, ZeroCount: 3,
			PositiveOffset: -half, PositiveBuckets: make([]float64, 2*half),
			NegativeOffset: -half, NegativeBuckets: make([]float64, 2*half),
		}
		// The first and the last bucket of each ladder stay empty.
		for i := 1; i < len(h.PositiveBuckets)-1; i++ {
			h.PositiveBuckets[i], h.NegativeBuckets[i] = float64(1+5*i%7), float64(2+3*i%8)
			h.Count += h.PositiveBuckets[i] + h.NegativeBuckets[i]
		}
		out = append(out, oracle.Series{
			Labels: map[string]string{"__name__": nativeArgsHistogram, "scale": strconv.Itoa(int(scale))},
			Points: []oracle.Point{{TMillis: at.UnixMilli(), Histogram: &h}},
		})
	}
	out = append(out, oracle.Series{
		Labels: map[string]string{"__name__": nativeArgsNaN, "scale": "0"},
		Points: []oracle.Point{{TMillis: at.UnixMilli(), Histogram: &oracle.Histogram{
			Count: 46, Sum: math.NaN(), ZeroCount: 4,
			PositiveBuckets: []float64{3, 5, 7}, NegativeBuckets: []float64{2, 1, 1},
		}}},
	})
	for _, scale := range nativeArgsScales {
		out = append(out, oracle.Series{
			Labels: map[string]string{"__name__": nativeArgsPair, "scale": strconv.Itoa(int(scale))},
			Points: []oracle.Point{{TMillis: at.UnixMilli(), Value: 1}},
		})
	}
	for name, values := range map[string][]float64{nativeArgsLevel: nativeArgsLevels, nativeArgsBound: nativeArgsBounds} {
		gauge := oracle.Series{Labels: map[string]string{"__name__": name}}
		for i, v := range values {
			gauge.Points = append(gauge.Points, oracle.Point{TMillis: at.Add(time.Duration(i) * nativeArgsStep).UnixMilli(), Value: v})
		}
		out = append(out, gauge)
	}
	return out
}

// seedNativeArgs inserts series.
func (s *server) seedNativeArgs(ctx context.Context, t *testing.T, series []oracle.Series) {
	t.Helper()
	ladder := func(buckets []float64) []uint64 {
		counts := make([]uint64, len(buckets))
		for i, c := range buckets {
			counts[i] = uint64(c)
		}
		return counts
	}
	for _, in := range series {
		name, attributes := in.Labels["__name__"], maps.Clone(in.Labels)
		delete(attributes, "__name__")
		for _, p := range in.Points {
			at := time.UnixMilli(p.TMillis).UTC()
			if p.Histogram == nil {
				s.exec(ctx, t, "INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) VALUES (?, ?, ?, ?)", name, attributes, at, p.Value)
				continue
			}
			h := p.Histogram
			s.exec(ctx, t, `INSERT INTO otel_metrics_exponential_histogram
    (MetricName, Attributes, TimeUnix, Count, Sum, Scale, ZeroCount, PositiveOffset, PositiveBucketCounts, NegativeOffset, NegativeBucketCounts, AggregationTemporality)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 2)`,
				name, attributes, at, uint64(h.Count), h.Sum, h.Scale, uint64(h.ZeroCount),
				h.PositiveOffset, ladder(h.PositiveBuckets), h.NegativeOffset, ladder(h.NegativeBuckets))
		}
	}
}

// assertNativeArgsAnswer serves query, over the seeded steps or at the last of
// them where step is 0, and compares every point with the reference engine's.
func assertNativeArgsAnswer(ctx context.Context, t *testing.T, mux http.Handler, series []oracle.Series, query string, step time.Duration) {
	t.Helper()
	start, end := nativeArgsStart(), classicMergeEvalTime
	if step == 0 {
		start = end
	}
	reference, err := oracle.Evaluate(t, series, oracle.Query{Expr: query, Start: start, End: end, Step: step})
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	want := map[string]float64{}
	for _, r := range reference {
		want[nativeArgsPointKey(r.Labels, r.TMillis)] = r.Value
	}
	if len(want) == 0 {
		t.Fatal("the reference answers no point")
	}

	rec := nativeArgsServe(ctx, mux, query, step)
	if rec.Code != http.StatusOK {
		t.Fatalf("step %s: HTTP %d: %s", step, rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  *[2]any           `json:"value"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	decodeJSON(t, rec.Body.String(), &resp)
	got := 0
	for _, r := range resp.Data.Result {
		if r.Value != nil {
			r.Values = append(r.Values, *r.Value)
		}
		for _, v := range r.Values {
			got++
			seconds, _ := v[0].(float64)
			raw, _ := v[1].(string)
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				t.Fatalf("value %v: %v", v[1], err)
			}
			key := nativeArgsPointKey(r.Metric, int64(seconds*1000))
			expected, ok := want[key]
			if !ok || !sameFloat(value, expected) {
				t.Errorf("step %s: %s answered %v; the reference answers %v (present: %v)", step, key, value, expected, ok)
			}
		}
	}
	if got != len(want) {
		t.Errorf("step %s: %d points; the reference answers %d", step, got, len(want))
	}
}

// assertNativeArgsFailure serves query, over the seeded steps or at the last of
// them where step is 0, and requires the many-to-many error the reference
// engine fails it with.
func assertNativeArgsFailure(ctx context.Context, t *testing.T, mux http.Handler, series []oracle.Series, query string, step time.Duration) {
	t.Helper()
	start, end := nativeArgsStart(), classicMergeEvalTime
	if step == 0 {
		start = end
	}
	_, err := oracle.Evaluate(t, series, oracle.Query{Expr: query, Start: start, End: end, Step: step})
	if err == nil {
		t.Fatal("the reference answers the query")
	}
	rec := nativeArgsServe(ctx, mux, query, step)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), chplan.ManyToManyMatchMessage) {
		t.Errorf("step %s: HTTP %d: %.300s; want 422 naming %q, as the reference fails with %v",
			step, rec.Code, rec.Body.String(), chplan.ManyToManyMatchMessage, err)
	}
}

// nativeArgsServe serves query over the seeded steps, or at the last of them
// where step is 0.
func nativeArgsServe(ctx context.Context, mux http.Handler, query string, step time.Duration) *httptest.ResponseRecorder {
	end := strconv.FormatInt(classicMergeEvalTime.Unix(), 10)
	path, params := "/api/v1/query", url.Values{"query": {query}, "time": {end}}
	if step > 0 {
		path, params = "/api/v1/query_range", url.Values{
			"query": {query},
			"start": {strconv.FormatInt(nativeArgsStart().Unix(), 10)},
			"end":   {end},
			"step":  {strconv.Itoa(int(step / time.Second))},
		}
	}
	req := httptest.NewRequest(http.MethodGet, path+"?"+params.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// nativeArgsPointKey names one point of an answer.
func nativeArgsPointKey(metric map[string]string, tMillis int64) string {
	return strings.TrimPrefix(fmt.Sprintf("%v@%d", metric, tMillis), "map")
}

// sameFloat reports whether a and b are the same float bit for bit, or both
// NaN.
func sameFloat(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b) || (math.IsNaN(a) && math.IsNaN(b))
}
