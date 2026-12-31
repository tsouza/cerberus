//go:build chdb

package prom_test

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/value"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// nativeEdgeName names the series [nativeEdgeHistograms] seeds.
const nativeEdgeName = "edge_exp_hist"

// nativeEdgeHistograms are native histograms at the edges of what float64
// bounds, a Count and a Sum hold: buckets whose bounds underflow to 0 or
// overflow to +Inf, so that several bounds are one float, and NaN and
// infinite observations, which Count holds and no bucket does.
func nativeEdgeHistograms() []trimHistogram {
	nan, inf := math.NaN(), math.Inf(1)
	edge := func(series string, h oracle.Histogram) trimHistogram {
		return trimHistogram{name: nativeEdgeName, series: series, h: h}
	}
	return []trimHistogram{
		edge("underflow_positive_half", oracle.Histogram{Count: 2, PositiveOffset: -1074, PositiveBuckets: []float64{2}}),
		edge("underflow_positive_lower", oracle.Histogram{Count: 2, PositiveOffset: -1075, PositiveBuckets: []float64{2}}),
		edge("underflow_positive_whole", oracle.Histogram{Count: 2, PositiveOffset: -1080, PositiveBuckets: []float64{2}}),
		edge("underflow_positive_through", oracle.Histogram{Count: 10, PositiveOffset: -1080, PositiveBuckets: []float64{1, 1, 1, 1, 1, 1, 1, 1, 1, 1}}),
		edge("underflow_positive_fine", oracle.Histogram{Count: 18, Scale: 1, PositiveOffset: -2152, PositiveBuckets: []float64{7, 0, 0, 11}}),
		edge("underflow_positive_scale3", oracle.Histogram{Count: 2, Scale: 3, PositiveOffset: -8601, PositiveBuckets: []float64{2}}),
		edge("underflow_negative_lower", oracle.Histogram{Count: 2, NegativeOffset: -1075, NegativeBuckets: []float64{2}}),
		edge("underflow_negative_whole", oracle.Histogram{Count: 2, NegativeOffset: -1080, NegativeBuckets: []float64{2}}),
		edge("underflow_negative_fine", oracle.Histogram{Count: 31, Scale: 1, NegativeOffset: -2150, NegativeBuckets: []float64{4, 9, 0, 5, 13}}),
		edge("underflow_negative_scale3", oracle.Histogram{Count: 12, Scale: 3, NegativeOffset: -8594, NegativeBuckets: []float64{5, 4, 3}}),
		edge("overflow", oracle.Histogram{Count: 24, Scale: 0, PositiveOffset: 1020, PositiveBuckets: []float64{1, 2, 3, 4, 5}, NegativeOffset: 1021, NegativeBuckets: []float64{4, 3, 2}}),
		edge("overflow_fine", oracle.Histogram{Count: 15, Scale: 1, PositiveOffset: 2045, PositiveBuckets: []float64{1, 2, 3, 4, 5}}),
		edge("nan_exact", oracle.Histogram{Count: 38, Sum: nan, Scale: -2, PositiveOffset: -13, PositiveBuckets: []float64{0, 0, 13, 8, 2, 13}}),
		edge("nan_reached", oracle.Histogram{Count: 23, Sum: nan, Scale: 0, PositiveOffset: -1, PositiveBuckets: []float64{7, 16}}),
		edge("nan_both", oracle.Histogram{Count: 46, Sum: nan, ZeroCount: 4, PositiveBuckets: []float64{3, 5, 7}, NegativeBuckets: []float64{2, 1, 1}}),
		edge("nan_only", oracle.Histogram{Count: 5, Sum: nan}),
		edge("count_above", oracle.Histogram{Count: 46, Sum: 3, ZeroCount: 4, PositiveBuckets: []float64{3, 5, 7}, NegativeBuckets: []float64{2, 1, 1}}),
		// A negative bucket reaching the largest float64, whose geometric mean
		// overflows.
		edge("overflow_mean", oracle.Histogram{Count: 8, Sum: 1e300, Scale: -4, PositiveOffset: 62, PositiveBuckets: []float64{3, 1, 2}, NegativeOffset: 62, NegativeBuckets: []float64{1, 1}}),
		edge("infinite", oracle.Histogram{Count: 16, Sum: inf, ZeroCount: 0, PositiveBuckets: []float64{3, 0, 7}, NegativeBuckets: []float64{0, 5}}),
	}
}

