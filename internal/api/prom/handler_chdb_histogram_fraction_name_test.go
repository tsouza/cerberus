//go:build chdb

package prom_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// TestHistogramFractionNativeName_ExactReference_ChDB holds histogram_fraction
// over a native histogram a selector names exactly to the reference engine
// bit for bit, whether or not the name ends in the exponential-histogram
// suffix and whether the selector names it as a metric or by a `__name__`
// equality.
func TestHistogramFractionNativeName_ExactReference_ChDB(t *testing.T) {
	const plain, suffixed = "request_duration", "request_duration_exp_hist"
	var histograms []trimHistogram
	for i, name := range []string{plain, suffixed} {
		// Two samples a series, so that a query reading another sample than
		// the newest, or another name's, answers another value.
		for _, age := range []time.Duration{0, 30 * time.Second} {
			more := float64(3*i) - age.Seconds()/30
			histograms = append(
				histograms,
				trimHistogram{name: name, series: "one", age: age, h: oracle.Histogram{
					Count: 14 + more, Sum: 25, ZeroCount: 2,
					PositiveBuckets: []float64{4 + more, 5, 3},
				}},
				trimHistogram{name: name, series: "two", age: age, h: oracle.Histogram{
					Count: 12 + more, Sum: 9, Scale: 1, ZeroCount: 1,
					PositiveOffset: -1, PositiveBuckets: []float64{2 + more, 3, 4},
					NegativeBuckets: []float64{2},
				}},
			)
		}
	}
	srv := newNativeHistogramServer(t, histograms, schema.DefaultOTelMetrics())
	series := nativeHistogramSeries(histograms)
	pinned := plain + " @ end()"
	selectors := []string{
		plain,
		fmt.Sprintf(`{__name__=%q}`, plain),
		fmt.Sprintf(`{__name__=%q, __name__!="other"}`, plain),
		fmt.Sprintf(`(%s{series="one"})`, plain),
		plain + " offset 20s",
		pinned,
		suffixed,
		fmt.Sprintf(`{__name__=%q}`, suffixed),
	}
	for _, selector := range selectors {
		queries := []string{
			fmt.Sprintf(`histogram_fraction(-1, 3, %s)`, selector),
			fmt.Sprintf(`last_over_time(histogram_fraction(-1, 3, %s)[1m:10s])`, selector),
		}
		if selector != pinned {
			// A computed bound beside an `@` over a range answers NaN,
			// whatever the metric is named and whichever kernel reads it.
			queries = append(queries, fmt.Sprintf(`histogram_fraction(scalar(vector(0.5)), 3, %s)`, selector))
		}
		for _, query := range queries {
			for _, step := range []time.Duration{0, trimRangeStep} {
				t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
					assertNativeFloatExactOver(t, srv, series, query, step)
				})
			}
		}
	}
}

// TestHistogramNameAsMatcher_ExactReference_ChDB holds histogram_fraction and
// histogram_quantile over a wrapped selector of a native histogram, whose name
// carries the suffix, to the reference engine bit for bit when a `__name__`
// matcher names it. The parser leaves the selector's own name empty then.
func TestHistogramNameAsMatcher_ExactReference_ChDB(t *testing.T) {
	const (
		name     = "request_duration_exp_hist"
		samples  = 5
		interval = 30 * time.Second
	)
	var histograms []trimHistogram
	for i := range samples {
		grown := float64(samples - i)
		// One scale for both series: the reference merges two of one scale in
		// either order to the same bits.
		for more, series := range []string{"one", "two"} {
			histograms = append(histograms, trimHistogram{name: name, series: series, age: time.Duration(i) * interval, h: oracle.Histogram{
				Count: 10 + float64(more) + 3*grown, Sum: 25 * grown, Scale: 1, ZeroCount: 2,
				PositiveBuckets: []float64{2 + float64(more) + 2*grown, 5, 1 + grown},
			}})
		}
	}
	srv := newNativeHistogramServer(t, histograms, schema.DefaultOTelMetrics())
	series := nativeHistogramSeries(histograms)
	selector := fmt.Sprintf(`{__name__=%q}`, name)
	for _, wrapped := range []string{
		`rate(%s[2m])`,
		`increase(%s[2m])`,
		`sum_over_time(%s[2m])`,
		`sum(%s)`,
		`avg(%s)`,
		`sum(rate(%s[2m]))`,
		`sum by (series) (rate(%s[2m]))`,
		`sum(increase(%s[2m]))`,
	} {
		for _, fn := range []string{"histogram_fraction(0, 3, %s)", "histogram_quantile(0.9, %s)"} {
			query := fmt.Sprintf(fn, fmt.Sprintf(wrapped, selector))
			t.Run(query, func(t *testing.T) { assertNativeFloatExactOver(t, srv, series, query, 0) })
		}
	}
	ranged := fmt.Sprintf(`histogram_fraction(0, 3, sum(rate(%s[2m])))`, selector)
	t.Run(ranged+" over a range", func(t *testing.T) { assertNativeFloatExactOver(t, srv, series, ranged, trimRangeStep) })
}
