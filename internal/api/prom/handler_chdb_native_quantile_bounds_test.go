//go:build chdb

package prom_test

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// TestNativeQuantileFractionPositiveScale_ExactReference_ChDB holds
// histogram_quantile and histogram_fraction over a native histogram at a
// positive scale to the reference Prometheus engine bit for bit, end to end
// over chDB. It asks the scale-3 series s3 of the trim fixtures — positive
// buckets, a zero bucket and negative buckets, none of whose bounds but
// every eighth is a power of two — for quantiles landing in each of those
// regions, at phi 0 and 1 and outside them, and for fractions whose bounds fall inside
// positive, zero and negative buckets, on their bounds and past the ladders,
// as instant and as range queries.
// The answers are exact only when every bucket bound is read as the
// reference reads it and every log2 and exp2 of the interpolation is Go's
// own.
func TestNativeQuantileFractionPositiveScale_ExactReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	const series = `trim_exp_hist{series="s3"}`
	var queries []string
	for _, phi := range []string{"-0.5", "1.5", "0", "0.01", "0.04", "0.06", "0.08", "0.1", "0.3", "0.5", "0.75", "0.9", "0.99", "1"} {
		queries = append(queries, fmt.Sprintf(`histogram_quantile(%s, %s)`, phi, series))
	}
	for _, bounds := range [][2]string{
		{"2", "3"},
		{"1.7", "2.9"},
		{"-1.9", "-1.7"},
		{"-1.8", "2.2"},
		{"-0.5", "2.5"},
		{"-inf", "2.1"},
		{"2.4", "inf"},
		// On a bucket's bound, off either end of the ladders, across the
		// zero bucket, and reversed.
		{"0", "2"},
		{"2", "2.1810154653305154"},
		{"-2", "2"},
		{"1e-300", "1e300"},
		{"-1e300", "-1e-300"},
		{"100", "200"},
		{"-200", "-100"},
		{"-inf", "inf"},
		{"-0.001", "0.001"},
		{"3", "2"},
		// Bounds the statement computes.
		{"scalar(vector(-1.8))", "scalar(vector(2.2))"},
		{"-1.8", "scalar(vector(2.9))"},
	} {
		queries = append(queries, fmt.Sprintf(`histogram_fraction(%s, %s, %s)`, bounds[0], bounds[1], series))
	}
	// Buckets whose bounds underflow to 0, on both sides.
	for _, side := range []string{"positive", "negative"} {
		underflow := fmt.Sprintf(`edge_exp_hist{series=~"underflow_%s.*"}`, side)
		for _, phi := range []string{"0", "0.5", "0.99", "1", "scalar(trim_point) / 2"} {
			queries = append(queries, fmt.Sprintf(`histogram_quantile(%s, %s)`, phi, underflow))
		}
		for _, bounds := range [][2]string{{"-5e-324", "0"}, {"0", "5e-324"}, {"-1e-310", "-5e-324"}, {"-1", "scalar(vector(5e-324))"}} {
			queries = append(queries, fmt.Sprintf(`histogram_fraction(%s, %s, %s)`, bounds[0], bounds[1], underflow))
		}
	}
	for _, query := range queries {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
				assertNativeFloatExact(t, srv, query, step)
			})
		}
	}
}

// nativeLadderName names the series [nativeLadderHistograms] seeds.
const nativeLadderName = "ladder_exp_hist"

// nativeLadderHistograms are native histograms at coarse and fine scales
// whose positive and negative ladders span the same magnitudes either side of
// 1, from 2^-nativeLadderOctaves to 2^nativeLadderOctaves. The first and the
// last bucket of each ladder are empty, except in one more series, "filled",
// at nativeLadderFilledScale.
func nativeLadderHistograms() []trimHistogram {
	const (
		nativeLadderOctaves     = 4
		nativeLadderFilledScale = 1
		nativeLadderEndCount    = 9
	)
	var out []trimHistogram
	for _, scale := range []int32{-1, 0, 1, 2, 3, 5} {
		half := int32(math.Ldexp(nativeLadderOctaves, int(scale)))
		h := oracle.Histogram{
			Sum: 1, Scale: scale, ZeroCount: 3, Count: 3,
			PositiveOffset: -half, PositiveBuckets: make([]float64, 2*half),
			NegativeOffset: -half, NegativeBuckets: make([]float64, 2*half),
		}
		for i := 1; i < len(h.PositiveBuckets)-1; i++ {
			// Counts no two neighbours share, so a read of the wrong bucket
			// answers another value.
			h.PositiveBuckets[i], h.NegativeBuckets[i] = float64(1+5*i%7), float64(2+3*i%8)
			h.Count += h.PositiveBuckets[i] + h.NegativeBuckets[i]
		}
		out = append(out, trimHistogram{name: nativeLadderName, series: fmt.Sprintf("scale%d", scale), h: h})
		if scale == nativeLadderFilledScale {
			filled := h
			filled.PositiveBuckets, filled.NegativeBuckets = slices.Clone(h.PositiveBuckets), slices.Clone(h.NegativeBuckets)
			for _, ladder := range [][]float64{filled.PositiveBuckets, filled.NegativeBuckets} {
				ladder[0], ladder[len(ladder)-1] = nativeLadderEndCount, nativeLadderEndCount
				filled.Count += 2 * nativeLadderEndCount
			}
			out = append(out, trimHistogram{name: nativeLadderName, series: "filled", h: filled})
		}
	}
	return out
}

