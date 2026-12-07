//go:build chdb

// chDB-backed pins for an event or link attribute compared with a number or
// a boolean (#4623), on the Search RPC: the gRPC counterpart of api/tempo's
// TestSearchNestedAttributeTyped_ChDB.
package grpc_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// nestedTypedSeed is one trace `…e01` of three spans. Span `001` carries the
// span attribute {limit: 1000}, an event {code: 404, level: info} and a link
// {http_status: 200, relation: follows}; span `002` an event {code: 500,
// level: info} and a link {http_status: 900, relation: parent}; span `003`
// an event {flag: true} and no link. Every value is stored as text, as the
// OTel-CH exporter writes it; the int and bool values are the ones the
// exporter received typed.
const nestedTypedSeed = `CREATE TABLE otel_traces (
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
    ` + "`Events.Timestamp`" + ` Array(DateTime64(9)),
    ` + "`Events.Name`" + ` Array(LowCardinality(String)),
    ` + "`Events.Attributes`" + ` Array(Map(LowCardinality(String), String)),
    ` + "`Links.TraceId`" + ` Array(String),
    ` + "`Links.SpanId`" + ` Array(String),
    ` + "`Links.TraceState`" + ` Array(String),
    ` + "`Links.Attributes`" + ` Array(Map(LowCardinality(String), String))
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);
INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName, ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage, ScopeName, ScopeVersion,
    ` + "`Events.Timestamp`, `Events.Name`, `Events.Attributes`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`" + `) VALUES
    (toDateTime64('2026-05-01 11:00:00.000000001', 9), 'e0000000000000000000000000000e01', '0000000000000001', '',                 'root',  'Server', 'svc', map('service.name', 'svc'), map('limit', '1000'), 3000000, 'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000001', 9)], ['probe'], [map('code', '404', 'level', 'info')],
     ['f0000000000000000000000000000f01'], ['00000000000000f1'], [''], [map('http_status', '200', 'relation', 'follows')]),
    (toDateTime64('2026-05-01 11:00:00.000000002', 9), 'e0000000000000000000000000000e01', '0000000000000002', '0000000000000001', 'child', 'Client', 'svc', map('service.name', 'svc'), map(),                3000,    'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000002', 9)], ['probe'], [map('code', '500', 'level', 'info')],
     ['f0000000000000000000000000000f01'], ['00000000000000f2'], [''], [map('http_status', '900', 'relation', 'parent')]),
    (toDateTime64('2026-05-01 11:00:00.000000003', 9), 'e0000000000000000000000000000e01', '0000000000000003', '0000000000000001', 'other', 'Client', 'svc', map('service.name', 'svc'), map(),                3000,    'Unset', '', '', '',
     [toDateTime64('2026-05-01 11:00:00.000000003', 9)], ['probe'], [map('flag', 'true')],
     [], [], [], []);`

// nestedTypedCases are the comparisons with the spansets reference Tempo
// answers over nestedTypedSeed: Tempo compares values of one type only, so a
// text never equals or orders against a number or a boolean. A literal on the
// left keeps its operator in the fetch layer, which fetches the spans the
// filter then rejects.
var nestedTypedCases = []struct{ query, want string }{
	// #4623's rows.
	{`{ event.level = 1 }`, ""},
	{`{ event.level > 1 }`, ""},
	{`{ event.level = 1.5 }`, ""},
	{`{ link.relation = true }`, ""},
	// Every comparison operator against a number, attribute on the left. The
	// 1000 bound orders differently as text ("404" > "1000").
	{`{ event.code = 500 }`, "e01: [] 002"},
	{`{ event.code != 500 }`, "e01: [] 001"},
	{`{ event.code < 500 }`, "e01: [] 001"},
	{`{ event.code <= 404 }`, "e01: [] 001"},
	{`{ event.code > 404 }`, "e01: [] 002"},
	{`{ event.code >= 500 }`, "e01: [] 002"},
	{`{ event.code < 1000 }`, "e01: [] 001 002"},
	{`{ event.code > -1 }`, "e01: [] 001 002"},
	{`{ link.http_status > 500 }`, "e01: [] 002"},
	{`{ link.http_status <= 200 }`, "e01: [] 001"},
	// The literal on the left.
	{`{ 500 = event.code }`, "e01: [] 002"},
	{`{ 500 >= event.code }`, "e01: [] 002"},
	{`{ 500 < link.http_status }`, ""},
	// Against another attribute under an ordering operator both are numbers,
	// and a span without the other attribute matches nothing.
	{`{ event.code > span.limit }`, ""},
	{`{ event.code < span.limit }`, "e01: [] 001"},
	{`{ span.limit > event.code }`, "e01: [] 001"},
	// A boolean compares with the text the exporter stores for one; a value
	// that is not a boolean matches neither `=` nor `!=`.
	{`{ event.flag = true }`, "e01: [] 003"},
	{`{ true = event.flag }`, "e01: [] 003"},
	{`{ event.flag != false }`, "e01: [] 003"},
	{`{ event.flag != true }`, ""},
	{`{ link.relation != true }`, ""},
}

// TestSearchNestedAttributeTyped_GRPC pins the spansets the Search RPC
// streams for each comparison: reference Tempo's answer, never a failed
// stream.
func TestSearchNestedAttributeTyped_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, nestedTypedSeed)
	client, cleanup := dialChDBSearchServerSchema(t, c, schema.DefaultOTelTraces())
	t.Cleanup(cleanup)

	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range nestedTypedCases {
		t.Run(tc.query, func(t *testing.T) {
			stream, err := client.Search(context.Background(), &tempopb.SearchRequest{
				Query: tc.query,
				Limit: 20,
				//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
				Start: uint32(start.Unix()),
				//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
				End: uint32(end.Unix()),
			})
			if err != nil {
				t.Fatalf("open stream: %v", err)
			}
			byID := map[string]*tempopb.TraceSearchMetadata{}
			for {
				f, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("recv: %v", err)
				}
				for _, tr := range f.Traces {
					byID[tr.TraceID] = tr
				}
			}
			if got := renderStreamedSpansets(byID); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
