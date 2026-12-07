//go:build chdb

// chDB-backed pins for the trace-level fields of a search summary —
// rootTraceName, rootServiceName and durationMs — on both search transports:
// /api/search and the streaming Search RPC, which share one summary pipeline.
package grpc_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// summaryDDL is the OTel-CH spans table, Links Nested column included.
const summaryDDL = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName String,
    SpanKind LowCardinality(String),
    ServiceName LowCardinality(String),
    ResourceAttributes Map(LowCardinality(String), String),
    SpanAttributes Map(LowCardinality(String), String),
    Duration UInt64,
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    Links Nested(TraceId String, SpanId String, TraceState String, Attributes Map(LowCardinality(String), String))
) ENGINE = MergeTree ORDER BY (ServiceName, SpanName, toDateTime(Timestamp))`

// summarySeed holds one trace per rule a summary's trace-level fields follow
// (offsets from 2026-05-13 12:00:00, one second apart per trace):
//
//	...01  root 'GET /a' (0ms +100ms) and a child ending 150ms in: the
//	       trace's extent outlasts its root (#4315).
//	...02  two spans without a parent: 'first-root' (0ms) and
//	       'second-root' (10ms); the later start names the root (#4326
//	       case 1, cerberus's stand-in for Tempo's storage order).
//	...03  two spans without a parent that start together: the greater
//	       span id, 'tie-high', names the root (#4326 case 1).
//	...04  the one span without a parent carries a child_of link to its own
//	       trace, so it is not a root and the trace has none (#4326 case 2).
//	...05  the one span without a parent links child_of to another trace
//	       and follows_from to its own: neither makes it a child, so it is
//	       the root (#4326 case 2's controls).
//	...06  the one span without a parent stores the all-zero parent, which
//	       Tempo stores as empty: it is the root (#4326 case 3).
const summarySeed = `INSERT INTO otel_traces
    (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
     ` + "`Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `)
VALUES
    (toDateTime64('2026-05-13 12:00:00.000', 9), 'e0000000000000000000000000000001', '5000000000000011', '',                 'GET /a',            'Server', 'frontend', map('service.name', 'frontend'), map(), 100000000, 'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.010', 9), 'e0000000000000000000000000000001', '5000000000000012', '5000000000000011', 'db',                'Client', 'backend',  map('service.name', 'backend'),  map(), 140000000, 'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:01.000', 9), 'e0000000000000000000000000000002', '5000000000000021', '',                 'first-root',        'Server', 'frontend', map('service.name', 'frontend'), map(), 50000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:01.010', 9), 'e0000000000000000000000000000002', '5000000000000022', '',                 'second-root',       'Server', 'edge',     map('service.name', 'edge'),     map(), 30000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:01.005', 9), 'e0000000000000000000000000000002', '5000000000000023', '5000000000000021', 'work',              'Client', 'backend',  map('service.name', 'backend'),  map(), 100000000, 'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:02.000', 9), 'e0000000000000000000000000000003', '5000000000000031', '',                 'tie-low',           'Server', 'frontend', map('service.name', 'frontend'), map(), 20000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:02.000', 9), 'e0000000000000000000000000000003', '5000000000000032', '',                 'tie-high',          'Server', 'edge',     map('service.name', 'edge'),     map(), 40000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:02.005', 9), 'e0000000000000000000000000000003', '5000000000000033', '5000000000000031', 'tie-child',         'Client', 'backend',  map('service.name', 'backend'),  map(), 10000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:03.000', 9), 'e0000000000000000000000000000004', '5000000000000041', '',                 'linked-entry',      'Server', 'frontend', map('service.name', 'frontend'), map(), 60000000,  'Unset', '', '', '',
        ['e0000000000000000000000000000004'], ['5000000000000049'], [''], [map('opentracing.ref_type', 'child_of')]),
    (toDateTime64('2026-05-13 12:00:03.010', 9), 'e0000000000000000000000000000004', '5000000000000042', '5000000000000041', 'linked-child',      'Client', 'backend',  map('service.name', 'backend'),  map(), 20000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:04.000', 9), 'e0000000000000000000000000000005', '5000000000000051', '',                 'cross-linked',      'Server', 'frontend', map('service.name', 'frontend'), map(), 70000000,  'Unset', '', '', '',
        ['e0000000000000000000000000000001', 'e0000000000000000000000000000005'], ['5000000000000011', '5000000000000059'], ['', ''],
        [map('opentracing.ref_type', 'child_of'), map('opentracing.ref_type', 'follows_from')]),
    (toDateTime64('2026-05-13 12:00:04.010', 9), 'e0000000000000000000000000000005', '5000000000000052', '5000000000000051', 'cross-child',       'Client', 'backend',  map('service.name', 'backend'),  map(), 20000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:05.000', 9), 'e0000000000000000000000000000006', '5000000000000061', '0000000000000000', 'zero-parent-entry', 'Server', 'frontend', map('service.name', 'frontend'), map(), 80000000,  'Unset', '', '', '', [], [], [], []),
    (toDateTime64('2026-05-13 12:00:05.010', 9), 'e0000000000000000000000000000006', '5000000000000062', '5000000000000061', 'zero-parent-child', 'Client', 'backend',  map('service.name', 'backend'),  map(), 20000000,  'Unset', '', '', '', [], [], [], [])`

// summaryWindow bounds every search of summarySeed.
var (
	summaryStart = time.Date(2026, 5, 13, 11, 0, 0, 0, time.UTC)
	summaryEnd   = time.Date(2026, 5, 13, 13, 0, 0, 0, time.UTC)
)

// traceFields is the trace-level fields of one search summary.
type traceFields struct {
	rootTraceName   string
	rootServiceName string
	durationMs      uint32
}

// summaryWant is each seeded trace's fields, keyed by trace id.
var summaryWant = map[string]traceFields{
	"e0000000000000000000000000000001": {"GET /a", "frontend", 150},
	"e0000000000000000000000000000002": {"second-root", "edge", 105},
	"e0000000000000000000000000000003": {"tie-high", "edge", 40},
	"e0000000000000000000000000000004": {"", "<root span not yet received>", 60},
	"e0000000000000000000000000000005": {"cross-linked", "frontend", 70},
	"e0000000000000000000000000000006": {"zero-parent-entry", "frontend", 80},
}

// searchBoth runs query over /api/search and over the Search RPC and returns
// each transport's summaries keyed by trace id.
func searchBoth(t *testing.T, httpURL string, client tempopb.StreamingQuerierClient, query string) map[string]map[string]traceFields {
	t.Helper()
	out := map[string]map[string]traceFields{"http": {}, "grpc": {}}

	u := httpURL + "/api/search?q=" + url.QueryEscape(query) + "&limit=20" +
		"&start=" + strconv.FormatInt(summaryStart.Unix(), 10) + "&end=" + strconv.FormatInt(summaryEnd.Unix(), 10)
	resp, err := http.Get(u) //nolint:noctx // test server on loopback.
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: status %d: %s", query, resp.StatusCode, body)
	}
	var sr tempo.SearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		t.Fatalf("%s: decode: %v", query, err)
	}
	for _, tr := range sr.Traces {
		//nolint:gosec // seeded durations are a few hundred milliseconds.
		out["http"][tr.TraceID] = traceFields{tr.RootTraceName, tr.RootServiceName, uint32(tr.DurationMs)}
	}

	stream, err := client.Search(context.Background(), &tempopb.SearchRequest{
		Query: query,
		Limit: 20,
		//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
		Start: uint32(summaryStart.Unix()),
		//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
		End: uint32(summaryEnd.Unix()),
	})
	if err != nil {
		t.Fatalf("%s: open stream: %v", query, err)
	}
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s: recv: %v", query, err)
		}
		for _, tr := range f.Traces {
			out["grpc"][tr.TraceID] = traceFields{tr.RootTraceName, tr.RootServiceName, tr.DurationMs}
		}
	}
	return out
}

