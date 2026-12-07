//go:build chdb

// chDB-backed gRPC-transport counterpart of the tempo package's
// search_event_link_fields_chdb_test.go: the streaming Search RPC returns, on
// each matched span, the event and link fields reference Tempo's vParquet4
// fetch layer loaded for it, the last element's value winning. Each
// expectation is the answer of the pinned Tempo engine's ExecuteSearch over a
// vParquet4 block holding the same spans.
package grpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// eventLinkDDL is otel_traces with the OTel-ClickHouse exporter's Events and
// Links Nested columns.
const eventLinkDDL = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9),
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName String,
    SpanKind LowCardinality(String),
    ServiceName LowCardinality(String),
    ResourceAttributes Map(String, String),
    SpanAttributes Map(String, String),
    Duration Int64,
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    Events Nested (
        Timestamp DateTime64(9),
        Name LowCardinality(String),
        Attributes Map(LowCardinality(String), String)
    ),
    Links Nested (
        TraceId String,
        SpanId String,
        TraceState String,
        Attributes Map(LowCardinality(String), String)
    )
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);`

// eventLinkSeed is the tempo package's eventLinkSeed (#4612): one trace whose
// Server root `…001` has events exception (IOError), log (level info),
// exception (TimeoutError) and a link (relation follows) to trace `0b…01`,
// whose Client `…002` has events exception (IOError), retry (no attributes)
// and links relation parent to `a1…01`/`…b1` and relation follows to
// `a2…02`/`…b2`, and whose Client `…003` has neither.
const eventLinkSeed = eventLinkDDL + `
INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000001', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'Root'), 3000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000101', 9), toDateTime64('2026-05-13 12:00:00.000000201', 9), toDateTime64('2026-05-13 12:00:00.000000301', 9)], ['exception', 'log', 'exception'],
        [map('exception.type', 'IOError', 'exception.message', 'm1'), map('level', 'info'), map('exception.type', 'TimeoutError', 'exception.message', 'IOError')],
        ['0b000000000000000000000000000001'], ['0000000000000a01'], [''], [map('relation', 'follows')]),
    (toDateTime64('2026-05-13 12:00:00.000000002', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildA'), 1000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000102', 9), toDateTime64('2026-05-13 12:00:00.000000202', 9)], ['exception', 'retry'],
        [map('exception.type', 'IOError'), map()],
        ['a1000000000000000000000000000001', 'a2000000000000000000000000000002'], ['00000000000000b1', '00000000000000b2'], ['', ''], [map('relation', 'parent'), map('relation', 'follows', 'peer', 'x')]),
    (toDateTime64('2026-05-13 12:00:00.000000003', 9), 'c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildB'), 1000, 'Unset', '', '', '',
        [], [], [], [], [], [], []);`

// TestSearchEventLinkFields_GRPC pins the event and link fields each matched
// span carries on the gRPC Search stream (#4602).
func TestSearchEventLinkFields_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, eventLinkSeed)
	client, cleanup := dialChDBSearchServerSchema(t, c, schema.DefaultOTelTraces())
	t.Cleanup(cleanup)

	for _, tc := range []struct{ query, want string }{
		{`{ event.exception.type =~ ".*Error" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
		{`{ event:name != "log" }`, "001: [] 001{event:name=s:exception} 002{event:name=s:retry} m=2"},
		{`{ event:name != "log" && event.exception.type = "IOError" }`, "001: [] 001{event:name=s:exception,exception.type=s:IOError} 002{event:name=s:exception,exception.type=s:IOError} m=2"},
		{`{ event.level = nil }`, "001: [] 001{level=s:nil} 002{level=s:nil} m=2"},
		{`{ event.exception.type >= "A" && event.exception.type < "J" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
		{`{ kind = client || (event:name != "zz" && event:name != "yy") }`, "001: [] 001{event:name=s:exception} 002{event:name=s:retry,kind=s:client} 003{event:name=s:,kind=s:client} m=3"},
		{`{ kind = server } > { event.exception.type = "IOError" }`, "001: [] 002{exception.type=s:IOError} m=1"},
		{`{ link.relation = "follows" }`, "001: [] 001{relation=s:follows} 002{relation=s:follows} m=2"},
		{`{ link:traceID != nil }`, "001: [] 001{link:traceID=s:b000000000000000000000000000001} 002{link:traceID=s:a2000000000000000000000000000002} m=2"},
		{`{ link.relation = "parent" } | select(link:traceID)`, "001: [] 002{link:traceID=s:a2000000000000000000000000000002,relation=s:parent} m=1"},
		{`{ kind = client } | select(link:spanID, link:traceID)`, "001: [] 002{kind=s:client,link:spanID=s:00000000000000b2,link:traceID=s:a2000000000000000000000000000002} 003{kind=s:client,link:spanID=s:0000000000000000,link:traceID=s:} m=2"},
	} {
		t.Run("4602/"+tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if got := grpcRenderSearch(ctx, t, client, tc.query); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// crossKeySeed holds the spans of eventLinkSeed with span.peer=ChildA on
// the Client `…002`, and a second trace whose Internal `…004` has no span
// attributes and one exception event without attributes. The tempo package's
// /api/search test seeds the same spans.
const crossKeySeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000001', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'Root'), 3000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000101', 9), toDateTime64('2026-05-13 12:00:00.000000201', 9), toDateTime64('2026-05-13 12:00:00.000000301', 9)], ['exception', 'log', 'exception'],
        [map('exception.type', 'IOError', 'exception.message', 'm1'), map('level', 'info'), map('exception.type', 'TimeoutError', 'exception.message', 'IOError')],
        ['0b000000000000000000000000000001'], ['0000000000000a01'], [''], [map('relation', 'follows')]),
    (toDateTime64('2026-05-13 12:00:00.000000002', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildA', 'peer', 'ChildA'), 1000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000102', 9), toDateTime64('2026-05-13 12:00:00.000000202', 9)], ['exception', 'retry'],
        [map('exception.type', 'IOError'), map()],
        ['a1000000000000000000000000000001', 'a2000000000000000000000000000002'], ['00000000000000b1', '00000000000000b2'], ['', ''], [map('relation', 'parent'), map('relation', 'follows', 'peer', 'x')]),
    (toDateTime64('2026-05-13 12:00:00.000000003', 9), 'c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildB'), 1000, 'Unset', '', '', '',
        [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000004', 9), 'c0000000000000000000000000000002', '3000000000000004', '', 'lonely', 'Internal', 'gateway', map('service.name', 'gateway'), map(), 1000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000104', 9)], ['exception'], [map()], [], [], [], []);`

// dedicatedColumnSeed is one trace whose spans carry attributes vParquet4
// keeps in dedicated columns (resource service.name and cluster, span
// http.method and http.url) beside attributes it pools: the Server
// `…005` (resource cluster=c1, region=eu, tier=gold; span http.method=GET,
// region=GET, env=eu), the Client `…006` (resource zone=eu; span
// http.url=/a, env=prod) and the Client `…007` (no resource attribute but
// service.name; span http.method=POST only). The tempo package's
// /api/search test seeds the same spans.
const dedicatedColumnSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000015', 9), 'c0000000000000000000000000000003', '3000000000000005', '', 'res-root', 'Server', 'svc3', map('service.name', 'svc3', 'cluster', 'c1', 'region', 'eu', 'tier', 'gold'), map('http.method', 'GET', 'region', 'GET', 'env', 'eu'), 2000, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000016', 9), 'c0000000000000000000000000000003', '3000000000000006', '3000000000000005', 'res-child', 'Client', 'svc3', map('service.name', 'svc3', 'zone', 'eu'), map('http.url', '/a', 'env', 'prod'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000017', 9), 'c0000000000000000000000000000003', '3000000000000007', '3000000000000005', 'res-bare', 'Client', 'svc3', map('service.name', 'svc3'), map('http.method', 'POST'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []);`

// defaultDedicatedSeed is one trace whose spans carry attributes a
// default-configured vParquet4 block keeps in the dedicated columns
// backend.DefaultDedicatedColumns adds: the Server `…008` (span
// http.route=/r, env=/r), the Client `…009` (span env=x and the text
// http.status_code=200), the Client `…00a` (span url.path=/p only) and the
// Client `…00b` (no span attribute). The tempo package's /api/search
// test seeds the same spans.
const defaultDedicatedSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000020', 9), 'c0000000000000000000000000000004', '3000000000000008', '', 'r-root', 'Server', 'svc4', map('service.name', 'svc4'), map('http.route', '/r', 'env', '/r'), 2000, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000021', 9), 'c0000000000000000000000000000004', '3000000000000009', '3000000000000008', 'r-a', 'Client', 'svc4', map('service.name', 'svc4'), map('env', 'x', 'http.status_code', '200'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000022', 9), 'c0000000000000000000000000000004', '300000000000000a', '3000000000000008', 'r-b', 'Client', 'svc4', map('service.name', 'svc4'), map('url.path', '/p'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000023', 9), 'c0000000000000000000000000000004', '300000000000000b', '3000000000000008', 'r-c', 'Client', 'svc4', map('service.name', 'svc4'), map(), 500, 'Unset', '', '', '', [], [], [], [], [], [], []);`

// TestSearchCrossKeyFields_GRPC pins, on the gRPC Search stream, the values
// each matched span carries from reference Tempo's pooled attribute
// iterator and its nil iterators (#4616). Each seed runs in a chDB session
// of its own, opened after the previous one closes.
func TestSearchCrossKeyFields_GRPC(t *testing.T) {
	for _, set := range []struct {
		name, seed string
		cases      []struct{ query, want string }
	}{
		{"crossKeySeed", crossKeySeed, []struct{ query, want string }{
			{`{ span.peer = "ChildA" || span.rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
			{`{ event.exception.type = "IOError" || event.exception.message = "nope" }`, "001: [] 001{exception.message=s:IOError,exception.type=s:IOError} 002{exception.type=s:IOError} m=2"},
			{`{ event.exception.type = "IOError" || event.exception.message != nil }`, "001: [] 001{exception.message=s:IOError,exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
			{`{ span.peer = nil && kind = server }`, "001: [] 001{kind=s:server,peer=s:nil} m=1"},
			{`{ link.relation = "parent" || link.peer = "follows" }`, "001: [] 002{relation=s:follows} m=1"},
		}},
		{"dedicatedColumnSeed", dedicatedColumnSeed, []struct{ query, want string }{
			{`{ resource.tier = "gold" || resource.zone = "eu" || resource.region = "gold" }`, "003: [] 005{region=s:eu,tier=s:gold} 006{zone=s:eu} m=2"},
			{`{ resource.region = nil && resource.zone = "eu" }`, "003: [] 006{region=s:nil,zone=s:eu} m=1"},
			{`{ span.http.method = nil && kind = client }`, "003: [] 006{http.method=s:nil,kind=s:client} m=1"},
		}},
		{"defaultDedicatedSeed", defaultDedicatedSeed, []struct{ query, want string }{
			{`{ span.url.path = nil && kind = client }`, "004: [] 009{kind=s:client,url.path=s:nil} 00b{kind=s:client,url.path=s:nil} m=2"},
		}},
	} {
		t.Run(set.name, func(t *testing.T) {
			c := chclienttest.NewChDB(t)
			c.Seed(t, eventLinkDDL)
			c.Seed(t, set.seed)
			client, cleanup := dialChDBSearchServerSchema(t, c, schema.DefaultOTelTraces())
			t.Cleanup(cleanup)
			for _, tc := range set.cases {
				t.Run("4616/"+tc.query, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					if got := grpcRenderSearch(ctx, t, client, tc.query); got != tc.want {
						t.Errorf("got\n%s\nwant\n%s", got, tc.want)
					}
				})
			}
		})
	}
}
