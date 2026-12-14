//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// referenceErrorsSeedTime anchors the seed and every query below.
var referenceErrorsSeedTime = time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)

// referenceErrorsSeed holds two `foo` series, each with two samples inside
// a 5m window ending at referenceErrorsSeedTime, so a range function over
// `foo[5m]` evaluates both series at that instant, and a `sf_series` that is
// 0.5 at the first of those samples and 2 at the second.
func referenceErrorsSeed() string {
	ts := func(d time.Duration) string {
		return referenceErrorsSeedTime.Add(-d).Format("2006-01-02 15:04:05.000")
	}
	return gaugeDDL + fmt.Sprintf(`
INSERT INTO otel_metrics_gauge VALUES
    ('foo', map('src', 'a', 'job', 'x'), toDateTime64('%[1]s', 9), 1.0),
    ('foo', map('src', 'a', 'job', 'x'), toDateTime64('%[2]s', 9), 2.0),
    ('foo', map('src', 'b', 'job', 'y'), toDateTime64('%[1]s', 9), 3.0),
    ('foo', map('src', 'b', 'job', 'y'), toDateTime64('%[2]s', 9), 5.0),
    ('sf_series', map(), toDateTime64('%[1]s', 9), 0.5),
    ('sf_series', map(), toDateTime64('%[2]s', 9), 2.0);`,
		ts(2*time.Minute), ts(time.Minute))
}

// referenceErrorCase is one query and reference Prometheus v3.16.0's
// answer to it (measured against prom/prometheus:v3.16.0 with
// --enable-feature=promql-experimental-functions): either a 422
// errorType=execution with its text, or a 200 whose result equals the
// result of sameAs, a spelling the reference answers identically.
type referenceErrorCase struct {
	name  string
	query string
	// rangeQuery sends the query to /query_range over the hour ending at
	// the seed time.
	rangeQuery bool
	// before evaluates an instant query that long before the seed time.
	before time.Duration
	// wantError is the reference's 422 text; empty means a 200.
	wantError string
	// sameAs, for a 200, is a query whose result must equal this one's.
	sameAs string
	// wantEmpty, for a 200, requires an empty result.
	wantEmpty bool
}

func runReferenceErrorCases(t *testing.T, cases []referenceErrorCase) {
	t.Helper()
	srv, _ := newChDBServer(t, referenceErrorsSeed())
	get := func(t *testing.T, q string, rangeQuery bool, before time.Duration) (int, queryResponse, string) {
		t.Helper()
		u := fmt.Sprintf("%s/api/v1/query?query=%s&time=%d", srv.URL, url.QueryEscape(q), referenceErrorsSeedTime.Add(-before).Unix())
		if rangeQuery {
			u = fmt.Sprintf("%s/api/v1/query_range?query=%s&start=%d&end=%d&step=60", srv.URL, url.QueryEscape(q),
				referenceErrorsSeedTime.Add(-time.Hour).Unix(), referenceErrorsSeedTime.Unix())
		}
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", q, err)
		}
		body := readBody(t, resp)
		var parsed queryResponse
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			t.Fatalf("unmarshal %s: %v\nbody=%s", q, err, body)
		}
		return resp.StatusCode, parsed, body
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, parsed, body := get(t, tc.query, tc.rangeQuery, tc.before)
			if tc.wantError != "" {
				if status != http.StatusUnprocessableEntity || parsed.ErrorType != "execution" || parsed.Error != tc.wantError {
					t.Fatalf("got %d %s %q; want 422 execution %q\nbody=%s", status, parsed.ErrorType, parsed.Error, tc.wantError, body)
				}
				return
			}
			if status != http.StatusOK {
				t.Fatalf("got %d; want 200\nbody=%s", status, body)
			}
			got := canonicalSeries(t, parsed.Data.Result)
			if tc.wantEmpty && got != "[]" {
				t.Fatalf("result = %s; want empty", got)
			}
			if tc.sameAs != "" {
				_, other, otherBody := get(t, tc.sameAs, tc.rangeQuery, tc.before)
				want := canonicalSeries(t, other.Data.Result)
				if got != want || want == "[]" {
					t.Fatalf("result = %s; want the non-empty result of %s = %s\nbody=%s", got, tc.sameAs, want, otherBody)
				}
			}
		})
	}
}

