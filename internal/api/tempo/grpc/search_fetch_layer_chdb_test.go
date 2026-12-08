//go:build chdb

// chDB-backed pin for the spans reference Tempo's fetch layer hands its
// engine, on the Search RPC: the gRPC counterpart of api/tempo's
// TestSearchFetchLayer_ChDB.
package grpc_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// fetchLayerSeed is two traces. Trace `…c01` (service checkout) is a root
// Server span `001` with a Client child `002` in error (child.index "0") and
// an Internal child `003` (child.index "3"). Trace `…c02` (service payments)
// is a root Server span `004` with a Client child `005` (child.index "1") and
// a Server child `006` in error (child.index "2").
const fetchLayerSeed = `CREATE TABLE otel_traces (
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
    ScopeVersion String
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);
INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-01 11:00:00.000000001', 9), 'c0000000000000000000000000000c01', '0000000000000001', '',                 'GET /checkout', 'Server',   'checkout', map('service.name', 'checkout'), map(),                    3000000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000002', 9), 'c0000000000000000000000000000c01', '0000000000000002', '0000000000000001', 'charge',        'Client',   'checkout', map('service.name', 'checkout'), map('child.index', '0'), 1000,    'Error', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000003', 9), 'c0000000000000000000000000000c01', '0000000000000003', '0000000000000001', 'render',        'Internal', 'checkout', map('service.name', 'checkout'), map('child.index', '3'), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01.000000001', 9), 'c0000000000000000000000000000c02', '0000000000000004', '',                 'GET /payments', 'Server',   'payments', map('service.name', 'payments'), map(),                    3000000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01.000000002', 9), 'c0000000000000000000000000000c02', '0000000000000005', '0000000000000004', 'lookup',        'Client',   'payments', map('service.name', 'payments'), map('child.index', '1'), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01.000000003', 9), 'c0000000000000000000000000000c02', '0000000000000006', '0000000000000004', 'settle',        'Server',   'payments', map('service.name', 'payments'), map('child.index', '2'), 1000,    'Error', '', '', '');`

// TestSearchFetchLayer_GRPC pins the spansets the Search RPC streams for
// the shapes of #4311, #4402 and #4406: reference Tempo's answer, each
// filter evaluated only over the spans its fetch layer returns.
func TestSearchFetchLayer_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, fetchLayerSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ query, want string }{
		{`{ !(name = resource.service.name) }`, "c01: [] 001 002 003\nc02: [] 004 005 006"},
		{`{ !(rootName = name) }`, "c01: [] 002 003\nc02: [] 005 006"},
		{`{ !(name = "GET /checkout") }`, ""},
		{`{ resource.service.name = "checkout" && !(kind = server) }`, ""},
		{`{ kind = client && !(status = error) }`, ""},
		{`{ (kind = server && status = error) || true }`, "c01: [] 001 002\nc02: [] 004 006"},
		{`{ (kind = server && status = error) || !("a" = "b") }`, "c01: [] 001 002\nc02: [] 004 006"},
		{`{ !(kind = client) || true }`, "c01: [] 002\nc02: [] 005"},
		{`{ resource.service.name = "checkout" || !("test" = "other") } && { kind = server }`, "c01: [] 001 002 003\nc02: [] 004 006"},
		{`{ traceDuration > 1000s || !("a" = "b") }`, "c01: [] 001 002 003\nc02: [] 004 005 006"},
		{`{ true || (kind = server && status = error) }`, "c02: [] 006"},
		{`{ "2" < span.child.index || true }`, "c01: [] 002\nc02: [] 005"},
		{`{ "2" < span.child.index }`, ""},
		{`{ span.child.index > "2" }`, "c01: [] 003"},
	} {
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
