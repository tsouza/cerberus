//go:build chdb

// chDB-backed gRPC-transport counterparts of the tempo package's
// search_stage_envelope_chdb_test.go: the streaming Search RPC must answer
// the stages after select() and by(), spanset aggregates, and spanset
// operations over such pipelines, as the HTTP /api/search handler does and
// as reference Tempo does — per-group spansets carrying their by() and
// aggregate attributes, the spansets of a search whose last stage collapses
// its spans, spans carrying every field the fetch layer loaded for them, and
// errSpansetOperationMultiple as codes.Internal with Tempo's text. A span
// attribute the query does not type renders as a string where the reference
// ingests an int (#4717).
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
const stageEnvelopeSeed = stageEnvelopeDDL + `
INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-13 12:00:00', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'Root', 'num', '5'), 3000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:01', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildA'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:02', 9), 'c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 'gateway', map('service.name', 'gateway'), map('rpc.method', 'ChildB', 'num', '7'), 1000, 'Unset', '', '', '');`

// groupedEnvelopeSeed is two traces. `…001`: a Server root `…001` and Client
// children `…002`, `…003`, all with trace.index=2, child.index 0 / 2 / 3, and
// custom_tag checkout / checkout / cart. `…002`: a lone Server span `…004`,
// earlier, with custom_tag cart, child.index 0, trace.index 0, in another
// service. The reference ingests both indexes as int attributes.
const groupedEnvelopeSeed = stageEnvelopeDDL + `
INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-13 12:00:00', 9), 'c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 'gateway', map('service.name', 'gateway'), map('custom_tag', 'checkout', 'child.index', '0', 'trace.index', '2'), 3000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:01', 9), 'c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 'gateway', map('service.name', 'gateway'), map('custom_tag', 'checkout', 'child.index', '2', 'trace.index', '2'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:02', 9), 'c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 'gateway', map('service.name', 'gateway'), map('custom_tag', 'cart', 'child.index', '3', 'trace.index', '2'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 11:30:00', 9), 'c0000000000000000000000000000002', '3000000000000004', '', 'solo', 'Server', 'other', map('service.name', 'other'), map('custom_tag', 'cart', 'child.index', '0', 'trace.index', '0'), 2000, 'Unset', '', '', '');`

// stageEnvelopeDDL is the OTel-ClickHouse spans table the seeds fill.
const stageEnvelopeDDL = `CREATE TABLE otel_traces (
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
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId);`

// grpcRenderSearch drives query over the streaming Search RPC and renders
// the answer as the tempo package's renderSearch renders the HTTP one: one
// line per trace, each spanset as `[<spanset attributes>]
// <span>{<span attributes>} … m=<matched>`, spansets sorted, span IDs their
// last three hex digits. A failed RPC renders as its code and message.
func grpcRenderSearch(ctx context.Context, t *testing.T, client tempopb.StreamingQuerierClient, query string) string {
	t.Helper()
	return grpcRenderSearchWindow(ctx, t, client, query,
		time.Date(2026, 5, 13, 11, 0, 0, 0, time.UTC), time.Date(2026, 5, 13, 13, 0, 0, 0, time.UTC))
}

