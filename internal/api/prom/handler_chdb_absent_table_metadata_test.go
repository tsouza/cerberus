//go:build chdb

// chDB round-trips of the metadata endpoints with a match[] on deployments
// where a configured metric table does not exist. Prometheus answers a
// selector over the series it holds; cerberus answers it over the metric
// tables that exist, as the same endpoints do without a match[]: the
// matcher fan-out lowers knowing which tables are absent, and reads none
// of them, by scan or by name resolution.

package prom_test

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// absentMetadataStart bounds the seeded samples: one per minute over
// [absentMetadataStart+20m, absentMetadataStart+45m]. Every metadata
// request reads [absentMetadataStart, absentMetadataStart+1h], and every
// instant query evaluates at absentMetadataStart+45m.
var absentMetadataStart = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)

// absentMetadataSamples is how many one-minute samples each series holds.
const absentMetadataSamples = 26

// absentMetadataEval is where the instant queries evaluate: the last
// sample's instant.
const absentMetadataEval = 45 * time.Minute

// absentMetadataKind is one metric table kind of a deployment: the series
// its table holds, as `<__name__>/<job>`, and the label names they carry.
type absentMetadataKind struct {
	series []string
	labels []string
}

// The table kinds, keyed as the deployments name them.
const (
	kindGauge     = "gauge"
	kindSum       = "sum"
	kindHistogram = "histogram"
	kindExp       = "exp"
)

// absentMetadataKinds are the series each kind's table holds; the regex
// match[] of the cases selects every one of them.
var absentMetadataKinds = map[string]absentMetadataKind{
	kindGauge:     {series: []string{"nrm_g/g"}, labels: []string{"__name__", "job"}},
	kindSum:       {series: []string{"nrm_c_total/c", "nrm_h_count/decoy"}, labels: []string{"__name__", "job"}},
	kindHistogram: {series: []string{"nrm_h_bucket/h", "nrm_h_count/h", "nrm_h_sum/h"}, labels: []string{"__name__", "job", "le"}},
	kindExp:       {series: []string{"nrm_e_exp_hist_count/e", "nrm_e_exp_hist_sum/e"}, labels: []string{"__name__", "job"}},
}

// absentMetadataDeployment is one deployment: the tables its schema
// configures, and the kinds whose table exists.
type absentMetadataDeployment struct {
	name string
	// schema configures the tables, named after prefix.
	schema func(prefix string) schema.Metrics
	// present are the kinds whose configured table the seed creates.
	present []string
}

// absentMetadataSchema configures every metric table under prefix.
func absentMetadataSchema(prefix string) schema.Metrics {
	s := schema.DefaultOTelMetrics()
	s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable = prefix+"gauge", prefix+"sum", prefix+"histogram", prefix+"exp"
	s.SummaryTable = prefix + "summary"
	return s
}

// absentMetadataTable returns the table s configures for kind.
func absentMetadataTable(s schema.Metrics, kind string) string {
	return map[string]string{kindGauge: s.GaugeTable, kindSum: s.SumTable, kindHistogram: s.HistogramTable, kindExp: s.ExpHistogramTable}[kind]
}

