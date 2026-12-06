//go:build chdb

// chDB-backed gRPC-transport counterpart of the tempo package's
// search_by_absent_key_chdb_test.go: the streaming Search RPC groups a by()
// key on an attribute some spans do not carry as reference Tempo does, the
// spans without the attribute in a spanset of their own labelled "nil", apart
// from the spans whose value is "". Each query runs with materialization off
// and on: rpc.method and k8s.namespace.name are materialized keys, foo is not.
package grpc_test

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
	commonv1 "github.com/tsouza/cerberus/internal/thirdparty/tempopb/common/v1"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
)

// absentKeyDDL is the OTel-CH traces table with the default materialized
// attribute columns for rpc.method and k8s.namespace.name, each defaulting to
// its map's value, "" when the map lacks the key.
const absentKeyDDL = `CREATE TABLE otel_traces (
    TraceId String,
    SpanId String,
    ParentSpanId String,
    SpanName String,
    SpanKind LowCardinality(String),
    Duration Int64,
    Timestamp DateTime64(9),
    StatusCode LowCardinality(String),
    StatusMessage String,
    ScopeName String,
    ScopeVersion String,
    ServiceName LowCardinality(String) DEFAULT ResourceAttributes['service.name'],
    SpanAttributes Map(String, String),
    ResourceAttributes Map(String, String),
    ` + "`__cerberus_materialized_rpc.method`" + ` LowCardinality(String) DEFAULT SpanAttributes['rpc.method'],
    ` + "`__cerberus_materialized_k8s.namespace.name`" + ` LowCardinality(String) DEFAULT ResourceAttributes['k8s.namespace.name']
) ENGINE = MergeTree() ORDER BY (Timestamp);`

// absentKeySeed is one trace `…007`: a Server root `…001` whose foo,
// rpc.method and k8s.namespace.name are all the empty string, a Client child
// `…002` carrying none of them, and a Client child `…003` carrying foo=x,
// rpc.method=x and k8s.namespace.name=ns.
const absentKeySeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000007', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-13 12:00:00.000000001', 9), 'Unset', map('foo', '', 'rpc.method', ''), map('service.name', 'gateway', 'k8s.namespace.name', '')),
    ('c0000000000000000000000000000007', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('c0000000000000000000000000000007', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000003', 9), 'Unset', map('foo', 'x', 'rpc.method', 'x'), map('service.name', 'gateway', 'k8s.namespace.name', 'ns'));`

// grpcRenderGroups drives query over the streaming Search RPC and renders the
// answer as one line per trace: the trace ID, then each spanset as `[<by()
// attributes>] <span> … m=<matched>`, spansets sorted. It keeps only the
// spanset attributes a by() stage adds and the span IDs (their last three hex
// digits), the parts a by() key decides. A failed RPC renders as its code and
// message.
func grpcRenderGroups(ctx context.Context, t *testing.T, client tempopb.StreamingQuerierClient, query string) string {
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
				var byAttrs []*commonv1.KeyValue
				for _, kv := range ss.Attributes {
					if strings.HasPrefix(kv.Key, "by(") {
						byAttrs = append(byAttrs, kv)
					}
				}
				parts := []string{"[" + strings.Join(protoKeyValueTexts(byAttrs), ",") + "]"}
				for _, sp := range ss.Spans {
					parts = append(parts, sp.SpanID[max(0, len(sp.SpanID)-3):])
				}
				sets = append(sets, strings.Join(parts, " ")+fmt.Sprintf(" m=%d", ss.Matched))
			}
			sort.Strings(sets)
			lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
		}
	}
	return strings.Join(lines, "\n")
}

func TestSearchByAbsentAttributeKey_GRPC(t *testing.T) {
	multiple := fmt.Sprintf("%s %s", codes.Internal, traceql.SpansetOperationMultipleMessage)
	cases := []struct{ query, want string }{
		{`{ } | by(span.foo) | select(name)`, "007: [by(span.foo)=s:] 001 m=1 | [by(span.foo)=s:nil] 002 m=1 | [by(span.foo)=s:x] 003 m=1"},
		{`{ } | by(.foo) | select(name)`, "007: [by(.foo)=s:] 001 m=1 | [by(.foo)=s:nil] 002 m=1 | [by(.foo)=s:x] 003 m=1"},
		{
			`{ } | by(span.rpc.method) | select(name)`,
			"007: [by(span.rpc.method)=s:] 001 m=1 | [by(span.rpc.method)=s:nil] 002 m=1 | [by(span.rpc.method)=s:x] 003 m=1",
		},
		{
			`{ } | by(resource.k8s.namespace.name) | select(name)`,
			"007: [by(resource.k8s.namespace.name)=s:] 001 m=1 | [by(resource.k8s.namespace.name)=s:nil] 002 m=1 | " +
				"[by(resource.k8s.namespace.name)=s:ns] 003 m=1",
		},
		{
			`{ } | by(.k8s.namespace.name) | select(name)`,
			"007: [by(.k8s.namespace.name)=s:] 001 m=1 | [by(.k8s.namespace.name)=s:nil] 002 m=1 | [by(.k8s.namespace.name)=s:ns] 003 m=1",
		},
		{`{ } | by(instrumentation.foo) | select(name)`, "007: [by(instrumentation.foo)=s:nil] 001 002 003 m=3"},
		{`{ } | by(span.foo) | count() > 1`, ""},
		{`{ } | by(span.rpc.method) | count() > 1`, ""},
		{`({ name != "child-b" } | by(span.foo)) >> ({ })`, multiple},
		{`({ name != "child-b" } | by(span.rpc.method)) >> ({ })`, multiple},
	}
	for _, materialized := range []bool{false, true} {
		c := chclienttest.NewChDB(t)
		c.Seed(t, absentKeyDDL)
		c.Seed(t, absentKeySeed)
		s := schema.DefaultOTelTraces()
		if materialized {
			s.MaterializedSpanAttributeColumns = schema.DefaultMaterializedSpanAttributeColumns()
			s.MaterializedResourceAttributeColumns = schema.DefaultMaterializedResourceAttributeColumns()
		}
		client, cleanup := dialChDBSearchServerSchema(t, c, s)
		t.Cleanup(cleanup)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				if got := grpcRenderGroups(ctx, t, client, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}
