//go:build chdb

// chDB round-trips of the spelling the Prometheus surface gives a stored
// metric name, and of the name resolution behind regex `__name__`
// selectors.
//
// Every name `/api/v1/label/__name__/values` advertises must select the
// series it was derived from through a `__name__` equality and a regex
// accepting that name alone, on /api/v1/series, on
// /api/v1/label/__name__/values and in an instant query, and every series
// must carry that name as its `__name__` — as in Prometheus, where a metric
// name is one label value. The stored forms: a Prometheus-grammar name,
// OTel-dotted names (gauge and classic histogram), a name holding a
// non-ASCII character, names holding a `-` (gauge and classic histogram),
// and names holding an invalid UTF-8 byte (gauge and classic histogram).
//
// The histogram base classification behind a bare name's companion
// fan-out holds a base whose stored spelling no equality candidate of its
// Prometheus-grammar spelling reaches, and a base whose samples straddle
// the window with none inside it.
//
// A regex `__name__` selector in a query or a range query answers exactly
// what the union of the equality selectors on the names it accepts
// answers: the name resolution that prunes its scan selects the same rows
// the regex does, through rate, subqueries, offsets, `@` and histogram
// companions.
//
// A companion name is spelled by itself, not by its base plus the
// suffix: a base one separator short of the candidates' cap is spelled in
// the grammar and its companions as stored, and every endpoint, the regex
// selector included, reads them so.

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// spellingStart / spellingEnd bound the window every metadata case requests.
var (
	spellingStart = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	spellingEnd   = spellingStart.Add(time.Hour)
	// spellingEval is the instant the instant queries evaluate at: inside
	// the window, within the lookback of the last sample.
	spellingEval = spellingStart.Add(47 * time.Minute)
	// spellingRangeStart / spellingRangeEnd / spellingRangeStep lay the
	// range queries' grid over the samples and past their end.
	spellingRangeStart = spellingStart.Add(15 * time.Minute)
	spellingRangeEnd   = spellingEval
	spellingRangeStep  = 2 * time.Minute
)

// spellingSeed seeds the stored forms, each series at one-minute steps
// across [spellingStart+20m, spellingStart+45m] with a counter-shaped value,
// and the straddling histogram's rows outside the window.
func spellingSeed() string {
	var gauge, sum, hist []string
	for i := range 26 {
		ts := spellingStart.Add(20*time.Minute + time.Duration(i)*time.Minute).Format("2006-01-02 15:04:05.000")
		at := fmt.Sprintf("toDateTime64('%s', 9)", ts)
		v := 10 * (i + 1)
		for _, row := range []struct{ name, job string }{
			{"'spell_plain'", "plain"},
			{"'spell.dotted.gauge'", "dotted"},
			{"'spéll_utf8'", "utf8"},
			{"'spell-dash'", "dash"},
			// A `-` and a `.`: spelled as stored, never by a candidate of
			// `spell-dash_dotted`.
			{"'spell-dash.dotted'", "dash_dotted"},
			{"concat('spell', unhex('FF'), '_invalid')", "invalid"},
		} {
			gauge = append(gauge, fmt.Sprintf("(%s, '', '', map('job', '%s'), %s, %d)", row.name, row.job, at, v))
		}
		sum = append(sum, fmt.Sprintf("('spell_lat_count', '', '', map('job', 'decoy'), %s, %d)", at, v))
		sum = append(sum, fmt.Sprintf("('straddle_seconds_count', '', '', map('job', 'straddle_sum'), %s, %d)", at, v))
		for _, row := range []struct{ name, job string }{
			{"'spell-lat'", "hist_dash"},
			{"'spell.hist.seconds'", "hist_dotted"},
			{"concat('spell', unhex('FF'), '_seconds')", "hist_invalid"},
			// Six dots: the base is spelled in the grammar, its companions,
			// one separator more, past the candidates' cap, as stored.
			{"'q.w.e.r.t.y.u'", "hist_capped"},
		} {
			hist = append(hist, fmt.Sprintf("(%s, '', '', map('job', '%s'), %s, %d, %d.5, [%d, %d], [0.5])", row.name, row.job, at, 2*v, v, v, v))
		}
	}
	for _, at := range []time.Time{spellingStart.Add(-30 * time.Minute), spellingEnd.Add(30 * time.Minute)} {
		hist = append(hist, fmt.Sprintf("('straddle_seconds', '', '', map('job', 'straddle'), toDateTime64('%s', 9), 2, 1.5, [1, 1], [0.5])",
			at.Format("2006-01-02 15:04:05.000")))
	}
	return metaShapedMetricsDDL + `
INSERT INTO otel_metrics_gauge (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES
    ` + strings.Join(gauge, ",\n    ") + `;
INSERT INTO otel_metrics_sum (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES
    ` + strings.Join(sum, ",\n    ") + `;
INSERT INTO otel_metrics_histogram (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES
    ` + strings.Join(hist, ",\n    ") + `;`
}

