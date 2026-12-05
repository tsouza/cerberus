//go:build chdb

// chDB-backed gRPC-transport counterparts of the tempo package's
// search_stage_envelope_chdb_test.go: the streaming Search RPC must answer
// the stages after select() and by(), and spanset operations over such
// pipelines, as the HTTP /api/search handler does and as reference Tempo
// does — per-group spansets carrying their by() attribute, spans carrying
// their selected attributes, and errSpansetOperationMultiple as
// codes.Internal with Tempo's text.
package grpc_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
	commonv1 "github.com/tsouza/cerberus/internal/thirdparty/tempopb/common/v1"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/traceql"
)

// stageEnvelopeSeed is one trace: a Server root `…001` (rpc.method=Root,
// num=5) with two Client children, `…002` (ChildA, no num) and `…003`
// (ChildB, num=7). The reference ingests num as an int attribute.
const stageEnvelopeSeed = `CREATE TABLE otel_traces (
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
    (toDateTime64('2026-05-13 12:00:00', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'Root', 'num', '5'), 3000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:01', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildA'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:02', 9), 'c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildB', 'num', '7'), 1000, 'Unset', '', '', '');`

// grpcRenderSearch drives query over the streaming Search RPC and renders
// the answer as the tempo package's renderSearch renders the HTTP one: one
// line per trace, each spanset as `[<spanset attributes>]
// <span>{<span attributes>} … m=<matched>`, spansets sorted, span IDs their
// last three hex digits. A failed RPC renders as its code and message.
func grpcRenderSearch(ctx context.Context, t *testing.T, client tempopb.StreamingQuerierClient, query string) string {
	t.Helper()
	start := time.Date(2026, 5, 13, 11, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 13, 13, 0, 0, 0, time.UTC)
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
			st := status.Convert(err)
			return fmt.Sprintf("%s %s", st.Code(), st.Message())
		}
		for _, tr := range f.Traces {
			var sets []string
			for _, ss := range tr.SpanSets {
				parts := []string{"[" + strings.Join(protoKeyValueTexts(ss.Attributes), ",") + "]"}
				for _, sp := range ss.Spans {
					id := sp.SpanID[max(0, len(sp.SpanID)-3):]
					if sp.Name != "" {
						id += "(" + sp.Name + ")"
					}
					parts = append(parts, id+"{"+renderProtoKeyValues(sp.Attributes)+"}")
				}
				sets = append(sets, strings.Join(parts, " ")+fmt.Sprintf(" m=%d", ss.Matched))
			}
			sort.Strings(sets)
			lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
		}
	}
	return strings.Join(lines, "\n")
}

// renderProtoKeyValues renders OTLP attributes as `key=<type>:<value>`,
// sorted (reference Tempo's span attribute order is its map's, unspecified).
func renderProtoKeyValues(kvs []*commonv1.KeyValue) string {
	out := protoKeyValueTexts(kvs)
	slices.Sort(out)
	return strings.Join(out, ",")
}

// protoKeyValueTexts renders OTLP attributes as `key=<type>:<value>`, in
// their order: a spanset's attributes follow its pipeline's by() stages.
func protoKeyValueTexts(kvs []*commonv1.KeyValue) []string {
	out := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		switch v := kv.GetValue().GetValue().(type) {
		case *commonv1.AnyValue_StringValue:
			out = append(out, kv.Key+"=s:"+v.StringValue)
		case *commonv1.AnyValue_BoolValue:
			out = append(out, fmt.Sprintf("%s=b:%t", kv.Key, v.BoolValue))
		case *commonv1.AnyValue_IntValue:
			out = append(out, fmt.Sprintf("%s=i:%d", kv.Key, v.IntValue))
		case *commonv1.AnyValue_DoubleValue:
			out = append(out, fmt.Sprintf("%s=d:%g", kv.Key, v.DoubleValue))
		default:
			out = append(out, kv.Key+"=?")
		}
	}
	return out
}

