//go:build chdb

// chDB-backed pins for the event and link fields /api/search returns on a
// matched span. Reference Tempo returns every field its vParquet4 fetch
// layer loaded for the span (asTraceSearchMetadata over span.AllAttributes):
// an event or link field holds one value per element, the fetch loads the
// value of each element that satisfies one of the field's conditions, the
// second fetch pass's after the first's, and the last value loaded wins.
// Each expectation is the answer of the pinned Tempo engine's ExecuteSearch
// over a vParquet4 block holding the same spans.
package tempo_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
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

// eventLinkSeed is one trace. The Server root `…001` has three events —
// exception (IOError, message m1), log (level info), exception
// (TimeoutError, message IOError) — and a link to trace `0b…01` (a leading
// zero) and span `…a01`, relation follows. The Client `…002` has two events —
// exception (IOError), retry with no attributes — and two links, relation
// parent to `a1…01`/`…b1` and relation follows (peer x) to `a2…02`/`…b2`. The
// Client `…003` has neither. The gRPC Search test seeds the same spans.
const eventLinkSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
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

// The request window around eventLinkSeed, in Unix seconds: 2026-05-13
// 11:00 to 13:00 UTC.
const (
	eventLinkWindowStart = "1778670000"
	eventLinkWindowEnd   = "1778677200"
)