// TestLabelFunctionArguments_ChDB pins reference Prometheus's checks of
// the static arguments of label_replace, label_join and count_values: an
// invalid regex or label name answers 422 errorType=execution with the
// reference's text whether or not a series matches, before any SQL runs;
// a parenthesised string literal is accepted wherever a bare one is.
func TestLabelFunctionArguments_ChDB(t *testing.T) {
	runReferenceErrorCases(t, []referenceErrorCase{
		{
			name: "label_replace invalid regex", query: `label_replace(foo, "dst", "$1", "src", "(")`,
			wantError: "invalid regular expression in label_replace(): (",
		},
		{
			name: "label_replace invalid regex, nothing matches", query: `label_replace(nomatch, "dst", "$1", "src", "(")`,
			wantError: "invalid regular expression in label_replace(): (",
		},
		{
			name: "label_replace invalid regex on query_range", query: `label_replace(foo, "dst", "$1", "src", "(")`, rangeQuery: true,
			wantError: "invalid regular expression in label_replace(): (",
		},
		{
			name: "label_replace regex checked before the destination", query: `label_replace(foo, "", "$1", "src", "(")`,
			wantError: "invalid regular expression in label_replace(): (",
		},
		{
			name: "label_replace empty destination", query: `label_replace(nomatch, "", "$1", "src", "(.*)")`,
			wantError: "invalid destination label name in label_replace(): ",
		},
		{
			name: "label_replace invalid UTF-8 destination", query: `label_replace(foo, "\xff", "$1", "src", "(.*)")`,
			wantError: "invalid destination label name in label_replace(): �",
		},
		{
			name: "label_replace source label is not checked", query: `label_replace(foo, "dst", "$1", "\xff", "(.*)")`,
			sameAs: `label_replace(foo, "dst", "$1", "nosuchlabel", "(.*)")`,
		},
		{
			name: "label_join empty destination", query: `label_join(nomatch, "", ",", "a")`,
			wantError: "invalid destination label name in label_join(): ",
		},
		{
			name: "label_join invalid UTF-8 source", query: `label_join(foo, "d", ",", "src", "\xff")`,
			wantError: "invalid source label name in label_join(): �",
		},
		{
			name: "label_join sources checked before the destination", query: `label_join(foo, "", ",", "")`,
			wantError: "invalid source label name in label_join(): ",
		},
		{
			name: "count_values invalid UTF-8 label", query: `count_values("\xff", nomatch)`,
			wantError: `invalid label name "\xff"`,
		},
		{
			name: "count_values empty label", query: `count_values("", foo)`,
			wantError: `invalid label name ""`,
		},
		{
			name: "label_replace parenthesised literals", query: `label_replace(foo, ("dst"), ("x$1"), ("src"), ("(.*)"))`,
			sameAs: `label_replace(foo, "dst", "x$1", "src", "(.*)")`,
		},
		{
			name: "label_join parenthesised literals", query: `label_join(foo, ("dst"), ((",")), ("src"), ("job"))`,
			sameAs: `label_join(foo, "dst", ",", "src", "job")`,
		},
		{
			name: "count_values parenthesised literal", query: `count_values(("v"), foo)`,
			sameAs: `count_values("v", foo)`,
		},
	})
}

