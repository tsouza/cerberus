//go:build chdb

// chDB round-trips of a regex `__name__` selector over exponential
// histograms. Prometheus keeps a native histogram as one series under its
// own name, whose samples are histograms: a regex selector selects it by
// that name, beside every float series of another name the regex accepts,
// and a function over the regex selector answers what the same function
// answers over each name it accepts.

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// The tables of the regex native-histogram deployment, named for it alone
// in chDB's shared catalog.
const (
	regexNativeGauge     = "rnh_gauge"
	regexNativeSum       = "rnh_sum"
	regexNativeHistogram = "rnh_histogram"
	regexNativeExp       = "rnh_exp"
)

// regexNativeStart bounds the seeded samples: one per minute over
// [regexNativeStart+20m, regexNativeStart+45m].
var regexNativeStart = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)

// regexNativeSamples is how many one-minute samples each series holds.
const regexNativeSamples = 26

// regexNativeSumColumns and regexNativeExpColumns are the sum and
// exponential histogram tables' columns past the common ones, with the
// temporality rate() reads over them.
const (
	regexNativeSumColumns = sumTableColumns + `, AggregationTemporality Int32`
	regexNativeExpColumns = expHistogramTableColumns + `, AggregationTemporality Int32`
)

// regexNativeSeed seeds a gauge fq_queue, a counter fq_drops_total, a
// classic histogram fq_wait_seconds, the native histogram
// fq_depth_exp_hist and a gauge fq_share of its label set, two native
// histograms of one label set, twin_a_exp_hist and twin_b_exp_hist, and
// dup_exp_hist, both a gauge (job "a") and a native histogram (job "b").
func regexNativeSeed() string {
	var gauge, sum, hist, exp []string
	for i := range regexNativeSamples {
		at := fmt.Sprintf("toDateTime64('%s', 9)",
			regexNativeStart.Add(20*time.Minute+time.Duration(i)*time.Minute).Format("2006-01-02 15:04:05.000"))
		v := 10 * (i + 1)
		gauge = append(gauge, fmt.Sprintf("('fq_queue', '', '', map('job', 'g'), %s, %d)", at, v%7))
		// fq_share shares fq_depth_exp_hist's label set.
		gauge = append(gauge, fmt.Sprintf("('fq_share', '', '', map('job', 'e'), %s, %d)", at, v))
		// dup_exp_hist names a gauge series and, under another label set,
		// a native histogram: two series of one name in disjoint tables.
		gauge = append(gauge, fmt.Sprintf("('dup_exp_hist', '', '', map('job', 'a'), %s, %d)", at, v))
		sum = append(sum, fmt.Sprintf("('fq_drops_total', '', '', map('job', 'd'), %s, %d, true, 2)", at, v))
		hist = append(hist, fmt.Sprintf("('fq_wait_seconds', '', '', map('job', 'h'), %s, %d, %d, [%d, %d], [0.5])", at, 2*v, v, v, v))
		for _, row := range []struct{ name, job string }{
			{"fq_depth_exp_hist", "e"},
			{"twin_a_exp_hist", "twin"},
			{"twin_b_exp_hist", "twin"},
			{"dup_exp_hist", "b"},
		} {
			exp = append(exp, fmt.Sprintf("('%s', '', '', map('job', '%s'), %s, %d, %d.5, 0, %d, 0, [%d, %d], 0, [], 2)",
				row.name, row.job, at, 4*v, v, v, v, 2*v))
		}
	}
	return nameResolutionTableDDL(regexNativeGauge, gaugeTableColumns, nameResolutionKeyByName) +
		nameResolutionTableDDL(regexNativeSum, regexNativeSumColumns, nameResolutionKeyByName) +
		nameResolutionTableDDL(regexNativeHistogram, histogramTableColumns, nameResolutionKeyByName) +
		nameResolutionTableDDL(regexNativeExp, regexNativeExpColumns, nameResolutionKeyByName) +
		"INSERT INTO " + regexNativeGauge + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES " + strings.Join(gauge, ", ") + ";\n" +
		"INSERT INTO " + regexNativeSum + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value, IsMonotonic, AggregationTemporality) VALUES " + strings.Join(sum, ", ") + ";\n" +
		"INSERT INTO " + regexNativeHistogram + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES " + strings.Join(hist, ", ") + ";\n" +
		"INSERT INTO " + regexNativeExp + " (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, Scale, ZeroCount, PositiveOffset, PositiveBucketCounts, NegativeOffset, NegativeBucketCounts, AggregationTemporality) VALUES " + strings.Join(exp, ", ") + ";\n"
}

