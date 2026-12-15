package chplan_test

import (
	"math"
	"testing"

	"github.com/prometheus/prometheus/model/histogram"

	"github.com/tsouza/cerberus/internal/chplan"
)

// Schemas whose bucket bounds the reference defines and a stored
// exponential histogram can carry: OTel's coarsest scale up to the finest
// schema the reference has precalculated fractions for. The reference
// computes a schema below -4 with the same power-of-two rule as -4 to -1.
const (
	otelMinScale       = -10
	referenceMaxSchema = chplan.MaxExponentialSchema
	// float64ZeroBoundExponent is the power of two at and below which a
	// bound rounds to 0: half the smallest subnormal, 2^-1075, ties to
	// even.
	float64ZeroBoundExponent = -1075
)

// exponentialIndexRange returns the first and last reference bucket index
// of schema's full range: from the bucket whose upper bound rounds to 0,
// below every subnormal, to the one past the last bucket counting regular
// numbers, whose upper bound is +Inf.
func exponentialIndexRange(schema int32) (first, last int32) {
	if schema < 0 {
		return float64ZeroBoundExponent >> -schema, (chplan.OverflowBoundExponent >> -schema) + 1
	}
	return float64ZeroBoundExponent << schema, (chplan.OverflowBoundExponent << schema) + 1
}

// referenceLadder returns the buckets the reference's own iterator reports
// for one ladder of indices first to last at schema, in the iterator's
// order: a positive bucket i spans (bound(i-1), bound(i)], a negative one
// [-bound(i), -bound(i-1)).
func referenceLadder(t testing.TB, schema, first, last int32, negative bool) []histogram.Bucket[float64] {
	t.Helper()
	n := int(last - first + 1)
	counts := make([]float64, n)
	for i := range counts {
		counts[i] = 1
	}
	spans := []histogram.Span{{Offset: first, Length: uint32(n)}}
	h := &histogram.FloatHistogram{Schema: schema, Count: float64(n)}
	it := h.PositiveBucketIterator
	if negative {
		h.NegativeSpans, h.NegativeBuckets = spans, counts
		it = h.NegativeBucketIterator
	} else {
		h.PositiveSpans, h.PositiveBuckets = spans, counts
	}
	out := make([]histogram.Bucket[float64], 0, n)
	for i := it(); i.Next(); {
		out = append(out, i.At())
	}
	if len(out) != n {
		t.Fatalf("schema %d: the reference iterated %d buckets, want %d", schema, len(out), n)
	}
	return out
}

// TestExponentialBucketBound_MatchesReferenceIterator holds
// ExponentialBucketBound to the bounds the reference's own bucket iterator
// reports, bit for bit, over the full index range of every schema from
// OTel's coarsest to the reference's finest: from the bucket below the
// smallest subnormal bound, through the top bucket of regular numbers,
// whose upper bound is math.MaxFloat64, to the +Inf bucket past it.
func TestExponentialBucketBound_MatchesReferenceIterator(t *testing.T) {
	for schema := int32(otelMinScale); schema <= referenceMaxSchema; schema++ {
		first, last := exponentialIndexRange(schema)
		buckets := referenceLadder(t, schema, first, last, false)
		if top := buckets[len(buckets)-2].Upper; top != math.MaxFloat64 {
			t.Fatalf("schema %d: the reference's last regular bucket ends at %v, want MaxFloat64: the index range is off", schema, top)
		}
		if lowest := buckets[0].Upper; lowest != 0 {
			t.Fatalf("schema %d: the reference's first bucket ends at %v, want 0: the index range is off", schema, lowest)
		}
		mismatches := 0
		for _, b := range buckets {
			lower, upper := chplan.ExponentialBucketBound(b.Index-1, schema), chplan.ExponentialBucketBound(b.Index, schema)
			if math.Float64bits(lower) == math.Float64bits(b.Lower) && math.Float64bits(upper) == math.Float64bits(b.Upper) {
				continue
			}
			mismatches++
			if mismatches <= maxReportedMismatches {
				t.Errorf("schema %d bucket %d: (%v, %v], reference (%v, %v]", schema, b.Index, lower, upper, b.Lower, b.Upper)
			}
		}
		if mismatches > 0 {
			t.Errorf("schema %d: %d of %d buckets differ", schema, mismatches, len(buckets))
		}
	}
}

// maxReportedMismatches caps the per-schema mismatch lines a failing run
// prints; the count of all of them follows.
const maxReportedMismatches = 5

// TestExponentialBucketBound_NegativeLadderMatchesReference holds the
// negative ladder to the reference's own negative-bucket iterator at both
// ends of every schema's range and on both sides of zero.
func TestExponentialBucketBound_NegativeLadderMatchesReference(t *testing.T) {
	for schema := int32(otelMinScale); schema <= referenceMaxSchema; schema++ {
		first, last := exponentialIndexRange(schema)
		for _, span := range [][2]int32{{first, first + edgeBuckets}, {-edgeBuckets, edgeBuckets}, {last - edgeBuckets, last}} {
			for _, b := range referenceLadder(t, schema, span[0], span[1], true) {
				if got := -chplan.ExponentialBucketBound(b.Index, schema); math.Float64bits(got) != math.Float64bits(b.Lower) {
					t.Errorf("schema %d negative bucket %d: lower %v, reference %v", schema, b.Index, got, b.Lower)
				}
				if got := -chplan.ExponentialBucketBound(b.Index-1, schema); math.Float64bits(got) != math.Float64bits(b.Upper) {
					t.Errorf("schema %d negative bucket %d: upper %v, reference %v", schema, b.Index, got, b.Upper)
				}
			}
		}
	}
}

// edgeBuckets is how many buckets past each end of a schema's range, and
// on each side of zero, the edge checks read.
const edgeBuckets = 8
