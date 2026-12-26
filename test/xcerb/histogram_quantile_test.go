package xcerb

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/promql"
	"pgregory.net/rapid"
)

const histogramQuantileExport = "xcerb_histogram_quantile"

// ladder is one row of xCerbHistogramQuantile's arguments.
type ladder struct{ phis, counts, bounds []float64 }

// reference answers l as the pinned Prometheus does. The counts' last is the
// +Inf bucket's when there is one more of them than of bounds.
func (l ladder) reference() []float64 {
	out := make([]float64, 0, len(l.phis))
	for _, phi := range l.phis {
		buckets := make(promql.Buckets, 0, len(l.counts))
		for i, count := range l.counts {
			bound := math.Inf(1)
			if i < len(l.bounds) {
				bound = l.bounds[i]
			}
			buckets = append(buckets, promql.Bucket{UpperBound: bound, Count: count})
		}
		quantile, _, _, _, _, _ := promql.BucketQuantile(phi, buckets)
		out = append(out, quantile)
	}
	return out
}

// encode writes rows as ClickHouse passes a block of them.
func encode(rows []ladder) []byte {
	var b []byte
	for _, l := range rows {
		b = appendArray(b, l.phis)
		b = appendArray(b, l.counts)
		b = appendArray(b, l.bounds)
	}
	return b
}

// edges are the values the generators reach for besides arbitrary floats: both
// zeros, the smallest subnormal and normal, and the largest finite value.
var edges = []float64{
	0, math.Copysign(0, -1), math.SmallestNonzeroFloat64, 0x1p-1022, math.MaxFloat64, 0.5, 1, 2, 1e9, -1,
}

// smallDeltas scale a count to a neighbour on either side of the reference's
// small-delta tolerance: 1e-12 of the two counts' sum.
var smallDeltas = []float64{1, 1 + 1e-13, 1 + 1.9e-12, 1 + 2.1e-12, 1 + 1e-11, 1 - 1e-13}

func value() *rapid.Generator[float64] {
	return rapid.OneOf(rapid.SampledFrom(edges), rapid.Float64())
}

// count generates a bucket's count: usually one a cumulative ladder holds,
// sometimes any value a broken series or an arithmetic expression can produce.
func count() *rapid.Generator[float64] {
	return rapid.OneOf(
		rapid.Map(rapid.IntRange(0, 20), func(n int) float64 { return float64(n) }),
		rapid.Map(rapid.SampledFrom(smallDeltas), func(scale float64) float64 { return 3 * scale }),
		value(),
		rapid.SampledFrom([]float64{math.NaN(), math.Inf(1), math.Inf(-1)}),
	)
}

// drawLadder draws a histogram: ascending finite bounds with repeats, and
// counts that are cumulative in half the rows and anything in the others. One
// in a few has no +Inf bucket.
func drawLadder(t *rapid.T) ladder {
	bounds := rapid.SliceOfN(value(), 0, 12).Draw(t, "bounds")
	slices.Sort(bounds)
	n := len(bounds) + 1
	if rapid.IntRange(0, 7).Draw(t, "without +Inf") == 0 {
		n--
	}
	counts := rapid.SliceOfN(count(), n, n).Draw(t, "counts")
	if rapid.Bool().Draw(t, "cumulative") {
		slices.Sort(counts)
	}
	phi := rapid.OneOf(rapid.Float64Range(0, 1), rapid.SampledFrom([]float64{0, math.Copysign(0, -1), 1, math.NaN(), -0.1, 1.1, math.Inf(1)}))
	return ladder{phis: rapid.SliceOfN(phi, 0, 4).Draw(t, "phis"), counts: counts, bounds: bounds}
}

// TestHistogramQuantile_AnswersTheReferencesBits: over blocks of generated
// histograms, the module's answer is Prometheus's, bit for bit.
func TestHistogramQuantile_AnswersTheReferencesBits(t *testing.T) {
	t.Parallel()
	inst := newInstance(t)
	rapid.Check(t, func(t *rapid.T) {
		rows := rapid.SliceOfN(rapid.Custom(drawLadder), 0, 5).Draw(t, "rows")
		var want []byte
		for _, l := range rows {
			want = appendArray(want, l.reference())
		}
		got, err := inst.call(histogramQuantileExport, encode(rows), int32(len(rows)))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("rows %+v:\n got %x\nwant %x", rows, got, want)
		}
	})
}

// TestHistogramQuantile_RefusesMalformedInput: a block that is not exactly the
// rows it claims answers a null buffer, never a trap or a wrong answer, and the
// instance keeps answering.
func TestHistogramQuantile_RefusesMalformedInput(t *testing.T) {
	t.Parallel()
	inst := newInstance(t)
	rapid.Check(t, func(t *rapid.T) {
		rows := rapid.SliceOfN(rapid.Custom(drawLadder), 1, 3).Draw(t, "rows")
		input, claimed := encode(rows), int32(len(rows))
		switch rapid.SampledFrom([]string{"truncated", "too few rows", "too many rows"}).Draw(t, "damage") {
		case "truncated":
			input = input[:rapid.IntRange(0, len(input)-1).Draw(t, "length")]
		case "too few rows":
			claimed--
		case "too many rows":
			claimed++
		}
		if _, err := inst.call(histogramQuantileExport, input, claimed); !errors.Is(err, errNull) {
			t.Fatalf("damaged input: err = %v; want %v", err, errNull)
		}
	})
	good := ladder{phis: []float64{0.5}, counts: []float64{2, 2}, bounds: []float64{8}}
	got, err := inst.call(histogramQuantileExport, encode([]ladder{good}), 1)
	if want := appendArray(nil, []float64{4}); err != nil || !bytes.Equal(got, want) {
		t.Errorf("after malformed input: %x, %v; want %x", got, err, want)
	}
}

// TestHistogramQuantile_MemoryDoesNotGrow: the module frees what a call uses,
// so ClickHouse can keep one instance for a whole query.
func TestHistogramQuantile_MemoryDoesNotGrow(t *testing.T) {
	t.Parallel()
	inst := newInstance(t)
	row := ladder{phis: []float64{0.5, 0.99}, counts: make([]float64, 1001), bounds: make([]float64, 1000)}
	for i := range row.bounds {
		row.bounds[i], row.counts[i+1] = float64(i), float64(i)
	}
	input := encode(slices.Repeat([]ladder{row}, 20))
	run := func() {
		if _, err := inst.call(histogramQuantileExport, input, 20); err != nil {
			t.Fatal(err)
		}
	}
	run()
	pages := inst.memory.Size(inst.store)
	for range 200 {
		run()
	}
	if got := inst.memory.Size(inst.store); got != pages {
		t.Errorf("memory grew from %d to %d pages over 200 calls", pages, got)
	}
}