// newSummaryServers serves summarySeed over both transports.
func newSummaryServers(t *testing.T) (string, tempopb.StreamingQuerierClient) {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, summaryDDL)
	c.Seed(t, summarySeed)
	h := tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client, cleanup := dialChDBSearchServerSchema(t, c, schema.DefaultOTelTraces())
	t.Cleanup(cleanup)
	return srv.URL, client
}

// TestSearchSummaryTraceFields_ChDB pins every summary's rootTraceName,
// rootServiceName and durationMs as the whole trace's, whichever of its spans
// the query matched: the root span reference Tempo names (#4326) and the
// trace's full extent (#4315). `{ kind = server }` matches each trace's
// server spans — the root in most, both parentless spans in two, the
// non-root linked span in one; `{ kind = client }` never matches a root.
// The structural relations and `nestedSetParent = -1` read the span-level
// root the nested-set numbering starts from, which the all-zero parent of
// trace ...06 also names (#4630): every trace answers each of them.
func TestSearchSummaryTraceFields_ChDB(t *testing.T) {
	httpURL, client := newSummaryServers(t)
	for _, query := range []string{
		`{ kind = server }`,
		`{ kind = server } | count() > 0`,
		`{ kind = server } | by(name)`,
		`{ kind = client }`,
		`{ kind = server } >> { }`,
		`{ kind = server } > { }`,
		`{ nestedSetParent = -1 }`,
	} {
		t.Run(query, func(t *testing.T) {
			for transport, got := range searchBoth(t, httpURL, client, query) {
				if len(got) != len(summaryWant) {
					t.Errorf("%s: got %d traces, want %d: %+v", transport, len(got), len(summaryWant), got)
				}
				for id, want := range summaryWant {
					if g, ok := got[id]; !ok || g != want {
						t.Errorf("%s: trace %s = %+v (present %v), want %+v", transport, id, g, ok, want)
					}
				}
			}
		})
	}
}

// TestSearchRootIntrinsics_ChDB pins the trace-scoped root intrinsics to the
// root the summaries name: a query on rootName / rootServiceName matches a
// trace exactly when its summary's root does.
func TestSearchRootIntrinsics_ChDB(t *testing.T) {
	httpURL, client := newSummaryServers(t)
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`{ rootName = "second-root" }`, []string{"e0000000000000000000000000000002"}},
		{`{ rootName = "first-root" }`, nil},
		{`{ rootName = "tie-high" }`, []string{"e0000000000000000000000000000003"}},
		{`{ rootName = "linked-entry" }`, nil},
		{`{ rootName = "cross-linked" }`, []string{"e0000000000000000000000000000005"}},
		{`{ rootName = "zero-parent-entry" }`, []string{"e0000000000000000000000000000006"}},
		{`{ rootServiceName = "edge" }`, []string{"e0000000000000000000000000000002", "e0000000000000000000000000000003"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			for transport, got := range searchBoth(t, httpURL, client, tc.query) {
				if len(got) != len(tc.want) {
					t.Errorf("%s: matched traces %v, want %v", transport, got, tc.want)
					continue
				}
				for _, id := range tc.want {
					if g, ok := got[id]; !ok || g != summaryWant[id] {
						t.Errorf("%s: trace %s = %+v (present %v), want %+v", transport, id, g, ok, summaryWant[id])
					}
				}
			}
		})
	}
}
