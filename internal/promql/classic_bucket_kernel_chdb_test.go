//go:build chdb

// chDB differential of the classic-bucket kernel against Prometheus's own
// BucketQuantile and BucketFraction (promql/quantile.go): every ladder below
// is a stored classic histogram read through a bare `_bucket` selector, and
// each answer must equal, exactly, the function the reference engine calls
// on the same buckets — and, through the parity oracle, the reference
// engine's own answer.
package promql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	prom "github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"golang.org/x/tools/txtar"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/spec"
)

// ckMetric is the stored name of every ladder; a query reads it as
// ckMetric + "_bucket".
const ckMetric = "ck"

// ckLadder is one stored classic histogram: its finite upper bounds and its
// per-bucket counts, the last of which is the +Inf overflow bucket.
type ckLadder struct {
	name   string
	bounds []float64
	counts []uint64
}

// ckLadders are the stored histograms, one series each, labelled
// {case=<name>}.
var ckLadders = []ckLadder{
	{"simple", []float64{0.5, 1, 2}, []uint64{1, 1, 2, 1}},
	// Rungs within a relative 1e-12 of the rung below them, which
	// ensureMonotonicAndIgnoreSmallDeltas snaps down to it (#4217).
	{"near_equal", []float64{1, 2}, []uint64{10_000_000_000_000, 1, 0}},
	{"near_equal_chain", []float64{1, 2, 4}, []uint64{10_000_000_000_000, 5, 5, 0}},
	// A rung 1.5e-12 above the one below it, past the tolerance.
	{"past_tolerance", []float64{1, 2}, []uint64{1_000_000_000_000, 3, 0}},
	// No observations at all (#4523).
	{"no_observations", []float64{1, 2}, []uint64{0, 0, 0}},
	{"negative_bounds", []float64{-2, -1, 0, 1}, []uint64{1, 2, 3, 4, 5}},
	{"zero_first_bound", []float64{0, 1}, []uint64{3, 2, 1}},
	{"overflow_only", nil, []uint64{5}},
	{"all_in_overflow", []float64{1, 2}, []uint64{0, 0, 5}},
	{"single_finite", []float64{1}, []uint64{2, 3}},
	{"first_bucket_only", []float64{1, 2}, []uint64{4, 0, 0}},
	{"wide_bounds", []float64{0.0000001, 1000}, []uint64{1, 2, 3}},
}

// ckBuckets is l as the reference engine reads it: one bucket per finite
// bound holding the cumulative count at it, then the +Inf bucket holding
// the total.
func ckBuckets(l ckLadder) prom.Buckets {
	buckets := make(prom.Buckets, 0, len(l.counts))
	cumulative := 0.0
	for i, count := range l.counts {
		cumulative += float64(count)
		bound := math.Inf(1)
		if i < len(l.bounds) {
			bound = l.bounds[i]
		}
		buckets = append(buckets, prom.Bucket{UpperBound: bound, Count: cumulative})
	}
	return buckets
}

// ckSeed stores every ladder once, at ckSampleTime.
func ckSeed() string {
	rows := make([]string, 0, len(ckLadders))
	for _, l := range ckLadders {
		bounds := make([]string, len(l.bounds))
		for i, b := range l.bounds {
			bounds[i] = strconv.FormatFloat(b, 'f', -1, 64)
		}
		counts := make([]string, len(l.counts))
		for i, c := range l.counts {
			counts[i] = strconv.FormatUint(c, 10)
		}
		rows = append(rows, fmt.Sprintf("    ('%s', map('case', '%s'), toDateTime64('2026-01-01 00:00:00', 9), [%s], CAST([%s], 'Array(Float64)'))",
			ckMetric, l.name, strings.Join(counts, ", "), strings.Join(bounds, ", ")))
	}
	return "CREATE TABLE otel_metrics_histogram (MetricName String, Attributes Map(String, String), " +
		"TimeUnix DateTime64(9), BucketCounts Array(UInt64), ExplicitBounds Array(Float64)) " +
		"ENGINE = MergeTree ORDER BY (MetricName, Attributes, TimeUnix);\n" +
		"INSERT INTO otel_metrics_histogram VALUES\n" + strings.Join(rows, ",\n") + ";\n"
}

// The instant query's evaluation instant and the range query's window:
// every step reads the one stored sample through the lookback.
var (
	ckInstant    = time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	ckRangeStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ckRangeEnd   = ckRangeStart.Add(2 * time.Minute)
)

const ckRangeStep = time.Minute

// ckWireValue renders an answer the way an expected_rows cell spells it.
func ckWireValue(v float64) any {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return v
}

// ckPromQLFloat spells v as a PromQL number literal.
func ckPromQLFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// ckAnswer is one output series: its extra labels beyond {case} and the
// reference answer for a ladder.
type ckAnswer struct {
	labels map[string]string
	value  func(prom.Buckets) float64
}

// ckCase is one query and the reference answers it yields per ladder.
type ckCase struct {
	name    string
	query   string
	answers []ckAnswer
	// nativeRankWalk also runs the query through the ClickHouse-native
	// quantilePrometheusHistogram rank walk.
	nativeRankWalk bool
}

func ckQuantile(phi float64) func(prom.Buckets) float64 {
	return func(b prom.Buckets) float64 {
		v, _, _, _, _, _ := prom.BucketQuantile(phi, append(prom.Buckets(nil), b...))
		return v
	}
}