// nativeEdgeQueries ask name for quantiles at the levels, and for fractions
// between each two neighbours of bounds, that nativeEdgeHistograms set apart.
// The ones whose arguments are literal are instant queries, and the ones whose
// arguments a step computes are range queries.
func nativeEdgeQueries(name string, bounds []string) map[string]time.Duration {
	queries := map[string]time.Duration{fmt.Sprintf(`histogram_quantiles(%s, "q", 0, 0.5, 1)`, name): 0}
	for _, phi := range []string{"NaN", "-1", "0", "0.01", "0.3", "0.5", "0.99", "1", "2"} {
		queries[fmt.Sprintf(`histogram_quantile(%s, %s)`, phi, name)] = 0
	}
	for _, phi := range []string{"NaN", "0", "0.3", "1"} {
		queries[fmt.Sprintf(`histogram_quantile(scalar(vector(%s)), %s)`, phi, name)] = trimRangeStep
	}
	for i, upper := range bounds[1:] {
		queries[fmt.Sprintf(`histogram_fraction(%s, %s, %s)`, bounds[i], upper, name)] = 0
		if i%2 == 0 {
			queries[fmt.Sprintf(`histogram_fraction(scalar(vector(%s)), scalar(vector(%s)), %s)`, bounds[i], upper, name)] = trimRangeStep
		}
	}
	return queries
}

// TestNativeHistogramEdges_ExactReference_ChDB holds the quantiles and the
// fractions of nativeEdgeHistograms to the reference engine bit for bit.
func TestNativeHistogramEdges_ExactReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	bounds := []string{"-Inf", "-1.7976931348623157e+308", "-1", "-1e-310", "-5e-324", "0", "5e-324", "1e-310", "0.7", "1.7976931348623157e+308", "+Inf"}
	queries := nativeEdgeQueries(nativeEdgeName, bounds)
	// An infinite mean leaves the empty buckets out.
	queries[fmt.Sprintf(`histogram_stddev(%s{series="infinite"})`, nativeEdgeName)] = 0
	queries[fmt.Sprintf(`histogram_stdvar(%s{series="infinite"})`, nativeEdgeName)] = trimRangeStep
	// Trimming takes the mean to the overflowing one of what is left.
	queries[fmt.Sprintf(`histogram_stddev(%s{series="overflow_mean"} </ 1.5)`, nativeEdgeName)] = 0
	queries[fmt.Sprintf(`histogram_stdvar(%s{series="overflow_mean"} </ 1.5)`, nativeEdgeName)] = trimRangeStep
	// A Count below zero is below every rank but phi 1's.
	for _, phi := range []string{"0", "0.3", "0.5", "0.99"} {
		queries[fmt.Sprintf(`histogram_quantile(%s, %s{series=~"nan_(exact|reached|both)"} * -1)`, phi, nativeEdgeName)] = 0
		queries[fmt.Sprintf(`histogram_quantile(scalar(vector(%s)), %s{series=~"nan_(exact|reached|both)"} * -1)`, phi, nativeEdgeName)] = trimRangeStep
	}
	// At phi 1 that Count is reached, by the first bucket the walk yields. A
	// histogram whose walk starts at an empty bucket is left out: its quantile
	// is wrong until #5131.
	queries[fmt.Sprintf(`histogram_quantile(1, %s{series="nan_both"} * -1)`, nativeEdgeName)] = 0
	queries[fmt.Sprintf(`histogram_quantile(scalar(vector(1)), %s{series="nan_both"} * -1)`, nativeEdgeName)] = trimRangeStep
	// Scaled counts are fractions, whose sum depends on the order they are
	// added in.
	for _, upper := range []string{"0.7", "1.5", "3", "5"} {
		queries[fmt.Sprintf(`histogram_fraction(-3, %s, %s * 0.1)`, upper, nativeEdgeName)] = 0
		queries[fmt.Sprintf(`histogram_fraction(-Inf, %s, %s / 3)`, upper, nativeEdgeName)] = trimRangeStep
	}
	for query, step := range queries {
		t.Run(query, func(t *testing.T) {
			assertNativeFloatExact(t, srv, query, step)
		})
	}
}

