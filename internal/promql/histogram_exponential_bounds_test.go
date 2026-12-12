package promql

import (
	"math"
	"testing"

	"github.com/prometheus/prometheus/model/histogram"
)

// TestExponentialBucketBound_MatchesReferenceIterator holds
// ExponentialBucketBound to the bounds the reference's own bucket iterator
// reports, bit for bit, for every schema the reference defines and indices
// on both sides of zero: a positive ladder reads bucket i (the reference's
// index) as (bound(i-1), bound(i)], a negative one as [-bound(i), -bound(i-1)).
func TestExponentialBucketBound_MatchesReferenceIterator(t *testing.T) {
	const (
		minSchema = -4
		firstIdx  = -40
		buckets   = 80
	)
	for schema := int32(minSchema); schema <= maxExponentialSchema; schema++ {
		counts := make([]float64, buckets)
		for i := range counts {
			counts[i] = 1
		}
		h := &histogram.FloatHistogram{
			Schema:          schema,
			Count:           2 * buckets,
			PositiveSpans:   []histogram.Span{{Offset: firstIdx, Length: buckets}},
			PositiveBuckets: counts,
			NegativeSpans:   []histogram.Span{{Offset: firstIdx, Length: buckets}},
			NegativeBuckets: counts,
		}
		checked := 0
		for it := h.PositiveBucketIterator(); it.Next(); checked++ {
			b := it.At()
			idx := b.Index
			if got := ExponentialBucketBound(idx-1, schema); math.Float64bits(got) != math.Float64bits(b.Lower) {
				t.Errorf("schema %d bucket %d: lower bound(%d) = %v, reference %v", schema, idx, idx-1, got, b.Lower)
			}
			if got := ExponentialBucketBound(idx, schema); math.Float64bits(got) != math.Float64bits(b.Upper) {
				t.Errorf("schema %d bucket %d: upper bound(%d) = %v, reference %v", schema, idx, idx, got, b.Upper)
			}
		}
		for it := h.NegativeBucketIterator(); it.Next(); checked++ {
			b := it.At()
			idx := b.Index
			if got := -ExponentialBucketBound(idx, schema); math.Float64bits(got) != math.Float64bits(b.Lower) {
				t.Errorf("schema %d negative bucket %d: lower %v, reference %v", schema, idx, got, b.Lower)
			}
			if got := -ExponentialBucketBound(idx-1, schema); math.Float64bits(got) != math.Float64bits(b.Upper) {
				t.Errorf("schema %d negative bucket %d: upper %v, reference %v", schema, idx, got, b.Upper)
			}
		}
		if checked != 2*buckets {
			t.Fatalf("schema %d: the reference iterated %d buckets, want %d", schema, checked, 2*buckets)
		}
	}
}
