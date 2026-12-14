//go:build chdb

package prom_test

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// The selectors of the set-operand sweeps. Every set operation matches on
// the default label set {job}:
//
//   - setOperandHist holds native histograms in {job="x"} and {job="y"};
//   - setOperandHist2 holds native histograms in {job="x"} and {job="w"};
//   - setOperandFloat holds floats in {job="x"} and {job="z"}.
//
// So `setOperandHist and setOperandFloat` keeps the histogram in {job="x"},
// `setOperandHist unless setOperandFloat` the one in {job="y"}, and
// `setOperandHist or setOperandFloat` both histograms and the float in
// {job="z"}. setOperandHist2 gives a nested set operation a second
// histogram operand.
const (
	setOperandHist  = "so_exp_hist"
	setOperandHist2 = "so2_exp_hist"
	setOperandFloat = "so_float"
)

// setOperandSlot is where a sweep wrapper takes its set-operation operand.
const setOperandSlot = "%s"

func setOperandSeries() []vmSeedSeries {
	const window = 5 * time.Minute
	const (
		matchedFloat   = 4
		unmatchedFloat = 9
	)
	return []vmSeedSeries{
		{map[string]string{"__name__": setOperandHist, "job": "x"}, 0, 0, window, true, nil},
		{map[string]string{"__name__": setOperandHist, "job": "y"}, 0, 0, window, true, nil},
		{map[string]string{"__name__": setOperandHist2, "job": "x"}, 0, 0, window, true, nil},
		{map[string]string{"__name__": setOperandHist2, "job": "w"}, 0, 0, window, true, nil},
		{map[string]string{"__name__": setOperandFloat, "job": "x"}, matchedFloat, 0, window, false, nil},
		{map[string]string{"__name__": setOperandFloat, "job": "z"}, unmatchedFloat, 0, window, false, nil},
	}
}

// forwardingSetOps are the set operations that forward native histograms
// past a float right operand: `and` keeps the histogram in {job="x"},
// `unless` the one in {job="y"}.
func forwardingSetOps() []string {
	return []string{
		"(" + setOperandHist + " and " + setOperandFloat + ")",
		"(" + setOperandHist + " unless " + setOperandFloat + ")",
	}
}

// mixedSetOps are the set operations whose result mixes native histograms
// and floats: `or` in both operand orders.
func mixedSetOps() []string {
	return []string{
		"(" + setOperandHist + " or " + setOperandFloat + ")",
		"(" + setOperandFloat + " or " + setOperandHist + ")",
	}
}

// composeSetOperandShapes puts each operand into each wrapper's slot.
func composeSetOperandShapes(wrappers, operands []string) []string {
	shapes := make([]string, 0, len(wrappers)*len(operands))
	for _, wrapper := range wrappers {
		for _, operand := range operands {
			shapes = append(shapes, strings.ReplaceAll(wrapper, setOperandSlot, operand))
		}
	}
	return shapes
}

// TestForwardedHistogramSetOpUnderFloatFunctionParity_ChDB pins cerberus
// issue #4800: a set operation forwarding native histograms under a
// float-only function or a unary operator. Prometheus's simpleFloatFunc and
// dateWrapper drop a histogram sample, timestamp() keeps its timestamp, and
// unary minus negates it.
func TestForwardedHistogramSetOpUnderFloatFunctionParity_ChDB(t *testing.T) {
	wrappers := []string{
		"abs(%s)", "ceil(%s)", "floor(%s)", "exp(%s)", "sqrt(%s)", "ln(%s)", "sgn(%s)", "round(%s)",
		"clamp(%s, 0, 5)", "clamp_min(%s, 5)", "clamp_max(%s, 5)", "sin(%s)", "deg(%s)",
		"timestamp(%s)", "day_of_month(%s)", "-%s",
	}
	runSetOperandSweep(t, composeSetOperandShapes(wrappers, forwardingSetOps()))
}

// TestHistogramSetOpUnderScalarBinopParity_ChDB pins cerberus issues #4800
// and #4801 for arithmetic and comparison with a scalar: a histogram sample
// survives `*` and `/` (as the left operand of `/`) and is dropped by every
// other operator, and a float sample is answered as usual.
func TestHistogramSetOpUnderScalarBinopParity_ChDB(t *testing.T) {
	var wrappers []string
	for _, op := range []string{"+", "-", "*", "/", "%", "^", "atan2", ">", "== bool"} {
		wrappers = append(wrappers, setOperandSlot+" "+op+" 2")
	}
	for _, op := range []string{"+", "*", "/", ">"} {
		wrappers = append(wrappers, "2 "+op+" "+setOperandSlot)
	}
	runSetOperandSweep(t, composeSetOperandShapes(wrappers, slices.Concat(forwardingSetOps(), mixedSetOps())))
}