// newRegexNativeServer mounts the prom handler over the seeded deployment.
func newRegexNativeServer(t *testing.T) *httptest.Server {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, regexNativeSeed())
	s := schema.DefaultOTelMetrics()
	s.GaugeTable, s.SumTable, s.HistogramTable, s.ExpHistogramTable = regexNativeGauge, regexNativeSum, regexNativeHistogram, regexNativeExp
	mux := http.NewServeMux()
	prom.New(c, s, nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// regexNativeRequest is one evaluation of a query: an instant query at
// eval, or a range query over [start, eval] at step.
type regexNativeRequest struct {
	name        string
	start, eval time.Time
	step        time.Duration
}

// regexNativeRequests are the evaluations every case runs: an instant
// query inside the samples, and a range query whose grid runs past their
// end.
var regexNativeRequests = []regexNativeRequest{
	{name: "instant", eval: regexNativeStart.Add(40 * time.Minute)},
	{name: "range", start: regexNativeStart.Add(25 * time.Minute), eval: regexNativeStart.Add(50 * time.Minute), step: 2 * time.Minute},
}

// regexNativeGet issues query as r and returns the status and body.
func regexNativeGet(t *testing.T, srvURL, query string, r regexNativeRequest) (int, string) {
	t.Helper()
	q := url.Values{"query": {query}}
	path := "/api/v1/query"
	if r.step == 0 {
		q.Set("time", fmt.Sprint(r.eval.Unix()))
	} else {
		path = "/api/v1/query_range"
		q.Set("start", fmt.Sprint(r.start.Unix()))
		q.Set("end", fmt.Sprint(r.eval.Unix()))
		q.Set("step", fmt.Sprint(int(r.step.Seconds())))
	}
	resp, err := http.Get(srvURL + path + "?" + q.Encode()) //nolint:noctx // test-local request against httptest
	if err != nil {
		t.Fatalf("GET %s: %v", query, err)
	}
	body := readBody(t, resp)
	return resp.StatusCode, body
}

// regexNativeResult returns the series query answers as r, each rendered as
// its JSON, sorted.
func regexNativeResult(t *testing.T, srvURL, query string, r regexNativeRequest) []string {
	t.Helper()
	status, body := regexNativeGet(t, srvURL, query, r)
	if status != http.StatusOK {
		t.Fatalf("%s (%s): status=%d body=%s", query, r.name, status, body)
	}
	var resp struct {
		Data struct {
			Result []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("%s: decode: %v; body=%s", query, err, body)
	}
	out := make([]string, 0, len(resp.Data.Result))
	for _, series := range resp.Data.Result {
		out = append(out, string(series))
	}
	sort.Strings(out)
	return out
}

// TestQuery_RegexName_NativeHistogram_ChDB pins that a regex `__name__`
// selector answers, bare, under rate() and under histogram_count(rate()),
// exactly the union of what the same query answers over each name the regex
// accepts: an exponential histogram's answer over its pinned name — a
// native histogram under its own name, its histogram rate, its count rate
// — and, when the regex also accepts float series of other names, their
// answers beside it. histogram_count() skips float samples, so over the
// wider regex it answers the histogram's count rate alone.
func TestQuery_RegexName_NativeHistogram_ChDB(t *testing.T) {
	srv := newRegexNativeServer(t)
	cases := []struct {
		name string
		// shape renders the query over a selector.
		shape string
		// regex is the selector the regex form uses; names are the pinned
		// selectors whose answers its answer is the union of.
		regex string
		names []string
	}{
		{"bare", "%s", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{"rate", "rate(%s[5m])", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{"histogram_count rate", "histogram_count(rate(%s[5m]))", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{"bare beside floats", "%s", `{__name__=~"fq_.*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total", "fq_share", "fq_wait_seconds_bucket", "fq_wait_seconds_count", "fq_wait_seconds_sum"}},
		{"rate beside floats", "rate(%s[5m])", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
		{"histogram_count rate beside floats", "histogram_count(rate(%s[5m]))", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist"}},
		{"two histograms of one label set", "%s", `{__name__=~"twin_.*"}`, []string{"twin_a_exp_hist", "twin_b_exp_hist"}},
		{"histogram beside a float of its label set", "%s", `{__name__=~"fq_(depth|share).*"}`, []string{"fq_depth_exp_hist", "fq_share"}},
		{"sum by rate beside floats", "sum by (job) (rate(%s[5m]))", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
		{"avg by beside floats", "avg by (job) (%s)", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
		{"count by beside floats", "count by (job) (%s)", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
		{"group by beside floats", "group by (job) (%s)", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
		{"histogram_sum rate", "histogram_sum(rate(%s[5m]))", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist"}},
		// A consumer that skips native-histogram samples reads the float
		// series alone.
		{"max_over_time subquery over rate", "max_over_time(rate(%s[5m])[10m:1m])", `{__name__=~"fq_(depth|drops).*"}`, []string{"fq_drops_total", "fq_depth_exp_hist"}},
		{"max beside floats", "max by (job) (%s)", `{__name__=~"fq_(depth|drops|queue).*"}`, []string{"fq_depth_exp_hist", "fq_queue", "fq_drops_total"}},
	}
	for _, c := range cases {
		for _, r := range regexNativeRequests {
			t.Run(c.name+"/"+r.name, func(t *testing.T) {
				var want []string
				for _, name := range c.names {
					want = append(want, regexNativeResult(t, srv.URL, fmt.Sprintf(c.shape, name), r)...)
				}
				sort.Strings(want)
				if len(want) == 0 {
					t.Fatalf("the pinned names answer no series: the case proves nothing")
				}
				query := fmt.Sprintf(c.shape, c.regex)
				if got := regexNativeResult(t, srv.URL, query, r); !reflect.DeepEqual(got, want) {
					t.Errorf("%s answers\n  %v\nwant the pinned names' answers\n  %v", query, got, want)
				}
			})
		}
	}
}

// TestQuery_RegexName_NativeHistogramNameDropCollision_ChDB pins that rate()
// over a regex `__name__` selector refuses two native histograms, or a
// native histogram and a float series, whose label sets differ only by
// name, as Prometheus refuses a vector holding two series of one label set
// once rate() drops `__name__`; that histogram_count() over such a selector,
// or over rate() of one, refuses two native histograms the same way; and
// that a sum() group mixing the two is dropped.
func TestQuery_RegexName_NativeHistogramNameDropCollision_ChDB(t *testing.T) {
	srv := newRegexNativeServer(t)
	for _, r := range regexNativeRequests {
		t.Run(r.name, func(t *testing.T) {
			for _, query := range []string{
				`rate({__name__=~"twin_.*"}[5m])`,
				`rate({__name__=~"fq_(depth|share).*"}[5m])`,
				// A native-histogram function drops `__name__` too.
				`histogram_count({__name__=~"twin_.*"})`,
				`histogram_count(rate({__name__=~"twin_.*"}[5m]))`,
			} {
				status, body := regexNativeGet(t, srv.URL, query, r)
				if status != http.StatusUnprocessableEntity || !strings.Contains(body, "vector cannot contain metrics with the same labelset") {
					t.Errorf("%s: status=%d body=%s, want 422 naming the duplicate label set", query, status, body)
				}
			}
			// A sum() group holding a float series and a native histogram is
			// dropped, as Prometheus drops a group whose members mix the two.
			query := `sum by (job) ({__name__=~"fq_(depth|share).*"})`
			if got := regexNativeResult(t, srv.URL, query, r); len(got) != 0 {
				t.Errorf("%s answers %v, want no series", query, got)
			}
		})
	}
}

// regexNativeSeriesShape is one series of an answer: its labels, whether
// its samples are floats or native histograms, and its float samples'
// values.
type regexNativeSeriesShape struct {
	labels    string
	histogram bool
	values    []string
}

// regexNativeShapes returns the shapes of series, an answer's series as
// [regexNativeResult] returns them, sorted by label set.
func regexNativeShapes(t *testing.T, series []string) []regexNativeSeriesShape {
	t.Helper()
	var out []regexNativeSeriesShape
	for _, raw := range series {
		var s struct {
			Metric     map[string]string `json:"metric"`
			Value      []any             `json:"value"`
			Values     [][]any           `json:"values"`
			Histogram  json.RawMessage   `json:"histogram"`
			Histograms json.RawMessage   `json:"histograms"`
		}
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		shape := regexNativeSeriesShape{histogram: s.Histogram != nil || s.Histograms != nil}
		if s.Value != nil {
			s.Values = append(s.Values, s.Value)
		}
		if shape.histogram == (len(s.Values) > 0) {
			t.Fatalf("series %s carries floats and histograms, or neither", raw)
		}
		for _, point := range s.Values {
			shape.values = append(shape.values, fmt.Sprint(point[1]))
		}
		keys := make([]string, 0, len(s.Metric))
		for k, v := range s.Metric {
			keys = append(keys, k+"="+v)
		}
		sort.Strings(keys)
		shape.labels = strings.Join(keys, ",")
		out = append(out, shape)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].labels < out[j].labels })
	return out
}

// TestQuery_RegexName_NativeHistogramSharingAFloatName_ChDB pins that a
// regex `__name__` selector accepting one name that both a float series
// and a native histogram carry, under different label sets, answers both
// series, as Prometheus does: they are two series, so neither hides the
// other, bare, under rate(), and under every aggregation the selector's
// split covers. An aggregation that skips native-histogram samples answers
// the float series alone. Each answer grouped by job, or per series, is
// also the union of the answers over each label set alone, which read one
// table each, so its values are the ones each half answers by itself.
func TestQuery_RegexName_NativeHistogramSharingAFloatName_ChDB(t *testing.T) {
	srv := newRegexNativeServer(t)
	const regex = `{__name__=~"dup.*"}`
	float := func(labels string) regexNativeSeriesShape { return regexNativeSeriesShape{labels: labels} }
	counted := func(labels, value string) regexNativeSeriesShape {
		return regexNativeSeriesShape{labels: labels, values: []string{value}}
	}
	hist := func(labels string) regexNativeSeriesShape {
		return regexNativeSeriesShape{labels: labels, histogram: true}
	}
	cases := []struct {
		name, shape string
		// want are the series answered; a want carrying a value pins every
		// float sample of its series to it.
		want []regexNativeSeriesShape
		// partitioned is true when the answer is the union of the answers
		// over each label set: an answer grouped by job, or per series.
		partitioned bool
	}{
		{"bare", "%s", []regexNativeSeriesShape{float("__name__=dup_exp_hist,job=a"), hist("__name__=dup_exp_hist,job=b")}, true},
		{"rate", "rate(%s[5m])", []regexNativeSeriesShape{float("job=a"), hist("job=b")}, true},
		{"sum by", "sum by (job) (%s)", []regexNativeSeriesShape{float("job=a"), hist("job=b")}, true},
		{"avg by", "avg by (job) (%s)", []regexNativeSeriesShape{float("job=a"), hist("job=b")}, true},
		{"count by", "count by (job) (%s)", []regexNativeSeriesShape{counted("job=a", "1"), counted("job=b", "1")}, false},
		{"group by", "group by (job) (%s)", []regexNativeSeriesShape{counted("job=a", "1"), counted("job=b", "1")}, false},
		{"sum by rate", "sum by (job) (rate(%s[5m]))", []regexNativeSeriesShape{float("job=a"), hist("job=b")}, true},
		{"count by rate", "count by (job) (rate(%s[5m]))", []regexNativeSeriesShape{counted("job=a", "1"), counted("job=b", "1")}, false},
		// One group holding a float series and a native histogram: count
		// and group count them both, sum and avg drop the group.
		{"count", "count(%s)", []regexNativeSeriesShape{counted("", "2")}, false},
		{"group", "group(%s)", []regexNativeSeriesShape{counted("", "1")}, false},
		{"sum", "sum(%s)", nil, false},
		{"avg", "avg(%s)", nil, false},
		// These skip native-histogram samples, and drop a group holding
		// nothing else.
		{"max by", "max by (job) (%s)", []regexNativeSeriesShape{float("job=a")}, true},
		{"topk", "topk(5, %s)", []regexNativeSeriesShape{float("__name__=dup_exp_hist,job=a")}, true},
		{"histogram_count rate", "histogram_count(rate(%s[5m]))", []regexNativeSeriesShape{float("job=b")}, true},
	}
	for _, c := range cases {
		for _, r := range regexNativeRequests {
			t.Run(c.name+"/"+r.name, func(t *testing.T) {
				query := fmt.Sprintf(c.shape, regex)
				answer := regexNativeResult(t, srv.URL, query, r)
				got := regexNativeShapes(t, answer)
				if len(got) != len(c.want) {
					t.Fatalf("%s answers series %v, want %v", query, got, c.want)
				}
				for i, want := range c.want {
					if got[i].labels != want.labels || got[i].histogram != want.histogram {
						t.Fatalf("%s answers series %v, want %v", query, got, c.want)
					}
					for _, v := range got[i].values {
						if len(want.values) > 0 && v != want.values[0] {
							t.Errorf("%s answers %s = %s, want %s", query, want.labels, v, want.values[0])
						}
					}
				}
				// The label-set oracle reads each half once more; the instant
				// request settles the values.
				if !c.partitioned || r.step > 0 {
					return
				}
				var parts []string
				for _, job := range []string{"a", "b"} {
					parts = append(parts, regexNativeResult(t, srv.URL, fmt.Sprintf(c.shape, `{__name__=~"dup.*", job="`+job+`"}`), r)...)
				}
				sort.Strings(parts)
				if !reflect.DeepEqual(answer, parts) {
					t.Errorf("%s answers\n  %v\nwant the answers over each label set\n  %v", query, answer, parts)
				}
			})
		}
	}
}

// regexNativeLateEval is an evaluation instant past every seeded sample by
// more than any lookback or range the cases below read, so a selector there
// reads samples only through its offset or `@`.
var regexNativeLateEval = regexNativeStart.Add(3 * time.Hour)

// TestQuery_RegexName_NativeHistogramReadThroughOffsetOrAt_ChDB pins an
// unpinned selector — a regex `__name__` matcher, or none — whose native
// histograms lie only in the instants its offset or `@` modifier reads: an
// evaluation long past the samples finds them there, as the pinned names
// do. A probe of the wrong instants would find none and run the query over
// the float series alone.
func TestQuery_RegexName_NativeHistogramReadThroughOffsetOrAt_ChDB(t *testing.T) {
	srv := newRegexNativeServer(t)
	at := regexNativeStart.Add(40 * time.Minute).Unix()
	late := []regexNativeRequest{
		{name: "instant", eval: regexNativeLateEval},
		{name: "range", start: regexNativeLateEval.Add(-10 * time.Minute), eval: regexNativeLateEval, step: 2 * time.Minute},
	}
	cases := []struct {
		shape, selector string
		names           []string
	}{
		{"%s offset 140m", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{"rate(%s[5m] offset 140m)", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{fmt.Sprintf("%%s @ %d", at), `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{fmt.Sprintf("rate(%%s[5m] @ %d)", at), `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		{"histogram_count(rate(%s[5m] offset 140m))", `{__name__=~"fq_depth.*"}`, []string{"fq_depth_exp_hist"}},
		// No `__name__` matcher: the probe reads the rows of the label set.
		{"%s offset 140m", `{job="e"}`, []string{"fq_depth_exp_hist", "fq_share"}},
		{fmt.Sprintf("%%s @ %d", at), `{job="e"}`, []string{"fq_depth_exp_hist", "fq_share"}},
		{"rate(%s[5m] offset 140m)", `{job=~"b|g"}`, []string{"dup_exp_hist", "fq_queue"}},
	}
	for _, c := range cases {
		for _, r := range late {
			t.Run(fmt.Sprintf(c.shape, c.selector)+"/"+r.name, func(t *testing.T) {
				var want []string
				for _, name := range c.names {
					want = append(want, regexNativeResult(t, srv.URL, fmt.Sprintf(c.shape, name), r)...)
				}
				sort.Strings(want)
				if len(want) == 0 {
					t.Fatalf("the pinned names answer no series: the case proves nothing")
				}
				query := fmt.Sprintf(c.shape, c.selector)
				if got := regexNativeResult(t, srv.URL, query, r); !reflect.DeepEqual(got, want) {
					t.Errorf("%s answers\n  %v\nwant the pinned names' answers\n  %v", query, got, want)
				}
			})
		}
	}
}
