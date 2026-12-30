//go:build integration

package chserver

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// operandLines are how many lines each stream has in each of two minutes, which
// are the two steps of the queries.
var operandLines = []struct {
	job, pod string
	lines    [2]int
}{
	{"a", "p1", [2]int{1, 2}},
	{"a", "p2", [2]int{3, 1}},
	{"b", "p1", [2]int{2, 4}},
}

// operandQueries are LogQL aggregations of something else than a range
// aggregation, and the value of each series at the two steps. In them R is the
// number of lines of each stream in the last minute.
var operandQueries = []struct {
	query string
	want  map[string][2]float64
}{
	{`sum(rate({job=~".+"}[1m]) * 60)`, map[string][2]float64{"map[]": {6, 7}}},
	{`sum by (job) (R * 2)`, map[string][2]float64{"map[job:a]": {8, 6}, "map[job:b]": {4, 8}}},
	{`sum without (pod, detected_level) (R - 1)`, map[string][2]float64{"map[job:a]": {2, 1}, "map[job:b]": {1, 3}}},
	{`sum(R / R)`, map[string][2]float64{"map[]": {3, 3}}},
	{`sum(R and R > 1)`, map[string][2]float64{"map[]": {5, 6}}},
	{`sum by (job) (max by (job, pod) (R))`, map[string][2]float64{"map[job:a]": {4, 3}, "map[job:b]": {2, 4}}},
	{`max(topk(2, R))`, map[string][2]float64{"map[]": {3, 4}}},
	{`sum by (x) (label_replace(R, "x", "$1", "pod", "(.*)"))`, map[string][2]float64{"map[x:p1]": {3, 6}, "map[x:p2]": {3, 1}}},
}

// TestLogQLAggregationOfOperands: a LogQL aggregation of a scaled range
// aggregation, a join, a set operation, another aggregation, a topk or a
// label_replace answers a value for each step, on both supported LTS lines.
func TestLogQLAggregationOfOperands(t *testing.T) {
	for _, image := range []string{classicBuild263, classicBuild268} {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), serverBootBudget)
			defer cancel()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
				t.Fatalf("apply the logs schema: %v", err)
			}
			start := time.Date(2026, time.May, 11, 0, 0, 0, 0, time.UTC)
			for _, stream := range operandLines {
				for minute, lines := range stream.lines {
					for i := range lines {
						s.exec(
							ctx, t, `INSERT INTO otel_logs (Timestamp, Body, ResourceAttributes, SeverityText) VALUES (?, ?, ?, ?)`,
							start.Add(time.Duration(minute)*time.Minute+time.Duration(i+1)*time.Second), "x",
							map[string]string{"job": stream.job, "pod": stream.pod}, "info",
						)
					}
				}
			}
			mux := http.NewServeMux()
			loki.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelLogs(), nil).Mount(mux)
			first, last := start.Add(time.Minute), start.Add(2*time.Minute)
			for _, tc := range operandQueries {
				query := strings.ReplaceAll(tc.query, "R", `count_over_time({job=~".+"}[1m])`)
				instant, ranged := map[string][]float64{}, map[string][]float64{}
				for series, values := range tc.want {
					ranged[series], instant[series] = values[:], values[1:]
				}
				for path, want := range map[string]map[string][]float64{
					"query?" + url.Values{"query": {query}, "time": {strconv.FormatInt(last.UnixNano(), 10)}}.Encode(): instant,
					"query_range?" + url.Values{
						"query": {query}, "step": {"60"},
						"start": {strconv.FormatInt(first.UnixNano(), 10)}, "end": {strconv.FormatInt(last.UnixNano(), 10)},
					}.Encode(): ranged,
				} {
					if got := operandAnswer(ctx, t, mux, path); !maps.EqualFunc(got, want, slices.Equal) {
						t.Errorf("%s\n%s\n got  %v\n want %v", query, path, got, want)
					}
				}
			}
		})
	}
}

// operandAnswer is the values of each series of a metric query, in the order of
// their time.
func operandAnswer(ctx context.Context, t *testing.T, mux http.Handler, path string) map[string][]float64 {
	t.Helper()
	var body struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	serveJSON(ctx, t, mux, "/loki/api/v1/"+path, &body)
	out := map[string][]float64{}
	for _, series := range body.Data.Result {
		if series.Value != nil {
			series.Values = append(series.Values, series.Value)
		}
		for _, sample := range series.Values {
			value, err := strconv.ParseFloat(fmt.Sprint(sample[1]), 64)
			if err != nil {
				t.Fatalf("sample %v: %v", sample, err)
			}
			name := fmt.Sprint(series.Metric)
			out[name] = append(out[name], value)
		}
	}
	return out
}
