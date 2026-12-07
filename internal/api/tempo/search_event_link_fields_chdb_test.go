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