// nonFiniteSumName names the series [nonFiniteSumHistograms] seeds.
const nonFiniteSumName = "sums_exp_hist"

// nonFiniteSumSeries are the Sums of the samples of each series of
// [nonFiniteSumHistograms], oldest first: finite, infinite and NaN throughout,
// turning so inside the window, and back.
func nonFiniteSumSeries() map[string][]float64 {
	nan, inf := math.NaN(), math.Inf(1)
	return map[string][]float64{
		"finite":       {15, 30, 45, 60, 75},
		"inf":          {inf, inf, inf, inf, inf},
		"neg_inf":      {-inf, -inf, -inf, -inf, -inf},
		"nan":          {nan, nan, nan, nan, nan},
		"turns_inf":    {15, 30, 45, inf, inf},
		"turns_neg":    {15, 30, 45, -inf, -inf},
		"turns_nan":    {15, 30, 45, 60, nan},
		"inf_then_nan": {15, 30, inf, nan, nan},
		"inf_once":     {15, 30, inf, 60, 75},
		"inf_first":    {inf, 30, 45, 60, 75},
		"both":         {15, 30, inf, -inf, -inf},
	}
}

// nonFiniteSumHistograms are counters of native histograms a second apart,
// each series once growing throughout and once reset before its fourth
// sample. From the first Sum that is not finite on, every sample adds one
// observation no bucket counts.
func nonFiniteSumHistograms() []trimHistogram {
	const resetAt = 3
	var out []trimHistogram
	for series, sums := range nonFiniteSumSeries() {
		for _, reset := range []bool{false, true} {
			name, outside := series, 0.0
			if reset {
				name += "_reset"
			}
			for i, sum := range sums {
				if math.IsNaN(sum) || math.IsInf(sum, 0) {
					outside++
				}
				n := float64(i + 1)
				if reset && i >= resetAt {
					n = float64(i - resetAt + 1)
				}
				out = append(out, trimHistogram{
					name: nonFiniteSumName, series: name, age: time.Duration(len(sums)-1-i) * time.Second,
					h: oracle.Histogram{
						Count: 20*n + outside, Sum: sum, ZeroCount: 2 * n,
						PositiveBuckets: []float64{4 * n, 6 * n, 3 * n}, NegativeBuckets: []float64{2 * n, 3 * n},
					},
				})
			}
		}
	}
	return out
}

// TestNativeHistogramNonFiniteSum_ExactReference_ChDB holds the range
// functions over histograms whose Sum is infinite or NaN to the reference
// engine: the Sum each answers, and the quantiles and fractions, which walk
// the buckets one way or the other, and count what they hold, by it.
func TestNativeHistogramNonFiniteSum_ExactReference_ChDB(t *testing.T) {
	histograms := nonFiniteSumHistograms()
	srv := newNativeHistogramServer(t, histograms, schema.DefaultOTelMetrics())
	series := nativeHistogramSeries(histograms)
	consumers := []string{"histogram_sum(%s)", "histogram_quantile(1, %s)", "histogram_fraction(2, 4, %s)", "histogram_fraction(-Inf, +Inf, %s)"}
	for _, fn := range []string{"rate", "increase", "delta", "irate", "idelta", "sum_over_time", "avg_over_time", "last_over_time"} {
		window := fmt.Sprintf("%s(%s[5s])", fn, nonFiniteSumName)
		if fn == "delta" {
			// Over a reset, a delta counts below zero.
			window = fmt.Sprintf(`delta(%s{series!~".+_reset"}[5s])`, nonFiniteSumName)
		}
		merged := fmt.Sprintf(`sum(%s(%s{series=~"turns_inf|finite"}[5s]))`, fn, nonFiniteSumName)
		for _, consumer := range consumers {
			for _, ask := range []struct {
				operand string
				step    time.Duration
			}{{window, 0}, {window, trimRangeStep}, {merged, trimRangeStep}} {
				query := fmt.Sprintf(consumer, ask.operand)
				t.Run(fmt.Sprintf("%s/step=%s", query, ask.step), func(t *testing.T) {
					assertNativeFloatExactOver(t, srv, series, query, ask.step)
				})
			}
		}
	}
}

