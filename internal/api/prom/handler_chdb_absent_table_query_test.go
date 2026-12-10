//go:build chdb

// chDB round-trips of queries whose selector reads only metric tables that
// do not exist, or only a table the schema configures as none. Prometheus
// has no series under such a selector: it answers as a selector over no
// series, an empty vector, so `x or y` answers y, absent(x) answers 1 and
// sum(x) answers nothing.

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// absentQueryRequests are the evaluations every case runs: an instant
// query inside the samples, and a range query over them.
var absentQueryRequests = []regexNativeRequest{
	{name: "instant", eval: absentMetadataStart.Add(absentMetadataEval)},
	{name: "range", start: absentMetadataStart.Add(30 * time.Minute), eval: absentMetadataStart.Add(absentMetadataEval), step: 3 * time.Minute},
}

// absentQueryDeployment is one deployment: its schema, the kinds whose
// table exists, the selector x that reads only tables that do not exist or
// are configured as none, and a selector y over a table that exists.
type absentQueryDeployment struct {
	name    string
	schema  func(prefix string) schema.Metrics
	present []string
	x, y    string
}

func TestQuery_AbsentMetricTable_AnswersAsNoSeries_ChDB(t *testing.T) {
	sumUnset := func(prefix string) schema.Metrics {
		s := absentMetadataSchema(prefix)
		s.SumTable = ""
		return s
	}
	deployments := []absentQueryDeployment{
		{"gauge absent", absentMetadataSchema, []string{kindSum, kindHistogram, kindExp}, `nrm_g`, `nrm_c_total`},
		{"gauge and sum absent", absentMetadataSchema, []string{kindHistogram, kindExp}, `nrm_g`, `nrm_h_count`},
		{"sum absent", absentMetadataSchema, []string{kindGauge, kindHistogram, kindExp}, `nrm_c_total`, `nrm_g`},
		{"classic histogram absent", absentMetadataSchema, []string{kindGauge, kindSum, kindExp}, `nrm_h_bucket`, `nrm_g`},
		{"classic histogram absent, rate", absentMetadataSchema, []string{kindGauge, kindSum, kindExp}, `rate(nrm_h_bucket[5m])`, `rate(nrm_g[5m])`},
		{"exponential histogram absent, companion", absentMetadataSchema, []string{kindGauge, kindSum, kindHistogram}, `nrm_e_exp_hist_count`, `nrm_g`},
		{"exponential histogram absent", absentMetadataSchema, []string{kindGauge, kindSum, kindHistogram}, `nrm_e_exp_hist`, `nrm_g`},
		{"exponential histogram absent, native-histogram function", absentMetadataSchema, []string{kindGauge, kindSum, kindHistogram}, `histogram_count({__name__=~"nrm_.*"})`, `nrm_g`},
		{"sum unset", sumUnset, []string{kindGauge, kindHistogram, kindExp}, `nrm_c_total`, `nrm_g`},
	}
	for i, d := range deployments {
		t.Run(d.name, func(t *testing.T) {
			s := d.schema(fmt.Sprintf("absq%d_", i))
			c := chclienttest.NewChDB(t)
			c.Seed(t, absentMetadataSeed(s, d.present))
			mux := http.NewServeMux()
			prom.New(c, s, nil).Mount(mux)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			for _, r := range absentQueryRequests {
				t.Run(r.name, func(t *testing.T) {
					y := regexNativeResult(t, srv.URL, d.y, r)
					if len(y) == 0 {
						t.Fatalf("%s answers no series: the case proves nothing", d.y)
					}
					for _, query := range []string{d.x, "sum(" + d.x + ")"} {
						if got := regexNativeResult(t, srv.URL, query, r); len(got) != 0 {
							t.Errorf("%s answers %v, want no series", query, got)
						}
					}
					if got := regexNativeResult(t, srv.URL, d.x+" or "+d.y, r); !reflect.DeepEqual(got, y) {
						t.Errorf("%s or %s answers %v, want %s's own %v", d.x, d.y, got, d.y, y)
					}
					assertAbsentAnswersOne(t, srv.URL, "absent("+d.x+")", r)
				})
			}
		})
	}
}