func TestSearchStagesAfterSelectAndBy_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, stageEnvelopeSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	multiple := fmt.Sprintf("%s %s", codes.Internal, traceql.SpansetOperationMultipleMessage)
	for _, tc := range []struct {
		issue, query, want string
	}{
		{
			"4386", `{ } | by(span.rpc.method) | select(span.rpc.method)`,
			"001: [by(span.rpc.method)=s:ChildA] 002{rpc.method=s:ChildA} m=1 | " +
				"[by(span.rpc.method)=s:ChildB] 003{rpc.method=s:ChildB} m=1 | " +
				"[by(span.rpc.method)=s:Root] 001{rpc.method=s:Root} m=1",
		},
		{
			"4386", `{ } | by(kind = server) | select(span.rpc.method)`,
			"001: [by(kind = server)=b:false] 002{rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=2 | " +
				"[by(kind = server)=b:true] 001{rpc.method=s:Root} m=1",
		},
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client } > { kind = client })`,
			"001: [] 001{rpc.method=s:Root} m=1",
		},
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client })`,
			"001: [] 001{rpc.method=s:Root} 002{rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=3",
		},
		{"4335", `({ } | by(rootName)) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4335", `({ } | by(resource.service.name)) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4335", `({ } | coalesce()) || ({ kind = server })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4335", `({ } | count() > 0) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4377", `({ } | by(name)) >> ({ })`, multiple},
		{"4377", `({ kind = server } | coalesce()) > ({ kind = client } | by(name))`, multiple},
		{"4377", `({ } | by(name) | coalesce()) >> ({ })`, "001: [] 002(child-a){} 003(child-b){} m=2"},
		// by() keys evaluated span by span as Tempo does: a comparison over
		// the absent num is false, arithmetic keeps its number type, a NOT
		// negates, and the attributes follow the by() stages in order.
		{
			"4386", `{ } | by(span.num > 1) | select(name)`,
			"001: [by(span.num > 1)=b:false] 002(child-a){} m=1 | [by(span.num > 1)=b:true] 001(root){} 003(child-b){} m=2",
		},
		{
			"4386", `{ } | by(span.num + 1) | select(name)`,
			"001: [by(span.num + 1)=b:false] 002(child-a){} m=1 | [by(span.num + 1)=i:6] 001(root){} m=1 | [by(span.num + 1)=i:8] 003(child-b){} m=1",
		},
		{
			"4386", `{ } | by(!(span.rpc.method = "Root")) | select(name)`,
			"001: [by(!(span.rpc.method = `Root`))=b:false] 001(root){} m=1 | " +
				"[by(!(span.rpc.method = `Root`))=b:true] 002(child-a){} 003(child-b){} m=2",
		},
		{
			"4386", `{ } | by(span.rpc.method) | by(kind) | select(name)`,
			"001: [by(span.rpc.method)=s:ChildA,by(kind)=s:client] 002(child-a){} m=1 | " +
				"[by(span.rpc.method)=s:ChildB,by(kind)=s:client] 003(child-b){} m=1 | " +
				"[by(span.rpc.method)=s:Root,by(kind)=s:server] 001(root){} m=1",
		},
		{"4386", `{ } | by(duration) | select(name)`, "001: [by(duration)=s:1µs] 002(child-a){} 003(child-b){} m=2 | [by(duration)=s:3µs] 001(root){} m=1"},
		{
			"4386", `{ } | by(duration * 2) | select(name)`,
			"001: [by(duration * 2)=d:2000] 002(child-a){} 003(child-b){} m=2 | [by(duration * 2)=d:6000] 001(root){} m=1",
		},
		{"4386", `{ } | by(nestedSetLeft / 0.0) | select(name)`, "001: [by(nestedSetLeft / 0.0)=d:+Inf] 001(root){} 002(child-a){} 003(child-b){} m=3"},
		{
			"4386", `{ } | by(span.num % 2) | select(name)`,
			"001: [by(span.num % 2)=b:false] 002(child-a){} m=1 | [by(span.num % 2)=i:1] 001(root){} 003(child-b){} m=2",
		},
		{"4377", `({ } | by(span.num > 1)) >> ({ })`, multiple},
		{"4377", `({ kind = client } | by(span.num + 1)) >> ({ })`, multiple},
	} {
		t.Run(tc.issue+"/"+tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if got := grpcRenderSearch(ctx, t, client, tc.query); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
