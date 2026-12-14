//go:build chdb

package prom_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// TestWireValuesMatchReferenceEncoding_ChDB holds every value cerberus
// writes, in every result type — vector, matrix, scalar, folded scalar,
// float and histogram samples — to the bytes the reference HTTP API writes
// for the same answer: exponent form below 1e-6 and from 1e21 in
// magnitude, -0 kept (`-step()` on an instant query, a negated zero
// vector), and a subquery's points on its own left-open, epoch-aligned
// grid (`absent(foo)[5m:1m]`).
func TestWireValuesMatchReferenceEncoding_ChDB(t *testing.T) {
	srv := newTrimServer(t)
	for _, tc := range []struct {
		query string
		steps []time.Duration
	}{
		{`vector(1e21)`, bothSteps},
		{`vector(1e-7)`, bothSteps},
		{`vector(999999999999999999999)`, bothSteps},
		{`vector(1e-6)`, bothSteps},
		{`-vector(0)`, bothSteps},
		{`-(trim_float * 0)`, bothSteps},
		{`trim_float * 1e21`, bothSteps},
		{`trim_float / 1e9`, bothSteps},
		{`-step()`, bothSteps},
		{`scalar(trim_point) * 1e21`, bothSteps},
		{`1e21`, bothSteps},
		{`-0`, bothSteps},
		{`trim_exp_hist`, bothSteps},
		{`trim_exp_hist * 1e21`, bothSteps},
		{`trim_exp_hist / 1e9`, bothSteps},
		{`trim_float[5m]`, instantOnly},
		{`absent(foo)[5m:1m]`, instantOnly},
		{`absent(trim_float)[5m:1m]`, instantOnly},
	} {
		for _, step := range tc.steps {
			t.Run(fmt.Sprintf("%s/step=%s", tc.query, step), func(t *testing.T) {
				reference, err := oracle.Evaluate(t, trimOracleSeries(), trimOracleQuery(tc.query, step))
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				want := map[string]string{}
				for _, r := range reference {
					want[wirePointKey(r.Labels, r.TMillis)] = string(r.Wire)
				}
				status, body := trimGet(t, srv, tc.query, step)
				if status != http.StatusOK {
					t.Fatalf("status=%d body=%s", status, body)
				}
				got := wirePoints(t, body)
				if len(want) == 0 {
					t.Fatalf("the reference answered no point for %s", tc.query)
				}
				keys := slices.Sorted(func(yield func(string) bool) {
					for k := range want {
						if !yield(k) {
							return
						}
					}
				})
				for _, k := range keys {
					if got[k] != want[k] {
						t.Errorf("%s: wire %s, reference %s", k, got[k], want[k])
					}
				}
				if len(got) != len(want) {
					t.Errorf("wire has %d points, reference %d\nbody=%s", len(got), len(want), body)
				}
			})
		}
	}
}

var (
	bothSteps   = []time.Duration{0, trimRangeStep}
	instantOnly = []time.Duration{0}
)

// wirePointKey identifies one point of an answer by its series and
// timestamp.
func wirePointKey(labels map[string]string, tMillis int64) string {
	return trimSeriesKey(labels) + "@" + fmt.Sprint(tMillis)
}

// wirePoints reads every point of a success body, whatever its result type,
// as the raw JSON of its value — a quoted float or a histogram object —
// keyed by [wirePointKey].
func wirePoints(t *testing.T, body string) map[string]string {
	t.Helper()
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	add := func(labels map[string]string, point []json.RawMessage) {
		var stamp float64
		if err := json.Unmarshal(point[0], &stamp); err != nil {
			t.Fatal(err)
		}
		const millisPerSecond = 1000
		var compact bytes.Buffer
		if err := json.Compact(&compact, point[1]); err != nil {
			t.Fatal(err)
		}
		out[wirePointKey(labels, int64(math.Round(stamp*millisPerSecond)))] = compact.String()
	}
	switch parsed.Data.ResultType {
	case "scalar":
		var point []json.RawMessage
		if err := json.Unmarshal(parsed.Data.Result, &point); err != nil {
			t.Fatal(err)
		}
		add(map[string]string{}, point)
	case "vector", "matrix":
		var series []struct {
			Metric     map[string]string   `json:"metric"`
			Value      []json.RawMessage   `json:"value"`
			Histogram  []json.RawMessage   `json:"histogram"`
			Values     [][]json.RawMessage `json:"values"`
			Histograms [][]json.RawMessage `json:"histograms"`
		}
		if err := json.Unmarshal(parsed.Data.Result, &series); err != nil {
			t.Fatal(err)
		}
		for _, s := range series {
			for _, p := range append(append(s.Values, s.Histograms...), s.Value, s.Histogram) {
				if len(p) != 0 {
					add(s.Metric, p)
				}
			}
		}
	default:
		t.Fatalf("unexpected result type in %s", strings.TrimSpace(body))
	}
	return out
}

// referenceWireValue is v as the reference HTTP API writes a sample value,
// unquoted ([oracle.WireFloat]).
func referenceWireValue(t *testing.T, v float64) string {
	t.Helper()
	s, err := strconv.Unquote(string(oracle.WireFloat(v)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
