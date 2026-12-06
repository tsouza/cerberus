//go:build chdb

// chDB-backed gRPC-transport counterpart of the tempo package's
// search_structural_distinct_chdb_test.go: the streaming Search RPC returns
// each span of a structural operator once, as reference Tempo does, with
// `matched` counting distinct spans.
package grpc_test

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"

	"github.com/tsouza/cerberus/internal/chclienttest"
)

// grpcStructuralFanoutSeed mirrors package tempo_test's structuralFanoutSeed
// (unexported there, so redeclared here): one trace `…d01`, a root `…001`
// (root) with a child `…002` (mid) and a leaf `…006`; mid has three leaves
// `…003`-`…005`; leaf `…003` has a child `…007` (deep).
const grpcStructuralFanoutSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('d0000000000000000000000000000d01', '5000000000000001', '', 'root', 'Server', 9000, toDateTime64('2026-05-01 12:00:00.000000001', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000002', '5000000000000001', 'mid', 'Server', 5000, toDateTime64('2026-05-01 12:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000003', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000003', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000004', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000004', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000005', '5000000000000002', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000005', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000006', '5000000000000001', 'leaf', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000006', 9), 'Unset', map(), map('service.name', 'gw')),
    ('d0000000000000000000000000000d01', '5000000000000007', '5000000000000003', 'deep', 'Internal', 500, toDateTime64('2026-05-01 12:00:00.000000007', 9), 'Unset', map(), map('service.name', 'gw'));`

// grpcRenderSpanIdentities drives query over the streaming Search RPC and
// renders the answer one line per trace: each spanset as its span IDs (the
// last three hex digits, sorted, a repeated span repeated) and
// ` m=<matched>`, spansets sorted and joined by ` | `.
func grpcRenderSpanIdentities(ctx context.Context, t *testing.T, client tempopb.StreamingQuerierClient, query string) string {
	t.Helper()
	start := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC)
	stream, err := client.Search(ctx, &tempopb.SearchRequest{
		Query: query,
		Limit: 20,
		//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
		Start: uint32(start.Unix()),
		//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
		End:             uint32(end.Unix()),
		SpansPerSpanSet: 20,
	})
	if err != nil {
		t.Fatalf("open stream for query %q: %v", query, err)
	}
	var lines []string
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		for _, tr := range f.Traces {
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
	}
	return strings.Join(lines, "\n")
}

func TestSearchStructuralReturnsDistinctSpans_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, grpcBoundsTracesDDL+"\n"+grpcStructuralFanoutSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	// Reference Tempo's answer to each query over the seed.
	for _, tc := range []struct{ query, want string }{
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
	} {
		t.Run(tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if got := grpcRenderSpanIdentities(ctx, t, client, tc.query); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
