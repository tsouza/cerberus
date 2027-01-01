//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chclienttest"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// vmSeedStart is the first sample instant of every vector-matching series.
var vmSeedStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// vmScrapeInterval is the spacing of every seeded series.
const vmScrapeInterval = 30 * time.Second

// vmSeedSeries is one seeded float series: its labels (with __name__),
// its value, and the inclusive window its scrapes cover, as offsets from
// vmSeedStart.
type vmSeedSeries struct {
	labels     map[string]string
	value      float64
	first, end time.Duration
	// histogram makes the series a native histogram, seeded with
	// vmHistogram instead of value.
	histogram bool
	// alsoStoredAs are further OTel spellings of the metric name the chDB
	// seed stores every sample under too, which the wire folds into the
	// one Prometheus name the reference reads.
	alsoStoredAs []string
}

// vmHistogram is every native-histogram series' sample: two
// observations in the scale-0 bucket (1, 2].
var vmHistogram = oracle.Histogram{Count: 2, Sum: 3, PositiveBuckets: []float64{2}}

// vmSeriesSet is the shared seed of the vector-matching parity cases.
//
//   - dup_b holds two series in the on(job) group {job="x"}; dup_a is a
//     single series in {job="y"}; dup_c is a single series in {job="x"}.
//     No series is named `nosuch`.
//   - inc_a holds two series in {job="x"} carrying an `extra` label;
//     inc_b is the single series of that group, without `extra`.
//   - stale_l stops scraping at 00:05 and goes stale at 00:10; late_r's
//     second series in {job="x"} starts at 00:11, so the duplicate exists
//     only at steps where stale_l is empty.
func vmSeriesSet() []vmSeedSeries {
	const (
		firstWindow = 5 * time.Minute
		lateStart   = 11 * time.Minute
		lateEnd     = 20 * time.Minute
	)
	return []vmSeedSeries{
		{map[string]string{"__name__": "dup_b", "job": "x", "i": "1"}, 1, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "dup_b", "job": "x", "i": "2"}, 2, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "dup_a", "job": "y"}, 5, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "dup_c", "job": "x"}, 10, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "inc_a", "job": "x", "extra": "e1", "inst": "1"}, 5, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "inc_a", "job": "x", "extra": "e2", "inst": "2"}, 6, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "inc_b", "job": "x"}, 2, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "stale_l", "job": "x"}, 3, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "late_r", "job": "x", "i": "1"}, 7, 0, lateEnd, false, nil},
		{map[string]string{"__name__": "late_r", "job": "x", "i": "2"}, 8, lateStart, lateEnd, false, nil},
		// Native histograms: hdup_exp_hist duplicates the on(job) group
		// {job="x"}, ha_exp_hist is alone in {job="y"}.
		{map[string]string{"__name__": "hdup_exp_hist", "job": "x", "i": "1"}, 0, 0, firstWindow, true, nil},
		{map[string]string{"__name__": "hdup_exp_hist", "job": "x", "i": "2"}, 0, 0, firstWindow, true, nil},
		{map[string]string{"__name__": "ha_exp_hist", "job": "y"}, 0, 0, firstWindow, true, nil},
		// hb_exp_hist is alone in {job="x"}; hc_exp_hist differs from it
		// only in its metric name.
		{map[string]string{"__name__": "hb_exp_hist", "job": "x"}, 0, 0, firstWindow, true, nil},
		{map[string]string{"__name__": "hc_exp_hist", "job": "x"}, 0, 0, firstWindow, true, nil},
		// hsp_exp_hist is stored under two OTel spellings of one
		// Prometheus name.
		{map[string]string{"__name__": "hsp_exp_hist", "job": "x"}, 0, 0, firstWindow, true, []string{"hsp.exp_hist"}},
		// nm_a and nm_b differ only in their metric name.
		{map[string]string{"__name__": "nm_a", "job": "x"}, 1, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "nm_b", "job": "x"}, 2, 0, firstWindow, false, nil},
		// mix_c holds two series in {job="x"}, one carrying `extra`.
		{map[string]string{"__name__": "mix_c", "job": "x"}, 1, 0, firstWindow, false, nil},
		{map[string]string{"__name__": "mix_c", "job": "x", "extra": "e1"}, 2, 0, firstWindow, false, nil},
		// sp_m is stored under two OTel spellings of one Prometheus name.
		{map[string]string{"__name__": "sp_m", "job": "x"}, 4, 0, firstWindow, false, []string{"sp.m"}},
	}
}

