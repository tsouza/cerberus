//go:build chdb

// chDB-backed pins that a structural operator returns each span once, as
// reference Tempo does: its SpanOperation evaluate collects the matching
// spans of the trace into one spanset, a set of distinct spans, so a parent
// with several matching children, or a span with several matching siblings,
// appears once and `matched` counts distinct spans. A spanset aggregate and a
// metrics function after the operator see the same distinct spans.
package tempo_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
)

// structuralFanoutSeed is one trace `…d01`: a Server root `…001` (root) with
// a Server child `…002` (mid) and a Client leaf `…006`; mid has three Client
// leaves `…003`, `…004`, `…005`; leaf `…003` has an Internal child `…007`
// (deep). mid is the parent of three leaves, and each of `…003`-`…005` has
// two leaf siblings.
const structuralFanoutSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('d0000000000000000000000000000d01', '5000000000000001', '', 'root', 'Server', 9000, toDateTime64('2026-05-01 12:00:00.000000001', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000002', '5000000000000001', 'mid', 'Server', 5000, toDateTime64('2026-05-01 12:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000003', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000003', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000004', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000004', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000005', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000005', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000006', '5000000000000001', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000006', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000007', '5000000000000003', 'deep', 'Internal', 500, toDateTime64('2026-05-01 12:00:00.000000007', 9), 'Unset', map(), map('service.name', 'gw'));`

// structuralDistinctCases are the structural searches over
// structuralFanoutSeed and reference Tempo's answer to each, rendered as
// renderSpanIdentities renders it: the spans' identities and `matched`, not
// their names or attributes.
var structuralDistinctCases = []struct{ query, want string }{
	{`{ name = "leaf" } < { name = "mid" }`, "d01: 002 m=1"},
	{`{ name = "leaf" } < { }`, "d01: 001 002 m=2"},
	{`{ } > { name = "leaf" }`, "d01: 003 004 005 006 m=4"},
	{`{ name = "leaf" } ~ { name = "leaf" }`, "d01: 003 004 005 m=3"},
	{`{ } ~ { }`, "d01: 002 003 004 005 006 m=5"},
	{`{ name = "leaf" } !< { }`, "d01: 003 004 005 006 007 m=5"},
	{`{ name = "leaf" } !~ { }`, "d01: 001 006 007 m=3"},
	{`{ } !> { }`, "d01: 001 m=1"},
	{`{ name = "leaf" } &< { name = "mid" }`, "d01: 002 003 004 005 m=4"},
	{`{ name = "leaf" } &~ { name = "leaf" }`, "d01: 003 004 005 m=3"},
	{`{ name = "leaf" } &> { }`, "d01: 003 007 m=2"},
	{`{ name = "leaf" } << { }`, "d01: 001 002 m=2"},
	{`{ name = "mid" } >> { }`, "d01: 003 004 005 007 m=4"},
	{`{ } >> { }`, "d01: 002 003 004 005 006 007 m=6"},
	{`{ } << { }`, "d01: 001 002 003 m=3"},
}

func TestSearchStructuralReturnsDistinctSpans_ChDB(t *testing.T) {
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, structuralFanoutSeed)
		for _, tc := range structuralDistinctCases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSpanIdentities(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// renderSpanIdentities runs query on /api/search and renders the answer one
// line per trace: each spanset as its span IDs (the last three hex digits,
// sorted, a repeated span repeated) and ` m=<matched>`, spansets sorted and
// joined by ` | `.
func renderSpanIdentities(t *testing.T, srv *httptest.Server, query string) string {
	t.Helper()
	var lines []string
	for _, tr := range searchTraces(t, srv, query) {
		var sets []string
		for _, ss := range tr.SpanSets {
			ids := make([]string, 0, len(ss.Spans))
			for _, sp := range ss.Spans {
				ids = append(ids, sp.SpanID[max(0, len(sp.SpanID)-3):])
			}
			sort.Strings(ids)
			sets = append(sets, strings.Join(ids, " ")+fmt.Sprintf(" m=%d", ss.Matched))
		}
		sort.Strings(sets)
		lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
	}
	return strings.Join(lines, "\n")
}

// searchTrace is the part of an /api/search trace these tests read.
type searchTrace struct {
	TraceID  string `json:"traceID"`
	SpanSets []struct {
		Spans []struct {
			SpanID string `json:"spanID"`
		} `json:"spans"`
		Matched int `json:"matched"`
	} `json:"spanSets"`
}

// TestStructuralStagesCountDistinctSpans_ChDB pins that a spanset aggregate
// after a structural operator counts each span once: mid is one parent of
// three leaves, so `count() > 1` over the leaves' parents named mid fails,
// and over all their parents (mid, root) passes.
func TestStructuralStagesCountDistinctSpans_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, structuralFanoutSeed)
	for _, tc := range []struct {
		query  string
		traces []string
	}{
		{`{ name = "leaf" } < { name = "mid" } | count() > 1`, nil},
		{`{ name = "leaf" } < { } | count() > 1`, []string{"d0000000000000000000000000000d01"}},
		{`{ name = "leaf" } < { } | count() > 2`, nil},
		{`{ name = "leaf" } ~ { name = "leaf" } | count() > 3`, nil},
		{`{ name = "leaf" } ~ { name = "leaf" } | count() > 2`, []string{"d0000000000000000000000000000d01"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			var got []string
			for _, tr := range searchTraces(t, srv, tc.query) {
				got = append(got, tr.TraceID)
			}
			if !slices.Equal(got, tc.traces) {
				t.Errorf("traces %v, want %v", got, tc.traces)
			}
		})
	}
}

// searchTraces runs query on /api/search and returns the traces it
// answers, in response order.
func searchTraces(t *testing.T, srv *httptest.Server, query string) []searchTrace {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/search?q=" + url.QueryEscape(query) + "&start=1777593600&end=1777680000&limit=20&spss=20")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status=%d body=%s", query, resp.StatusCode, body)
	}
	var sr struct {
		Traces []searchTrace `json:"traces"`
	}
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	return sr.Traces
}

