package prom

import (
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/promql"
)

// Boundary-rule constants matching upstream Prometheus's
// util/jsonutil.MarshalHistogram vocabulary exactly: which of a
// bucket's two edges are inclusive.
const (
	boundariesLowerExclusiveUpperInclusive = 0
	boundariesLowerInclusiveUpperExclusive = 1
	boundariesBothInclusive                = 3
)

// histogramSample builds the `[timestamp_seconds_float, {count, sum,
// buckets}]` wire pair upstream Prometheus emits for a histogram-valued
// point (marshalSampleJSON / marshalHPointJSON's `histogram` key
// shape — prometheus/web/api/v1/json_codec.go), from a decoded
// chclient.HistogramValue. Populated only when a row carries one — the
// histogram-VALUED shapes (a bare exp-histogram selector, `sum()` over
// one, `rate()`/`increase()` over one).
func histogramSample(ts time.Time, hv *chclient.HistogramValue) Sample {
	stamp := float64(ts.UnixMilli()) / 1e3
	return Sample{stamp, histogramFromValue(hv)}
}

// histogramFromValue converts cerberus's decoded OTel exponential
// (native) histogram representation — log-scale buckets addressed by
// (Scale, Offset, BucketCounts) rather than explicit boundaries — into
// upstream Prometheus's wire shape: an explicit (lower, upper, count)
// triple per POPULATED bucket, walked in ascending value order.
//
// Each bound is the one the reference engine gives the bucket
// ([promql.ExponentialBucketBound]): base^k, with base = 2^(2^-Scale), read
// as a power of two at a scale at or below zero and from the reference's
// precalculated fractions at a positive scale, where base^k computed
// directly can land an ULP away from the bound the reference prints.
//
//   - Negative buckets cover `[-base^(offset+i+1), -base^(offset+i))` —
//     lower inclusive, upper exclusive — walked from the
//     LARGEST-magnitude bucket (the end of the array) toward zero, so
//     the output is ascending by value.
//   - Positive buckets cover `(base^(offset+i), base^(offset+i+1)]` —
//     lower exclusive, upper inclusive.
//   - The zero bucket spans `[-ZeroThreshold, +ZeroThreshold]` (both
//     inclusive) whatever sides the other buckets are on, as the
//     reference's FloatHistogram.ZeroBucket gives it to its encoder; with
//     a zero threshold of 0 its lower bound is -0.
//
// A bucket whose count is zero is never appended, matching upstream's
// own `if bucket.Count == 0 { continue }`.
func histogramFromValue(hv *chclient.HistogramValue) *Histogram {
	if hv == nil {
		return nil
	}
	bound := func(k int32) float64 { return promql.ExponentialBucketBound(k, hv.Scale) }

	// The negative ladder is collected outward from zero, index by index,
	// and appended largest magnitude first, so the output ascends by value.
	var negative []HistogramBucket
	idx := hv.NegativeOffset
	for _, count := range hv.NegativeBucketCounts {
		if count != 0 {
			negative = append(negative, HistogramBucket{
				Boundaries: boundariesLowerInclusiveUpperExclusive,
				Lower:      formatWireFloat(-bound(idx + 1)),
				Upper:      formatWireFloat(-bound(idx)),
				Count:      formatWireFloat(count),
			})
		}
		idx++
	}
	slices.Reverse(negative)
	buckets := negative
	if hv.ZeroCount != 0 {
		buckets = append(buckets, HistogramBucket{
			Boundaries: boundariesBothInclusive,
			Lower:      formatWireFloat(-hv.ZeroThreshold),
			Upper:      formatWireFloat(hv.ZeroThreshold),
			Count:      formatWireFloat(hv.ZeroCount),
		})
	}
	idx = hv.PositiveOffset
	for _, count := range hv.PositiveBucketCounts {
		if count != 0 {
			buckets = append(buckets, HistogramBucket{
				Boundaries: boundariesLowerExclusiveUpperInclusive,
				Lower:      formatWireFloat(bound(idx)),
				Upper:      formatWireFloat(bound(idx + 1)),
				Count:      formatWireFloat(count),
			})
		}
		idx++
	}

	return &Histogram{
		Count:   formatWireFloat(hv.Count),
		Sum:     formatWireFloat(hv.Sum),
		Buckets: buckets,
	}
}

// The magnitudes between which the reference writes a value in positional
// notation, below the first and from the second in exponent form
// (util/jsonutil.MarshalFloat).
const (
	wirePositionalMin   = 1e-6
	wirePositionalLimit = 1e21
)

// formatWireFloat renders f the way the reference HTTP API writes every
// sample value, scalar, histogram count, sum, bucket bound and bucket
// count (util/jsonutil.MarshalFloat): the shortest decimal that reads back
// as f, in exponent form when its magnitude is below 1e-6 or from 1e21 and
// positional otherwise, with zero positional and -0 keeping its sign.
// Every value this package puts on the wire goes through it.
func formatWireFloat(f float64) string {
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < wirePositionalMin || abs >= wirePositionalLimit) {
		format = 'e'
	}
	return strconv.FormatFloat(f, format, -1, 64)
}