// vmSeed renders the series set as the oracle's input and as the chDB
// seed, so both backends read one source of truth.
func vmSeed(t *testing.T) (string, []oracle.Series) {
	t.Helper()
	return vmSeedOf(t, vmSeriesSet())
}

// vmSeedOf renders set as the oracle's input and as the chDB seed.
func vmSeedOf(t *testing.T, set []vmSeedSeries) (string, []oracle.Series) {
	t.Helper()
	var rows, histRows []string
	var series []oracle.Series
	for _, s := range set {
		attrs := make([]string, 0, len(s.labels))
		keys := make([]string, 0, len(s.labels))
		for k := range s.labels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if k == "__name__" {
				continue
			}
			attrs = append(attrs, fmt.Sprintf("'%s', '%s'", k, s.labels[k]))
		}
		os := oracle.Series{Labels: s.labels}
		names := append([]string{s.labels["__name__"]}, s.alsoStoredAs...)
		for at := s.first; at <= s.end; at += vmScrapeInterval {
			stamp := vmSeedStart.Add(at)
			if s.histogram {
				h := vmHistogram
				os.Points = append(os.Points, oracle.Point{TMillis: stamp.UnixMilli(), Histogram: &h})
				for _, name := range names {
					histRows = append(histRows, fmt.Sprintf("('%s', map(%s), toDateTime64('%s', 9), %g, %g, %d, 0, %d, [%g], 0, [])",
						name, strings.Join(attrs, ", "), stamp.Format("2006-01-02 15:04:05"),
						h.Count, h.Sum, h.Scale, h.PositiveOffset, h.PositiveBuckets[0]))
				}
				continue
			}
			os.Points = append(os.Points, oracle.Point{TMillis: stamp.UnixMilli(), Value: s.value})
			for _, name := range names {
				rows = append(rows, fmt.Sprintf("('%s', map(%s), toDateTime64('%s', 9), %s)",
					name, strings.Join(attrs, ", "), stamp.Format("2006-01-02 15:04:05"),
					strconv.FormatFloat(s.value, 'f', -1, 64)))
			}
		}
		series = append(series, os)
	}
	seed := `CREATE TABLE otel_metrics_gauge (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Value Float64
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
CREATE TABLE otel_metrics_exponential_histogram (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Count UInt64, Sum Float64, Scale Int32, ZeroCount UInt64,
 PositiveOffset Int32, PositiveBucketCounts Array(UInt64), NegativeOffset Int32, NegativeBucketCounts Array(UInt64)
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
INSERT INTO otel_metrics_gauge (MetricName,Attributes,TimeUnix,Value) VALUES
` + strings.Join(rows, ",\n") + `;
INSERT INTO otel_metrics_exponential_histogram (MetricName,Attributes,TimeUnix,Count,Sum,Scale,ZeroCount,PositiveOffset,PositiveBucketCounts,NegativeOffset,NegativeBucketCounts) VALUES
` + strings.Join(histRows, ",\n") + ";"
	return seed, series
}

// vmQuery is one evaluation: an instant query at start when step is zero,
// a range query otherwise.
type vmQuery struct {
	expr       string
	start, end time.Time
	step       time.Duration
}