// TestStructuralMetricsCountDistinctSpans_ChDB pins that a metrics function
// after a structural operator observes each span once: the leaves' parents
// are mid and root, two spans, however many leaves each has.
func TestStructuralMetricsCountDistinctSpans_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, structuralFanoutSeed)
	for _, tc := range []struct {
		query string
		want  float64
	}{
		{`{ name = "leaf" } < { } | count_over_time()`, 2},
		{`{ name = "leaf" } ~ { name = "leaf" } | count_over_time()`, 3},
		{`{ } > { name = "leaf" } | count_over_time()`, 4},
	} {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := http.Get(srv.URL + "/api/metrics/query_range?" + url.Values{
				"q": {tc.query}, "start": {"1777636800"}, "end": {"1777640400"}, "step": {"3600s"},
			}.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			var mr tempo.MetricsQueryRangeResponse
			if err := json.Unmarshal([]byte(body), &mr); err != nil {
				t.Fatalf("decode: %v\nbody: %s", err, body)
			}
			var total float64
			for _, series := range mr.Series {
				for _, sample := range series.Samples {
					total += sample.Value
				}
			}
			if total != tc.want {
				t.Errorf("counted %g spans, want %g: %s", total, tc.want, body)
			}
		})
	}
}

// structuralRedeliveredSeed is one trace `…d02`: a root `…101` (root) with
// one child `…102` (only) whose row is stored twice, as an at-least-once
// OTLP redelivery leaves it. Reference Tempo combines the redelivered span
// into one, so `…102` has no sibling.
const structuralRedeliveredSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('d0000000000000000000000000000d02', '6000000000000101', '', 'root', 'Server', 9000, toDateTime64('2026-05-01 12:00:00.000000011', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d02', '6000000000000102', '6000000000000101', 'only', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000012', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d02', '6000000000000102', '6000000000000101', 'only', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000012', 9), 'Unset', map(), map('service.name', 'gw'));`

// TestSiblingOfRedeliveredSpan_ChDB pins that a span stored as two rows is
// not its own sibling: `~` finds no sibling of `…102`, and `!~` keeps it.
// The `!~` case reads which spans answer, not how many rows each fills —
// a search lists a span stored as several rows once per row, which #4600
// tracks.
func TestSiblingOfRedeliveredSpan_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, structuralRedeliveredSeed)
	for _, tc := range []struct{ query, want string }{
		{`{ name = "only" } ~ { name = "only" }`, ""},
		{`{ } ~ { }`, ""},
		{`{ } &~ { }`, ""},
	} {
		t.Run(tc.query, func(t *testing.T) {
			if got := renderSpanIdentities(t, srv, tc.query); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
	t.Run(`{ } !~ { }`, func(t *testing.T) {
		ids := map[string]bool{}
		for _, tr := range searchTraces(t, srv, `{ } !~ { }`) {
			for _, ss := range tr.SpanSets {
				for _, sp := range ss.Spans {
					ids[sp.SpanID] = true
				}
			}
		}
		if want := map[string]bool{"6000000000000101": true, "6000000000000102": true}; !maps.Equal(ids, want) {
			t.Errorf("spans %v, want %v", slices.Sorted(maps.Keys(ids)), slices.Sorted(maps.Keys(want)))
		}
	})
}
