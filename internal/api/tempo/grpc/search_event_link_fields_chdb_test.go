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

// eventLinkSeed is the tempo package's eventLinkSeed (#4612): one trace whose
// Server root `…001` has events exception (IOError), log (level info),
// exception (TimeoutError) and a link (relation follows) to trace `0b…01`,
// whose Client `…002` has events exception (IOError), retry (no attributes)
// and links relation parent to `a1…01`/`…b1` and relation follows to
// `a2…02`/`…b2`, and whose Client `…003` has neither.
const eventLinkSeed = `CREATE TABLE otel_traces (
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
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);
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