// TestVectorMatchingParity_ChDB pins vector-vector binary operations
// against the Prometheus reference engine through the HTTP handler: the
// duplicate-series check (#4218, with series told apart by their metric
// name, #4793, and through one-to-one histogram merges, #4795),
// group_left/group_right include labels (#4219), colliding group_x result
// label sets (#4802), comparison metric-name retention (#4220), matching on
// the metric name (#4803), range native-histogram group_x (#4794) and the
// metric-name identity of native-histogram joins (#4815). Every case answers
// what the reference answers, or fails with 422 exactly when the
// reference fails.
func TestVectorMatchingParity_ChDB(t *testing.T) {
	seed, series := vmSeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, _ := newResolvedServer(t, client)

	const (
		firstWindowEnd = 5 * time.Minute
		lateWindowEnd  = 20 * time.Minute
	)
	instant := func(expr string) vmQuery {
		at := vmSeedStart.Add(firstWindowEnd)
		return vmQuery{expr: expr, start: at, end: at}
	}
	ranged := func(expr string) vmQuery {
		return vmQuery{expr: expr, start: vmSeedStart, end: vmSeedStart.Add(firstWindowEnd), step: time.Minute}
	}
	lateRanged := func(expr string) vmQuery {
		return vmQuery{expr: expr, start: vmSeedStart, end: vmSeedStart.Add(lateWindowEnd), step: time.Minute}
	}

	exprs := []string{
		// #4218: one-to-one.
		`nosuch + on(job) dup_b`,
		`dup_b + on(job) dup_a`,
		`dup_a + on(job) dup_b`,
		`dup_b + on(job) nosuch`,
		`dup_b + on(job) dup_c`,
		`dup_c + on(job) dup_b`,
		// #4218: group_left.
		`nosuch + on(job) group_left dup_b`,
		`dup_a + on(job) group_left dup_b`,
		`dup_b + on(job) group_left dup_a`,
		`dup_b + on(job) group_left nosuch`,
		`dup_b + on(job) group_left dup_c`,
		// #4218: group_right.
		`dup_b + on(job) group_right nosuch`,
		`dup_b + on(job) group_right dup_a`,
		`dup_a + on(job) group_right dup_b`,
		`nosuch + on(job) group_right dup_b`,
		`dup_c + on(job) group_right dup_b`,
		// #4218: a comparison that would drop the duplicated pair still
		// raises first; on() and ignoring() matching.
		`dup_a < on(job) dup_b`,
		`dup_c < on(job) group_left dup_b`,
		`dup_b > on(job) group_right dup_c`,
		`dup_a + on() dup_c`,
		`dup_b + on() dup_a`,
		`dup_a + on() dup_b`,
		`nosuch + on() dup_b`,
		`dup_b + ignoring(i) dup_c`,
		`dup_a + ignoring(i) dup_b`,
		`dup_b + ignoring(i) dup_a`,
		// #4218 through the histogram-float join (every case answers
		// empty or fails).
		`hdup_exp_hist * on(job) dup_a`,
		`ha_exp_hist * on(job) dup_b`,
		`hdup_exp_hist * on(job) group_left nosuch`,
		`dup_b * on(job) ha_exp_hist`,
		`dup_a * on(job) hdup_exp_hist`,
		// count_values: a value label spelled __name__ is removed again
		// by the without-list's reserved labels.
		`count_values without(i) ("__name__", dup_b)`,
		// #4219.
		`inc_a * on(job) group_left(extra) inc_b`,
		`inc_b * on(job) group_right(extra) inc_a`,
		// #4220.
		`inc_a > inc_a - 1`,
		`inc_a > on(job) group_left inc_b`,
		`inc_b < on(job) group_right inc_a`,
		`inc_a > on(job, extra, inst) (inc_a - 1)`,
		`inc_a > ignoring(extra) (inc_a - 1)`,
		`inc_a == bool inc_a`,
		`inc_a + inc_a`,
		// #4793: series that differ only in __name__ are two members of
		// one match group; one metric stored under two OTel spellings is
		// one series.
		`{__name__=~"nm_a|nm_b"} + on(job) dup_c`,
		`dup_c + on(job) {__name__=~"nm_a|nm_b"}`,
		`{__name__=~"nm_a|nm_b"} + dup_c`,
		`dup_c + {__name__=~"nm_a|nm_b"}`,
		`{__name__=~"nm_a|nm_b"} + ignoring(i) dup_c`,
		`{__name__=~"nm_a|nm_b"} > bool on(job) dup_c`,
		`sp_m + on(job) dup_c`,
		`dup_c + on(job) sp_m`,
		`sp_m + dup_c`,
		`dup_c - sp_m`,
		`sp_m > dup_b`,
		`dup_c / inc_b`,
		// #4802: two many-side series of one match group with one result
		// label set.
		`dup_b * on(job) group_left(i) dup_c`,
		`dup_c * on(job) group_right(i) dup_b`,
		`{__name__=~"dup_c|inc_b"} * on(job) group_left stale_l`,
		`stale_l * on(job) group_right {__name__=~"dup_c|inc_b"}`,
		`{__name__=~"dup_c|inc_b"} > on(job) group_left stale_l`,
		`{__name__=~"dup_c|inc_b"} > on(job) group_left(__name__) stale_l`,
		`{__name__=~"dup_c|inc_b"} > bool on(job) group_left stale_l`,
		`sp_m * on(job) group_left stale_l`,
		`dup_b < on(job) group_left(i) dup_c`,
		`mix_c * on(job) group_left(extra) dup_c`,
		`dup_c * on(job) group_right(extra) mix_c`,
		`mix_c{extra="e1"} * on(job) group_left(extra) dup_c`,
		`hdup_exp_hist * on(job) group_left(i) dup_c`,
		`{__name__=~"nm_a|nm_b"}`,
		// #4803: on(__name__) and ignoring(__name__) read the metric name.
		`dup_c > on(__name__) inc_b`,
		`dup_c > on(__name__, job) inc_b`,
		`dup_c > ignoring(__name__) inc_b`,
		`dup_c + on(__name__) dup_c`,
		`dup_c > on(__name__) dup_c`,
		`dup_c > on(__name__, job) dup_c`,
		`{__name__=~"dup_c|inc_b"} + on(__name__) {__name__=~"dup_c|inc_b"}`,
		`{__name__=~"dup_c|inc_b"} > on(__name__) {__name__=~"dup_c|inc_b"}`,
		`{__name__=~"dup_a|dup_c"} - on(__name__, job) {__name__=~"dup_a|dup_c"}`,
		`{__name__=~"dup_c|inc_b"} + on(__name__, job) {__name__=~"dup_c|inc_b"}`,
		`{__name__=~"dup_c|inc_b"} > on(__name__) group_left dup_c`,
		`sp_m > on(__name__) sp_m`,
		// #4795: one-to-one native-histogram on()/ignoring() merges.
		`hdup_exp_hist + on(job) ha_exp_hist`,
		`hdup_exp_hist{i="9"} + on(job) hdup_exp_hist`,
		`hdup_exp_hist == on(job) ha_exp_hist`,
		`ha_exp_hist + on(job) hdup_exp_hist`,
		`hdup_exp_hist + on(job) hb_exp_hist`,
		`hb_exp_hist - on(job) hdup_exp_hist`,
		`hdup_exp_hist + on(job, i) hdup_exp_hist`,
		`hdup_exp_hist != ignoring(i) hb_exp_hist`,
		`hb_exp_hist + on(job) hb_exp_hist`,
		`hb_exp_hist == bool on(job) hb_exp_hist`,
		`hb_exp_hist == on(job) hb_exp_hist`,
		`hb_exp_hist == ignoring(i) hb_exp_hist`,
		`hdup_exp_hist + on(job) group_left(i) hb_exp_hist`,
		// #4218 and #4794 through the native-histogram group_x join.
		`hdup_exp_hist + on(job) group_left ha_exp_hist`,
		`ha_exp_hist + on(job) group_left hdup_exp_hist`,
		`hdup_exp_hist{i="9"} + on(job) group_left hdup_exp_hist`,
		`hdup_exp_hist + on(job) group_right hdup_exp_hist{i="9"}`,
		`hdup_exp_hist + on(job) group_left hb_exp_hist`,
		`hb_exp_hist + on(job) group_right hdup_exp_hist`,
		`hdup_exp_hist == on(job) group_left hb_exp_hist`,
		// #4815: the native-histogram joins tell apart two series that
		// differ only in __name__, float operands and histogram operands
		// alike, and read one metric stored under two OTel spellings as one
		// series.
		`{__name__=~"nm_a|nm_b"} * on(job) group_left hb_exp_hist`,
		`{__name__=~"nm_a|nm_b"} * hb_exp_hist`,
		`{__name__=~"nm_a|nm_b"} * on(job) hb_exp_hist`,
		`hb_exp_hist * on(job) group_right {__name__=~"nm_a|nm_b"}`,
		`hb_exp_hist * {__name__=~"nm_a|nm_b"}`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) + hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) + on(job) hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) + on(job) group_left hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) + on(__name__) hb_exp_hist`,
		`hb_exp_hist + (hb_exp_hist or on(__name__) hc_exp_hist)`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) * on(job) dup_c`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) * dup_c`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) == hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) == bool hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) == on(job) group_left hb_exp_hist`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) </ dup_c`,
		`(hb_exp_hist or on(__name__) hc_exp_hist) </ on(job) group_left dup_c`,
		`hsp_exp_hist + hb_exp_hist`,
		`hsp_exp_hist + on(job) group_left hb_exp_hist`,
		`hsp_exp_hist * on(job) group_left dup_c`,
		`dup_c * on(job) group_right hsp_exp_hist`,
		`sp_m * hb_exp_hist`,
		`hb_exp_hist * on(job) group_left sp_m`,
		// #4790: left-hand duplicates that match nothing answer; a
		// right-hand duplicate fails.
		`label_replace(dup_b, "job", "same", "", "") + on(job) vector(1)`,
		`vector(1) + on(job) label_replace(dup_b, "job", "same", "", "")`,
		// A name label_replace or label_join writes is the series' metric
		// name: a match reads it, a comparison and a set operator keep it.
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)") * on(job, __name__) dup_c`,
		`dup_c * on(job, __name__) label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`inc_b * on(job, __name__) label_replace(dup_c, "__name__", "inc_b", "", "")`,
		`inc_b * on(job, __name__) label_join(dup_c, "__name__", "_", "job")`,
		`label_join(dup_c, "__name__", "_", "job") * on(__name__) dup_c`,
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)") * on(job, __name__) group_left dup_c`,
		`dup_c * on(job, __name__) group_right label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`dup_c * on(job) group_left(__name__) label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)") > on(job, __name__) dup_c`,
		`label_replace(dup_c, "__name__", "foo", "", "") == label_replace(dup_c, "__name__", "foo", "", "")`,
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)") and on(__name__) dup_c`,
		`dup_c and on(job, __name__) label_join(dup_c, "__name__", "_", "job")`,
		`inc_b and on(__name__) label_replace(dup_c, "__name__", "inc_b", "", "")`,
		`label_replace(dup_c, "__name__", "foo", "job", "(.*)") unless on(__name__) dup_c`,
		`dup_c or on(__name__) label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`inc_b or on(__name__) label_replace(dup_c, "__name__", "inc_b", "", "")`,
		`inc_b or label_replace(dup_c, "__name__", "foo", "job", "(.*)")`,
		`dup_c and label_join(dup_c, "__name__", "_", "job")`,
		// A regex that does not match leaves the name.
		`label_replace(dup_c, "__name__", "foo", "job", "other") * on(__name__) dup_c`,
		`label_replace({__name__=~"nm_a|nm_b"}, "__name__", "foo", "__name__", "nm_a") and on(__name__) nm_b`,
		`label_replace(rate(dup_c[2m]), "__name__", "foo", "", "") * on(__name__) dup_c`,
		`label_replace(hb_exp_hist, "__name__", "foo", "", "") + on(__name__) hb_exp_hist`,
		`label_replace(hb_exp_hist, "__name__", "foo", "", "") and on(__name__) hb_exp_hist`,
		// `__name__` as the source label reads the series' metric name.
		`label_replace(dup_c, "__name__", "foo", "__name__", "")`,
		`label_replace(hb_exp_hist, "__name__", "foo", "__name__", "")`,
		`label_replace(dup_c, "__name__", "new_$1", "__name__", "(.*)")`,
		`label_replace(hb_exp_hist, "__name__", "new_$1", "__name__", "(.*)")`,
		`label_replace({__name__=~"nm_a|nm_b"}, "__name__", "pre_$1", "__name__", "(.*)")`,
		`label_join(dup_c, "__name__", "_", "__name__", "job")`,
		`label_join(hb_exp_hist, "__name__", "_", "__name__", "job")`,
		`label_join(label_replace(dup_c, "__name__", "foo", "", ""), "__name__", "_", "__name__", "job")`,
		`label_join(count by (__name__) (label_replace(dup_c, "__name__", "foo", "", "")), "__name__", "-", "__name__", "__name__")`,
		`label_replace({__name__=~"nm_a|nm_b"}, "metric", "$1", "__name__", "(.*)")`,
		`label_replace(hb_exp_hist, "metric", "$1", "__name__", "(.*)")`,
		`label_replace(hb_exp_hist or ha_exp_hist or dup_a, "metric", "$1", "__name__", "(.*)")`,
		`label_join({__name__=~"nm_a|nm_b"}, "job", "-", "__name__", "job")`,
		`label_replace(rate(dup_c[2m]), "metric", "<$1>", "__name__", "(.*)")`,
		`label_replace(label_replace(dup_c, "__name__", "foo", "", ""), "metric", "$1", "__name__", "(.*)")`,
		`count by (__name__, metric) (label_replace(label_replace(dup_c, "__name__", "foo", "", ""), "metric", "$1", "__name__", "(.*)"))`,
		`sum by (metric) (label_replace({__name__=~"nm_a|nm_b"}, "metric", "$1", "__name__", "(.*)"))`,
		// A set operator without on(__name__) leaves a written name out of
		// its match, whatever its operands' sample kinds.
		`hb_exp_hist or label_replace(hb_exp_hist, "__name__", "foo", "", "")`,
		`label_replace(hb_exp_hist, "__name__", "foo", "", "") or hb_exp_hist`,
		`hb_exp_hist and label_replace(hb_exp_hist, "__name__", "foo", "", "")`,
		`hb_exp_hist unless label_replace(hb_exp_hist, "__name__", "foo", "", "")`,
		`hb_exp_hist or on(__name__) label_replace(hb_exp_hist, "__name__", "foo", "", "")`,
		`hb_exp_hist or label_replace(dup_c, "__name__", "foo", "", "")`,
		`dup_c or label_replace(hb_exp_hist, "__name__", "foo", "", "")`,
		`label_replace(dup_c, "__name__", "foo", "", "") or hb_exp_hist`,
		`sum(hb_exp_hist or label_replace(dup_c, "__name__", "foo", "", ""))`,
		`count(label_replace(hb_exp_hist, "__name__", "foo", "", "") or dup_c)`,
		`label_replace(dup_c, "metric", "$1", "__name__", "(.*)") and label_replace(nm_a, "__name__", "foo", "", "")`,
		// A name written over a range function's rows, which carry none. The
		// count() cases check the match alone: arithmetic keeps a written
		// name on its output, which #5228 tracks.
		`label_replace(rate(dup_c[2m]), "__name__", "foo", "", "")`,
		`label_replace(rate(dup_c[2m]), "__name__", "ra", "", "") + on(__name__, job) label_replace(rate(inc_b[2m]), "__name__", "rb", "", "")`,
		`count(label_replace(rate(dup_c[2m]), "__name__", "ra", "", "") + on(__name__, job) label_replace(rate(inc_b[2m]), "__name__", "ra", "", ""))`,
		`label_join(dup_c, "__name__", "a", "job") * on(__name__, job) group_left label_replace(max_over_time(dup_b[4m:1m]), "__name__", "c", "i", "(1)")`,
		`dup_c and on(__name__) label_replace(sum_over_time(dup_c[2m]), "__name__", "dup_c", "", "")`,
		`count(label_replace(sum(dup_c), "__name__", "dup_c", "", "") * on(__name__) dup_c)`,
		`label_replace(sum_over_time(dup_b[2m]), "__name__", "n$1", "i", "(.*)") or on(__name__) label_replace(sum_over_time(dup_b[2m]), "__name__", "n1", "", "")`,
		`topk(1, label_replace(sum_over_time(dup_b[2m]), "__name__", "foo", "", ""))`,
		`sum(label_replace(sum_over_time(dup_b[2m]), "__name__", "foo", "", ""))`,
		`count by (__name__) (label_replace(sum_over_time(dup_b[2m]), "__name__", "n$1", "i", "(.*)"))`,
		// A label function over another one's range function rows, and over a
		// count of native histograms, one row per step.
		`label_replace(label_replace(rate(dup_c[2m]), "foo", "x", "", ""), "bar", "y", "", "")`,
		`label_replace(label_join(sum_over_time(dup_b[2m]), "foo", "-", "job", "i"), "__name__", "n1", "", "")`,
		`label_replace(count(hdup_exp_hist), "foo", "x", "", "")`,
		`label_join(count by (job) (hdup_exp_hist), "foo", "-", "job")`,
		`label_replace(label_replace(sum_over_time(dup_b[2m]), "i", "1", "", ""), "foo", "x", "", "")`,
	}
	var queries []vmQuery
	for _, expr := range exprs {
		queries = append(queries, instant(expr), ranged(expr))
	}
	queries = append(
		queries,
		lateRanged(`stale_l + on(job) late_r`),
		lateRanged(`stale_l + on(job) group_left late_r`),
		lateRanged(`late_r + on(job) group_right stale_l`),
		lateRanged(`late_r + on(job) stale_l`),
	)
	for _, q := range queries {
		name := q.expr + "/instant"
		if q.step > 0 {
			name = fmt.Sprintf("%s/range_%s", q.expr, q.end.Sub(q.start))
		}
		t.Run(name, func(t *testing.T) {
			assertVectorMatchingParity(t, server.URL, series, q)
		})
	}
}

func assertVectorMatchingParity(t *testing.T, baseURL string, series []oracle.Series, q vmQuery) {
	t.Helper()
	reference, refErr := oracle.Evaluate(t, series, oracle.Query{Expr: q.expr, Start: q.start, End: q.end, Step: q.step})

	params := url.Values{"query": {q.expr}}
	endpoint := "/api/v1/query"
	if q.step == 0 {
		params.Set("time", q.start.Format(time.RFC3339))
	} else {
		endpoint = "/api/v1/query_range"
		params.Set("start", q.start.Format(time.RFC3339))
		params.Set("end", q.end.Format(time.RFC3339))
		params.Set("step", q.step.String())
	}
	response, err := http.Get(baseURL + endpoint + "?" + params.Encode()) //nolint:noctx // test-local server
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, response)

	if refErr != nil {
		if response.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("%s: reference failed (%v) but cerberus answered status=%d body=%s", q.expr, refErr, response.StatusCode, body)
		}
		return
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("%s: reference answered %d samples but cerberus status=%d body=%s", q.expr, len(reference), response.StatusCode, body)
	}
	want := []string{}
	for _, sample := range reference {
		value := strconv.FormatFloat(sample.Value, 'f', -1, 64)
		if sample.Histogram != nil {
			value = vmHistogramValue(t, sample.Histogram)
		}
		want = append(want, vmRecord(t, wireLabelSpelling(sample.Labels), sample.TMillis, value))
	}
	slices.Sort(want)
	got := vmWireRecords(t, body, q.step > 0)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n cerberus  %v\n reference %v", q.expr, got, want)
	}
}

// wireLabelSpelling is labels with each name spelled as cerberus spells a
// stored label name on the wire: in the Prometheus label grammar, a dot
// written as an underscore (docs/operations.md § "Prometheus
// resource-attribute labels").
func wireLabelSpelling(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for name, value := range labels {
		out[format.OTelToPromLabel(name)] = value
	}
	return out
}

func vmRecord(t *testing.T, labels map[string]string, stamp int64, value string) string {
	t.Helper()
	encoded, err := json.Marshal(labels)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s@%d=%s", encoded, stamp, value)
}

// vmHistogramValue renders a reference histogram sample the way
// vmWireRecords renders a wire one: its count, its sum and each populated
// positive bucket as boundary-rule:lower:upper:count, the rule Prometheus
// gives a positive bucket being 0 (open lower bound, closed upper). The seed
// populates positive buckets alone, so any other part fails the test rather
// than be left out of the comparison.
func vmHistogramValue(t *testing.T, h *oracle.Histogram) string {
	t.Helper()
	if h.ZeroCount != 0 || len(h.NegativeBuckets) != 0 {
		t.Fatalf("reference histogram %+v carries zero or negative buckets the comparison does not render", h)
	}
	const positiveBucketRule = 0
	base := math.Exp2(math.Exp2(-float64(h.Scale)))
	buckets := []string{}
	for j, count := range h.PositiveBuckets {
		if count == 0 {
			continue
		}
		index := float64(h.PositiveOffset) + float64(j)
		buckets = append(buckets, fmt.Sprintf("%d:%s:%s:%s", positiveBucketRule,
			strconv.FormatFloat(math.Pow(base, index), 'f', -1, 64),
			strconv.FormatFloat(math.Pow(base, index+1), 'f', -1, 64),
			strconv.FormatFloat(count, 'f', -1, 64)))
	}
	return fmt.Sprintf("hist{count=%s sum=%s buckets=%v}",
		strconv.FormatFloat(h.Count, 'f', -1, 64), strconv.FormatFloat(h.Sum, 'f', -1, 64), buckets)
}

// vmWireHistogramValue renders a wire native-histogram sample's value in
// vmHistogramValue's form.
func vmWireHistogramValue(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var h struct {
		Count   string              `json:"count"`
		Sum     string              `json:"sum"`
		Buckets [][]json.RawMessage `json:"buckets"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatalf("invalid wire histogram %s: %v", raw, err)
	}
	buckets := []string{}
	for _, b := range h.Buckets {
		var rule int
		var lower, upper, count string
		const wireBucketFields = 4
		if len(b) != wireBucketFields {
			t.Fatalf("invalid wire bucket %s", b)
		}
		for i, dst := range []any{&rule, &lower, &upper, &count} {
			if err := json.Unmarshal(b[i], dst); err != nil {
				t.Fatalf("invalid wire bucket %s: %v", b, err)
			}
		}
		buckets = append(buckets, fmt.Sprintf("%d:%s:%s:%s", rule, lower, upper, count))
	}
	return fmt.Sprintf("hist{count=%s sum=%s buckets=%v}", h.Count, h.Sum, buckets)
}

