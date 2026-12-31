//go:build chdb

package prom_test

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// TestHistogramValueSubquery_MatchesReference_ChDB holds the histogram value
// functions evaluated at a subquery's steps to the reference engine:
// histogram_fraction over classic histograms, native ones and both at once,
// and every one over a histogram another expression computed. A range query's
// first steps read subquery points that precede its start, under an `offset`
// and an `@` ones further away still, and the stored samples begin and end
// inside the subquery's range, so an evaluation at other times answers other
// points.
func TestHistogramValueSubquery_MatchesReference_ChDB(t *testing.T) {
	const (
		classicName  = "lat"
		nativeName   = "request_duration"
		suffixedName = "request_size_exp_hist"
		samples      = 12
		interval     = 15 * time.Second
	)
	bounds := []float64{1, 2, 5}
	var (
		native      []trimHistogram
		classicRows []string
	)
	classic := map[string][]oracle.Point{}
	// The series "late" starts halfway through, so that a point evaluated
	// before its first sample answers nothing.
	for i := range samples {
		age := time.Duration(samples-1-i) * interval
		at := trimSeedTime.Add(-age)
		for k, series := range []string{"steady", "late"} {
			if series == "late" && i < samples/2 {
				continue
			}
			counts := []float64{float64(1 + i), float64(3 + k + i%4), float64(2 * i), 1}
			total := 0.0
			for b, c := range counts {
				total += c
				le := "+Inf"
				if b < len(bounds) {
					le = strconv.FormatFloat(bounds[b], 'f', -1, 64)
				}
				key := series + "|" + le
				classic[key] = append(classic[key], oracle.Point{TMillis: at.UnixMilli(), Value: total})
			}
			classicRows = append(classicRows, fmt.Sprintf("('%s', map('series','%s'), toDateTime64('%s',9), [%g,%g,%g,%g], [1,2,5])",
				classicName, series, at.Format(time.DateTime), counts[0], counts[1], counts[2], counts[3]))
			for _, name := range []string{nativeName, suffixedName} {
				native = append(native, trimHistogram{name: name, series: "native_" + series, age: age, h: oracle.Histogram{
					Count: 2 + counts[0] + counts[1] + counts[2], Sum: total, Scale: int32(k), ZeroCount: 2, PositiveBuckets: counts[:3],
				}})
			}
		}
	}
	srv, _ := newChDBServer(t, nativeHistogramSeed(native)+"\n"+histogramDDL+"\nINSERT INTO otel_metrics_histogram VALUES "+strings.Join(classicRows, ",")+";")
	series := nativeHistogramSeries(native)
	for key, points := range classic {
		name, le, _ := strings.Cut(key, "|")
		series = append(series, oracle.Series{
			Labels: map[string]string{"__name__": classicName + "_bucket", "series": name, "le": le},
			Points: points,
		})
	}

	shapes := []string{
		`sum_over_time(histogram_fraction(0, 3, SEL)[1m:20s])`,
		`last_over_time(histogram_fraction(0, 3, SEL)[1m:20s] offset 40s)`,
		`sum_over_time(histogram_fraction(0, 3, SEL)[1m:20s] @ start() offset 30s)`,
		`count_over_time(histogram_fraction(0, 3, SEL)[2m:7s])`,
		`sum_over_time(histogram_fraction(0, 3, SEL)[1m:20s] @ end())`,
		`sum_over_time(histogram_fraction(0, 3, SEL offset 35s)[1m:20s])`,
		`sum_over_time(abs(histogram_fraction(0, 3, SEL))[1m:20s])`,
		`sum_over_time(sum(histogram_fraction(0, 3, SEL))[1m:20s])`,
		`max_over_time(sum_over_time(histogram_fraction(0, 3, SEL)[1m:20s])[1m:30s])`,
	}
	computed := []string{
		`sum_over_time(histogram_count(SEL * 2)[1m:20s])`,
		`sum_over_time(histogram_sum(sum(SEL))[1m:20s])`,
		`last_over_time(histogram_avg(SEL * 2)[1m:20s] offset 40s)`,
		`sum_over_time(abs(histogram_stddev(SEL * 2))[1m:20s])`,
		`sum_over_time(histogram_stdvar(SEL * 2)[1m:20s] @ end())`,
		`sum_over_time(histogram_fraction(0, 3, SEL * 2)[1m:20s])`,
	}
	// A query of both kinds reads what one of each does, and takes ClickHouse
	// many times as long to analyse.
	const bothKindsShapes = 3
	for _, sel := range []struct {
		selector string
		shapes   []string
	}{
		{classicName + "_bucket", append(slices.Clone(shapes), `sum_over_time(histogram_fraction(0, 3, SEL * 2)[1m:20s])`)},
		{nativeName, shapes},
		{suffixedName, computed},
		{fmt.Sprintf(`{__name__=~"%s_bucket|%s"}`, classicName, nativeName), shapes[:bothKindsShapes]},
	} {
		for _, shape := range sel.shapes {
			query := strings.ReplaceAll(shape, "SEL", sel.selector)
			for _, step := range []time.Duration{0, trimRangeStep} {
				t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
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
					if len(want) == 0 || !slices.EqualFunc(got, want, sameFloatPoint) {
						t.Errorf("wire=%v reference=%v", describeTrimPoints(got), describeTrimPoints(want))
					}
				})
			}
		}
	}
}

// sameFloatPoint reports whether a and b are one float point: the same
// series and time, and values as near as [oracle.EqualValues] holds a sum
// added in another order.
func sameFloatPoint(a, b trimPoint) bool {
	return a.float != nil && b.float != nil && a.key() == b.key() && oracle.EqualValues(*a.float, *b.float)
}

func describeTrimPoints(points []trimPoint) []string {
	out := make([]string, len(points))
	for i, p := range points {
		out[i] = describeTrimPoint(p)
	}
	return out
}