// TestDoubleExponentialSmoothingFactorDomain_ChDB pins where reference
// Prometheus applies double_exponential_smoothing's factor domain: only
// when it evaluates a series. A range argument that matches nothing
// answers empty whatever the factors; an out-of-domain factor answers 422
// with the reference's text as soon as one series is evaluated, whether
// the factor is a literal or computed.
func TestDoubleExponentialSmoothingFactorDomain_ChDB(t *testing.T) {
	const trend = "invalid trend factor. Expected: 0 < tf < 1, got: 1.000000"
	runReferenceErrorCases(t, []referenceErrorCase{
		{name: "literal trend factor, nothing matches", query: `double_exponential_smoothing(nomatch[5m], 0.9, 1)`, wantEmpty: true},
		{name: "literal trend factor, nothing matches, query_range", query: `double_exponential_smoothing(nomatch[5m], 0.9, 1)`, rangeQuery: true, wantEmpty: true},
		{name: "literal trend factor, nothing matches, subquery", query: `double_exponential_smoothing(nomatch[5m:1m], 0.9, 1)`, wantEmpty: true},
		{name: "literal trend factor, series evaluated", query: `double_exponential_smoothing(foo[5m], 0.9, 1)`, wantError: trend},
		{name: "literal trend factor, series evaluated, query_range", query: `double_exponential_smoothing(foo[5m], 0.9, 1)`, rangeQuery: true, wantError: trend},
		{name: "literal trend factor, series evaluated, subquery", query: `double_exponential_smoothing(foo[5m:1m], 0.9, 1)`, wantError: trend},
		{
			name: "literal smoothing factor checked first", query: `double_exponential_smoothing(foo[5m], 0, 1)`,
			wantError: "invalid smoothing factor. Expected: 0 < sf < 1, got: 0.000000",
		},
		{name: "computed smoothing factor, nothing matches", query: `double_exponential_smoothing(nomatch[5m], scalar(sum(foo)), 0.5)`, wantEmpty: true},
		{
			name: "computed smoothing factor, series evaluated", query: `double_exponential_smoothing(foo[5m], scalar(sum(foo)), 0.5)`,
			wantError: "invalid smoothing factor. Expected: 0 < sf < 1, got: 7.000000",
		},
		{
			name:   "literal factor nested in a computed factor, nothing matches",
			query:  `double_exponential_smoothing(foo[5m], scalar(double_exponential_smoothing(nomatch[5m], 0.9, 1)), 0.5)`,
			sameAs: `double_exponential_smoothing(foo[5m], scalar(nomatch), 0.5)`,
		},
		{
			name:      "literal factor nested in a computed factor, series evaluated",
			query:     `double_exponential_smoothing(foo[5m], scalar(double_exponential_smoothing(foo[5m], 0.9, 1)), 0.5)`,
			wantError: trend,
		},
		// Reference judges both factors at each evaluated step, smoothing
		// factor first: the trend factor fails the first step foo is
		// evaluated at, before the smoothing factor fails a later one.
		{
			name: "factors judged per step, query_range", query: `double_exponential_smoothing(foo[5m], scalar(sf_series), 1)`,
			rangeQuery: true, wantError: trend,
		},
		{
			name: "factors judged per step, at the first evaluated step", query: `double_exponential_smoothing(foo[5m], scalar(sf_series), 1)`,
			before: 2 * time.Minute, wantError: trend,
		},
		{
			name: "factors judged per step, at a later step", query: `double_exponential_smoothing(foo[5m], scalar(sf_series), 1)`,
			wantError: "invalid smoothing factor. Expected: 0 < sf < 1, got: 2.000000",
		},
		{
			name: "factors judged per step, subquery", query: `double_exponential_smoothing(foo[5m:1m], scalar(sf_series), 1)`,
			rangeQuery: true, wantError: trend,
		},
		// Computed factors in domain at every evaluated step answer.
		{
			name: "computed factors in domain, query_range", query: `double_exponential_smoothing(foo[5m], scalar(sum(foo)) / 10, 0.5)`,
			rangeQuery: true, sameAs: `double_exponential_smoothing(foo[5m], 0.5 * (scalar(sum(foo)) / 5), 0.5)`,
		},
		{
			name: "computed factors in domain, subquery", query: `double_exponential_smoothing(foo[5m:1m], 0.5, scalar(sum(foo)) / 10)`,
			rangeQuery: true, sameAs: `double_exponential_smoothing(foo[5m:1m], 0.5, 0.5 * (scalar(sum(foo)) / 5))`,
		},
		// A computed quantile level that nests a guarded factor runs that
		// guard, and still answers the out-of-range level rules: +Inf above
		// one, -Inf below zero, and NaN at the first step of the range,
		// where no window holds the two samples the smoothing needs.
		{
			name:      "guarded factor nested in a quantile level",
			query:     `quantile(scalar(sum(double_exponential_smoothing(foo[5m], scalar(sum(foo)), 0.5))), foo)`,
			wantError: "invalid smoothing factor. Expected: 0 < sf < 1, got: 7.000000",
		},
		{
			name:   "quantile level above one, nesting an in-domain factor",
			query:  `quantile(scalar(sum(double_exponential_smoothing(foo[5m], scalar(sum(foo)) / 10, 0.5))) + 10, foo)`,
			sameAs: `quantile(2, foo)`,
		},
		{
			name:       "quantile level below zero, nesting an in-domain factor, query_range",
			query:      `quantile(-10 - scalar(sum(double_exponential_smoothing(foo[5m], scalar(sum(foo)) / 10, 0.5))), foo)`,
			rangeQuery: true, sameAs: `quantile(-10 - scalar(sum(double_exponential_smoothing(foo[5m], 0.5, 0.5))), foo)`,
		},
		{
			name: "in-domain factors", query: `double_exponential_smoothing(foo[5m], 0.5, 0.5)`,
			sameAs: `double_exponential_smoothing(foo[5m], 0.5, (0.5))`,
		},
	})
}

// canonicalSeries renders a vector or matrix result with its series in a
// fixed order: an instant vector's series order is unspecified.
func canonicalSeries(t *testing.T, result any) string {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var series []json.RawMessage
	if err := json.Unmarshal(raw, &series); err != nil {
		t.Fatalf("result %s is not a series list: %v", raw, err)
	}
	keys := make([]string, len(series))
	for i, s := range series {
		keys[i] = string(s)
	}
	slices.Sort(keys)
	return "[" + strings.Join(keys, ",") + "]"
}
