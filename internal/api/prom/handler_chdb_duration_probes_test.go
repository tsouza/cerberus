//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// durationProbeEval is the instant the duration-arithmetic probes evaluate
// at, and the end of their range.
var durationProbeEval = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// durationProbes are queries spelt with duration literals and the duration
// functions outside a range, a subquery step or an offset. The parser reads
// each as a number, an arithmetic operation, parentheses or a function
// call, never as a duration expression node.
var durationProbes = []string{`max_of(1m,2m)`, `1m+1m`, `(5m)`, `-(5m)`, `step()`, `2^1m`}

// TestDurationProbes_AnswerAsPrometheus_ChDB pins each duration probe, at
// an instant and over a range, to the answer of the Prometheus engine the
// parity oracle runs: the result type, and every timestamp and value as
// the reference writes it.
func TestDurationProbes_AnswerAsPrometheus_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, "")
	const step = time.Minute
	for _, query := range durationProbes {
		for _, rangeQuery := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/range=%v", query, rangeQuery), func(t *testing.T) {
				q := oracle.Query{Expr: query, Start: durationProbeEval, End: durationProbeEval}
				params := url.Values{"query": {query}}
				path, wantType := "/api/v1/query", "scalar"
				if rangeQuery {
					q.Start, q.Step = durationProbeEval.Add(-2*step), step
					path, wantType = "/api/v1/query_range", "matrix"
					params.Set("start", strconv.FormatInt(q.Start.Unix(), 10))
					params.Set("end", strconv.FormatInt(q.End.Unix(), 10))
					params.Set("step", strconv.FormatInt(int64(step/time.Second), 10))
				} else {
					params.Set("time", strconv.FormatInt(q.Start.Unix(), 10))
				}
				want, err := oracle.Evaluate(t, nil, q)
				if err != nil {
					t.Fatal(err)
				}
				if len(want) == 0 {
					t.Fatalf("the reference answers %s with no point", query)
				}
				gotType, got := durationProbePoints(t, srv.URL, path, params)
				if gotType != wantType {
					t.Fatalf("%s %s answers a %s, the reference a %s", path, params.Encode(), gotType, wantType)
				}
				wantPoints := make([]string, len(want))
				for i, r := range want {
					var value string
					if err := json.Unmarshal(r.Wire, &value); err != nil {
						t.Fatal(err)
					}
					wantPoints[i] = fmt.Sprintf("%d=%s", r.TMillis, value)
				}
				if !slices.Equal(got, wantPoints) {
					t.Fatalf("%s %s answers %v, the reference %v", path, params.Encode(), got, wantPoints)
				}
			})
		}
	}
}

// durationProbePoints returns the result type of a 200 answer to an
// instant or range query whose result is one unlabelled scalar or series,
// and its points as `<milliseconds>=<value>`.
func durationProbePoints(t *testing.T, base, path string, params url.Values) (string, []string) {
	t.Helper()
	resp, err := http.Get(base + path + "?" + params.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: status %d body %s", path, params.Encode(), resp.StatusCode, body)
	}
	var env struct {
		Data struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	var points [][]json.RawMessage
	if env.Data.ResultType == "scalar" {
		var point []json.RawMessage
		if err := json.Unmarshal(env.Data.Result, &point); err != nil {
			t.Fatal(err)
		}
		points = append(points, point)
	} else {
		var series []struct {
			Metric map[string]string   `json:"metric"`
			Values [][]json.RawMessage `json:"values"`
		}
		if err := json.Unmarshal(env.Data.Result, &series); err != nil {
			t.Fatal(err)
		}
		for _, s := range series {
			if len(s.Metric) != 0 {
				t.Fatalf("%s %s answers a series labelled %v; the probes' answers carry no label", path, params.Encode(), s.Metric)
			}
			points = append(points, s.Values...)
		}
	}
	out := make([]string, len(points))
	for i, p := range points {
		var seconds float64
		var value string
		if err := json.Unmarshal(p[0], &seconds); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(p[1], &value); err != nil {
			t.Fatal(err)
		}
		const millisPerSecond = 1000
		out[i] = fmt.Sprintf("%d=%s", int64(seconds*millisPerSecond), value)
	}
	return env.Data.ResultType, out
}
