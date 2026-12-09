//go:build chdb

// chDB round-trips of the metadata endpoints for `__name__` matchers over
// every stored-name form the regex `__name__` matcher reads: a stored name
// matching as written, an OTel-dotted name matching through the
// metric-name-grammar normalisation, a name holding a non-ASCII character
// (matched as written, and not through a normalisation the wire does not
// spell it by), a name holding an invalid UTF-8 byte (read as U+FFFD, as
// Go's regexp reads it), sum-stored and classic-histogram names, and a
// negated regex beside a label matcher.
//
// Each answer is the one reference Prometheus gives a selector over these
// names, with each stored name's spelling as the selector's regex reads it
// (see promql.metricNamePredicateOn) and each series named by its wire
// spelling (format.WireMetricName): the regex `__name__` lowering resolves
// the matching stored names before it reads the rows, and these pins hold
// that resolution to selecting exactly the rows the matcher selects.

package prom_test

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// nameResolutionStart / nameResolutionEnd bound the window every case
// requests; every seeded row lies inside it.
var (
	nameResolutionStart = time.Date(2026, 12, 7, 13, 53, 0, 0, time.UTC)
	nameResolutionEnd   = nameResolutionStart.Add(time.Hour)
)

// nameResolutionSeed seeds one series per stored-name form, each carrying a
// `job` value naming it.
func nameResolutionSeed() string {
	ts := nameResolutionStart.Add(30 * time.Minute).Format("2006-01-02 15:04:05.000")
	return metaShapedMetricsDDL + fmt.Sprintf(`
INSERT INTO otel_metrics_gauge (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES
    ('fleeting_provisioner_instances', '', '', map('job', 'plain', 'pool', 'p1'), toDateTime64('%[1]s', 9), 1),
    ('fleeting.provisioner.capacity', '', '', map('job', 'dotted', 'zone', 'z1'), toDateTime64('%[1]s', 9), 1),
    ('métrica.ção_fleeting', '', '', map('job', 'utf8'), toDateTime64('%[1]s', 9), 1),
    (concat('bad', unhex('FF'), 'fleeting_seconds'), '', '', map('job', 'invalid'), toDateTime64('%[1]s', 9), 1),
    ('unrelated_metric', '', '', map('job', 'other', 'shard', 's1'), toDateTime64('%[1]s', 9), 1);
INSERT INTO otel_metrics_sum (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Value) VALUES
    ('fleeting_provisioner_instances_total', '', '', map('job', 'sum'), toDateTime64('%[1]s', 9), 1);
INSERT INTO otel_metrics_histogram (MetricName, MetricDescription, MetricUnit, Attributes, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds) VALUES
    ('fleeting_latency_seconds', '', '', map('job', 'histogram'), toDateTime64('%[1]s', 9), 3, 1.5, [1, 2], [0.5]);`,
		ts)
}

