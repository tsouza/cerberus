//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// requestParamsEval is the instant the request-parameter tests evaluate at.
var requestParamsEval = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// requestParamsSeed seeds lb_gauge with one series whose newest sample is
// 10 minutes before the evaluation instant (stale under the default 5m
// lookback, fresh under 15m), one 2 minutes before it, and one 20 minutes
// before it; lb_named_only carries a series with no label but its name.
const requestParamsSeed = `
CREATE TABLE otel_metrics_gauge (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Value Float64
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
INSERT INTO otel_metrics_gauge (MetricName,Attributes,TimeUnix,Value) VALUES
 ('lb_gauge', map('series','ten'), toDateTime64('2026-03-01 11:50:00',9), 10.),
 ('lb_gauge', map('series','two'), toDateTime64('2026-03-01 11:58:00',9), 2.),
 ('lb_gauge', map('series','twenty'), toDateTime64('2026-03-01 11:40:00',9), 20.),
 ('lb_named_only', map(), toDateTime64('2026-03-01 11:58:00',9), 1.);
`

// requestParamsSeries is requestParamsSeed as the parity oracle reads it.
var requestParamsSeries = []oracle.Series{
	{Labels: map[string]string{"__name__": "lb_gauge", "series": "ten"}, Points: []oracle.Point{{TMillis: requestParamsEval.Add(-10 * time.Minute).UnixMilli(), Value: 10}}},
	{Labels: map[string]string{"__name__": "lb_gauge", "series": "two"}, Points: []oracle.Point{{TMillis: requestParamsEval.Add(-2 * time.Minute).UnixMilli(), Value: 2}}},
	{Labels: map[string]string{"__name__": "lb_gauge", "series": "twenty"}, Points: []oracle.Point{{TMillis: requestParamsEval.Add(-20 * time.Minute).UnixMilli(), Value: 20}}},
	{Labels: map[string]string{"__name__": "lb_named_only"}, Points: []oracle.Point{{TMillis: requestParamsEval.Add(-2 * time.Minute).UnixMilli(), Value: 1}}},
}

// TestLookbackDelta_ReferenceStalenessWindow_ChDB pins `lookback_delta` on
// /query and /query_range to the reference engine's per-query lookback
// (#4235): the window decides which series an instant selector — bare,
// aggregated, inside a subquery — still reads, and every answer is the
// parity oracle's under the same lookback.
func TestLookbackDelta_ReferenceStalenessWindow_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, requestParamsSeed)
	const step = 5 * time.Minute
	for _, query := range []string{`lb_gauge`, `sum(lb_gauge)`, `max_over_time(lb_gauge[10m:1m])`, `lb_gauge offset 1m`} {
		for _, lookback := range []string{"", "0", "1m", "15m", "900", "30m"} {
			for _, rangeQuery := range []bool{false, true} {
				name := fmt.Sprintf("%s/lookback=%q/range=%v", query, lookback, rangeQuery)
				t.Run(name, func(t *testing.T) {
					q := oracle.Query{Expr: query, Start: requestParamsEval, End: requestParamsEval}
					params := url.Values{"query": {query}}
					path := "/api/v1/query"
					if rangeQuery {
						q.Start, q.Step = requestParamsEval.Add(-2*step), step
						path = "/api/v1/query_range"
						params.Set("start", strconv.FormatInt(q.Start.Unix(), 10))
						params.Set("end", strconv.FormatInt(q.End.Unix(), 10))
						params.Set("step", strconv.FormatInt(int64(step/time.Second), 10))
					} else {
						params.Set("time", strconv.FormatInt(q.Start.Unix(), 10))
					}
					if lookback != "" {
						params.Set("lookback_delta", lookback)
						d, err := parsePromDuration(lookback)
						if err != nil {
							t.Fatal(err)
						}
						q.LookbackDelta = d
					}
					want, err := oracle.Evaluate(t, requestParamsSeries, q)
					if err != nil {
						t.Fatal(err)
					}
					got := wireSamples(t, srv.URL, path, params)
					if !slices.Equal(got, oracleSamples(want)) {
						t.Fatalf("%s %s answers %v, the reference %v", path, params.Encode(), got, oracleSamples(want))
					}
				})
			}
		}
	}
}