// eventLinkFieldCases are the event and link conditions the tests pin, with
// reference Tempo's answer over eventLinkSeed.
var eventLinkFieldCases = []struct{ query, want string }{
	// The value of the last element whose value satisfies the condition.
	{`{ event.exception.type = "IOError" }`, "001: [] 001{exception.type=s:IOError} 002{exception.type=s:IOError} m=2"},
	{`{ event.exception.type =~ ".*Error" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	{`{ event.exception.type != nil }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	{`{ event:name = "exception" }`, "001: [] 001{event:name=s:exception} 002{event:name=s:exception} m=2"},
	{`{ event:name != "log" }`, "001: [] 001{event:name=s:exception} 002{event:name=s:retry} m=2"},
	{`{ event.exception.type = "IOError" || event.exception.type = "TimeoutError" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	{`{ event:name = "log" || event:name = "retry" }`, "001: [] 001{event:name=s:log} 002{event:name=s:retry} m=2"},
	// An element that has attributes but not the one `= nil` reads loads
	// the string "nil".
	{`{ event.level = nil }`, "001: [] 001{level=s:nil} 002{level=s:nil} m=2"},
	// Under AllConditions the first pass loads only from the elements that
	// satisfy every event condition.
	{`{ event:name != "log" && event.exception.type = "IOError" }`, "001: [] 001{event:name=s:exception,exception.type=s:IOError} 002{event:name=s:exception,exception.type=s:IOError} m=2"},
	// Conditions on one attribute share one value predicate, so an element
	// loads its value when the value satisfies either of them.
	{`{ event.exception.type >= "A" && event.exception.type < "J" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	{`{ event.exception.type = "IOError" && event.exception.type != "X" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	// An unscoped condition clears AllConditions: every element loads.
	{`{ .rpc.method = "ChildA" && event:name != "log" && event.exception.type = "IOError" }`, "001: [] 002{event:name=s:retry,exception.type=s:IOError,rpc.method=s:ChildA} m=1"},
	// The folded array operators compare each element; a non-string
	// element compares as text.
	{`{ event.exception.type =~ "IO.*" || event.exception.type =~ "Time.*" }`, "001: [] 001{exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
	{`{ kind = server || (event:name !~ "lo.*" && event:name !~ "zz.*") }`, "001: [] 001{event:name=s:exception,kind=s:server} 002{event:name=s:retry} m=2"},
	{`{ event.level = 1 || event.level = 2 }`, ""},
	// A not-in predicate keeps the empty row of a span without events.
	{`{ kind = client || (event:name != "zz" && event:name != "yy") }`, "001: [] 001{event:name=s:exception} 002{event:name=s:retry,kind=s:client} 003{event:name=s:,kind=s:client} m=3"},
	// The second pass (select) reads every element, after the first.
	{`{ event.exception.type = "IOError" } | select(event:name)`, "001: [] 001{event:name=s:exception,exception.type=s:IOError} 002{event:name=s:retry,exception.type=s:IOError} m=2"},
	{`{ event.level = nil } | select(event.level)`, "001: [] 001{level=s:info} 002{level=s:nil} m=2"},
	{`{ link.peer = nil } | select(link.peer)`, "001: [] 001{peer=s:nil} 002{peer=s:x} m=2"},
	// event:name read with no predicate is "" on a span without events.
	{`{ kind = client } | select(event:name)`, "001: [] 002{event:name=s:retry,kind=s:client} 003{event:name=s:,kind=s:client} m=2"},
	// The fields reach the spans of a structural relation, a spanset
	// operation and an aggregate ending.
	{`{ kind = server } > { event.exception.type = "IOError" }`, "001: [] 002{exception.type=s:IOError} m=1"},
	{`{ event.exception.type = "IOError" } && { link.relation = "follows" }`, "001: [] 001{exception.type=s:IOError,relation=s:follows} 002{exception.type=s:IOError,relation=s:follows} m=2"},
	{`{ event.exception.type = "IOError" } | count() > 1`, "001: [count()=i:2] 001{exception.type=s:IOError} 002{exception.type=s:IOError} m=2"},
	// Links: a trace ID without its leading zeros, and a span without links
	// reads link:spanID as sixteen zeros and link:traceID as "".
	{`{ link.relation = "follows" }`, "001: [] 001{relation=s:follows} 002{relation=s:follows} m=2"},
	{`{ link.relation = "parent" || link.relation = "nope" }`, "001: [] 002{relation=s:parent} m=1"},
	{`{ link:traceID != nil }`, "001: [] 001{link:traceID=s:b000000000000000000000000000001} 002{link:traceID=s:a2000000000000000000000000000002} m=2"},
	{`{ link:traceID = "a1000000000000000000000000000001" }`, "001: [] 002{link:traceID=s:a1000000000000000000000000000001} m=1"},
	{`{ link.relation = "parent" && link:spanID != nil }`, "001: [] 002{link:spanID=s:00000000000000b1,relation=s:parent} m=1"},
	{`{ link.relation = "parent" } | select(link:traceID)`, "001: [] 002{link:traceID=s:a2000000000000000000000000000002,relation=s:parent} m=1"},
	{`{ kind = client } | select(link:spanID, link:traceID)`, "001: [] 002{kind=s:client,link:spanID=s:00000000000000b2,link:traceID=s:a2000000000000000000000000000002} 003{kind=s:client,link:spanID=s:0000000000000000,link:traceID=s:} m=2"},
	{`{ link.peer = nil }`, "001: [] 001{peer=s:nil} 002{peer=s:nil} m=2"},
	{`{ kind = client || (link:traceID != "aa" && link:traceID != "bb") }`, "001: [] 001{link:traceID=s:b000000000000000000000000000001} 002{kind=s:client,link:traceID=s:a2000000000000000000000000000002} 003{kind=s:client,link:traceID=s:} m=3"},
	// A link ID literal Tempo cannot read as an ID builds no predicate: the
	// field loads from every link and from a span without links.
	{`{ kind = client || link:spanID != "zz" }`, "001: [] 001{link:spanID=s:0000000000000a01} 002{kind=s:client,link:spanID=s:00000000000000b2} 003{kind=s:client,link:spanID=s:0000000000000000} m=3"},
	{`{ kind = client || link:traceID = "nothex" }`, "001: [] 002{kind=s:client,link:traceID=s:a2000000000000000000000000000002} 003{kind=s:client,link:traceID=s:} m=2"},
}

// TestSearchEventLinkFields_ChDB pins the event and link fields each matched
// span carries on /api/search (#4602).
func TestSearchEventLinkFields_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, eventLinkDDL)
	c.Seed(t, eventLinkSeed)
	mux := http.NewServeMux()
	tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil).Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, tc := range eventLinkFieldCases {
		t.Run(fmt.Sprintf("4602/%s", tc.query), func(t *testing.T) {
			if got := renderSearchWindow(t, srv, tc.query, eventLinkWindowStart, eventLinkWindowEnd); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// crossKeySeed holds the spans of eventLinkSeed with span.peer=ChildA on
// the Client `…002`, and a second trace whose Internal `…004` has no span
// attributes and one exception event without attributes. The gRPC Search
// test seeds the same spans.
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
// service.name; span http.method=POST only). The gRPC Search test seeds the
// same spans.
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
// Client `…00b` (no span attribute). The gRPC Search test seeds the
// same spans.
const defaultDedicatedSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000020', 9), 'c0000000000000000000000000000004', '3000000000000008', '', 'r-root', 'Server', 'svc4', map('service.name', 'svc4'), map('http.route', '/r', 'env', '/r'), 2000, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000021', 9), 'c0000000000000000000000000000004', '3000000000000009', '3000000000000008', 'r-a', 'Client', 'svc4', map('service.name', 'svc4'), map('env', 'x', 'http.status_code', '200'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000022', 9), 'c0000000000000000000000000000004', '300000000000000a', '3000000000000008', 'r-b', 'Client', 'svc4', map('service.name', 'svc4'), map('url.path', '/p'), 500, 'Unset', '', '', '', [], [], [], [], [], [], []),
    (toDateTime64('2026-05-13 12:00:00.000000023', 9), 'c0000000000000000000000000000004', '300000000000000b', '3000000000000008', 'r-c', 'Client', 'svc4', map('service.name', 'svc4'), map(), 500, 'Unset', '', '', '', [], [], [], [], [], [], []);`

// crossKeyFieldSeeds are the conditions whose fields reference Tempo's
// pooled attribute iterator and nil iterators load, grouped by the seed they
// run over, with its answer.
var crossKeyFieldSeeds = []struct {
	name, seed string
	cases      []struct{ query, want string }
}{
	{"crossKeySeed", crossKeySeed, []struct{ query, want string }{
		// A key's value loads when it satisfies a predicate written for
		// another key of the same scope and pass.
		{`{ span.peer = "ChildA" || span.rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
		{`{ span.rpc.method =~ "Child.*" || span.peer = "Root" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=2"},
		{`{ span.peer = "ChildA" || span.rpc.method != "ChildA" }`, "001: [] 001{rpc.method=s:Root} 002{peer=s:ChildA,rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=3"},
		{`{ .peer = "ChildA" || .rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
		// A presence test in the pool loads every key the pool reads.
		{`{ span.peer != nil || span.rpc.method = "Root" }`, "001: [] 001{rpc.method=s:Root} 002{peer=s:ChildA,rpc.method=s:ChildA} m=2"},
		// Each pass pools its own conditions: select()'s second pass does not
		// load rpc.method=Root, which the first pass's predicate rejects.
		{`{ span.rpc.method = "ChildA" || kind = server } | select(span.peer)`, "001: [] 001{kind=s:server} 002{peer=s:ChildA,rpc.method=s:ChildA} m=2"},
		// The pool spans every spanset filter of the query.
		{`{ span.rpc.method = "Root" } > { span.peer = "ChildA" || span.rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
		{`{ span.peer = "ChildA" || span.rpc.method = "Nope" } && { kind = client }`, "001: [] 002{kind=s:client,peer=s:ChildA,rpc.method=s:ChildA} 003{kind=s:client} m=2"},
		{`{ span.peer = "ChildA" || span.rpc.method = "Root" } | by(kind) | count() > 0`, "001: [by(kind)=s:client,count()=i:1] 002{kind=s:client,peer=s:ChildA,rpc.method=s:ChildA} m=1 | [by(kind)=s:server,count()=i:1] 001{kind=s:server,rpc.method=s:Root} m=1"},
		// Event and link elements pool their scope's predicates too, and the
		// last element that loads a key wins.
		{`{ event.exception.type = "IOError" || event.exception.message = "nope" }`, "001: [] 001{exception.message=s:IOError,exception.type=s:IOError} 002{exception.type=s:IOError} m=2"},
		{`{ event.exception.type = "IOError" || event.exception.message != nil }`, "001: [] 001{exception.message=s:IOError,exception.type=s:TimeoutError} 002{exception.type=s:IOError} m=2"},
		{`{ kind = server || event.exception.message = "IOError" || event.exception.type = "m1" }`, "001: [] 001{exception.message=s:IOError,exception.type=s:IOError,kind=s:server} m=1"},
		{`{ event.exception.type =~ "IO.*" || event.exception.message =~ ".*1" }`, "001: [] 001{exception.message=s:IOError,exception.type=s:IOError} 002{exception.type=s:IOError} m=2"},
		{`{ kind = server } > { event.exception.type = "IOError" || event.exception.message = "nope" }`, "001: [] 002{exception.type=s:IOError} m=1"},
		{`{ link.relation != nil || link.peer = "zz" }`, "001: [] 001{relation=s:follows} 002{peer=s:x,relation=s:follows} m=2"},
		{`{ link.relation = "parent" || link.peer = "follows" }`, "001: [] 002{relation=s:follows} m=1"},
		// Under AllConditions an element passes the first pass when each key
		// the conditions name satisfies one of the pooled predicates: the
		// third exception (TimeoutError, message IOError) passes.
		{`{ event.exception.type = "IOError" && event.exception.message =~ ".+" }`, "001: [] 001{exception.message=s:IOError,exception.type=s:TimeoutError} m=1"},
		// `= nil` loads "nil" on a span that carries other pooled attributes.
		{`{ span.peer = nil && kind = server }`, "001: [] 001{kind=s:server,peer=s:nil} m=1"},
		{`{ span.peer = nil && span.rpc.method = "Root" }`, "001: [] 001{peer=s:nil,rpc.method=s:Root} m=1"},
	}},
	{"dedicatedColumnSeed", dedicatedColumnSeed, []struct{ query, want string }{
		{`{ span.rpc.method = nil && kind = server }`, "003: [] 005{kind=s:server,rpc.method=s:nil} m=1"},
		{`{ resource.region = nil && resource.zone = "eu" }`, "003: [] 006{region=s:nil,zone=s:eu} m=1"},
		{`{ resource.zone = nil && kind = server }`, "003: [] 005{kind=s:server,zone=s:nil} m=1"},
		// Resource attributes pool among themselves.
		{`{ resource.tier = "gold" || resource.zone = "eu" || resource.region = "gold" }`, "003: [] 005{region=s:eu,tier=s:gold} 006{zone=s:eu} m=2"},
		{`{ resource.tier != nil || resource.region = "x" }`, "003: [] 005{region=s:eu,tier=s:gold} m=1"},
		// A dedicated column's `= nil` loads "nil" wherever the column is
		// empty; its conditions stay out of the pool.
		{`{ resource.cluster = nil && kind = client }`, "003: [] 006{cluster=s:nil,kind=s:client} 007{cluster=s:nil,kind=s:client} m=2"},
		{`{ resource.k8s.pod.name = nil && kind = server }`, "003: [] 005{k8s.pod.name=s:nil,kind=s:server} m=1"},
		{`{ span.http.method = nil && kind = client }`, "003: [] 006{http.method=s:nil,kind=s:client} m=1"},
		{`{ span.http.method = "GET" || span.region = "POST" }`, "003: [] 005{http.method=s:GET} m=1"},
		{`{ resource.tier = "gold" || resource.region = "c1" || resource.cluster = "eu" }`, "003: [] 005{tier=s:gold} m=1"},
		// A literal of another type than a dedicated column's joins the pool,
		// which never finds the column's key.
		{`{ span.http.method = 5 || span.region = "GET" }`, "003: [] 005{region=s:GET} m=1"},
		{`{ resource.cluster = 5 || resource.tier = "gold" || resource.region = "c1" }`, "003: [] 005{tier=s:gold} m=1"},
	}},
	{"defaultDedicatedSeed", defaultDedicatedSeed, []struct{ query, want string }{
		// The columns backend.DefaultDedicatedColumns adds stay out of the
		// pool, and do not count as attributes the span carries.
		{`{ span.http.route = "zz" || span.env = "/r" }`, "004: [] 008{env=s:/r} m=1"},
		{`{ span.env = "zz" || span.http.route = "/r" || kind = server }`, "004: [] 008{http.route=s:/r,kind=s:server} m=1"},
		{`{ span.http.route != nil || span.env = "zz" }`, "004: [] 008{http.route=s:/r} m=1"},
		{`{ span.http.route = nil && kind = client }`, "004: [] 009{http.route=s:nil,kind=s:client} 00a{http.route=s:nil,kind=s:client} 00b{http.route=s:nil,kind=s:client} m=3"},
		{`{ span.url.path = nil && kind = client }`, "004: [] 009{kind=s:client,url.path=s:nil} 00b{kind=s:client,url.path=s:nil} m=2"},
		// A number column's attribute compared with a literal of another type
		// is read as text, and takes the pool.
		{`{ span.http.status_code = "zzz" || span.env = "200" || kind = client }`, "004: [] 009{http.status_code=s:200,kind=s:client} 00a{kind=s:client} 00b{kind=s:client} m=3"},
	}},
}

// TestSearchCrossKeyFields_ChDB pins the values each matched span carries
// on /api/search from reference Tempo's pooled attribute iterator and its
// nil iterators (#4616). Each seed runs in a chDB session of its own,
// opened after the previous one closes.
func TestSearchCrossKeyFields_ChDB(t *testing.T) {
	for _, set := range crossKeyFieldSeeds {
		t.Run(set.name, func(t *testing.T) {
			c := chclienttest.NewChDB(t)
			c.Seed(t, eventLinkDDL)
			c.Seed(t, set.seed)
			mux := http.NewServeMux()
			tempo.New(c, schema.DefaultOTelTraces(), "v-test", nil).Mount(mux)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			for _, tc := range set.cases {
				t.Run("4616/"+tc.query, func(t *testing.T) {
					if got := renderSearchWindow(t, srv, tc.query, eventLinkWindowStart, eventLinkWindowEnd); got != tc.want {
						t.Errorf("got\n%s\nwant\n%s", got, tc.want)
					}
				})
			}
		})
	}
}

// crossKeyMaterializedSeed is crossKeySeed's trace `…01` in the materialized
// table (materializedSelectDDL), whose rpc.method has a column of its own.
const crossKeyMaterializedSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-13 12:00:00.000000001', 9), 'Unset', map('rpc.method', 'Root'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000002', 9), 'Unset', map('rpc.method', 'ChildA', 'peer', 'ChildA'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000003', 9), 'Unset', map('rpc.method', 'ChildB'), map('service.name', 'gateway'));`

// TestSearchCrossKeyFields_Materialized pins that the pooled and nil values
// answer the same with the materialized attribute columns routed as without
// them: a field read through its own column still takes the pool.
func TestSearchCrossKeyFields_Materialized(t *testing.T) {
	for _, materialized := range []bool{false, true} {
		t.Run(fmt.Sprintf("materialized=%t", materialized), func(t *testing.T) {
			srv := newMaterializedServer(t, materialized, crossKeyMaterializedSeed)
			for _, tc := range []struct{ query, want string }{
				{`{ span.peer = "ChildA" || span.rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
				{`{ span.rpc.method =~ "Child.*" || span.peer = "Root" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=2"},
				{`{ span.peer != nil || span.rpc.method = "Root" }`, "001: [] 001{rpc.method=s:Root} 002{peer=s:ChildA,rpc.method=s:ChildA} m=2"},
				{`{ span.peer = nil && kind = server }`, "001: [] 001{kind=s:server,peer=s:nil} m=1"},
				{`{ span.rpc.method = "Root" } > { span.peer = "ChildA" || span.rpc.method = "Nope" }`, "001: [] 002{peer=s:ChildA,rpc.method=s:ChildA} m=1"},
			} {
				t.Run("4616/"+tc.query, func(t *testing.T) {
					if got := renderSearchWindow(t, srv, tc.query, eventLinkWindowStart, eventLinkWindowEnd); got != tc.want {
						t.Errorf("got\n%s\nwant\n%s", got, tc.want)
					}
				})
			}
		})
	}
}
