//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/api/format"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// unquotedNamesEvalTime is the instant every query of
// TestQuery_UnquotedNames_ChDB is evaluated at.
var unquotedNamesEvalTime = time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)

// unquotedNamesSamples are the seeded samples, as (metric name, label name,
// label value, age before the evaluation instant, value). foo carries two
// samples so `offset 500ms` reads a different one than no offset does.
var unquotedNamesSamples = []struct {
	name, label, value string
	age                time.Duration
	v                  float64
}{
	{"foo", "job", "api", 2 * time.Second, 1},
	{"foo", "job", "api", 200 * time.Millisecond, 2},
	{"foo", "path", "b.c", time.Second, 3},
	{"up", "job", "api", time.Second, 1},
	{"http.server.duration", "job", "api", time.Second, 5},
}

// TestQuery_UnquotedNames_ChDB answers the queries of #4199 and #4227 over
// seeded samples and requires the Prometheus engine's answer
// (test/spec/parityoracle/promql) over the same samples.
//
// A row with a reading is a keyword directly followed by a dot and a digit:
// cerberus reads it as the keyword and a number, as Prometheus's default
// parser does, so the row first checks that the default parser prints the
// query as the reading, then grades cerberus against the engine's answer to
// the reading. The oracle's own parser runs with upstream's unquoted-names
// option, which reads `bool.5` as a metric name. Every other row is graded
// against the engine's answer to the query text itself.
func TestQuery_UnquotedNames_ChDB(t *testing.T) {
	at := unquotedNamesEvalTime
	var seed strings.Builder
	seed.WriteString(gaugeDDL + "\nINSERT INTO otel_metrics_gauge VALUES")
	series := map[string]*oracle.Series{}
	var order []string
	for i, s := range unquotedNamesSamples {
		if i > 0 {
			seed.WriteString(",")
		}
		ts := at.Add(-s.age)
		seed.WriteString(fmt.Sprintf("\n    ('%s', map('%s', '%s'), toDateTime64('%s', 9), %g)",
			s.name, s.label, s.value, ts.Format("2006-01-02 15:04:05.000"), s.v))
		key := s.name + "/" + s.label + "/" + s.value
		if series[key] == nil {
			series[key] = &oracle.Series{Labels: map[string]string{"__name__": s.name, s.label: s.value}}
			order = append(order, key)
		}
		series[key].Points = append(series[key].Points, oracle.Point{TMillis: ts.UnixMilli(), Value: s.v})
	}
	seed.WriteString(";")
	seeded := make([]oracle.Series, 0, len(order))
	for _, key := range order {
		seeded = append(seeded, *series[key])
	}
	srv, _ := newChDBServer(t, seed.String())

	defaultParser := promparser.NewParser(promparser.Options{EnableExperimentalFunctions: true})
	for _, tc := range []struct{ query, reading string }{
		{"1 > bool.5", "1 > bool 0.5"},
		{"foo > bool.5", "foo > bool 0.5"},
		{"foo offset.5", "foo offset 500ms"},
		{"time() atan2.5", "time() atan2 0.5"},
		{"http.server.duration", ""},
		{`http.server.duration{job="api"}`, ""},
		{"sum by (job) (http.server.duration)", ""},
		{"up # it's a comment\n+ http.server.duration", ""},
		{"# don't count health checks\nfoo{path=~'a|b.c'}", ""},
		{"# the \"main panel\nfoo{path=~\"a|b.c\"}", ""},
	} {
		t.Run(tc.query, func(t *testing.T) {
			reference := tc.query
			if tc.reading != "" {
				expr, err := defaultParser.ParseExpr(tc.query)
				if err != nil {
					t.Fatalf("Prometheus's default parser rejects %q: %v", tc.query, err)
				}
				if got := expr.String(); got != tc.reading {
					t.Fatalf("Prometheus's default parser reads %q as %q, want %q", tc.query, got, tc.reading)
				}
				reference = tc.reading
			}
			results, err := oracle.Evaluate(t, seeded, oracle.Query{Expr: reference, Start: at})
			if err != nil {
				t.Fatal(err)
			}
			want := make([]string, 0, len(results))
			for _, r := range results {
				// Cerberus answers a stored metric name under its Prometheus
				// wire spelling (docs/operations.md, dot → underscore).
				if name, ok := r.Labels[model.MetricNameLabel]; ok {
					r.Labels[model.MetricNameLabel] = format.OTelToPromMetric(name)
				}
				want = append(want, unquotedNamesRow(r.Labels, r.TMillis, strconv.FormatFloat(r.Value, 'f', -1, 64)))
			}
			slices.Sort(want)
			if len(want) == 0 {
				t.Fatalf("the reference answers %q with no sample; the row would compare nothing", reference)
			}

			params := url.Values{"query": {tc.query}, "time": {at.Format(time.RFC3339Nano)}}
			resp, err := http.PostForm(srv.URL+"/api/v1/query", params) //nolint:noctx // test-local server
			if err != nil {
				t.Fatal(err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			if got := unquotedNamesWireRows(t, body); !slices.Equal(got, want) {
				t.Fatalf("%q answers\n  %v\nthe reference answers\n  %v", tc.query, got, want)
			}
		})
	}
}

func unquotedNamesRow(ls map[string]string, tMillis int64, value string) string {
	return fmt.Sprintf("%s@%d=%s", labels.FromMap(ls).String(), tMillis, value)
}

// unquotedNamesWireRows decodes an instant-query vector or scalar answer
// into rows comparable with unquotedNamesRow.
func unquotedNamesWireRows(t *testing.T, body string) []string {
	t.Helper()
	var env struct {
		Data struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var samples []struct {
		Metric map[string]string `json:"metric"`
		Value  []json.RawMessage `json:"value"`
	}
	switch env.Data.ResultType {
	case "vector":
		if err := json.Unmarshal(env.Data.Result, &samples); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
	case "scalar":
		var point []json.RawMessage
		if err := json.Unmarshal(env.Data.Result, &point); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		samples = append(samples, struct {
			Metric map[string]string `json:"metric"`
			Value  []json.RawMessage `json:"value"`
		}{Metric: map[string]string{}, Value: point})
	default:
		t.Fatalf("result type %q: %s", env.Data.ResultType, body)
	}
	rows := make([]string, 0, len(samples))
	for _, s := range samples {
		const pointFields = 2
		if len(s.Value) != pointFields {
			t.Fatalf("point %v: %s", s.Value, body)
		}
		var stamp float64
		var value string
		if err := json.Unmarshal(s.Value[0], &stamp); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(s.Value[1], &value); err != nil {
			t.Fatal(err)
		}
		const millisPerSecond = 1000
		rows = append(rows, unquotedNamesRow(s.Metric, int64(stamp*millisPerSecond+0.5), value))
	}
	slices.Sort(rows)
	return rows
}