// nameResolutionGet issues one metadata request over the case window and
// returns the response body, failing on a non-200 status.
func nameResolutionGet(t *testing.T, srvURL, path string, matchers []string) string {
	t.Helper()
	q := url.Values{
		"start": {fmt.Sprintf("%d", nameResolutionStart.Unix())},
		"end":   {fmt.Sprintf("%d", nameResolutionEnd.Unix())},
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

// seriesNameJobs reduces a /api/v1/series answer to `<__name__>/<job>` per
// series, sorted.
func seriesNameJobs(t *testing.T, body string) []string {
	t.Helper()
	sets := decodeSeriesData(t, body)
	out := make([]string, 0, len(sets))
	for _, s := range sets {
		out = append(out, s["__name__"]+"/"+s["job"])
	}
	sort.Strings(out)
	return out
}

func TestMetadataEndpoints_RegexNameForms_ChDB(t *testing.T) {
	srv, _ := newChDBServer(t, nameResolutionSeed())

	cases := []struct {
		name     string
		matchers []string
		// series is `<__name__>/<job>` per matched series; labels and
		// jobs follow from it, and are asserted against the endpoints'
		// own answers.
		series []string
		labels []string
	}{
		{
			name:     "regex over every form",
			matchers: []string{`{__name__=~".*fleeting.*"}`},
			series: []string{
				"bad\uFFFDfleeting_seconds/invalid",
				"fleeting_latency_seconds_bucket/histogram",
				"fleeting_latency_seconds_bucket/histogram",
				"fleeting_latency_seconds_count/histogram",
				"fleeting_latency_seconds_sum/histogram",
				"fleeting_provisioner_capacity/dotted",
				"fleeting_provisioner_instances/plain",
				"fleeting_provisioner_instances_total/sum",
				"métrica.ção_fleeting/utf8",
			},
			labels: []string{"__name__", "job", "le", "pool", "zone"},
		},
		{
			name:     "regex matches a dotted name only through the normalisation",
			matchers: []string{`{__name__=~"fleeting_provisioner_capacity"}`},
			series:   []string{"fleeting_provisioner_capacity/dotted"},
			labels:   []string{"__name__", "job", "zone"},
		},
		{
			name:     "regex matches a non-ASCII name as written",
			matchers: []string{`{__name__=~"m.trica\\..*"}`},
			series:   []string{"métrica.ção_fleeting/utf8"},
			labels:   []string{"__name__", "job"},
		},
		{
			name:     "regex reads a non-ASCII name under no spelling the wire does not give it",
			matchers: []string{`{__name__=~"m_trica___o_fleeting"}`},
		},
		{
			name:     "regex reads an invalid byte as one character",
			matchers: []string{`{__name__=~"bad.fleeting.*"}`},
			series:   []string{"bad\uFFFDfleeting_seconds/invalid"},
			labels:   []string{"__name__", "job"},
		},
		{
			name:     "regex reads a name holding an invalid byte under no spelling the wire does not give it",
			matchers: []string{`{__name__=~"bad_fleeting_seconds"}`},
		},
		{
			name:     "regex naming histogram companions",
			matchers: []string{`{__name__=~"fleeting_latency_seconds_(count|sum)"}`},
			series: []string{
				"fleeting_latency_seconds_count/histogram",
				"fleeting_latency_seconds_sum/histogram",
			},
			labels: []string{"__name__", "job"},
		},
		{
			name:     "negated regex beside a label matcher",
			matchers: []string{`{__name__!~".*fleeting.*", job=~".+"}`},
			series:   []string{"unrelated_metric/other"},
			labels:   []string{"__name__", "job", "shard"},
		},
		{
			name:     "regex and negated regex together",
			matchers: []string{`{__name__=~"fleeting.*", __name__!~".*_(total|sum|count|bucket)"}`},
			series: []string{
				"fleeting_provisioner_capacity/dotted",
				"fleeting_provisioner_instances/plain",
			},
			labels: []string{"__name__", "job", "pool", "zone"},
		},
		{
			name:     "several match[] mixing exact and regex",
			matchers: []string{`{__name__="unrelated_metric"}`, `{__name__=~"bad.*"}`},
			series:   []string{"bad\uFFFDfleeting_seconds/invalid", "unrelated_metric/other"},
			labels:   []string{"__name__", "job", "shard"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := seriesNameJobs(t, nameResolutionGet(t, srv.URL, "/api/v1/series", c.matchers)); !equalStringSlice(got, c.series) {
				t.Errorf("/series:\n got  %q\n want %q", got, c.series)
			}
			// A match[] selecting no series answers `__name__` alone on
			// /labels, where Prometheus answers no label (#4236).
			if len(c.series) > 0 {
				if got := decodeStringData(t, nameResolutionGet(t, srv.URL, "/api/v1/labels", c.matchers)); !equalStringSlice(got, c.labels) {
					t.Errorf("/labels:\n got  %q\n want %q", got, c.labels)
				}
			}
			jobs, names := map[string]bool{}, map[string]bool{}
			for _, s := range c.series {
				name, job, _ := strings.Cut(s, "/")
				names[name], jobs[job] = true, true
			}
			wantJobs, wantNames := slices.Sorted(maps.Keys(jobs)), slices.Sorted(maps.Keys(names))
			if got := decodeStringData(t, nameResolutionGet(t, srv.URL, "/api/v1/label/job/values", c.matchers)); !equalStringSlice(got, wantJobs) {
				t.Errorf("/label/job/values:\n got  %q\n want %q", got, wantJobs)
			}
			if got := decodeStringData(t, nameResolutionGet(t, srv.URL, "/api/v1/label/__name__/values", c.matchers)); !equalStringSlice(got, wantNames) {
				t.Errorf("/label/__name__/values:\n got  %q\n want %q", got, wantNames)
			}
		})
	}
}