// spellingAdvertised is every name the catalog advertises over the seed:
// each stored form under its wire spelling, the histogram bases as their
// companions.
var spellingAdvertised = []string{
	"q.w.e.r.t.y.u_bucket",
	"q.w.e.r.t.y.u_count",
	"q.w.e.r.t.y.u_sum",
	"spell-dash",
	"spell-dash.dotted",
	"spell-lat_bucket",
	"spell-lat_count",
	"spell-lat_sum",
	"spell_dotted_gauge",
	"spell_hist_seconds_bucket",
	"spell_hist_seconds_count",
	"spell_hist_seconds_sum",
	"spell_lat_count",
	"spell_plain",
	"spell\uFFFD_invalid",
	"spell\uFFFD_seconds_bucket",
	"spell\uFFFD_seconds_count",
	"spell\uFFFD_seconds_sum",
	"spéll_utf8",
	"straddle_seconds_count",
}

// spellingGet issues one metadata request over the window and returns the
// body, failing on a non-200 status.
func spellingGet(t *testing.T, srvURL, path string, matchers ...string) string {
	t.Helper()
	q := url.Values{
		"start": {fmt.Sprint(spellingStart.Unix())},
		"end":   {fmt.Sprint(spellingEnd.Unix())},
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

// spellingNameJobs reduces a /api/v1/series answer to `<__name__>/<job>`
// per distinct pair, sorted.
func spellingNameJobs(t *testing.T, body string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, s := range decodeSeriesData(t, body) {
		seen[s["__name__"]+"/"+s["job"]] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestMetricNameSpelling_AdvertisedNamesSelectTheirSeries_ChDB pins that
// every advertised name selects back exactly the series carrying it, on
// every endpoint and through every matcher form.
func TestMetricNameSpelling_AdvertisedNamesSelectTheirSeries_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, spellingSeed())

	advertised := decodeStringData(t, spellingGet(t, srv.URL, "/api/v1/label/__name__/values"))
	if !slices.Equal(advertised, spellingAdvertised) {
		t.Fatalf("/label/__name__/values:\n got  %q\n want %q", advertised, spellingAdvertised)
	}
	for _, name := range advertised {
		t.Run(name, func(t *testing.T) {
			selectors := []string{
				"{__name__=" + strconv.QuoteToASCII(name) + "}",
				"{__name__=~" + strconv.QuoteToASCII(regexp.QuoteMeta(name)) + "}",
			}
			var series []string
			for _, sel := range selectors {
				got := spellingNameJobs(t, spellingGet(t, srv.URL, "/api/v1/series", sel))
				if len(got) == 0 {
					t.Fatalf("/series %s selects nothing", sel)
				}
				for _, s := range got {
					if n, _, _ := strings.Cut(s, "/"); n != name {
						t.Errorf("/series %s returns a series named %q", sel, n)
					}
				}
				if series == nil {
					series = got
				} else if !slices.Equal(got, series) {
					t.Errorf("/series %s = %q; the equality selects %q", sel, got, series)
				}
				names := decodeStringData(t, spellingGet(t, srv.URL, "/api/v1/label/__name__/values", sel))
				if !slices.Equal(names, []string{name}) {
					t.Errorf("/label/__name__/values %s = %q", sel, names)
				}
			}
			if strings.HasSuffix(name, "_bucket") {
				// A bucket series is selected per `le`; the instant query
				// below reads the companion rows the same way the
				// series endpoint does.
				return
			}
			for _, sel := range selectors {
				vec := decodeVectorQuery(t, srv.URL, sel, spellingEval.Unix())
				if len(vec) == 0 {
					t.Fatalf("instant query %s answers nothing", sel)
				}
				for _, s := range vec {
					if s.Metric["__name__"] != name {
						t.Errorf("instant query %s answers a series named %q", sel, s.Metric["__name__"])
					}
				}
			}
		})
	}
}

// TestMetricNameSpelling_HistogramBaseClassification_ChDB pins the bare-name
// companion fan-out over the histogram base classification, which reads
// only the rows of the names the matchers ask about.
func TestMetricNameSpelling_HistogramBaseClassification_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, spellingSeed())

	cases := []struct {
		name     string
		matchers []string
		series   []string
	}{
		{
			name:     "a base stored under a spelling no candidate reaches fans out under that spelling",
			matchers: []string{`{__name__="spell-lat"}`},
			series:   []string{"spell-lat_bucket/hist_dash", "spell-lat_count/hist_dash", "spell-lat_sum/hist_dash"},
		},
		{
			name:     "a base holding an invalid byte fans out under its U+FFFD spelling",
			matchers: []string{`{__name__="spell\ufffd_seconds"}`},
			series:   []string{"spell\uFFFD_seconds_bucket/hist_invalid", "spell\uFFFD_seconds_count/hist_invalid", "spell\uFFFD_seconds_sum/hist_invalid"},
		},
		{
			name:     "its grammar spelling names no base, so no companion is read",
			matchers: []string{`{__name__="spell_lat"}`},
		},
		{
			name:     "a dotted base fans out under its grammar spelling",
			matchers: []string{`{__name__="spell_hist_seconds"}`},
			series:   []string{"spell_hist_seconds_bucket/hist_dotted", "spell_hist_seconds_count/hist_dotted", "spell_hist_seconds_sum/hist_dotted"},
		},
		{
			name:     "a base its companions spell as stored fans out under that spelling",
			matchers: []string{`{__name__="q.w.e.r.t.y.u"}`},
			series:   []string{"q.w.e.r.t.y.u_bucket/hist_capped", "q.w.e.r.t.y.u_count/hist_capped", "q.w.e.r.t.y.u_sum/hist_capped"},
		},
		{
			name:     "the grammar spelling of a base its companions spell as stored names no base",
			matchers: []string{`{__name__="q_w_e_r_t_y_u"}`},
		},
		{
			name:     "a base with no sample inside the window is no base",
			matchers: []string{`{__name__="straddle_seconds"}`},
		},
		{
			name:     "a regex reads the companions of the bases it accepts",
			matchers: []string{`{__name__=~"s(pell|traddle).*_count"}`},
			series:   []string{"spell-lat_count/hist_dash", "spell_hist_seconds_count/hist_dotted", "spell_lat_count/decoy", "spell\uFFFD_seconds_count/hist_invalid", "straddle_seconds_count/straddle_sum"},
		},
		{
			name:     "a regex beside a negated regex",
			matchers: []string{`{__name__=~"spell.*_(sum|count)", __name__!~"spell_.*"}`},
			series:   []string{"spell-lat_count/hist_dash", "spell-lat_sum/hist_dash", "spell\uFFFD_seconds_count/hist_invalid", "spell\uFFFD_seconds_sum/hist_invalid"},
		},
		{
			name:     "several match[]",
			matchers: []string{`{__name__="spell-lat"}`, `{__name__=~"spell_hist_seconds_sum"}`},
			series:   []string{"spell-lat_bucket/hist_dash", "spell-lat_count/hist_dash", "spell-lat_sum/hist_dash", "spell_hist_seconds_sum/hist_dotted"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := spellingNameJobs(t, spellingGet(t, srv.URL, "/api/v1/series", c.matchers...)); !equalStringSlice(got, c.series) {
				t.Errorf("/series:\n got  %q\n want %q", got, c.series)
			}
		})
	}
}

