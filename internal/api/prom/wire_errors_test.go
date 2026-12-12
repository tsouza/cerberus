package prom_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
)

// wireAnswer is the status and error envelope an endpoint answers.
type wireAnswer struct {
	Status    int
	ErrorType string
	Error     string
	Data      json.RawMessage
}

// askProm sends params to path on base, as a POST form, and reads the answer.
func askProm(t *testing.T, base, path string, params url.Values) wireAnswer {
	t.Helper()
	resp, err := http.PostForm(base+path, params) //nolint:noctx // test-local server
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	body := readBody(t, resp)
	var env struct {
		ErrorType string          `json:"errorType"`
		Error     string          `json:"error"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("%s answered %d with no Prometheus envelope: %s", path, resp.StatusCode, body)
	}
	return wireAnswer{Status: resp.StatusCode, ErrorType: env.ErrorType, Error: env.Error, Data: env.Data}
}

// wantBadData fails unless a is upstream's 400 bad_data with text want.
func wantBadData(t *testing.T, what string, a wireAnswer, want string) {
	t.Helper()
	if a.Status != http.StatusBadRequest || a.ErrorType != "bad_data" || a.Error != want {
		t.Errorf("%s answers %d %s %q, want 400 bad_data %q", what, a.Status, a.ErrorType, a.Error, want)
	}
}

// queryEndpointParams are the parameters each parse-boundary endpoint is
// sent alongside `query`, valid so the query text alone decides the answer.
var queryEndpointParams = map[string]url.Values{
	"/api/v1/query":           {"time": {"1700000000"}},
	"/api/v1/query_range":     {"start": {"1699996400"}, "end": {"1700000000"}, "step": {"60"}},
	"/api/v1/format_query":    {},
	"/api/v1/parse_query":     {},
	"/api/v1/query_exemplars": {"start": {"1699996400"}, "end": {"1700000000"}},
}

// TestParseErrorBodies_QueryParameterEnvelope pins the parse-error body of
// every parse-boundary endpoint to upstream web/api/v1's (#4198): /query,
// /query_range, /format_query and /parse_query wrap the parser's error as
// invalidParamError(err, "query"); /query_exemplars answers it bare. An
// empty or absent `query`, whitespace alone and a comment alone reach the
// parser like any other text.
func TestParseErrorBodies_QueryParameterEnvelope(t *testing.T) {
	t.Parallel()
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name    string
		query   *string
		errText string
	}{
		{"unclosed", ptr(`sum(foo`), `1:8: parse error: unclosed left parenthesis`},
		{"empty", ptr(``), `unknown position: parse error: no expression found in input`},
		{"absent", nil, `unknown position: parse error: no expression found in input`},
		{"whitespace", ptr(` `), `1:1: parse error: no expression found in input`},
		{"comment", ptr(`# just a comment`), `1:1: parse error: no expression found in input`},
	} {
		for path, base := range queryEndpointParams {
			t.Run(tc.name+path, func(t *testing.T) {
				t.Parallel()
				params := url.Values{}
				for k, v := range base {
					params[k] = v
				}
				if tc.query != nil {
					params.Set("query", *tc.query)
				}
				want := `invalid parameter "query": ` + tc.errText
				if path == "/api/v1/query_exemplars" {
					want = tc.errText
				}
				wantBadData(t, path, askProm(t, srv.URL, path, params), want)
			})
		}
	}
}

func ptr(s string) *string { return &s }

// TestQueryRange_ExpressionTypeInQueryEnvelope pins the range-query type
// check's body: the reference engine refuses a range- or string-typed
// expression while it builds the query, and the API wraps that refusal in
// the `query` parameter's envelope (#4198).
func TestQueryRange_ExpressionTypeInQueryEnvelope(t *testing.T) {
	t.Parallel()
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)
	for query, typ := range map[string]string{`foo[5m]`: "range vector", `"text"`: "string"} {
		params := url.Values{"query": {query}, "start": {"1699996400"}, "end": {"1700000000"}, "step": {"60"}}
		wantBadData(t, query, askProm(t, srv.URL, "/api/v1/query_range", params),
			`invalid parameter "query": invalid expression type "`+typ+`" for range query, must be Scalar or instant Vector`)
	}
}

