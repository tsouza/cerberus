//go:build chdb

// chDB-backed pins for a spanset filter or a spanset operation after another
// TraceQL pipeline stage on /api/search. Reference Tempo evaluates such a
// stage over each spanset the stage before it returned
// (SpansetFilter.evaluate, SpansetOperation.evaluate): it keeps the spans of
// the spanset the expression matches, drops a spanset it matches none of,
// and keeps the spanset's attributes. Each expectation is reference Tempo's
// answer over the same spans, with materialization off and on.
package tempo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// pipelineTailSeed is three traces: ...001 an error root `a` with a child
// `b`, ...002 one span `c`, ...003 one error span `d`. Each span carries its
// own rpc.method, a materialized key.
const pipelineTailSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('d0000000000000000000000000000001', '4000000000000011', '', 'a', 'Server', 1000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Error', map('rpc.method', 'A'), map('service.name', 'tail')),
    ('d0000000000000000000000000000001', '4000000000000012', '4000000000000011', 'b', 'Server', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Unset', map('rpc.method', 'B'), map('service.name', 'tail')),
    ('d0000000000000000000000000000002', '4000000000000013', '', 'c', 'Server', 1000, toDateTime64('2026-05-01 11:00:01', 9), 'Unset', map('rpc.method', 'C'), map('service.name', 'tail')),
    ('d0000000000000000000000000000003', '4000000000000014', '', 'd', 'Server', 1000, toDateTime64('2026-05-01 11:00:02', 9), 'Error', map('rpc.method', 'D'), map('service.name', 'tail'));`

func TestSearchSpansetStageAfterAnotherStage_ChDB(t *testing.T) {
	// Traces come newest first, as the search response orders them.
	cases := []struct {
		query string
		want  []string
	}{
		{`{ } | { status = error }`, []string{
			"003: [] 014{status=s:error} m=1",
			"001: [] 011{status=s:error} m=1",
		}},
		// Both operands evaluate over each trace's spanset; && keeps the
		// spans of either in a spanset both match.
		{`{ } | { } && { status = error }`, []string{
			"003: [] 014{status=s:error} m=1",
			"001: [] 011{status=s:error} 012{} m=2",
		}},
		// The filter evaluates over each by() group and keeps its key.
		{`by(name) | { name = "b" }`, []string{
			"001: [by(name)=s:b] 012(b){} m=1",
		}},
		{`{ } | by(span.rpc.method) | { status = error }`, []string{
			"003: [by(span.rpc.method)=s:D] 014{rpc.method=s:D,status=s:error} m=1",
			"001: [by(span.rpc.method)=s:A] 011{rpc.method=s:A,status=s:error} m=1",
		}},
		// After a spanset aggregate filter the stage reads the spans of the
		// spansets it passed, and keeps its value: trace ...003's error span
		// goes with its one-span trace.
		{`{ } | count() > 1 | { status = error }`, []string{
			"001: [count()=i:2] 011{status=s:error} m=1",
		}},
		{`{ } | count() > 1 | { } && { status = error }`, []string{
			"001: [count()=i:2] 011{status=s:error} 012{} m=2",
		}},
		{`{ } | count() > 1 | { } > { }`, []string{
			"001: [count()=i:2] 012{} m=1",
		}},
		{`{ } | count() > 1 | { span.rpc.method = "B" } | count() > 0`, []string{
			"001: [count()=i:2,count()=i:1] 012{rpc.method=s:B} m=1",
		}},
		{`{ } | { status = error } | count() > 0`, []string{
			"003: [count()=i:1] 014{status=s:error} m=1",
			"001: [count()=i:1] 011{status=s:error} m=1",
		}},
		{`{ } | { span.rpc.method =~ "A|B" } >> { name = "b" }`, []string{
			"001: [] 012(b){rpc.method=s:B} m=1",
		}},
		{`{ } | coalesce() | { name = "b" }`, []string{
			"001: [] 012(b){} m=1",
		}},
		// A negation or an OR evaluates span by span over the spans Tempo's
		// fetch layer returns for the whole query: with an aggregate, a by()
		// or an OR the request does not keep AllConditions, and `{ }` hands
		// it a match-all condition, so it returns every span; without them
		// it returns only the spans the negated condition matches.
		{`{ } | { !(status = error) }`, nil},
		{`{ } | count() > 0 | { !(status = error) }`, []string{
			"002: [count()=i:1] 013{} m=1",
			"001: [count()=i:2] 012{} m=1",
		}},
		{`{ } | { status = error || !(name = "b") }`, []string{
			"003: [] 014{status=s:error} m=1",
			"002: [] 013{} m=1",
			"001: [] 011{status=s:error} m=1",
		}},
		{`{ } | count() > 0 | { kind = server && !(status = error) }`, []string{
			"002: [count()=i:1] 013{kind=s:server} m=1",
			"001: [count()=i:2] 012{kind=s:server} m=1",
		}},
		{`by(name) | { !(status = error) }`, []string{
			"002: [by(name)=s:c] 013(c){} m=1",
			"001: [by(name)=s:b] 012(b){} m=1",
		}},
		{`{ } | count() > 1 | { span.rpc.method = "B" || !(name = "a") }`, []string{
			"001: [count()=i:2] 012{rpc.method=s:B} m=1",
		}},
		// A filter after a structural relation reads the attribute over the
		// relation's span envelope, which carries no materialized column.
		{`{ } > { } | { span.rpc.method = "B" }`, []string{
			"001: [] 012{rpc.method=s:B} m=1",
		}},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, pipelineTailSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got, want := renderSearch(t, srv, tc.query), strings.Join(tc.want, "\n"); got != want {
					t.Errorf("got\n%s\nwant\n%s", got, want)
				}
			})
		}
	}
}

// TestMetricsSpansetStageAfterAnotherStage_ChDB pins that a metrics function
// after a spanset filter or spanset operation stage observes the spans of
// the spansets that stage returns. Each count is reference Tempo's over the
// same spans.
func TestMetricsSpansetStageAfterAnotherStage_ChDB(t *testing.T) {
	const window = "&start=1777633200&end=1777640400&step=7200s"
	cases := []struct {
		query string
		count float64
	}{
		{`{ resource.service.name = "tail" } | { status = error } | count_over_time()`, 2},
		// Trace ...003's error span goes with its one-span trace.
		{`{ resource.service.name = "tail" } | count() > 1 | { status = error } | count_over_time()`, 1},
		{`{ resource.service.name = "tail" } | by(name) | { name = "b" } | count_over_time()`, 1},
		{`{ resource.service.name = "tail" } | count() > 1 | { } > { } | count_over_time()`, 1},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, pipelineTailSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				resp, err := http.Get(srv.URL + "/api/metrics/query_range?q=" + url.QueryEscape(tc.query) + window)
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				body := readBody(t, resp)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status=%d body=%s", resp.StatusCode, body)
				}
				if got := sampleTotal(t, body); got != tc.count {
					t.Errorf("counted %g spans, want %g\n%s", got, tc.count, body)
				}
			})
		}
	}
}

// sampleTotal sums every sample value of a /api/metrics/query_range answer.
func sampleTotal(t *testing.T, body string) float64 {
	t.Helper()
	var answer struct {
		Series []struct {
			Samples []struct {
				Value float64 `json:"value"`
			} `json:"samples"`
		} `json:"series"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	total := 0.0
	for _, series := range answer.Series {
		for _, sample := range series.Samples {
			total += sample.Value
		}
	}
	return total
}

// TestSearchSpansetFilterAfterRelationReadsEventFields_ChDB pins a spanset
// filter after a structural relation that reads an event field: the
// relation's span envelope does not name the Events columns, so the filter
// has the relation carry them.
func TestSearchSpansetFilterAfterRelationReadsEventFields_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, eventLinkDDL)
	c.Seed(t, eventLinkSeed)
	mux := http.NewServeMux()
	tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, tc := range []struct{ query, want string }{
		{`{ kind = server } > { } | { event.exception.type = "IOError" }`, "001: [] 002{exception.type=s:IOError} m=1"},
		{`{ } > { } | { event:name = "retry" }`, "001: [] 002{event:name=s:retry} m=1"},
		// Both arms of a set operation read the relation's rows with the
		// field carried once, so they keep one column list.
		{`{ } > { } | { event:name = "retry" } && { }`, "001: [] 002{event:name=s:retry} 003{} m=2"},
		{`{ } > { } | { } && { event.exception.type = "IOError" }`, "001: [] 002{exception.type=s:IOError} 003{} m=2"},
		{`{ kind = server } > { } | { event:name = "retry" } || { name = "child-b" }`, "001: [] 002{event:name=s:retry} 003(child-b){} m=2"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			if got := renderSearchWindow(t, srv, tc.query, eventLinkWindowStart, eventLinkWindowEnd); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
	// A metrics function decorates no span, so only the stage has the
	// relation carry the field.
	resp, err := http.Get(srv.URL + "/api/metrics/query_range?q=" + url.QueryEscape(`{ } > { } | { event:name = "retry" } | count_over_time()`) + "&start=" + eventLinkWindowStart + "&end=" + eventLinkWindowEnd + "&step=7200s")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if got := sampleTotal(t, body); got != 1 {
		t.Errorf("counted %g spans, want 1\n%s", got, body)
	}
}

// TestSearchSpansetStageAfterSelectOrGroupRejected_ChDB pins the shapes
// still rejected (#4640): a spanset operation while a by() split is in
// effect, a spanset filter or operation after select(), and any such stage
// in a query whose spanset filters read a value Tempo's fetch layer may not
// have loaded: a nil comparison, an ordering with a literal on the left, a
// nested-set position.
func TestSearchSpansetStageAfterSelectOrGroupRejected_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, pipelineTailSeed)
	for _, query := range []string{
		`by(name) | { } && { status = error }`,
		`{ } | by(name) | count() > 0 | { } > { }`,
		`{ } | select(name) | { status = error }`,
		`{ } | select(name) | { } && { }`,
		`{ } | count() > 0 | { 5 < span.n }`,
		`{ 5 < span.n } | count() > 0 | { }`,
		`{ } | count() > 0 | { span.foo = nil }`,
		`{ } | count() > 0 | { nestedSetParent != -1 }`,
		`by(name) | { nestedSetLeft = 0 }`,
	} {
		t.Run(query, func(t *testing.T) {
			if got := renderSearch(t, srv, query); !strings.HasPrefix(got, "422 ") {
				t.Errorf("got %s, want a 422", got)
			}
		})
	}
}