// TestHistogramSetOpBesideHistogramSeriesParity_ChDB pins cerberus issues
// #4800 and #4801 for a set operation as an operand of arithmetic with a
// native histogram, on either side: Prometheus adds and subtracts two
// histograms, drops a histogram paired with a float under `+` and `-`, and
// scales a histogram by a float under `*` and `/`.
func TestHistogramSetOpBesideHistogramSeriesParity_ChDB(t *testing.T) {
	var wrappers []string
	for _, op := range []string{"+", "-", "*", "/"} {
		wrappers = append(wrappers, setOperandHist+" "+op+" "+setOperandSlot, setOperandSlot+" "+op+" "+setOperandHist)
	}
	runSetOperandSweep(t, composeSetOperandShapes(wrappers, slices.Concat(forwardingSetOps(), mixedSetOps())))
}

// TestHistogramSetOpBesideFloatSeriesParity_ChDB is
// [TestHistogramSetOpBesideHistogramSeriesParity_ChDB] with a float vector
// as the other operand: float pairs answer as usual, histogram pairs are
// dropped or scaled the same way, and a comparison keeps the float pairs
// that compare true.
func TestHistogramSetOpBesideFloatSeriesParity_ChDB(t *testing.T) {
	var wrappers []string
	for _, op := range []string{"+", "*", "=="} {
		wrappers = append(wrappers, setOperandFloat+" "+op+" "+setOperandSlot, setOperandSlot+" "+op+" "+setOperandFloat)
	}
	runSetOperandSweep(t, composeSetOperandShapes(wrappers, slices.Concat(forwardingSetOps(), mixedSetOps())))
}

// TestForwardedHistogramSetOpWrappersParity_ChDB pins the wrappers that
// read a set operation forwarding native histograms, directly or through a
// second set operation: the result is the left operand's histograms, which
// every wrapper reads as it reads a bare native histogram (cerberus issue
// #4800).
func TestForwardedHistogramSetOpWrappersParity_ChDB(t *testing.T) {
	forwarding := slices.Concat(forwardingSetOps(), []string{
		"(" + setOperandHist + " and (" + setOperandHist2 + " or " + setOperandFloat + "))",
		"((" + setOperandHist + " unless " + setOperandFloat + ") and " + setOperandHist2 + ")",
	})
	wrappers := []string{
		"sum(%s)", "avg(%s)", "count(%s)", "topk(1, %s)", "count_values(\"v\", %s)",
		"histogram_count(%s)", "histogram_quantile(0.5, %s)", "absent(%s)", "rate(%s[2m:1m])",
		"%s or " + setOperandFloat, "%s * on(job) " + setOperandFloat,
	}
	runSetOperandSweep(t, composeSetOperandShapes(wrappers, forwarding))
}

// runSetOperandSweep grades every shape as an instant and as a range query
// against the Prometheus reference engine over [setOperandSeries].
func runSetOperandSweep(t *testing.T, shapes []string) {
	t.Helper()
	seed, series := vmSeedOf(t, setOperandSeries())
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, _ := newResolvedServer(t, client)

	const window = 5 * time.Minute
	at := vmSeedStart.Add(window)
	for _, shape := range shapes {
		for _, q := range []vmQuery{
			{expr: shape, start: at, end: at},
			{expr: shape, start: vmSeedStart, end: at, step: time.Minute},
		} {
			name := shape + "/instant"
			if q.step > 0 {
				name = shape + "/range"
			}
			t.Run(name, func(t *testing.T) {
				assertSetOperandParity(t, server.URL, series, q)
			})
		}
	}
}

// assertSetOperandParity answers q on cerberus and on the reference and
// requires the same samples: the same series at the same timestamps, each
// float equal under [oracle.EqualValues] and each histogram equal in its
// count, sum and buckets. A query the reference refuses must answer 422.
func assertSetOperandParity(t *testing.T, baseURL string, series []oracle.Series, q vmQuery) {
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
	want := map[string]string{}
	for _, sample := range reference {
		value := strconv.FormatFloat(sample.Value, 'g', -1, 64)
		if sample.Histogram != nil {
			value = vmHistogramValue(t, sample.Histogram)
		}
		want[vmRecord(t, wireLabelSpelling(sample.Labels), sample.TMillis, "")] = value
	}
	got := map[string]string{}
	for _, record := range vmWireRecords(t, body, q.step > 0) {
		key, value, _ := strings.Cut(record, "=")
		key += "="
		if _, duplicate := got[key]; duplicate {
			t.Fatalf("%s: cerberus answered %s twice: %s", q.expr, key, body)
		}
		got[key] = value
	}
	if !setOperandSamplesEqual(got, want) {
		t.Fatalf("%s:\n cerberus  %v\n reference %v", q.expr, sortedSetOperandSamples(got), sortedSetOperandSamples(want))
	}
}

// setOperandSamplesEqual reports whether got and want hold the same keys
// with equal values: identical text, or two floats [oracle.EqualValues]
// accepts.
func setOperandSamplesEqual(got, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			return false
		}
		if g == w {
			continue
		}
		gf, gErr := strconv.ParseFloat(g, 64)
		wf, wErr := strconv.ParseFloat(w, 64)
		if gErr != nil || wErr != nil || !oracle.EqualValues(gf, wf) {
			return false
		}
	}
	return true
}

func sortedSetOperandSamples(samples map[string]string) []string {
	out := make([]string, 0, len(samples))
	for key, value := range samples {
		out = append(out, fmt.Sprintf("%s%s", key, value))
	}
	slices.Sort(out)
	return out
}