// grpcRenderSearchWindow is grpcRenderSearch over the request window
// [start, end].
func grpcRenderSearchWindow(ctx context.Context, t *testing.T, client tempopb.StreamingQuerierClient, query string, start, end time.Time) string {
	t.Helper()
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
				"[by(kind = server)=b:true] 001{kind=s:server,rpc.method=s:Root} m=1",
		},
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client } > { kind = client })`,
			"001: [] 001{kind=s:server,rpc.method=s:Root} m=1",
		},
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client })`,
			"001: [] 001{kind=s:server,rpc.method=s:Root} 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=3",
		},
		{"4335", `({ } | by(rootName)) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4335", `({ } | by(resource.service.name)) && ({ })`, "001: [] 001{service.name=s:gateway} 002{service.name=s:gateway} 003{service.name=s:gateway} m=3"},
		{"4335", `({ } | coalesce()) || ({ kind = server })`, "001: [] 001{kind=s:server} 002{} 003{} m=3"},
		{"4335", `({ } | count() > 0) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4377", `({ } | by(name)) >> ({ })`, multiple},
		{"4377", `({ kind = server } | coalesce()) > ({ kind = client } | by(name))`, multiple},
		{"4377", `({ } | by(name) | coalesce()) >> ({ })`, "001: [] 002(child-a){} 003(child-b){} m=2"},
		// by() keys evaluated span by span as Tempo does: a comparison over
		// the absent num is false, arithmetic keeps its number type, a NOT
		// negates, and the attributes follow the by() stages in order.
		{
			"4386", `{ } | by(span.num > 1) | select(name)`,
			"001: [by(span.num > 1)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num > 1)=b:true] 001(root){num=s:5} 003(child-b){num=s:7} m=2",
		},
		{
			"4386", `{ } | by(span.num + 1) | select(name)`,
			"001: [by(span.num + 1)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num + 1)=i:6] 001(root){num=s:5} m=1 | " +
				"[by(span.num + 1)=i:8] 003(child-b){num=s:7} m=1",
		},
		{
			"4386", `{ } | by(!(span.rpc.method = "Root")) | select(name)`,
			"001: [by(!(span.rpc.method = `Root`))=b:false] 001(root){rpc.method=s:Root} m=1 | " +
				"[by(!(span.rpc.method = `Root`))=b:true] 002(child-a){} 003(child-b){} m=2",
		},
		{
			"4386", `{ } | by(span.rpc.method) | by(kind) | select(name)`,
			"001: [by(span.rpc.method)=s:ChildA,by(kind)=s:client] 002(child-a){kind=s:client,rpc.method=s:ChildA} m=1 | " +
				"[by(span.rpc.method)=s:ChildB,by(kind)=s:client] 003(child-b){kind=s:client,rpc.method=s:ChildB} m=1 | " +
				"[by(span.rpc.method)=s:Root,by(kind)=s:server] 001(root){kind=s:server,rpc.method=s:Root} m=1",
		},
		{"4386", `{ } | by(duration) | select(name)`, "001: [by(duration)=s:1µs] 002(child-a){} 003(child-b){} m=2 | " +
			"[by(duration)=s:3µs] 001(root){} m=1"},
		{
			"4386", `{ } | by(duration * 2) | select(name)`,
			"001: [by(duration * 2)=d:2000] 002(child-a){} 003(child-b){} m=2 | " +
				"[by(duration * 2)=d:6000] 001(root){} m=1",
		},
		{"4386", `{ } | by(nestedSetLeft / 0.0) | select(name)`, "001: [by(nestedSetLeft / 0.0)=d:+Inf] 001(root){nestedSetLeft=i:1} 002(child-a){nestedSetLeft=i:2} 003(child-b){nestedSetLeft=i:4} m=3"},
		{
			"4386", `{ } | by(span.num % 2) | select(name)`,
			"001: [by(span.num % 2)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num % 2)=i:1] 001(root){num=s:5} 003(child-b){num=s:7} m=2",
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

// TestSearchSpanAttributes_GRPC pins the fields each matched span carries
// (#4388, #4387), the spansets of a search whose last stage collapses its
// spans (#4316) and the attributes a spanset aggregate gives its spansets
// (#4573) over stageEnvelopeSeed.
func TestSearchSpanAttributes_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, stageEnvelopeSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	for _, tc := range []struct {
		issue, query, want string
	}{
		{"4388", `{ kind = client }`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4388", `{ kind = client } | select(span.rpc.method)`, "001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2"},
		{"4388", `{ span.rpc.method = "ChildA" || kind = server }`, "001: [] 001{kind=s:server} 002{rpc.method=s:ChildA} m=2"},
		{"4388", `{ name = "child-a" || kind = server }`, "001: [] 001{kind=s:server} 002(child-a){} m=2"},
		{"4388", `{ kind = server } > { kind = client }`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4387", `{ kind = client } | select(.rpc.method)`, "001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2"},
		{"4387", `{ kind = server } | select(.service.name)`, "001: [] 001{kind=s:server,service.name=s:gateway} m=1"},
		{"4316", `{ kind = server } | by(name)`, "001: [by(name)=s:root] 001(root){kind=s:server} m=1"},
		{"4316", `{ kind = server } | count() > 0`, "001: [count()=i:1] 001{kind=s:server} m=1"},
		{"4316", `{ } | count() > 1`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{"4316", `{ kind = client } | coalesce()`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4573", `{ } | count() > 1 | select(name)`, "001: [count()=i:3] 001(root){} 002(child-a){} 003(child-b){} m=3"},
		{"4573", `{ } | by(name) | count() > 0 | select(name)`, "001: [by(name)=s:child-a,count()=i:1] 002(child-a){} m=1 | " +
			"[by(name)=s:child-b,count()=i:1] 003(child-b){} m=1 | " +
			"[by(name)=s:root,count()=i:1] 001(root){} m=1"},
		{"4573", `{ } | avg(duration) > 0 | select(name)`, "001: [avg(duration)=s:1.666µs] 001(root){} 002(child-a){} 003(child-b){} m=3"},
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

// TestSearchEnvelopeAggregates_GRPC pins the field aggregates after
// coalesce() or another field aggregate (#4407) and the aggregate attributes
// in stage order (#4573) over groupedEnvelopeSeed.
func TestSearchEnvelopeAggregates_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, groupedEnvelopeSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	for _, tc := range []struct {
		issue, query, want string
	}{
		{"4407", `{ } | coalesce() | max(span.trace.index) > 1`, "001: [max(span.trace.index)=i:2] 001{trace.index=s:2} 002{trace.index=s:2} 003{trace.index=s:2} m=3"},
		{"4407", `{ } | max(span.trace.index) > 0 | max(span.trace.index) > 0`, "001: [max(span.trace.index)=i:2,max(span.trace.index)=i:2] 001{trace.index=s:2} 002{trace.index=s:2} 003{trace.index=s:2} m=3"},
		{"4407", `{ } >> { } | max(span.child.index) > 0 | max(span.child.index) > 0`, "001: [max(span.child.index)=i:3,max(span.child.index)=i:3] 002{child.index=s:2} 003{child.index=s:3} m=2"},
		{"4407", `{ } | count() > 0 | max(span.trace.index) > 0`, "001: [count()=i:3,max(span.trace.index)=i:2] 001{trace.index=s:2} 002{trace.index=s:2} 003{trace.index=s:2} m=3"},
		{"4316", `{ } | by(name) | count() > 0`, "001: [by(name)=s:child-a,count()=i:1] 002(child-a){} m=1 | " +
			"[by(name)=s:child-b,count()=i:1] 003(child-b){} m=1 | " +
			"[by(name)=s:root,count()=i:1] 001(root){} m=1\n" +
			"002: [by(name)=s:solo,count()=i:1] 004(solo){} m=1"},
		{"4573", `{ } | count() > 0 | by(span.custom_tag) | count() > 1`, "001: [count()=i:3,by(span.custom_tag)=s:checkout,count()=i:2] 001{custom_tag=s:checkout} 002{custom_tag=s:checkout} m=2"},
		{"4573", `{ } | avg(span.child.index) > 0`, "001: [avg(span.child.index)=d:1.6666666666666667] 001{child.index=s:0} 002{child.index=s:2} 003{child.index=s:3} m=3"},
		{"4573", `{ } | by(span.custom_tag) | avg(duration) > 0`, "001: [by(span.custom_tag)=s:cart,avg(duration)=s:1µs] 003{custom_tag=s:cart} m=1 | " +
			"[by(span.custom_tag)=s:checkout,avg(duration)=s:2µs] 001{custom_tag=s:checkout} 002{custom_tag=s:checkout} m=2\n" +
			"002: [by(span.custom_tag)=s:cart,avg(duration)=s:2µs] 004{custom_tag=s:cart} m=1"},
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