// assertAbsentAnswersOne asserts query answers one series with no label,
// valued 1 at every evaluation instant of r — Prometheus's absent() of a
// selector with no equality matcher but its name, over no series.
func assertAbsentAnswersOne(t *testing.T, srvURL, query string, r regexNativeRequest) {
	t.Helper()
	got := regexNativeResult(t, srvURL, query, r)
	if len(got) != 1 {
		t.Fatalf("%s answers %v, want one series", query, got)
	}
	var series struct {
		Metric map[string]string `json:"metric"`
		Value  []any             `json:"value"`
		Values [][]any           `json:"values"`
	}
	if err := json.Unmarshal([]byte(got[0]), &series); err != nil {
		t.Fatalf("%s: decode %s: %v", query, got[0], err)
	}
	if len(series.Metric) != 0 {
		t.Errorf("%s labels = %v, want none", query, series.Metric)
	}
	points := series.Values
	if r.step == 0 {
		points = [][]any{series.Value}
	}
	steps := 1
	if r.step > 0 {
		steps = int(r.eval.Sub(r.start)/r.step) + 1
	}
	if len(points) != steps || slices.ContainsFunc(points, func(p []any) bool { return len(p) != 2 || p[1] != "1" }) {
		t.Errorf("%s points = %v, want %d points valued 1", query, points, steps)
	}
	if strings.Contains(got[0], "histogram") {
		t.Errorf("%s answers a histogram: %s", query, got[0])
	}
}

// TestQuery_RegexSelectorOverAbsentExpHistogramTable_ChDB pins a regex
// `__name__` selector whose native-histogram half reads an exponential
// histogram table that does not exist, before the handler knows it is
// absent: the probe of that half meets ClickHouse's UNKNOWN_TABLE, the
// handler learns the table is absent and runs the request again, and the
// selector answers its float series, as the pinned names do.
func TestQuery_RegexSelectorOverAbsentExpHistogramTable_ChDB(t *testing.T) {
	s := absentMetadataSchema("absqexp_")
	c := chclienttest.NewChDB(t)
	c.Seed(t, absentMetadataSeed(s, []string{kindGauge, kindSum, kindHistogram}))
	cases := []struct {
		shape, regex string
		names        []string
	}{
		{"%s", `{__name__=~"nrm_(g|c_total)"}`, []string{"nrm_g", "nrm_c_total"}},
		// The seed's sum table carries no temporality, which rate() over a
		// sum reads, so rate() selects the gauge alone.
		{"rate(%s[5m])", `{__name__=~"nrm_g"}`, []string{"nrm_g"}},
		{"sum by (job) (%s)", `{__name__=~"nrm_(g|c_total)"}`, []string{"nrm_g", "nrm_c_total"}},
		{"count by (job) (%s)", `{__name__=~"nrm_(g|c_total)"}`, []string{"nrm_g", "nrm_c_total"}},
	}
	for _, r := range absentQueryRequests {
		for _, c2 := range cases {
			t.Run(r.name+"/"+fmt.Sprintf(c2.shape, "regex"), func(t *testing.T) {
				// A fresh handler knows of no absent table yet.
				mux := http.NewServeMux()
				prom.New(c, s, nil).Mount(mux)
				srv := httptest.NewServer(mux)
				defer srv.Close()
				var want []string
				for _, name := range c2.names {
					want = append(want, regexNativeResult(t, srv.URL, fmt.Sprintf(c2.shape, name), r)...)
				}
				sort.Strings(want)
				if len(want) == 0 {
					t.Fatalf("the pinned names answer no series: the case proves nothing")
				}
				fresh := http.NewServeMux()
				prom.New(c, s, nil).Mount(fresh)
				freshSrv := httptest.NewServer(fresh)
				defer freshSrv.Close()
				query := fmt.Sprintf(c2.shape, c2.regex)
				if got := regexNativeResult(t, freshSrv.URL, query, r); !reflect.DeepEqual(got, want) {
					t.Errorf("%s answers\n  %v\nwant the pinned names' answers\n  %v", query, got, want)
				}
			})
		}
	}
}
