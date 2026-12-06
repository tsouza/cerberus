//go:build chdb

// chDB-backed pin for a TraceQL metrics query on the Search RPC: the gRPC
// counterpart of api/tempo's
// TestSearchMetricsQueryAnswersTheSpansetPipeline_ChDB. Reference Tempo's
// Engine.ExecuteSearch evaluates only the query's spanset pipeline, so the
// stream carries the spansets of the first stage.
package grpc_test

import (
	"context"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// metricsQuerySeed is two traces. Trace `…e01` (3ms) is a root `001` with
// children `002` (named "b") and `003` (named "c"), each 1µs long. Trace
// `…e02` is one 500µs root span `004`.
const metricsQuerySeed = `CREATE TABLE otel_traces (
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
    (toDateTime64('2026-05-01 11:00:00.000000001', 9), 'e0000000000000000000000000000e01', '0000000000000001', '',                 'root', 'Server', 'gateway', map('service.name', 'gateway'), map(), 3000000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000002', 9), 'e0000000000000000000000000000e01', '0000000000000002', '0000000000000001', 'b',    'Client', 'gateway', map('service.name', 'gateway'), map(), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000003', 9), 'e0000000000000000000000000000e01', '0000000000000003', '0000000000000001', 'c',    'Client', 'gateway', map('service.name', 'gateway'), map(), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01', 9),           'e0000000000000000000000000000e02', '0000000000000004', '',                 'solo', 'Server', 'gateway', map('service.name', 'gateway'), map(), 500000,  'Unset', '', '', '');`

// TestSearchMetricsQueryAnswersTheSpansetPipeline_GRPC pins the spansets
// the Search RPC streams for a metrics query: reference Tempo's answer, the
// spansets of the query's spanset pipeline alone.
func TestSearchMetricsQueryAnswersTheSpansetPipeline_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, metricsQuerySeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ query, want string }{
		// The root spans: their name is their trace's root name.
		{`{ rootName = name } | count_over_time()`, "e01: [] 001\ne02: [] 004"},
		// Every span.
		{`{ } | count_over_time()`, "e01: [] 001 002 003\ne02: [] 004"},
		{`{ } | rate() by (name)`, "e01: [] 001 002 003\ne02: [] 004"},
		{`{ } | compare({ rootName = name })`, "e01: [] 001 002 003\ne02: [] 004"},
		// The spans shorter than their trace: `e01`'s children. `e02`'s one
		// span lasts as long as its trace.
		{`{ traceDuration > duration } | count_over_time()`, "e01: [] 002 003"},
		{`{ name = "b" || name = "c" } | count_over_time()`, "e01: [] 002 003"},
		// No span is named "q", so no spanset reaches the aggregate.
		{`{ name = "q" } | count() > 1 | count_over_time()`, ""},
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

// renderStreamedSpansets renders each trace's spansets as
// `<trace>: [<spanset attribute keys>] <span> …`, the spansets in sorted
// order and each trace and span as the last three hex digits of its ID.
func renderStreamedSpansets(byID map[string]*tempopb.TraceSearchMetadata) string {
	lines := make([]string, 0, len(byID))
	for id, tr := range byID {
		sets := make([]string, 0, len(tr.SpanSets))
		for _, ss := range tr.SpanSets {
			keys := make([]string, 0, len(ss.Attributes))
			for _, kv := range ss.Attributes {
				keys = append(keys, kv.Key)
			}
			parts := []string{"[" + strings.Join(keys, ",") + "]"}
			for _, sp := range ss.Spans {
				parts = append(parts, sp.SpanID[len(sp.SpanID)-3:])
			}
			sort.Strings(parts[1:])
			sets = append(sets, strings.Join(parts, " "))
		}
		sort.Strings(sets)
		lines = append(lines, id[len(id)-3:]+": "+strings.Join(sets, " | "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