// TestNativeHistogramLadderEdges_ExactReference_ChDB holds the reads around a
// bucket's own edge to the reference engine bit for bit, over several scales
// at once. A fraction's bound that is a bucket's bound is where the bucket
// ClickHouse's log2 estimates is not the bucket the bound lies in: at
// 2.82842712474619 and the other bounds listed first the log2 rounds down and
// the bound lies one bucket above the estimate, a negative power of two closes
// the bucket below its estimate, and just under a positive bound the log2 can
// round up to it. Levels 0 and 1 read the lowest and the highest populated
// bucket, which are not the ladders' ends here.
func TestNativeHistogramLadderEdges_ExactReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	var queries []string
	for _, bounds := range [][2]float64{
		{0, 2.82842712474619},
		{0, 1.414213562373095},
		{0, 0.8408964152537144},
		{0, 0.45850202160233555},
		{0, 0.1051120519067143},
		{-1, 1},
		{-2, math.Nextafter(2, 0)},
		{-0.5, math.Nextafter(0.7071067811865475, 0)},
		{-0.25, 4},
		{-2.82842712474619, math.Nextafter(1.0905077326652577, 0)},
		{-0.7071067811865475, 0.3},
		{math.Inf(-1), -0.3},
		{-16, 16},
		// Inside the first and the last bucket of each ladder.
		{-0.07, 0.07},
		{-15, 15},
		{math.Inf(-1), math.Inf(1)},
	} {
		literal := [2]string{ladderBound(bounds[0]), ladderBound(bounds[1])}
		queries = append(queries,
			fmt.Sprintf(`histogram_fraction(%s, %s, %s)`, literal[0], literal[1], nativeLadderName),
			fmt.Sprintf(`histogram_fraction(scalar(vector(%s)), scalar(vector(%s)), %s)`, literal[0], literal[1], nativeLadderName))
	}
	for _, level := range []string{"0", "0.5", "1", "scalar(vector(0))", "scalar(vector(1))", "scalar(trim_point) / 2", "(time() % 5) / 5"} {
		queries = append(queries, fmt.Sprintf(`histogram_quantile(%s, %s)`, level, nativeLadderName))
	}
	queries = append(queries, fmt.Sprintf(`histogram_quantiles(%s, "q", 0, (time() %% 5) / 5, 1)`, nativeLadderName))
	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			assertNativeFloatExact(t, srv, query, trimRangeStep)
		})
	}
}

// ladderBound renders v as PromQL reads it back.
func ladderBound(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// assertNativeFloatExact asks srv for query, as an instant query at step 0 and
// as a range query otherwise, and requires the reference engine's points, each
// a float equal bit for bit.
func assertNativeFloatExact(t *testing.T, srv *httptest.Server, query string, step time.Duration) {
	t.Helper()
	assertNativeFloatExactOver(t, srv, trimOracleSeries(), query, step)
}

// assertNativeFloatExactOver is [assertNativeFloatExact] over the series srv
// was seeded with.
func assertNativeFloatExactOver(t *testing.T, srv *httptest.Server, series []oracle.Series, query string, step time.Duration) {
	t.Helper()
	reference, err := oracle.Evaluate(t, series, trimOracleQuery(query, step))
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
	if len(want) == 0 || len(got) != len(want) {
		t.Fatalf("wire=%v reference=%v", got, want)
	}
	for i := range want {
		if want[i].float == nil || got[i].float == nil || want[i].key() != got[i].key() ||
			!sameFloatBits(*got[i].float, *want[i].float) {
			t.Errorf("point %d: wire=%s reference=%s (bit for bit)", i, describeTrimPoint(got[i]), describeTrimPoint(want[i]))
		}
	}
}

// sameFloatBits reports whether a and b are one float bit for bit, or both
// NaN, whose bits the wire does not carry.
func sameFloatBits(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b) || (math.IsNaN(a) && math.IsNaN(b))
}

// describeTrimPoint renders a float point with its value's full precision.
func describeTrimPoint(p trimPoint) string {
	if p.float == nil {
		return p.key() + " (histogram)"
	}
	return fmt.Sprintf("%s=%v", p.key(), *p.float)
}
