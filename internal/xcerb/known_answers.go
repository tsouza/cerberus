package xcerb

import (
	"fmt"
	"math"
	"strings"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chsql"
)

// knownAnswer is one row a kernel must answer exactly: its arguments, each a
// Float64 array, and the values the reference gives for them.
type knownAnswer struct {
	arguments [][]float64
	want      []float64
}

// frag renders the arguments as a tuple of array literals.
func (a knownAnswer) frag() chsql.Frag {
	arguments := make([]chsql.Frag, 0, len(a.arguments))
	for _, values := range a.arguments {
		elements := make([]chsql.Frag, 0, len(values))
		for _, v := range values {
			elements = append(elements, chsql.InlineLit(v))
		}
		arguments = append(arguments, chsql.Array(elements...))
	}
	return chsql.Tuple(arguments...)
}

// bits renders the wanted values as answersQuery renders the kernel's.
func (a knownAnswer) bits() string {
	values := make([]string, 0, len(a.want))
	for _, v := range a.want {
		values = append(values, fmt.Sprintf("%0*X", valueHexDigits, math.Float64bits(v)))
	}
	return strings.Join(values, valueSeparator)
}

// HistogramQuantile is Prometheus's BucketQuantile over one classic ladder:
// the quantiles to answer, the cumulative counts with the +Inf bucket's last,
// and the finite upper bounds. A ladder without a +Inf bucket, one whose
// counts are not one more than its bounds, answers NaN, as the reference does.
var HistogramQuantile = Kernel{
	feature: chopt.FeatureXCerbHistogramQuantile,
	name:    "xCerbHistogramQuantile",
	export:  "xcerb_histogram_quantile",
	arguments: "ARGUMENTS (phis Array(Float64), counts Array(Float64), bounds Array(Float64)) " +
		"RETURNS Array(Float64)",
	row: "Tuple(Array(Float64), Array(Float64), Array(Float64))",
	answers: []knownAnswer{
		// Interpolation inside a bucket, on a boundary, and the +Inf bucket.
		{[][]float64{{0, 0.05, 0.3, 0.4, 0.5, 1}, {1, 2, 4, 10}, {1, 2, 5}}, []float64{0, 0.5, 3.5, 5, 5, 5}},
		// Quantiles outside [0, 1].
		{[][]float64{{-0.1, 1.1, math.NaN()}, {1, 2}, {1}}, []float64{math.Inf(-1), math.Inf(1), math.NaN()}},
		// A first bucket at or below zero.
		{[][]float64{{0.5}, {3, 4}, {-2}}, []float64{-2}},
		// No buckets, only +Inf, no observations, no +Inf bucket.
		{[][]float64{{0.5}, {}, {}}, []float64{math.NaN()}},
		{[][]float64{{0.5}, {4}, {}}, []float64{math.NaN()}},
		{[][]float64{{0.5}, {0, 0}, {1}}, []float64{math.NaN()}},
		{[][]float64{{0.5}, {1, 2}, {1, 2}}, []float64{math.NaN()}},
		// Equal bounds coalesce, a decrease is flattened, a small one ignored.
		{[][]float64{{0.25}, {1, 1, 4, 4}, {1, 1, 2}}, []float64{0.5}},
		{[][]float64{{0.75}, {4, 2, 8, 8}, {1, 2, 3}}, []float64{2.5}},
		{[][]float64{{0.5}, {4.0000000000004, 4, 8}, {1, 2}}, []float64{0.9999999999999001}},
		// A NaN count.
		{[][]float64{{0.5}, {5, math.NaN(), math.NaN(), 5}, {1, 2, 3}}, []float64{3}},
		// No quantile asked for.
		{[][]float64{{}, {1, 2}, {1}}, []float64{}},
	},
}