// spellingRange is one range query's answer, keyed by its series' label
// set and holding each step's value.
type spellingRange map[string][][2]any

// spellingQueryRange issues a range query over the spellingRange grid and
// decodes its matrix.
func spellingQueryRange(t *testing.T, srvURL, query string) spellingRange {
	t.Helper()
	q := url.Values{
		"query": {query},
		"start": {fmt.Sprint(spellingRangeStart.Unix())},
		"end":   {fmt.Sprint(spellingRangeEnd.Unix())},
		"step":  {fmt.Sprint(spellingRangeStep.Seconds())},
	}
	resp, err := http.Get(srvURL + "/api/v1/query_range?" + q.Encode())
	if err != nil {
		t.Fatalf("GET %s: %v", query, err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query_range %s: status=%d body=%s", query, resp.StatusCode, body)
	}
	var parsed struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("decode %s: %v\n%s", query, err, body)
	}
	out := spellingRange{}
	for _, r := range parsed.Data.Result {
		key, err := json.Marshal(r.Metric)
		if err != nil {
			t.Fatal(err)
		}
		out[string(key)] = r.Values
	}
	return out
}

// spellingInstant is one instant query's answer, keyed by its series'
// label set.
func spellingInstant(t *testing.T, srvURL, query string, at time.Time) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, s := range decodeVectorQuery(t, srvURL, query, at.Unix()) {
		key, err := json.Marshal(s.Metric)
		if err != nil {
			t.Fatal(err)
		}
		out[string(key)] = s.Value[1]
	}
	return out
}

