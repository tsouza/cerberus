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
		return trimHistogram{nativeEdgeName, series, h}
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

// TestNativeHistogramStoredZeroThreshold_ExactReference_ChDB holds a schema
// that stores the zero threshold to the reference engine bit for bit: a bucket
// that reaches into the zero bucket starts at the threshold, on either side,
// and one that lies inside it whole does too.
func TestNativeHistogramStoredZeroThreshold_ExactReference_ChDB(t *testing.T) {
	const name = "threshold_exp_hist"
	ladder := []float64{17, 0, 2, 16, 15, 7, 11, 9}
	histograms := []trimHistogram{
		{name, "positive", oracle.Histogram{Count: 77, Sum: 1, Scale: -2, ZeroThreshold: 0.0078125, PositiveOffset: -10, PositiveBuckets: ladder}},
		{name, "negative", oracle.Histogram{Count: 77, Sum: -1, Scale: -2, ZeroThreshold: 0.0078125, NegativeOffset: -10, NegativeBuckets: ladder}},
		{name, "both", oracle.Histogram{Count: 24, Sum: 1, ZeroCount: 6, ZeroThreshold: 0.3, PositiveOffset: -3, PositiveBuckets: []float64{1, 2, 3, 4}, NegativeOffset: -2, NegativeBuckets: []float64{5, 3}}},
		{name, "nan", oracle.Histogram{Count: 28, Sum: math.NaN(), ZeroCount: 6, ZeroThreshold: 0.3, PositiveOffset: -3, PositiveBuckets: []float64{1, 2, 3, 4}, NegativeOffset: -2, NegativeBuckets: []float64{5, 3}}},
		{name, "count_above", oracle.Histogram{Count: 99, Sum: 1, ZeroThreshold: 0.3, NegativeOffset: -3, NegativeBuckets: []float64{5, 3}}},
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

// TestHistogramFractionUnpinnedSelector_ExactReference_ChDB holds
// histogram_fraction over a selector that pins no one name to the reference
// engine: it answers the native histograms and the classic ones the selector
// matches, skips the floats, and refuses a native and a classic histogram of
// one label set.
func TestHistogramFractionUnpinnedSelector_ExactReference_ChDB(t *testing.T) {
	const labelsetCollision = "vector cannot contain metrics with the same labelset"
	series := trimOracleSeries()
	seed := trimSeed() + classicHistogramTableDDL
	// "clash" holds the label set of a native histogram of trim_exp_hist.
	for name, label := range map[string]string{"classic": "c", "clash": "h"} {
		seed += fmt.Sprintf("INSERT INTO otel_metrics_histogram (MetricName,Attributes,TimeUnix,Count,Sum,BucketCounts,ExplicitBounds) VALUES ('%s', map('series','%s'), toDateTime64('%s',9), 10, 5, [2,3,5], [1,2]);\n",
			name, label, trimSeedTime.Format(time.DateTime))
		for le, count := range map[string]float64{"1": 2, "2": 5, "+Inf": 10} {
			series = append(series, oracle.Series{
				Labels: map[string]string{"__name__": name + "_bucket", "series": label, "le": le},
				Points: []oracle.Point{{TMillis: trimSeedTime.UnixMilli(), Value: count}},
			})
		}
	}
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	mux := http.NewServeMux()
	prom.New(client, schema.DefaultOTelMetrics(), nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	answered := map[string]time.Duration{}
	for _, selector := range []string{`{__name__=~"trim_exp_hist|trim_float"}`, `{__name__=~"trim_exp_hist|classic_bucket|trim_float"}`} {
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.5, %s)`, selector)] = 0
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.7, %s)`, selector)] = trimRangeStep
		answered[fmt.Sprintf(`histogram_fraction(-1, 1.7, %s @ end())`, selector)] = trimRangeStep
		answered[fmt.Sprintf(`histogram_fraction(-1, scalar(trim_point), %s)`, selector)] = trimRangeStep
	}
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
