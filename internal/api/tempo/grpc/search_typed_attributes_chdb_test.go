//go:build chdb

// chDB-backed gRPC-transport counterpart of the tempo package's
// search_typed_attributes_chdb_test.go: the streaming Search RPC types each
// returned span, event or link attribute value as /api/search does, by what
// the query fixes about it (internal/traceql/search_envelope_kind.go). Each
// expectation is reference Tempo's answer over the same spans, except where
// a case says otherwise.
package grpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// typedAttributeSeed is the tempo package's typedAttributeSeed: one trace
// whose Server `…001` carries the int span attribute fetch.probe=1, the
// double ratio=0.75, the bool flag=true, the string http.method=GET and the int
// http.status_code=200, an
// event with the int code=404 and a link with the bool sampled=false and the
// int http_status=200, and whose Client `…002` carries ratio=0.25, an event
// with code=500 and a link with sampled=true and http_status=900.
const typedAttributeSeed = eventLinkDDL + `
INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-13 12:00:00.000000001', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'entry', 'Server', 'gateway', map('service.name', 'gateway'), map('fetch.probe', '1', 'ratio', '0.75', 'flag', 'true', 'http.method', 'GET', 'http.status_code', '200'), 3000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000101', 9)], ['probe'], [map('code', '404')],
        ['a1000000000000000000000000000001'], ['00000000000000b1'], [''], [map('sampled', 'false', 'http_status', '200')]),
    (toDateTime64('2026-05-13 12:00:00.000000002', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child', 'Client', 'gateway', map('service.name', 'gateway'), map('ratio', '0.25'), 1000, 'Unset', '', '', '',
        [toDateTime64('2026-05-13 12:00:00.000000102', 9)], ['probe'], [map('code', '500')],
        ['a2000000000000000000000000000002'], ['00000000000000b2'], [''], [map('sampled', 'true', 'http_status', '900')]);`

// typedAttributeCases are the tempo package's cases, with reference Tempo's
// answer over typedAttributeSeed.
var typedAttributeCases = []struct{ query, want string }{
	// A value a condition with an int, float or boolean literal loads holds
	// the literal's type: Tempo reads the condition from that typed column.
	{`{ event.code >= 500 }`, "001: [] 002{code=i:500} m=1"},
	{`{ 500 >= event.code }`, "001: [] 002{code=i:500} m=1"},
	{`{ event.code < 1000 }`, "001: [] 001{code=i:404} 002{code=i:500} m=2"},
	{`{ event.code != 500 }`, "001: [] 001{code=i:404} m=1"},
	{`{ event.code = 404 || event.code = 500 }`, "001: [] 001{code=i:404} 002{code=i:500} m=2"},
	{`{ link.sampled = true }`, "001: [] 002{sampled=b:true} m=1"},
	{`{ link.sampled != true }`, "001: [] 001{sampled=b:false} m=1"},
	{`{ link.http_status <= 200 }`, "001: [] 001{http_status=i:200} m=1"},
	{`{ span.fetch.probe = 1 }`, "001: [] 001{fetch.probe=i:1} m=1"},
	{`{ span.ratio > 0.5 }`, "001: [] 001{ratio=d:0.75} m=1"},
	{`{ span.flag = true }`, "001: [] 001{flag=b:true} m=1"},
	// An int literal outranks a float one the same text satisfies.
	{`{ span.fetch.probe = 1 || span.fetch.probe = 1.0 }`, "001: [] 001{fetch.probe=i:1} m=1"},
	// A literal types only a text written as a value of its type: the int
	// condition loads fetch.probe, and `!= true`, which the text "1" also
	// satisfies, does not make it a boolean.
	{`{ span.flag != true || span.fetch.probe = 1 }`, "001: [] 001{fetch.probe=i:1} m=1"},
	// A dedicated int column's own condition types the value it loads, even
	// when another condition pools the attribute.
	{`{ span.http.status_code = "zzz" || span.http.status_code = 200 }`, "001: [] 001{http.status_code=i:200} m=1"},
	// A string literal leaves the value a string.
	{`{ span.fetch.probe = "1" }`, "001: [] 001{fetch.probe=s:1} m=1"},
	// A field the query reads as a number is an int or a double by its text:
	// arithmetic, an aggregate's operand, an ordering comparison with another
	// field. An unscoped attribute is read as a number in both its scopes.
	{`{ (span.fetch.probe + 1) != nil }`, "001: [] 001{fetch.probe=i:1} m=1"},
	{`{ .fetch.probe + 1 > 1 }`, "001: [] 001{fetch.probe=i:1} m=1"},
	{`{ span.ratio * 2 > 1 }`, "001: [] 001{ratio=d:0.75} m=1"},
	{`{ } | max(span.ratio) > 0`, "001: [max(span.ratio)=d:0.75] 001{ratio=d:0.75} 002{ratio=d:0.25} m=2"},
	{`{ event.code > span.fetch.probe }`, "001: [] 001{code=i:404,fetch.probe=i:1} m=1"},
	// No condition fixes the type of a selected field, so it stays the
	// carrier's text. Reference Tempo answers the stored int, fetch.probe=i:1
	// (#4717).
	{`{ } | select(span.fetch.probe)`, "001: [] 001{fetch.probe=s:1} 002{} m=2"},
	// A read with no predicate of a dedicated column, span or resource, loads
	// "nil" on a span that lacks it (#4705); a value the column holds keeps
	// the column's type.
	{`{ kind = server } | select(span.http.method)`, "001: [] 001{http.method=s:GET,kind=s:server} m=1"},
	{`{ } | select(span.http.method)`, "001: [] 001{http.method=s:GET} 002{http.method=s:nil} m=2"},
	{`{ } | select(span.http.status_code)`, "001: [] 001{http.status_code=i:200} 002{http.status_code=s:nil} m=2"},
	{`{ } | select(resource.cluster)`, "001: [] 001{cluster=s:nil} 002{cluster=s:nil} m=2"},
	{`{ span.http.method = "GET" }`, "001: [] 001{http.method=s:GET} m=1"},
	{`{ } | by(span.http.method)`, "001: [by(span.http.method)=s:GET] 001{http.method=s:GET} m=1 | [by(span.http.method)=s:nil] 002{http.method=s:nil} m=1"},
}

// TestSearchTypedAttributes_GRPC pins the type of each returned field on
// the gRPC Search stream (#4605, #4705).
func TestSearchTypedAttributes_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, typedAttributeSeed)
	client, cleanup := dialChDBSearchServerSchema(t, c, schema.DefaultOTelTraces())
	t.Cleanup(cleanup)
	for _, tc := range typedAttributeCases {
		t.Run(tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if got := grpcRenderSearch(ctx, t, client, tc.query); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
