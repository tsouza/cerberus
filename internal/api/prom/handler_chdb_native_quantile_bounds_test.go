//go:build chdb

package prom_test

import (
	"fmt"
	"math"
	"net/http"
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
// regions, at phi 0 and 1, and for fractions whose bounds fall inside
// positive, zero and negative buckets, on their bounds and past the ladders, as instant and as range queries.
// The answers are exact only when every bucket bound is read as the
// reference reads it and every log2 and exp2 of the interpolation is Go's
// own.
func TestNativeQuantileFractionPositiveScale_ExactReference_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	const series = `trim_exp_hist{series="s3"}`
	var queries []string
	for _, phi := range []string{"0", "0.01", "0.04", "0.06", "0.08", "0.1", "0.3", "0.5", "0.75", "0.9", "0.99", "1"} {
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
	for _, query := range queries {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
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
				if len(want) == 0 || len(got) != len(want) {
					t.Fatalf("wire=%v reference=%v", got, want)
				}
				for i := range want {
					if want[i].float == nil || got[i].float == nil || want[i].key() != got[i].key() ||
						math.Float64bits(*got[i].float) != math.Float64bits(*want[i].float) {
						t.Fatalf("point %d: wire=%s reference=%s (bit for bit)\nbody=%s", i, describeTrimPoint(got[i]), describeTrimPoint(want[i]), body)
					}
				}
			})
		}
	}
}

// describeTrimPoint renders a float point with its value's full precision.
func describeTrimPoint(p trimPoint) string {
	if p.float == nil {
		return p.key() + " (histogram)"
	}
	return fmt.Sprintf("%s=%v", p.key(), *p.float)
}