func vmWireRecords(t *testing.T, body string, matrix bool) []string {
	t.Helper()
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric     map[string]string   `json:"metric"`
				Value      []json.RawMessage   `json:"value"`
				Values     [][]json.RawMessage `json:"values"`
				Histogram  []json.RawMessage   `json:"histogram"`
				Histograms [][]json.RawMessage `json:"histograms"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	wantType := "vector"
	if matrix {
		wantType = "matrix"
	}
	if parsed.Status != "success" || parsed.Data.ResultType != wantType {
		t.Fatalf("invalid response: %s", body)
	}
	got := []string{}
	for _, s := range parsed.Data.Result {
		points, histograms := s.Values, s.Histograms
		if !matrix {
			points = nil
			if s.Value != nil {
				points = [][]json.RawMessage{s.Value}
			}
			histograms = nil
			if s.Histogram != nil {
				histograms = [][]json.RawMessage{s.Histogram}
			}
		}
		for i, point := range append(points, histograms...) {
			if len(point) != 2 {
				t.Fatalf("invalid wire point %v in %s", point, body)
			}
			var stamp float64
			if err := json.Unmarshal(point[0], &stamp); err != nil {
				t.Fatal(err)
			}
			var value string
			if i >= len(points) {
				value = vmWireHistogramValue(t, point[1])
			} else if err := json.Unmarshal(point[1], &value); err != nil {
				t.Fatal(err)
			}
			const millisPerSecond = 1000
			got = append(got, vmRecord(t, s.Metric, int64(stamp*millisPerSecond+0.5), value))
		}
	}
	slices.Sort(got)
	return got
}