// TestNativeHistogramStoredZeroThreshold_ExactReference_ChDB holds a schema
// that stores the zero threshold to the reference engine bit for bit: a bucket
// that reaches into the zero bucket starts at the threshold, on either side,
// and one that lies inside it whole does too.
func TestNativeHistogramStoredZeroThreshold_ExactReference_ChDB(t *testing.T) {
	const name = "threshold_exp_hist"
	ladder := []float64{17, 0, 2, 16, 15, 7, 11, 9}
	histograms := []trimHistogram{
		{name: name, series: "positive", h: oracle.Histogram{Count: 77, Sum: 1, Scale: -2, ZeroThreshold: 0.0078125, PositiveOffset: -10, PositiveBuckets: ladder}},
		{name: name, series: "negative", h: oracle.Histogram{Count: 77, Sum: -1, Scale: -2, ZeroThreshold: 0.0078125, NegativeOffset: -10, NegativeBuckets: ladder}},
		{name: name, series: "both", h: oracle.Histogram{Count: 24, Sum: 1, ZeroCount: 6, ZeroThreshold: 0.3, PositiveOffset: -3, PositiveBuckets: []float64{1, 2, 3, 4}, NegativeOffset: -2, NegativeBuckets: []float64{5, 3}}},
		{name: name, series: "nan", h: oracle.Histogram{Count: 28, Sum: math.NaN(), ZeroCount: 6, ZeroThreshold: 0.3, PositiveOffset: -3, PositiveBuckets: []float64{1, 2, 3, 4}, NegativeOffset: -2, NegativeBuckets: []float64{5, 3}}},
		{name: name, series: "count_above", h: oracle.Histogram{Count: 99, Sum: 1, ZeroThreshold: 0.3, NegativeOffset: -3, NegativeBuckets: []float64{5, 3}}},
	}
	s := schema.DefaultOTelMetrics()
	s.ZeroThresholdColumn = zeroThresholdColumn
	srv := newNativeHistogramServer(t, histograms, s)
	series := nativeHistogramSeries(histograms)
	for query, step := range nativeEdgeQueries(name, []string{"-Inf", "-0.4", "-0.3", "-0.2", "-0.005", "0", "0.0078125", "0.2", "0.3", "0.4", "+Inf"}) {
		t.Run(query, func(t *testing.T) {
			assertNativeFloatExactOver(t, srv, series, query, step)
		})
	}
}

// newUnpinnedFractionServer serves the histograms of trimSeed, each sampled
// twice a second apart, beside two classic ones, and answers a statement within
// maxSQLBytes, or the default bound for 0. "clash" holds the label set of a native histogram of
// trim_exp_hist.
func newUnpinnedFractionServer(t *testing.T, maxSQLBytes int64) (*httptest.Server, []oracle.Series) {
	t.Helper()
	var histograms []trimHistogram
	for _, h := range trimHistograms {
		older := h
		older.age += time.Second
		histograms = append(histograms, older, h)
	}
	series := nativeHistogramSeries(histograms)
	var seed strings.Builder
	seed.WriteString(nativeHistogramSeed(histograms) + classicHistogramTableDDL)
	for name, label := range map[string]string{"classic": "c", "clash": "h"} {
		fmt.Fprintf(&seed, "INSERT INTO otel_metrics_histogram (MetricName,Attributes,TimeUnix,Count,Sum,BucketCounts,ExplicitBounds) VALUES ('%s', map('series','%s'), toDateTime64('%s',9), 10, 5, [2,3,5], [1,2]);\n",
			name, label, trimSeedTime.Format(time.DateTime))
		for le, count := range map[string]float64{"1": 2, "2": 5, "+Inf": 10} {
			series = append(series, oracle.Series{
				Labels: map[string]string{"__name__": name + "_bucket", "series": label, "le": le},
				Points: []oracle.Point{{TMillis: trimSeedTime.UnixMilli(), Value: count}},
			})
		}
	}
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed.String())
	mux := http.NewServeMux()
	h := prom.New(client, schema.DefaultOTelMetrics(), nil)
	h.Engine.MaxEmittedSQLBytes = maxSQLBytes
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, series
}