func ckFraction(lower, upper float64) func(prom.Buckets) float64 {
	return func(b prom.Buckets) float64 {
		return prom.BucketFraction(lower, upper, append(prom.Buckets(nil), b...))
	}
}

func ckCases() []ckCase {
	var cases []ckCase
	for _, phi := range []float64{-0.5, 0, 0.1, 0.25, 0.5, 0.75, 0.9999999999999, 1, 1.5, math.NaN()} {
		cases = append(cases, ckCase{
			name:           "quantile_" + ckPromQLFloat(phi),
			query:          "histogram_quantile(" + ckPromQLFloat(phi) + ", " + ckMetric + "_bucket)",
			answers:        []ckAnswer{{value: ckQuantile(phi)}},
			nativeRankWalk: true,
		})
	}
	plural := []float64{-0.5, 0.5, 1.5}
	answers := make([]ckAnswer, len(plural))
	phis := make([]string, len(plural))
	for i, phi := range plural {
		answers[i] = ckAnswer{labels: map[string]string{"q": labels.FormatOpenMetricsFloat(phi)}, value: ckQuantile(phi)}
		phis[i] = ckPromQLFloat(phi)
	}
	cases = append(cases, ckCase{
		name:           "quantiles",
		query:          "histogram_quantiles(" + ckMetric + `_bucket, "q", ` + strings.Join(phis, ", ") + ")",
		answers:        answers,
		nativeRankWalk: true,
	})
	inf, nan := math.Inf(1), math.NaN()
	for _, bounds := range [][2]float64{
		{0, 1},
		{-inf, 0.5},
		{0.5, inf},
		{-inf, inf},
		{1, 1},
		{2, 1},
		{nan, 1},
		{0, nan},
		{0.3, 0.7},
		{-1, 0.5},
		{-3, -1.5},
		{1.5, 1e9},
		{-inf, -inf},
		{inf, inf},
		{0.0000001, 500},
	} {
		lower, upper := bounds[0], bounds[1]
		cases = append(cases, ckCase{
			name:    "fraction_" + ckPromQLFloat(lower) + "_" + ckPromQLFloat(upper),
			query:   "histogram_fraction(" + ckPromQLFloat(lower) + ", " + ckPromQLFloat(upper) + ", " + ckMetric + "_bucket)",
			answers: []ckAnswer{{value: ckFraction(lower, upper)}},
		})
	}
	return cases
}

// TestClassicBucketKernel_MatchesPrometheusBuckets_ChDB answers every ckCase
// over every ladder, instant and range, through the default kernel and —
// for a quantile — the native rank walk too, and requires the reference
// answer of each.
func TestClassicBucketKernel_MatchesPrometheusBuckets_ChDB(t *testing.T) {
	subtests := spec.NewSubtestShard(t)
	seed := ckSeed()
	for _, tc := range ckCases() {
		lowerers := map[string]promql.RangeLowerers{"fanout": {}}
		if tc.nativeRankWalk {
			lowerers["native_rank_walk"] = promql.RangeLowerers{QuantileRankWalk: promql.NativeQuantileRankWalkLowerer{}}
		}
		for lowererName, lowerer := range lowerers {
			for _, rangeMode := range []bool{false, true} {
				mode := "instant"
				if rangeMode {
					mode = "range"
				}
				subtests.Run(tc.name+"/"+lowererName+"/"+mode, func(t *testing.T) {
					ckRun(t, tc, seed, lowerer, rangeMode)
				})
			}
		}
	}
}

func ckRun(t *testing.T, tc ckCase, seed string, lowerer promql.RangeLowerers, rangeMode bool) {
	t.Helper()
	const fixturePermissions = 0o600
	start, end, step, endpoint := ckInstant, ckInstant, time.Duration(0), "/api/v1/query"
	if rangeMode {
		start, end, step, endpoint = ckRangeStart, ckRangeEnd, ckRangeStep, "/api/v1/query_range"
	}
	expected := [][]any{}
	for at := start; !at.After(end); at = at.Add(ckRangeStep) {
		for _, l := range ckLadders {
			for _, a := range tc.answers {
				attrs := map[string]string{"case": l.name}
				for k, v := range a.labels {
					attrs[k] = v
				}
				expected = append(expected, []any{"", attrs, at.Format(time.RFC3339), ckWireValue(a.value(ckBuckets(l)))})
			}
		}
		if !rangeMode {
			break
		}
	}
	want, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	archive := &txtar.Archive{Files: []txtar.File{
		{Name: "query.promql", Data: []byte(tc.query + "\n")},
		{Name: "parity", Data: []byte("oracle: prometheus\nendpoint: " + endpoint + "\nscope: full\n")},
		{Name: "seed", Data: []byte(seed)},
		{Name: "expected_rows", Data: want},
	}}
	path := filepath.Join(t.TempDir(), "classic_bucket_kernel.txtar")
	if err := os.WriteFile(path, txtar.Format(archive), fixturePermissions); err != nil {
		t.Fatal(err)
	}
	fixture, err := spec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(tc.query)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(), start, end, step,
		promql.LowerOpts{Lowerers: lowerer})
	if err != nil {
		t.Fatalf("LowerAtRangeOpts(%q): %v", tc.query, err)
	}
	plan = spec.AssertScanTimeBoundAccepts(t, plan)
	sql, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	rows := spec.RunRoundTripSQL(t, fixture, sql, args)
	spec.RunParity(t, fixture, spec.ParityEval{Start: start, End: end, Step: step}, rows)
}
