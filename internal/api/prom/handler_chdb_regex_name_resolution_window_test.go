//go:build chdb

// chDB round-trips holding the regex `__name__` name resolution's window to
// the span Prometheus reads for a selector. Each name's only sample sits
// just inside that span, at its earliest instant, and the tables are
// sorted by time one row per granule, with a row of another name
// [windowGranuleFence] after each sample, so the resolution's indexHint
// reads a sample's granule only when the window reaches the sample: a
// window narrower than the read misses the name, and its series goes
// unanswered.

package prom_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// The tables of the window test, named for it alone in chDB's shared
// catalog.
const (
	windowGauge     = "nr_window_gauge"
	windowSum       = "nr_window_sum"
	windowHistogram = "nr_window_histogram"
	windowExp       = "nr_window_exp"
)

// windowKeyByTime sorts a table by time, one row per granule, so an
// indexHint on a time range reads exactly the rows inside it.
const windowKeyByTime = `ORDER BY (TimeUnix, MetricName) SETTINGS index_granularity = 1`

// windowEval is the instant the queries evaluate at; windowAt is the
// instant an `@` modifier pins.
var (
	windowEval = time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	windowAt   = windowEval.Add(-2 * time.Hour)
)

// windowEdge is how far inside the earliest instant of a read each sample
// sits.
const windowEdge = time.Second

// windowGranuleFence is how long after each sample a row of the name no
// query selects sits. A granule's key range reaches the next granule's
// first key, so without the fence a sample's granule would overlap the
// next sample's instant, and a window reaching that instant would read it.
const windowGranuleFence = time.Millisecond

// windowFenceName is the name of the fence rows.
const windowFenceName = "nr_fence"

func TestQuery_RegexName_ResolutionWindowCoversTheRead_ChDB(t *testing.T) {
	cases := []struct {
		name string
		// metric is the name's stored spelling; query selects it by a
		// regex.
		metric, query string
		// sample is the instant of the name's only sample, at the earliest
		// instant the query reads plus windowEdge. A subquery's first step
		// is the first step-aligned instant after its range starts, so its
		// read starts one lookback before that step.
		sample time.Time
		// rangeStart, when set, makes the query a range query over
		// [rangeStart, windowEval] at a five-minute step.
		rangeStart time.Time
	}{
		{"lookback", "nr_edge_lookback", `{__name__=~"nr_edge_lookback.*"}`, windowEval.Add(-5*time.Minute + windowEdge), time.Time{}},
		{"range", "nr_edge_range", `count_over_time({__name__=~"nr_edge_range.*"}[10m])`, windowEval.Add(-10*time.Minute + windowEdge), time.Time{}},
		{"offset", "nr_edge_offset", `{__name__=~"nr_edge_offset.*"} offset 1h`, windowEval.Add(-time.Hour - 5*time.Minute + windowEdge), time.Time{}},
		{"at", "nr_edge_at", fmt.Sprintf(`{__name__=~"nr_edge_at.*"} @ %d`, windowAt.Unix()), windowAt.Add(-5*time.Minute + windowEdge), time.Time{}},
		{"subquery", "nr_edge_subquery", `max_over_time({__name__=~"nr_edge_subquery.*"}[30m:1m])`, windowEval.Add(-34*time.Minute + windowEdge), time.Time{}},
		{"range start", "nr_edge_rstart", `{__name__=~"nr_edge_rstart.*"}`, windowEval.Add(-30*time.Minute - 5*time.Minute + windowEdge), windowEval.Add(-30 * time.Minute)},
	}
	var rows []string
	for _, c := range cases {
		rows = append(rows,
			fmt.Sprintf("('%s', '', '', map('job', '%s'), toDateTime64('%s', 9), 1)",
				c.metric, c.name, c.sample.Format("2006-01-02 15:04:05.000")),
			fmt.Sprintf("('%s', '', '', map('job', 'fence'), toDateTime64('%s', 9), 1)",
				windowFenceName, c.sample.Add(windowGranuleFence).Format("2006-01-02 15:04:05.000")))
	}
	seed := nameResolutionTableDDL(windowGauge, gaugeTableColumns, windowKeyByTime) +
		nameResolutionTableDDL(windowSum, sumTableColumns, windowKeyByTime) +
		nameResolutionTableDDL(windowHistogram, histogramTableColumns, windowKeyByTime) +
		nameResolutionTableDDL(windowExp, expHistogramTableColumns, windowKeyByTime) +
		"INSERT INTO " + windowGauge + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES " + strings.Join(rows, ", ") + ";\n"
	c := chclienttest.NewChDB(t)
	c.Seed(t, seed)
	s := schema.DefaultOTelMetrics()
	s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable = windowGauge, windowSum, windowHistogram, windowExp
	mux := http.NewServeMux()
	prom.New(c, s, nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"query": {tc.query}}
			path := "/api/v1/query"
			if tc.rangeStart.IsZero() {
				q.Set("time", fmt.Sprint(windowEval.Unix()))
			} else {
				path = "/api/v1/query_range"
				q.Set("start", fmt.Sprint(tc.rangeStart.Unix()))
				q.Set("end", fmt.Sprint(windowEval.Unix()))
				q.Set("step", "300")
			}
			resp, err := http.Get(srv.URL + path + "?" + q.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", tc.query, resp.StatusCode, body)
			}
			got := absentGaugeSeries(t, body)
			if len(got) != 1 || !slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, "/"+tc.name) }) {
				t.Errorf("%s: series = %v, want the one series of job %q", tc.query, got, tc.name)
			}
		})
	}
}