// TestHistogramFractionUnpinnedSelector_CompactForm_ChDB holds a sum of
// histogram_fraction()s past the emitted-statement bound, which is written in
// the compact form, to the reference engine. The bound is one that sums of two
// pass, written out in full.
func TestHistogramFractionUnpinnedSelector_CompactForm_ChDB(t *testing.T) {
	const maxSQLBytes = 60_000
	srv, series := newUnpinnedFractionServer(t, maxSQLBytes)
	const query = `histogram_fraction(-1, 1.5, {__name__=~"trim_exp_hist|classic_bucket"}) + histogram_fraction(-2, 1.7, {__name__=~"trim_exp_hist|classic_bucket"})`
	for _, step := range []time.Duration{0, trimRangeStep} {
		t.Run(fmt.Sprintf("step=%s", step), func(t *testing.T) {
			assertNativeFloatExactOver(t, srv, series, query, step)
		})
	}
}

// TestHistogramFractionPerSampleRange_ExactReference_ChDB holds a range
// histogram_fraction computed over the samples to the reference engine: a
// series ends at its stale marker, and two histograms of one label set and
// different names are refused.
func TestHistogramFractionPerSampleRange_ExactReference_ChDB(t *testing.T) {
	const (
		labelsetCollision = "vector cannot contain metrics with the same labelset"
		staleFlags        = 1
	)
	sample := func(name, series string) trimHistogram {
		return trimHistogram{name: name, series: series, h: trimHistograms[0].h}
	}
	histograms := []trimHistogram{sample("ends_exp_hist", "a"), sample("ends_exp_hist", "b"), sample("other_exp_hist", "b")}
	series := nativeHistogramSeries(histograms)
	// The marker lands at the range's last step.
	marker := histValuedEvalTime.Add(trimRangeStep)
	for i, s := range series {
		if s.Labels["__name__"] == "ends_exp_hist" && s.Labels["series"] == "a" {
			series[i].Points = append(s.Points, oracle.Point{
				TMillis: marker.UnixMilli(), Histogram: &oracle.Histogram{Sum: math.Float64frombits(value.StaleNaN)},
			})
		}
	}
	client := chclienttest.NewChDB(t)
	client.Seed(t, nativeHistogramSeed(histograms)+
		fmt.Sprintf("INSERT INTO otel_metrics_exponential_histogram (MetricName,Attributes,TimeUnix,Flags) VALUES ('ends_exp_hist', map('series','a'), toDateTime64('%s',9), %d);\n",
			marker.Format(time.DateTime), staleFlags))
	s := schema.DefaultOTelMetrics()
	s.FlagsColumnProbed = true
	mux := http.NewServeMux()
	prom.New(client, s, nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	t.Run("stale", func(t *testing.T) {
		assertNativeFloatExactOver(t, srv, series, `histogram_fraction(-1, 1.5, ends_exp_hist)`, trimRangeStep)
	})
	t.Run("collision", func(t *testing.T) {
		const query = `histogram_fraction(-1, 1.5, {__name__=~"ends_exp_hist|other_exp_hist"})`
		if _, err := oracle.Evaluate(t, series, trimOracleQuery(query, trimRangeStep)); err == nil || !strings.Contains(err.Error(), labelsetCollision) {
			t.Fatalf("reference error = %v, want %q", err, labelsetCollision)
		}
		if status, body := trimGet(t, srv, query, trimRangeStep); status != http.StatusUnprocessableEntity || !strings.Contains(body, labelsetCollision) {
			t.Errorf("status=%d body=%s, want 422 naming %q", status, body, labelsetCollision)
		}
	})
}

// TestHistogramFractionUnpinnedSelector_ExactReference_ChDB holds
// histogram_fraction over a selector that pins no one name to the reference
// engine: it answers the native histograms and the classic ones the selector
// matches, skips the floats, and refuses a native and a classic histogram of
// one label set.
func TestHistogramFractionUnpinnedSelector_ExactReference_ChDB(t *testing.T) {
	const labelsetCollision = "vector cannot contain metrics with the same labelset"
	srv, series := newUnpinnedFractionServer(t, 0)

	answered := map[string]time.Duration{}
	for _, selector := range []string{`{__name__=~"trim_exp_hist|trim_float"}`, `{__name__=~"trim_exp_hist|classic_bucket|trim_float"}`} {
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.5, %s)`, selector)] = 0
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.7, %s)`, selector)] = trimRangeStep
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.7, %s @ end())`, selector)] = trimRangeStep
		answered[fmt.Sprintf(`histogram_fraction(-1, scalar(trim_point), %s)`, selector)] = trimRangeStep
	}
	// A bucket series always has a bound, so an "le" that admits none leaves
	// the classic histograms out, and one that admits some rungs but not +Inf
	// makes them NaN.
	for selector, step := range map[string]time.Duration{
		`{__name__=~"trim_exp_hist|classic_bucket", le=""}`:    0,
		`{__name__=~"trim_exp_hist|classic_bucket", le!~".+"}`: trimRangeStep,
		`{__name__=~"trim_exp_hist|classic_bucket", le=~"9|"}`: trimRangeStep,
		`{__name__=~"trim_exp_hist|classic_bucket", le=~"2|"}`: 0,
		`{__name__=~"trim_exp_hist|classic_bucket", le!="1"}`:  trimRangeStep,
		`classic_bucket{le="2"}`:                               trimRangeStep,
		// Left out, "clash" cannot collide with a native histogram.
		`{__name__=~"trim_exp_hist|clash_bucket", le=""}`: 0,
	} {
		answered[fmt.Sprintf(`histogram_fraction(0, 1.6, %s)`, selector)] = step
	}
	answered[`histogram_fraction(8, 1, {__name__=~"trim_exp_hist|classic_bucket", le=""})`] = trimRangeStep
	answered[`histogram_fraction(0, 1.6, classic_bucket{le="9"}) or vector(-1)`] = 0
	answered[`histogram_quantile(0.5, classic_bucket{le="9"}) or vector(-1)`] = 0
	answered[`histogram_quantile(0.5, classic_bucket{le="2"})`] = 0
	// The enclosing subquery picks each step's newest sample itself.
	answered[`max_over_time(histogram_fraction(-1, 1.5, {__name__=~"trim_exp_.*"})[2s:1s])`] = 0
	for query, step := range answered {
		t.Run(query, func(t *testing.T) {
			assertNativeFloatExactOver(t, srv, series, query, step)
		})
	}
	for _, step := range []time.Duration{0, trimRangeStep} {
		t.Run(fmt.Sprintf("collision/step=%s", step), func(t *testing.T) {
			const query = `histogram_fraction(-1, 1.5, {__name__=~"trim_exp_hist|clash_bucket"})`
			if _, err := oracle.Evaluate(t, series, trimOracleQuery(query, step)); err == nil || !strings.Contains(err.Error(), labelsetCollision) {
				t.Fatalf("reference error = %v, want %q", err, labelsetCollision)
			}
			if status, body := trimGet(t, srv, query, step); status != http.StatusUnprocessableEntity || !strings.Contains(body, labelsetCollision) {
				t.Errorf("status=%d body=%s, want 422 naming %q", status, body, labelsetCollision)
			}
		})
	}
}