// TestMetricNameSpelling_RegexSelectorsAnswerTheirNamesUnion_ChDB pins that
// a regex `__name__` selector in a query answers what the equality
// selectors on the names it accepts answer together, in every query shape
// the name resolution prunes.
func TestMetricNameSpelling_RegexSelectorsAnswerTheirNamesUnion_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, spellingSeed())

	// shape wraps a selector into the query under test.
	shapes := map[string]func(sel string) string{
		"selector":  func(sel string) string { return sel },
		"rate":      func(sel string) string { return "rate(" + sel + "[5m] offset 3m)" },
		"subquery":  func(sel string) string { return "max_over_time((" + sel + " @ end())[10m:2m])" },
		"aggregate": func(sel string) string { return "sum by (__name__, job, le) (" + sel + ")" },
	}
	// Each regex and the advertised names it accepts. The series of no two
	// names share a label set once a function drops the name, so the union
	// of the equality selectors is the regex selector's answer.
	regexes := []struct {
		regex string
		names []string
	}{
		{`spell_(plain|dotted_gauge)|sp.ll.utf8|spell.dash`, []string{"spell_plain", "spell_dotted_gauge", "spéll_utf8", "spell-dash"}},
		{`spell._(invalid|seconds_count)|spell(-lat|_hist_seconds)_count|q.w.e.r.t.y.u_count`, []string{
			"spell\uFFFD_invalid", "spell\uFFFD_seconds_count", "spell-lat_count", "spell_hist_seconds_count", "q.w.e.r.t.y.u_count",
		}},
		{`spell-lat_bucket`, []string{"spell-lat_bucket"}},
	}
	for shapeName, shape := range shapes {
		for _, re := range regexes {
			t.Run(shapeName+"/"+re.regex, func(t *testing.T) {
				regexQuery := shape(fmt.Sprintf("{__name__=~%q}", re.regex))
				equalities := make([]string, 0, len(re.names))
				for _, n := range re.names {
					equalities = append(equalities, shape("{__name__="+strconv.QuoteToASCII(n)+"}"))
				}
				union := strings.Join(equalities, " or ")
				if got, want := spellingQueryRange(t, srv.URL, regexQuery), spellingQueryRange(t, srv.URL, union); !rangeAnswersEqual(got, want) {
					t.Errorf("range %s:\n got  %v\n want %v (%s)", regexQuery, got, want, union)
				}
				if got, want := spellingInstant(t, srv.URL, regexQuery, spellingEval), spellingInstant(t, srv.URL, union, spellingEval); !instantAnswersEqual(got, want) {
					t.Errorf("instant %s:\n got  %v\n want %v (%s)", regexQuery, got, want, union)
				}
			})
		}
	}
}

func rangeAnswersEqual(a, b spellingRange) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || fmt.Sprint(va) != fmt.Sprint(vb) {
			return false
		}
	}
	return true
}

func instantAnswersEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || fmt.Sprint(va) != fmt.Sprint(vb) {
			return false
		}
	}
	return true
}