// TestFormatQuery_PrettyPrintsPastTheLineWidth pins /format_query to
// upstream's formatQuery, expr.Pretty(0): an expression longer than the
// pretty-printer's line width is split and indented (#4198).
func TestFormatQuery_PrettyPrintsPastTheLineWidth(t *testing.T) {
	t.Parallel()
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	query := `sum by (job, instance) (rate(http_server_request_duration_seconds_count{job="api-server", handler="/api/v1/query"}[5m])) / sum by (job, instance) (rate(http_server_request_duration_seconds_count[5m]))`
	want := "  sum by (job, instance) (\n" +
		"    rate(http_server_request_duration_seconds_count{handler=\"/api/v1/query\",job=\"api-server\"}[5m])\n" +
		"  )\n" +
		"/\n" +
		"  sum by (job, instance) (rate(http_server_request_duration_seconds_count[5m]))"
	a := askProm(t, srv.URL, "/api/v1/format_query", url.Values{"query": {query}})
	var got string
	if a.Status != http.StatusOK || json.Unmarshal(a.Data, &got) != nil || got != want {
		t.Fatalf("/format_query answers %d %s, want 200 %q", a.Status, a.Data, want)
	}
}

// TestRequestParameterErrors_ReferenceBodies pins each request-parameter
// refusal of #4235 to upstream web/api/v1's body, the
// `invalid parameter "<name>": ` envelope included.
func TestRequestParameterErrors_ReferenceBodies(t *testing.T) {
	t.Parallel()
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	rng := func(extra url.Values) url.Values {
		v := url.Values{"query": {"up"}, "start": {"1699996400"}, "end": {"1700000000"}, "step": {"60"}}
		for k, x := range extra {
			v[k] = x
		}
		return v
	}
	for _, tc := range []struct {
		path   string
		params url.Values
		want   string
	}{
		{"/api/v1/series", url.Values{"match[]": {`foo{`}}, `invalid parameter "match[]": 1:5: parse error: unexpected end of input inside braces`},
		{"/api/v1/query", url.Values{"query": {"up"}, "time": {"abc"}}, `invalid parameter "time": invalid time value for 'time': cannot parse "abc" to a valid timestamp`},
		{"/api/v1/query_range", rng(url.Values{"start": {"abc"}}), `invalid parameter "start": cannot parse "abc" to a valid timestamp`},
		{"/api/v1/query_range", rng(url.Values{"end": {"1699990000"}}), `invalid parameter "end": end timestamp must not be before start time`},
		{"/api/v1/query_range", rng(url.Values{"step": {"0"}}), `invalid parameter "step": zero or negative query resolution step widths are not accepted. Try a positive integer`},
		{"/api/v1/query", url.Values{"query": {"up"}, "limit": {"abc"}}, `invalid parameter "limit": strconv.Atoi: parsing "abc": invalid syntax`},
		{"/api/v1/query", url.Values{"query": {"up"}, "lookback_delta": {"abc"}}, `error parsing lookback delta duration: cannot parse "abc" to a valid duration`},
		{"/api/v1/query_range", rng(url.Values{"limit": {"abc"}}), `invalid parameter "limit": strconv.Atoi: parsing "abc": invalid syntax`},
		{"/api/v1/query_range", rng(url.Values{"lookback_delta": {"abc"}}), `error parsing lookback delta duration: cannot parse "abc" to a valid duration`},
		{"/api/v1/query", url.Values{"query": {"up"}, "limit": {"-1"}}, `invalid parameter "limit": limit must be non-negative`},
		{"/api/v1/query_range", rng(url.Values{"start": nil}), `invalid parameter "start": cannot parse "" to a valid timestamp`},
		{"/api/v1/query_range", rng(url.Values{"step": nil}), `invalid parameter "step": cannot parse "" to a valid duration`},
		{"/api/v1/query", url.Values{"query": {"up"}, "timeout": {"1e30"}}, `invalid parameter "timeout": cannot parse "1e30" to a valid duration. It overflows int64`},
		{"/api/v1/query_range", rng(url.Values{"timeout": {"0"}}), `invalid parameter "timeout": timeout must be positive, got 0s`},
		{"/api/v1/series", url.Values{}, `no match[] parameter provided`},
		{"/api/v1/series", url.Values{"match[]": {`up`}, "start": {"abc"}}, `invalid parameter "start": invalid time value for 'start': cannot parse "abc" to a valid timestamp`},
	} {
		wantBadData(t, tc.path+"?"+tc.params.Encode(), askProm(t, srv.URL, tc.path, tc.params), tc.want)
	}
}