// TestLimit_AtMostLimitSeries_ChDB pins `limit` on /query and /query_range
// (#4235): at most limit series, each one the reference answers.
func TestLimit_AtMostLimitSeries_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, requestParamsSeed)
	want, err := oracle.Evaluate(t, requestParamsSeries, oracle.Query{Expr: `lb_gauge`, Start: requestParamsEval, End: requestParamsEval, LookbackDelta: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	reference := oracleSamples(want)
	for _, path := range []string{"/api/v1/query", "/api/v1/query_range"} {
		for limit, series := range map[string]int{"1": 1, "2": 2, "0": len(reference), "10": len(reference)} {
			params := url.Values{"query": {`lb_gauge`}, "lookback_delta": {"1h"}, "limit": {limit}}
			if path == "/api/v1/query" {
				params.Set("time", strconv.FormatInt(requestParamsEval.Unix(), 10))
			} else {
				params.Set("start", strconv.FormatInt(requestParamsEval.Unix(), 10))
				params.Set("end", strconv.FormatInt(requestParamsEval.Unix(), 10))
				params.Set("step", "60")
			}
			got := wireSamples(t, srv.URL, path, params)
			if len(got) != series {
				t.Errorf("%s limit=%s answers %d series %v, want %d", path, limit, len(got), got, series)
			}
			for _, s := range got {
				if !slices.Contains(reference, s) {
					t.Errorf("%s limit=%s answers %s, which the reference does not", path, limit, s)
				}
			}
		}
	}
}

// TestLimit_CutsSelectorsAndRankingsInReferenceOrder_ChDB pins which series an
// instant query with a `limit` answers (#5197) where the reference's order is
// the series' label order or one the query gives: a selector, functions and
// arithmetic over one, a sort, an ungrouped topk or bottomk. Its aggregation
// and vector match hold one series per group, in the selector's order; the
// reference orders wider groups by the series it met first, which the test
// does not claim. The seed stores the series in several parts, so ClickHouse
// returns an unordered result in no fixed order.
func TestLimit_CutsSelectorsAndRankingsInReferenceOrder_ChDB(t *testing.T) {
	const (
		seriesCount = 60
		// valueStride is coprime to seriesCount, so the values order the
		// series unlike their labels do.
		valueStride = 37
		limit       = 7
	)
	at := requestParamsEval.Add(-time.Minute)
	series := make([]oracle.Series, seriesCount)
	var seed strings.Builder
	seed.WriteString(requestParamsSeed)
	for i := range series {
		name, value := fmt.Sprintf("s%02d", i), float64(i*valueStride%seriesCount)
		series[i] = oracle.Series{
			Labels: map[string]string{"__name__": "limit_gauge", "series": name},
			Points: []oracle.Point{{TMillis: at.UnixMilli(), Value: value}},
		}
	}
	for i := range series {
		s := series[i*valueStride%seriesCount]
		fmt.Fprintf(&seed, "INSERT INTO otel_metrics_gauge (MetricName,Attributes,TimeUnix,Value) VALUES ('limit_gauge', map('series','%s'), fromUnixTimestamp64Milli(toInt64(%d)), %v);\n",
			s.Labels["series"], at.UnixMilli(), s.Points[0].Value)
	}
	srv, _ := newChDBServer(t, seed.String())
	for _, query := range []string{
		`limit_gauge`,
		`limit_gauge * 2`,
		`sum by (series) (limit_gauge)`,
		`limit_gauge * on (series) limit_gauge`,
		`sort(limit_gauge)`,
		`(sort_desc(limit_gauge))`,
		`-sort_desc(limit_gauge) > -50`,
		`sort_by_label_desc(limit_gauge, "series")`,
		`topk(20, limit_gauge)`,
		`bottomk(20, limit_gauge) + 1`,
		`topk(scalar(vector(20)), limit_gauge)`,
	} {
		t.Run(query, func(t *testing.T) {
			want, err := oracle.EvaluateInEngineOrder(t, series, oracle.Query{Expr: query, Start: requestParamsEval, End: requestParamsEval})
			if err != nil {
				t.Fatal(err)
			}
			if len(want) <= limit {
				t.Fatalf("the reference answers %d series, too few for limit=%d to cut", len(want), limit)
			}
			got := wireSamplesInOrder(t, srv.URL, "/api/v1/query", url.Values{
				"query": {query}, "time": {strconv.FormatInt(requestParamsEval.Unix(), 10)}, "limit": {strconv.Itoa(limit)},
			})
			if reference := oracleSamplesInOrder(want[:limit]); !slices.Equal(got, reference) {
				t.Errorf("limit=%d answers %v, the reference %v", limit, got, reference)
			}
		})
	}
}

// TestLabels_MatchedNamesOnlyWhenASeriesMatches_ChDB pins
// /api/v1/labels?match[]= to upstream's labelNames (#4236): the names of
// the matched series, `__name__` among them, and none when nothing matches.
func TestLabels_MatchedNamesOnlyWhenASeriesMatches_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, requestParamsSeed)
	window := url.Values{
		"start": {strconv.FormatInt(requestParamsEval.Add(-time.Hour).Unix(), 10)},
		"end":   {strconv.FormatInt(requestParamsEval.Unix(), 10)},
	}
	for _, tc := range []struct {
		match []string
		want  []string
	}{
		{[]string{`anchored`}, []string{}},
		{[]string{`lb_gauge{series="none"}`}, []string{}},
		{[]string{`anchored`, `lb_named_only`}, []string{"__name__"}},
		{[]string{`lb_named_only`}, []string{"__name__"}},
		{[]string{`lb_gauge`}, []string{"__name__", "series"}},
	} {
		params := url.Values{"match[]": tc.match}
		maps.Copy(params, window)
		resp, err := http.Get(srv.URL + "/api/v1/labels?" + params.Encode()) //nolint:noctx // test-local server
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp)
		var env struct {
			Data []string `json:"data"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil || env.Data == nil || !slices.Equal(env.Data, tc.want) {
			t.Errorf("/api/v1/labels match[]=%v answers %d %s, want data %q", tc.match, resp.StatusCode, body, tc.want)
		}
	}
}

// parsePromDuration reads a duration the way the reference API reads
// `lookback_delta`: seconds, or a Prometheus duration.
func parsePromDuration(s string) (time.Duration, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Duration(f * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	return d, err
}

// wireSamples answers params on path and flattens the vector or matrix to
// sorted `<series>@<unix>=<value>` strings.
func wireSamples(t *testing.T, base, path string, params url.Values) []string {
	t.Helper()
	out := wireSamplesInOrder(t, base, path, params)
	slices.Sort(out)
	return out
}

// wireSamplesInOrder is wireSamples in the order the response lists them.
func wireSamplesInOrder(t *testing.T, base, path string, params url.Values) []string {
	t.Helper()
	resp, err := http.Get(base + path + "?" + params.Encode()) //nolint:noctx // test-local server
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: status %d body %s", path, params.Encode(), resp.StatusCode, body)
	}
	var env struct {
		Data struct {
			Result []struct {
				Metric map[string]string   `json:"metric"`
				Value  []json.RawMessage   `json:"value"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, s := range env.Data.Result {
		points := s.Values
		if len(s.Value) != 0 {
			points = append(points, s.Value)
		}
		for _, p := range points {
			var stamp float64
			var value string
			if err := json.Unmarshal(p[0], &stamp); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(p[1], &value); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%s%v@%d=%s", s.Metric["__name__"], s.Metric["series"], int64(stamp), value))
		}
	}
	return out
}

// oracleSamples flattens the reference's answer the way wireSamples does.
func oracleSamples(rs []oracle.Result) []string {
	out := oracleSamplesInOrder(rs)
	slices.Sort(out)
	return out
}

// oracleSamplesInOrder is oracleSamples in the reference's order.
func oracleSamplesInOrder(rs []oracle.Result) []string {
	const millisPerSecond = 1000
	out := []string{}
	for _, r := range rs {
		out = append(out, fmt.Sprintf("%s%v@%d=%s", r.Labels["__name__"], r.Labels["series"], r.TMillis/millisPerSecond, strconv.FormatFloat(r.Value, 'f', -1, 64)))
	}
	return out
}