// TestMetricNameSpelling_EqualitySelectsOnlyWhatTheWireNames_ChDB pins that
// a `__name__` equality selects only the series the wire names by its
// value, as in Prometheus, where an equality and a regex on the same
// literal select the same series: an equality on a spelling no series is
// advertised under selects nothing, even where that spelling's candidates
// hold a stored name. A classic histogram's companions are spelled by
// their whole name, so a companion of a base one separator short of the
// candidates' cap is advertised as stored, and an equality on the grammar
// spelling of that companion, its bucket ladder or its quantile names no
// series. Every other `__name__` matcher beside a companion's equality
// tests the companion's name, as Prometheus tests the one name a series
// carries.
func TestMetricNameSpelling_EqualitySelectsOnlyWhatTheWireNames_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, spellingSeed())

	cases := []struct {
		query string
		// series is `<__name__>/<job>` per series answered, sorted; a
		// function answers its series without a name.
		series []string
	}{
		{`{__name__="q_w_e_r_t_y_u_count"}`, nil},
		{`{__name__="q_w_e_r_t_y_u_sum"}`, nil},
		{`{__name__="q_w_e_r_t_y_u_bucket"}`, nil},
		{`{__name__=~"q_w_e_r_t_y_u_count"}`, nil},
		{`histogram_quantile(0.9, {__name__="q_w_e_r_t_y_u_bucket"})`, nil},
		{`histogram_quantile(0.9, rate(q_w_e_r_t_y_u_bucket[5m]))`, nil},
		{`rate(q_w_e_r_t_y_u_count[5m])`, nil},
		{`{__name__="spell-dash_dotted"}`, nil},
		{`{__name__="q.w.e.r.t.y.u_count"}`, []string{"q.w.e.r.t.y.u_count/hist_capped"}},
		{`histogram_quantile(0.9, {__name__="q.w.e.r.t.y.u_bucket"})`, []string{"/hist_capped"}},
		{`rate({__name__="q.w.e.r.t.y.u_count"}[5m])`, []string{"/hist_capped"}},
		{`{__name__="spell-dash.dotted"}`, []string{"spell-dash.dotted/dash_dotted"}},
		{`{__name__="spell_hist_seconds_count"}`, []string{"spell_hist_seconds_count/hist_dotted"}},
		{`{__name__="spell_dotted_gauge"}`, []string{"spell_dotted_gauge/dotted"}},
		// Every other `__name__` matcher beside a companion's equality tests
		// the companion's own name, not its stored base.
		{`{__name__="q.w.e.r.t.y.u_count", __name__!="q.w.e.r.t.y.u"}`, []string{"q.w.e.r.t.y.u_count/hist_capped"}},
		{`{__name__="q.w.e.r.t.y.u_count", __name__!="q.w.e.r.t.y.u_count"}`, nil},
		{`{__name__="spell_hist_seconds_sum", __name__=~"spell_hist_seconds_sum"}`, []string{"spell_hist_seconds_sum/hist_dotted"}},
		{`{__name__="spell_hist_seconds_bucket", __name__!="spell_hist_seconds"}`, []string{"spell_hist_seconds_bucket/hist_dotted"}},
		{`{__name__="spell_hist_seconds_bucket", __name__!~".*_bucket"}`, nil},
		{`{__name__="spell-lat_count", __name__=~".*_count"}`, []string{"spell-lat_count/hist_dash"}},
	}
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			var got []string
			for _, s := range decodeVectorQuery(t, srv.URL, c.query, spellingEval.Unix()) {
				got = append(got, s.Metric["__name__"]+"/"+s.Metric["job"])
			}
			sort.Strings(got)
			// A bucket selector answers a series per `le`.
			got = slices.Compact(got)
			if !slices.Equal(got, c.series) {
				t.Errorf("instant query %s answers %q, want %q", c.query, got, c.series)
			}
			if !strings.HasPrefix(c.query, "{") {
				// A function's argument is no match[] selector.
				return
			}
			if got := spellingNameJobs(t, spellingGet(t, srv.URL, "/api/v1/series", c.query)); !equalStringSlice(got, c.series) {
				t.Errorf("/series %s = %q, want %q", c.query, got, c.series)
			}
		})
	}
}