// TestQueryLimit_TruncatesSeries pins `limit` on /query and /query_range to
// upstream's truncateResults: at most limit series, every series when the
// limit is absent or 0 (#4235).
func TestQueryLimit_TruncatesSeries(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_700_000_000, 0).UTC()
	samples := []chclient.Sample{
		{MetricName: "up", Labels: map[string]string{"job": "a"}, Timestamp: at, Value: 1},
		{MetricName: "up", Labels: map[string]string{"job": "b"}, Timestamp: at, Value: 1},
		{MetricName: "up", Labels: map[string]string{"job": "c"}, Timestamp: at, Value: 1},
	}
	srv := newServer(&stubQuerier{samples: samples})
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		limit string
		want  int
	}{{"", 3}, {"0", 3}, {"1", 1}, {"2", 2}, {"5", 3}} {
		for path, params := range map[string]url.Values{
			"/api/v1/query":       {"query": {"up"}, "time": {"1700000000"}},
			"/api/v1/query_range": {"query": {"up"}, "start": {"1700000000"}, "end": {"1700000000"}, "step": {"60"}},
		} {
			params.Set("limit", tc.limit)
			a := askProm(t, srv.URL, path, params)
			var data struct {
				Result []json.RawMessage `json:"result"`
			}
			if a.Status != http.StatusOK || json.Unmarshal(a.Data, &data) != nil || len(data.Result) != tc.want {
				t.Errorf("%s limit=%q answers %d with %d series, want 200 with %d", path, tc.limit, a.Status, len(data.Result), tc.want)
			}
		}
	}
}

// TestCountValuesAndTopKParameterErrors_ReferenceBodies pins the four
// parameter refusals of #4232 to the reference's 422 bodies.
func TestCountValuesAndTopKParameterErrors_ReferenceBodies(t *testing.T) {
	t.Parallel()
	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)
	for query, want := range map[string]string{
		`topk(NaN, foo)`:        `Parameter value is NaN`,
		`topk(Inf, foo)`:        `Scalar value +Inf overflows int64`,
		`limit_ratio(NaN, foo)`: `Ratio value is NaN`,
		`count_values("", foo)`: `invalid label name ""`,
	} {
		a := askProm(t, srv.URL, "/api/v1/query", url.Values{"query": {query}, "time": {"1700000000"}})
		if a.Status != http.StatusUnprocessableEntity || a.ErrorType != "execution" || a.Error != want {
			t.Errorf("%s answers %d %s %q, want 422 execution %q", query, a.Status, a.ErrorType, a.Error, want)
		}
	}
}

// TestErrorBodies_NeverCarryTheEngineStage sends a request down every error
// path of the handler — a refused parameter, a parse error, a lowering
// refusal, a ClickHouse failure at open and while draining, a canceled and a
// timed-out query, and the metadata endpoints' failures — and requires no
// error body to carry the engine's `engine: <stage>: ` envelope (#4232).
func TestErrorBodies_NeverCarryTheEngineStage(t *testing.T) {
	t.Parallel()
	failing := errors.New("chclient: query: ClickHouse rejected the query")
	queries := []url.Values{
		{"query": {"up"}, "time": {"abc"}},
		{"query": {"sum(up"}},
		{"query": {`count_values("", up)`}},
		{"query": {`up[2m-2m]`}},
		{"query": {"up"}},
		{"query": {"rate(up[5m])"}, "start": {"1699996400"}, "end": {"1700000000"}, "step": {"60"}},
	}
	for name, q := range map[string]*stubQuerier{
		"failing":   {err: failing},
		"canceled":  {err: errors.Join(failing, context.Canceled)},
		"no-errors": {},
	} {
		srv := newServer(q)
		t.Cleanup(srv.Close)
		for _, params := range queries {
			for _, path := range []string{"/api/v1/query", "/api/v1/query_range", "/api/v1/series", "/api/v1/labels", "/api/v1/query_exemplars"} {
				p := url.Values{"match[]": {"up"}, "start": {"1699996400"}, "end": {"1700000000"}, "step": {"60"}}
				for k, v := range params {
					p[k] = v
				}
				a := askProm(t, srv.URL, path, p)
				if strings.Contains(a.Error, "engine: ") {
					t.Errorf("%s %s (%s querier) answers %d %q, which carries the engine's stage envelope", path, p.Encode(), name, a.Status, a.Error)
				}
			}
		}
	}
}