// absentMetadataSeed drops every table s configures and creates the ones of
// present, each holding its kind's series.
func absentMetadataSeed(s schema.Metrics, present []string) string {
	var b strings.Builder
	for _, t := range []string{s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable, s.SummaryTable} {
		if t != "" {
			b.WriteString("DROP TABLE IF EXISTS " + t + ";\n")
		}
	}
	var gauge, sum, hist, exp []string
	for i := range absentMetadataSamples {
		at := fmt.Sprintf("toDateTime64('%s', 9)", absentMetadataStart.Add(20*time.Minute+time.Duration(i)*time.Minute).Format("2006-01-02 15:04:05.000"))
		v := 10 * (i + 1)
		gauge = append(gauge, fmt.Sprintf("('nrm_g', '', '', map('job', 'g'), %s, %d)", at, v))
		sum = append(sum,
			fmt.Sprintf("('nrm_c_total', '', '', map('job', 'c'), %s, %d, true)", at, v),
			// A sum stored under a histogram companion's name: the bare
			// base's companion fan-out reads the sum and gauge tables too.
			fmt.Sprintf("('nrm_h_count', '', '', map('job', 'decoy'), %s, %d, true)", at, v))
		hist = append(hist, fmt.Sprintf("('nrm_h', '', '', map('job', 'h'), %s, %d, %d, [%d, %d], [0.5])", at, 2*v, v, v, v))
		exp = append(exp, fmt.Sprintf("('nrm_e_exp_hist', '', '', map('job', 'e'), %s, %d, %d, 0, 0, 0, [%d], 0, [])", at, v, v, v))
	}
	for _, kind := range present {
		table := absentMetadataTable(s, kind)
		switch kind {
		case kindGauge:
			b.WriteString(nameResolutionTableDDL(table, gaugeTableColumns, nameResolutionKeyByName))
			b.WriteString("INSERT INTO " + table + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES " + strings.Join(gauge, ", ") + ";\n")
		case kindSum:
			b.WriteString(nameResolutionTableDDL(table, sumTableColumns, nameResolutionKeyByName))
			b.WriteString("INSERT INTO " + table + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value, IsMonotonic) VALUES " + strings.Join(sum, ", ") + ";\n")
		case kindHistogram:
			b.WriteString(nameResolutionTableDDL(table, histogramTableColumns, nameResolutionKeyByName))
			b.WriteString("INSERT INTO " + table + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES " + strings.Join(hist, ", ") + ";\n")
		case kindExp:
			b.WriteString(nameResolutionTableDDL(table, expHistogramTableColumns, nameResolutionKeyByName))
			b.WriteString("INSERT INTO " + table + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, Scale, ZeroCount, PositiveOffset, PositiveBucketCounts, NegativeOffset, NegativeBucketCounts) VALUES " + strings.Join(exp, ", ") + ";\n")
		}
	}
	return b.String()
}

// absentMetadataCase is one match[] request shape: the matchers, and the
// series of the tables that exist they select.
type absentMetadataCase struct {
	name     string
	matchers []string
	// selects reports whether the matchers select series, with the
	// classic histogram table present or not.
	selects func(series string, histogram bool) bool
	// queried is true when a query over the one matcher answers the same
	// series.
	queried bool
}

var absentMetadataCases = []absentMetadataCase{
	{"regex", []string{`{__name__=~"nrm_.*"}`}, func(string, bool) bool { return true }, true},
	{"regex beside a label", []string{`{__name__!~"nrm_g", job=~".+"}`}, func(s string, _ bool) bool { return !strings.HasPrefix(s, "nrm_g/") }, true},
	// A bare name expands to its classic histogram companions when a
	// classic histogram stores a series under it, and names no series
	// otherwise.
	{"bare histogram base", []string{`nrm_h`}, func(s string, histogram bool) bool { return histogram && strings.HasPrefix(s, "nrm_h_") }, false},
	{"histogram companion", []string{`nrm_h_count`}, func(s string, _ bool) bool { return strings.HasPrefix(s, "nrm_h_count/") }, true},
	{"several", []string{`nrm_c_total`, `{__name__=~"nrm_e.*"}`}, func(s string, _ bool) bool {
		return strings.HasPrefix(s, "nrm_c_total/") || strings.HasPrefix(s, "nrm_e")
	}, false},
}

func TestMetadataMatch_AbsentMetricTable_ChDB(t *testing.T) {
	every := []string{kindGauge, kindSum, kindHistogram, kindExp}
	without := func(kind string) []string {
		return slices.DeleteFunc(slices.Clone(every), func(k string) bool { return k == kind })
	}
	deployments := []absentMetadataDeployment{
		{name: "every table", schema: absentMetadataSchema, present: every},
		{name: "no gauge table", schema: absentMetadataSchema, present: without(kindGauge)},
		{name: "no sum table", schema: absentMetadataSchema, present: without(kindSum)},
		{name: "no histogram table", schema: absentMetadataSchema, present: without(kindHistogram)},
		{name: "no exponential histogram table", schema: absentMetadataSchema, present: without(kindExp)},
		{name: "gauge and histogram tables only", schema: absentMetadataSchema, present: []string{kindGauge, kindHistogram}},
		{name: "no gauge or sum table", schema: absentMetadataSchema, present: []string{kindHistogram, kindExp}},
		{
			name: "renamed tables, no sum table",
			schema: func(prefix string) schema.Metrics {
				s := absentMetadataSchema(prefix)
				s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable = prefix+"g_renamed", prefix+"s_renamed", prefix+"h_renamed", prefix+"e_renamed"
				return s
			},
			present: without(kindSum),
		},
		{
			name: "sum table disabled, no exponential histogram table",
			schema: func(prefix string) schema.Metrics {
				s := absentMetadataSchema(prefix)
				s.SumTable = ""
				return s
			},
			present: []string{kindGauge, kindHistogram},
		},
		{
			name: "gauge and sum one table, no histogram table",
			schema: func(prefix string) schema.Metrics {
				s := absentMetadataSchema(prefix)
				s.SumTable = s.GaugeTable
				return s
			},
			present: []string{kindGauge, kindExp},
		},
	}
	for i, d := range deployments {
		t.Run(d.name, func(t *testing.T) {
			s := d.schema(fmt.Sprintf("nrm%d_", i))
			c := &unknownTableCounter{Client: chclienttest.NewChDB(t)}
			c.Seed(t, absentMetadataSeed(s, d.present))
			mux := http.NewServeMux()
			prom.New(c, s, nil).Mount(mux)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			for _, mc := range absentMetadataCases {
				t.Run(mc.name, func(t *testing.T) {
					var series []string
					labelSet, jobSet := map[string]bool{}, map[string]bool{}
					for _, kind := range d.present {
						if kind == kindSum && s.SumTable == "" {
							continue
						}
						k := absentMetadataKinds[kind]
						for _, ser := range k.series {
							if !mc.selects(ser, slices.Contains(d.present, kindHistogram)) {
								continue
							}
							series = append(series, ser)
							_, job, _ := strings.Cut(ser, "/")
							jobSet[job] = true
							for _, l := range k.labels {
								if l != "le" || strings.Contains(ser, "_bucket/") {
									labelSet[l] = true
								}
							}
						}
					}
					sort.Strings(series)
					series = slices.Compact(series)
					if len(series) > 0 {
						labelSet["__name__"] = true
					}
					labels := slices.Sorted(maps.Keys(labelSet))
					if len(labels) == 0 {
						labels = []string{"__name__"}
					}
					jobs := slices.Sorted(maps.Keys(jobSet))

					if got := absentMetadataSeries(t, srv.URL, mc.matchers); !equalStringSlice(got, series) {
						t.Errorf("/series %v = %q, want %q", mc.matchers, got, series)
					}
					// A match[] selecting no series answers `__name__` alone
					// on /labels, where Prometheus answers no label (#4236).
					if len(series) > 0 {
						if got := decodeStringData(t, absentMetadataGet(t, srv.URL, "/api/v1/labels", mc.matchers)); !equalStringSlice(got, labels) {
							t.Errorf("/labels %v = %q, want %q", mc.matchers, got, labels)
						}
					}
					if got := decodeStringData(t, absentMetadataGet(t, srv.URL, "/api/v1/label/job/values", mc.matchers)); !equalStringSlice(got, jobs) {
						t.Errorf("/label/job/values %v = %q, want %q", mc.matchers, got, jobs)
					}
					if mc.queried {
						seen := map[string]bool{}
						for _, v := range decodeVectorQuery(t, srv.URL, mc.matchers[0], absentMetadataStart.Add(absentMetadataEval).Unix()) {
							seen[v.Metric["__name__"]+"/"+v.Metric["job"]] = true
						}
						if got := slices.Sorted(maps.Keys(seen)); !equalStringSlice(got, series) {
							t.Errorf("query %s = %q, want %q", mc.matchers[0], got, series)
						}
					}
				})
			}
			// The first request that reads an absent table learns which
			// tables are absent; every later one reads none of them.
			want := int64(1)
			if len(d.present) == len(every) {
				want = 0
			}
			if got := c.rejected.Load(); got != want {
				t.Errorf("rejections naming an absent table = %d, want %d", got, want)
			}
		})
	}
}

// absentMetadataGet issues one metadata request over the window and returns
// the body, failing on a non-200 status.
func absentMetadataGet(t *testing.T, srvURL, path string, matchers []string) string {
	t.Helper()
	q := url.Values{
		"start": {fmt.Sprint(absentMetadataStart.Unix())},
		"end":   {fmt.Sprint(absentMetadataStart.Add(time.Hour).Unix())},
	}
	for _, m := range matchers {
		q.Add("match[]", m)
	}
	resp, err := http.Get(srvURL + path + "?" + q.Encode())
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s %v: status=%d body=%s", path, matchers, resp.StatusCode, body)
	}
	return body
}

// absentMetadataSeries reduces a /api/v1/series answer to `<__name__>/<job>`
// per distinct pair, sorted.
func absentMetadataSeries(t *testing.T, srvURL string, matchers []string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, s := range decodeSeriesData(t, absentMetadataGet(t, srvURL, "/api/v1/series", matchers)) {
		seen[s["__name__"]+"/"+s["job"]] = true
	}
	return slices.Sorted(maps.Keys(seen))
}
