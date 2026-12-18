package prom_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/prometheus/util/jsonutil"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// exemplarsResponse mirrors prom.Response specialised to the
// query_exemplars data shape so the test decoder doesn't have to walk
// through `any`.
type exemplarsResponse struct {
	Status    string                `json:"status"`
	Data      []prom.ExemplarSeries `json:"data"`
	ErrorType string                `json:"errorType"`
	Error     string                `json:"error"`
}

// TestQueryExemplars — table-test for /api/v1/query_exemplars.
//
// The current schema doesn't expose exemplars so the success path always
// returns `data:[]`; the cases below pin every other observable: input
// validation (missing / unparseable / bogus-time params), HTTP-method
// support (GET + POST), and the empty-array envelope shape. When the
// schema gains an exemplars column, the fixtures here can grow to cover
// single-series + multi-series results without changing the input wiring.
func TestQueryExemplars(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		method     string
		query      url.Values
		wantStatus int
		wantErrKey string
	}{
		{
			name:       "empty result — GET happy path",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up"}, "start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "empty result — POST happy path",
			method:     http.MethodPost,
			query:      url.Values{"query": {"http_request_duration_seconds_bucket"}, "start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "single-series matcher — happy path",
			method:     http.MethodGet,
			query:      url.Values{"query": {`http_request_duration_seconds_bucket{job="api"}`}, "start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "multi-series matchers — happy path",
			method:     http.MethodGet,
			query:      url.Values{"query": {`http_request_duration_seconds_bucket{job=~"api|db"}`}, "start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "missing query",
			method:     http.MethodGet,
			query:      url.Values{"start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
		{
			name:       "unparseable promql",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up +"}, "start": {"1717995600"}, "end": {"1717999200"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
		{
			name:       "missing start",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up"}, "end": {"1717999200"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
		{
			name:       "missing end",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up"}, "start": {"1717995600"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
		{
			name:       "bogus start",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up"}, "start": {"yesterday"}, "end": {"1717999200"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
		{
			name:       "end before start",
			method:     http.MethodGet,
			query:      url.Values{"query": {"up"}, "start": {"1717999200"}, "end": {"1717995600"}},
			wantStatus: http.StatusBadRequest,
			wantErrKey: prom.ErrBadData,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &stubQuerier{}
			srv := newServer(q)
			t.Cleanup(srv.Close)

			var resp *http.Response
			var err error
			switch tc.method {
			case http.MethodGet:
				resp, err = http.Get(srv.URL + "/api/v1/query_exemplars?" + tc.query.Encode())
			case http.MethodPost:
				resp, err = http.Post(
					srv.URL+"/api/v1/query_exemplars",
					"application/x-www-form-urlencoded",
					strings.NewReader(tc.query.Encode()),
				)
			default:
				t.Fatalf("unsupported method %q", tc.method)
			}
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status: got %d, want %d; body=%s", resp.StatusCode, tc.wantStatus, body)
			}

			if tc.wantStatus != http.StatusOK {
				var got prom.Response
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if got.Status != "error" {
					t.Fatalf("status: got %q, want error", got.Status)
				}
				if got.ErrorType != tc.wantErrKey {
					t.Fatalf("errorType: got %q, want %q", got.ErrorType, tc.wantErrKey)
				}
				return
			}

			var parsed exemplarsResponse
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Fatalf("unmarshal: %v\nbody=%s", err, body)
			}
			if parsed.Status != "success" {
				t.Fatalf("status: got %q, want success; err=%s", parsed.Status, parsed.Error)
			}
			// The empty-data path returns an empty slice, not a null. Both decode to len(Data)==0 in Go, so verify the raw
			// JSON shape too.
			if len(parsed.Data) != 0 {
				t.Fatalf("expected empty data slice, got %d entries", len(parsed.Data))
			}
			if !strings.Contains(body, `"data":[]`) {
				t.Errorf("expected JSON to contain `\"data\":[]`; got %s", body)
			}

			// The wired handler now reaches CH and runs the EmitQueryExemplars
			// SQL; the stub Querier returns zero rows so `data` stays empty,
			// which is the empty-result happy-path contract.
			if q.lastSQL == "" {
				t.Errorf("exemplars handler did not reach CH; lastSQL is empty")
			}
		})
	}
}

// newServerWithSchema mounts a prom handler against a caller-supplied
// schema.Metrics rather than the fixed schema.DefaultOTelMetrics() that
// newServer wires — needed to exercise routing decisions
// (schema.Metrics.ExemplarSources's candidate-set resolution) that only
// trigger when a specific table isn't configured. Mirrors the
// newServerWith* family in handler_subquery_budget_test.go /
// handler_query_timeout_test.go.
func newServerWithSchema(q prom.Querier, s schema.Metrics) *httptest.Server {
	h := prom.New(q, s, nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	return httptest.NewServer(mux)
}

// TestQueryExemplars_NoExemplarCarryingTableShortCircuit pins the
// empty-candidate-set short-circuit: a deployment whose only configured
// metrics table is the summary table (the OTel-CH summary DDL has no
// Exemplars column upstream) answers `data:[]` without a ClickHouse
// round-trip, rather than erroring on a metric family that legitimately
// has no exemplars.
//
// The load-bearing assertion is that the stub Querier's QueryExemplars
// is never invoked: q.lastSQL stays empty because handleQueryExemplars
// returns before reaching chsql.EmitQueryExemplarsUnion. The ordinary
// empty-result path in TestQueryExemplars asserts the opposite (lastSQL
// non-empty), so a regression in either direction is caught.
func TestQueryExemplars_NoExemplarCarryingTableShortCircuit(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	s.GaugeTable = ""
	s.SumTable = ""
	s.HistogramTable = ""
	s.ExpHistogramTable = ""

	q := &stubQuerier{}
	srv := newServerWithSchema(q, s)
	t.Cleanup(srv.Close)

	query := url.Values{
		"query": {`http_request_duration_seconds{quantile="0.99"}`},
		"start": {"1717995600"},
		"end":   {"1717999200"},
	}
	resp, err := http.Get(srv.URL + "/api/v1/query_exemplars?" + query.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", resp.StatusCode, body)
	}

	var parsed exemplarsResponse
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, body)
	}
	if parsed.Status != "success" {
		t.Fatalf("status: got %q, want success; err=%s", parsed.Status, parsed.Error)
	}
	if len(parsed.Data) != 0 {
		t.Fatalf("expected empty data slice, got %d entries", len(parsed.Data))
	}
	if !strings.Contains(body, `"data":[]`) {
		t.Errorf("expected JSON to contain `\"data\":[]`; got %s", body)
	}
	if q.lastSQL != "" {
		t.Errorf("expected the empty-candidate-set short-circuit to skip CH entirely; got lastSQL=%q", q.lastSQL)
	}
}

// TestQueryExemplars_NeverReadsSummaryTable — the summary table carries
// no Exemplars column, so no arm of the fan-out may name it whatever the
// selector looks like. A summary metric's series name has no
// _bucket/_count/_sum/_total suffix (summaries expose "quantile" as a
// LABEL, not a name suffix), so it takes the widest candidate set there
// is — the exact shape most at risk of sweeping the summary table in.
func TestQueryExemplars_NeverReadsSummaryTable(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	if s.SummaryTable == "" {
		t.Fatal("default schema has no SummaryTable; the assertion below would be vacuous")
	}

	q := &stubQuerier{}
	srv := newServerWithSchema(q, s)
	t.Cleanup(srv.Close)

	query := url.Values{
		"query": {`http_request_duration_seconds{quantile="0.99"}`},
		"start": {"1717995600"},
		"end":   {"1717999200"},
	}
	resp, err := http.Get(srv.URL + "/api/v1/query_exemplars?" + query.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", resp.StatusCode, body)
	}
	if q.lastSQL == "" {
		t.Fatal("exemplars handler did not reach CH; lastSQL is empty")
	}
	if strings.Contains(q.lastSQL, s.SummaryTable) {
		t.Errorf("SQL reads the summary table %q, which has no Exemplars column:\n%s", s.SummaryTable, q.lastSQL)
	}
}

// TestQueryExemplars_UnpinnedMetricName — a selector that pins no
// `__name__` equality matcher is answered, not rejected. Before the
// table fan-out, both shapes below returned 400 "metric name is
// required" (issue #1435): resolution was keyed on a literal metric name
// because a single table had to be guessed from it. Upstream Prometheus
// queries its exemplar store with whatever matchers the request carries,
// and so does cerberus now — the matchers do the filtering and the scan
// fans across every exemplar-carrying table.
func TestQueryExemplars_UnpinnedMetricName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		query string
	}{
		{name: "no __name__ matcher at all", query: `{job="api"}`},
		{name: "regex __name__ matcher", query: `{__name__=~"http_.*"}`},
		{name: "negated __name__ matcher", query: `{__name__!="up",job="api"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &stubQuerier{}
			srv := newServer(q)
			t.Cleanup(srv.Close)

			query := url.Values{
				"query": {tc.query},
				"start": {"1717995600"},
				"end":   {"1717999200"},
			}
			resp, err := http.Get(srv.URL + "/api/v1/query_exemplars?" + query.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: got %d, want 200; body=%s", resp.StatusCode, body)
			}

			var parsed exemplarsResponse
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Fatalf("unmarshal: %v\nbody=%s", err, body)
			}
			if parsed.Status != "success" {
				t.Fatalf("status: got %q, want success; err=%s", parsed.Status, parsed.Error)
			}
			// The query must actually be asked of ClickHouse — a 200
			// produced by short-circuiting to data:[] would be the same
			// rejection wearing a different status code.
			if q.lastSQL == "" {
				t.Fatal("exemplars handler did not reach CH; lastSQL is empty")
			}
			for _, table := range []string{
				schema.DefaultOTelMetrics().GaugeTable,
				schema.DefaultOTelMetrics().SumTable,
				schema.DefaultOTelMetrics().HistogramTable,
				schema.DefaultOTelMetrics().ExpHistogramTable,
			} {
				if !strings.Contains(q.lastSQL, table) {
					t.Errorf("unpinned-name scan misses table %q:\n%s", table, q.lastSQL)
				}
			}
		})
	}
}

// TestQueryExemplars_CompanionSuffixFansOutAcrossLayouts — a
// `<base>_count` name is ambiguous across three physical layouts (issue
// #1705): the classic-histogram companion columns on the bare-named
// histogram row, an OTel-hostmetrics cumulative Sum under the suffixed
// name, and a standalone gauge literally named `<x>_count`. The scan
// must read every one of them — the same candidate set
// schema.Metrics.TablesFor resolves for the sample path — instead of
// answering from whichever branch a suffix chain happened to pick.
//
// The histogram arm also has to filter on the BARE name: the OTel-CH
// exporter writes no row under `<base>_count`, so an arm carrying the
// suffixed matcher would be an inert arm that can never match.
func TestQueryExemplars_CompanionSuffixFansOutAcrossLayouts(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	q := &stubQuerier{}
	srv := newServerWithSchema(q, s)
	t.Cleanup(srv.Close)

	query := url.Values{
		"query": {`http_request_duration_seconds_count{job="api"}`},
		"start": {"1717995600"},
		"end":   {"1717999200"},
	}
	resp, err := http.Get(srv.URL + "/api/v1/query_exemplars?" + query.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", resp.StatusCode, body)
	}
	if q.lastSQL == "" {
		t.Fatal("exemplars handler did not reach CH; lastSQL is empty")
	}

	// Every table the sample path resolves for this name must appear in
	// the exemplar scan — the two resolvers share the suffix heuristic.
	for _, table := range s.TablesFor("http_request_duration_seconds_count") {
		if !strings.Contains(q.lastSQL, table) {
			t.Errorf("`_count` scan misses candidate table %q:\n%s", table, q.lastSQL)
		}
	}

	// The histogram arm reads the bare-named row: the suffixed name is
	// bound on the value-table arms, the bare name on the histogram arm.
	var sawBare, sawSuffixed bool
	for _, a := range q.lastArgs {
		switch a {
		case "http_request_duration_seconds":
			sawBare = true
		case "http_request_duration_seconds_count":
			sawSuffixed = true
		}
	}
	if !sawBare {
		t.Errorf("no arm filters on the bare histogram row key; args=%v", q.lastArgs)
	}
	if !sawSuffixed {
		t.Errorf("no arm filters on the queried suffixed name; args=%v", q.lastArgs)
	}
}

// TestQueryExemplars_EnvelopeShape compares the handler body byte for byte
// with the value and timestamp encoders used by Prometheus marshalExemplarJSON.
func TestQueryExemplars_EnvelopeShape(t *testing.T) {
	t.Parallel()

	base := time.Unix(1717999199, 0)
	rows := []chclient.ExemplarRow{
		{Value: 1e-7, Timestamp: base.Add(1500 * time.Microsecond)},
		{Value: 1e21, Timestamp: base.Add(250 * time.Millisecond)},
		{Value: 0.0125, Timestamp: base.Add(500 * time.Millisecond)},
		{Value: math.Copysign(0, -1), Timestamp: base.Add(999 * time.Microsecond)},
		{Value: 100, Timestamp: base},
		{Value: 1e-6, Timestamp: base.Add(2 * time.Millisecond)},
		{Value: -9.5e20, Timestamp: base.Add(3 * time.Millisecond)},
		{Value: math.NaN(), Timestamp: base.Add(4 * time.Millisecond)},
		{Value: math.Inf(1), Timestamp: base.Add(5 * time.Millisecond)},
		{Value: math.Inf(-1), Timestamp: base.Add(6 * time.Millisecond)},
	}
	want := jsoniter.NewStream(jsoniter.ConfigCompatibleWithStandardLibrary, nil, 0)
	want.WriteRaw(`{"status":"success","data":[{"seriesLabels":{"__name__":"requests_total"},"exemplars":[`)
	for i := range rows {
		rows[i].MetricName = "requests_total"
		rows[i].TraceID = "abc123"
		rows[i].SpanID = "def456"
		if i > 0 {
			want.WriteMore()
		}
		want.WriteRaw(`{"labels":{"span_id":"def456","trace_id":"abc123"},"value":`)
		jsonutil.MarshalFloat(rows[i].Value, want)
		want.WriteRaw(`,"timestamp":`)
		jsonutil.MarshalTimestamp(rows[i].Timestamp.UnixMilli(), want)
		want.WriteObjectEnd()
	}
	want.WriteRaw("]}]}\n")

	srv := newServer(&stubQuerier{exemplarRows: rows})
	t.Cleanup(srv.Close)
	status, body := getExemplars(t, srv, "requests_total")
	if status != http.StatusOK || body != string(want.Buffer()) {
		t.Fatalf("status %d, body mismatch:\ngot  %s\nwant %s", status, body, want.Buffer())
	}
}

// TestQueryExemplars_Route — sanity check that the route is wired,
// independent of the body assertions. Hits the handler with a no-arg
// request and expects the canonical 400/bad_data envelope (not a 404).
func TestQueryExemplars_Route(t *testing.T) {
	t.Parallel()

	srv := newServer(&stubQuerier{})
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/v1/query_exemplars")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		t.Fatalf("route not mounted — got 404; body=%s", readBody(t, resp))
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d, want 400; body=%s", resp.StatusCode, readBody(t, resp))
	}
	// Header middleware should still apply.
	if got := resp.Header.Get("X-Prometheus-API-Version"); got != "v1" {
		t.Errorf("X-Prometheus-API-Version: got %q, want v1", got)
	}
	// Discard body to satisfy the request lifecycle.
	_ = fmt.Sprintf("%v", readBody(t, resp))
}

// getExemplars issues one GET /api/v1/query_exemplars against srv for
// query over a fixed window and returns the status code and raw body.
func getExemplars(t *testing.T, srv *httptest.Server, query string) (int, string) {
	t.Helper()
	v := url.Values{"query": {query}, "start": {"1717995600"}, "end": {"1717999200"}}
	resp, err := http.Get(srv.URL + "/api/v1/query_exemplars?" + v.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	return resp.StatusCode, readBody(t, resp)
}

// argsContain reports whether want is bound as one of args.
func argsContain(args []any, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// TestQueryExemplars_AnyExpression — upstream Prometheus answers
// `/api/v1/query_exemplars` for any PromQL expression: it runs
// `parser.ExtractSelectors` over the parsed AST and reads the exemplars of
// every series any of the selectors match. Grafana sends the panel's own
// expression, which for a heatmap or a latency quantile is always an
// aggregate or a function call, so the endpoint must read the selectors out
// of those shapes rather than reject them. Each case pins that every
// selector's metric name reaches the emitted SQL.
func TestQueryExemplars_AnyExpression(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		query     string
		wantNames []string
	}{
		{
			name:      "aggregate",
			query:     `sum by (le) (rate(traces_span_metrics_duration_bucket{service_name="payments"}[1m]))`,
			wantNames: []string{"traces_span_metrics_duration"},
		},
		{
			name:      "histogram_quantile call",
			query:     `histogram_quantile(0.99, sum by (le) (rate(traces_span_metrics_duration_bucket{service_name="payments"}[1m])))`,
			wantNames: []string{"traces_span_metrics_duration"},
		},
		{
			name:      "binary expression over two selectors",
			query:     `rate(http_requests_total{job="api"}[5m]) / rate(http_errors_total{job="api"}[5m])`,
			wantNames: []string{"http_requests_total", "http_errors_total"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q := &stubQuerier{}
			srv := newServer(q)
			t.Cleanup(srv.Close)

			status, body := getExemplars(t, srv, tc.query)
			if status != http.StatusOK {
				t.Fatalf("status: got %d, want 200; body=%s", status, body)
			}
			if q.lastSQL == "" {
				t.Fatal("exemplars handler did not reach CH; lastSQL is empty")
			}
			for _, name := range tc.wantNames {
				if !argsContain(q.lastArgs, name) {
					t.Errorf("selector name %q is not bound in the exemplar SQL; args=%v", name, q.lastArgs)
				}
			}
		})
	}
}

// TestQueryExemplars_SeriesMatchedByTwoSelectorsIsReturnedOnce — a series
// two selectors both match is one series in the response, carrying each of
// its exemplars once. Upstream's exemplar storage walks its series index
// once and keeps a series when it matches SOME matcher set, so neither the
// series nor its exemplars can be doubled. The stub hands back the rows the
// union would produce when both selectors' arms read the same row.
func TestQueryExemplars_SeriesMatchedByTwoSelectorsIsReturnedOnce(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	row := chclient.ExemplarRow{
		MetricName:  "http_requests_total",
		Attributes:  map[string]string{"job": "api", "env": "prod"},
		ServiceName: "checkout",
		Timestamp:   ts,
		Value:       0.25,
		TraceID:     "trace-1",
		SpanID:      "span-1",
	}
	other := row
	other.Timestamp = ts.Add(time.Second)
	other.TraceID = "trace-2"
	other.SpanID = "span-2"
	q := &stubQuerier{exemplarRows: []chclient.ExemplarRow{row, other, row, other}}
	srv := newServer(q)
	t.Cleanup(srv.Close)

	status, body := getExemplars(t, srv, `http_requests_total{job="api"} + http_requests_total{env="prod"}`)
	if status != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", status, body)
	}
	var parsed exemplarsResponse
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, body)
	}
	if len(parsed.Data) != 1 {
		t.Fatalf("got %d series, want 1: %s", len(parsed.Data), body)
	}
	got := parsed.Data[0].Exemplars
	if len(got) != 2 {
		t.Fatalf("series carries %d exemplars, want 2 (each once): %+v", len(got), got)
	}
	if got[0].Labels["trace_id"] == got[1].Labels["trace_id"] {
		t.Errorf("both exemplars carry trace_id %q; want trace-1 and trace-2", got[0].Labels["trace_id"])
	}
}

// TestQueryExemplars_IdenticalSelectorsReadOnce — an expression that names
// the same selector twice (`x / x offset 1h`) reads it once: the selectors
// select the same series, so a second arm per table is a wasted scan.
func TestQueryExemplars_IdenticalSelectorsReadOnce(t *testing.T) {
	t.Parallel()

	single := &stubQuerier{}
	srvSingle := newServer(single)
	t.Cleanup(srvSingle.Close)
	if status, body := getExemplars(t, srvSingle, `rate(http_requests_total{job="api"}[5m])`); status != http.StatusOK {
		t.Fatalf("single selector: status %d; body=%s", status, body)
	}

	twice := &stubQuerier{}
	srvTwice := newServer(twice)
	t.Cleanup(srvTwice.Close)
	if status, body := getExemplars(t, srvTwice, `rate(http_requests_total{job="api"}[5m]) / rate(http_requests_total{job="api"}[5m] offset 1h)`); status != http.StatusOK {
		t.Fatalf("repeated selector: status %d; body=%s", status, body)
	}
	if twice.lastSQL != single.lastSQL {
		t.Errorf("a repeated selector changed the SQL:\nsingle: %s\ntwice:  %s", single.lastSQL, twice.lastSQL)
	}
}

// TestQueryExemplars_NoSelector — an expression with no vector selector at
// all (`vector(1)`, a scalar literal) selects no series. Upstream returns a
// success envelope with no `data` key and does not consult its exemplar
// storage; cerberus answers the same way without a ClickHouse round trip.
func TestQueryExemplars_NoSelector(t *testing.T) {
	t.Parallel()

	for _, query := range []string{`vector(1)`, `1 + 2`, `time()`} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()

			q := &stubQuerier{}
			srv := newServer(q)
			t.Cleanup(srv.Close)

			status, body := getExemplars(t, srv, query)
			if status != http.StatusOK {
				t.Fatalf("status: got %d, want 200; body=%s", status, body)
			}
			if strings.TrimSpace(body) != `{"status":"success"}` {
				t.Errorf("body: got %s, want {\"status\":\"success\"}", body)
			}
			if q.lastSQL != "" {
				t.Errorf("a selector-free expression reached CH: %s", q.lastSQL)
			}
		})
	}
}

// TestQueryExemplars_ParseError — an unparseable expression is a 400
// bad_data carrying the parser's own message, as upstream answers, and
// never reaches ClickHouse.
func TestQueryExemplars_ParseError(t *testing.T) {
	t.Parallel()

	q := &stubQuerier{}
	srv := newServer(q)
	t.Cleanup(srv.Close)

	const query = `sum(rate(http_requests_total[5m])`
	status, body := getExemplars(t, srv, query)
	if status != http.StatusBadRequest {
		t.Fatalf("status: got %d, want 400; body=%s", status, body)
	}
	var got prom.Response
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ErrorType != prom.ErrBadData {
		t.Errorf("errorType: got %q, want %q", got.ErrorType, prom.ErrBadData)
	}
	_, perr := promparse.New().ParseExpr(query)
	if perr == nil {
		t.Fatal("the fixture parses; the assertion below would be vacuous")
	}
	if got.Error != perr.Error() {
		t.Errorf("error: got %q, want the parser's %q", got.Error, perr.Error())
	}
	if q.lastSQL != "" {
		t.Errorf("an unparseable expression reached CH: %s", q.lastSQL)
	}
}
