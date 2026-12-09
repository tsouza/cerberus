//go:build chdb

// chDB-backed gRPC-transport counterpart of the tempo package's
// search_arithmetic_keys_chdb_test.go: the streaming Search RPC answers a
// by() key over arithmetic as reference Tempo's BinaryOperation.execute
// (pkg/traceql/ast_execute.go) computes it span by span, with
// materialization off and on.
package grpc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
)

// arithmeticKeySeed is one trace `…007`: a Server root `…001` whose num is
// the integer 5, a Client child `…002` carrying no num, and a Client child
// `…003` whose num is the float 2.5. Their nested-set lefts are 1, 2 and 4.
const arithmeticKeySeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000007', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-13 12:00:00.000000001', 9), 'Unset', map('num', '5'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000007', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('c0000000000000000000000000000007', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-13 12:00:00.000000003', 9), 'Unset', map('num', '2.5'), map('service.name', 'gateway'));`

func TestSearchArithmeticGroupKeys_GRPC(t *testing.T) {
	divisionByZero := fmt.Sprintf("%s %s", codes.Internal, traceql.DivisionByZeroMessage)
	moduloByZero := fmt.Sprintf("%s %s", codes.Internal, traceql.ModuloByZeroMessage)
	cases := []struct{ issue, query, want string }{
		{
			"4692", `{ } | by(10 - nestedSetLeft) | select(name)`,
			"007: [by(10 - nestedSetLeft)=i:6] 003 m=1 | [by(10 - nestedSetLeft)=i:8] 002 m=1 | [by(10 - nestedSetLeft)=i:9] 001 m=1",
		},
		// nil / num is Tempo's false.
		{"4693", `{ } | by(instrumentation.x / span.num) | select(name)`, "007: [by(instrumentation.x / span.num)=b:false] 001 002 003 m=3"},
		// 2.5 * 2 is computed on the float path, a double; 5 * 2 on the
		// integer path.
		{"4694", `{ } | by(span.num * 2) | select(name)`, "007: [by(span.num * 2)=b:false] 002 m=1 | [by(span.num * 2)=d:5] 003 m=1 | [by(span.num * 2)=i:10] 001 m=1"},
		{"4694", `{ } | by(span.num / 0.5) | select(name)`, "007: [by(span.num / 0.5)=b:false] 002 m=1 | [by(span.num / 0.5)=d:10] 001 m=1 | [by(span.num / 0.5)=d:5] 003 m=1"},
		{"4698", `{ } | by(span.num / 0) | select(name)`, divisionByZero},
		{"4698", `{ span.num / 0 > 1 }`, divisionByZero},
		{"4698", `{ } | by(span.num / 0)`, divisionByZero},
		{"4698", `{ } | by(span.num % 0)`, moduloByZero},
		{"4698", `{ } | by(span.num / 0) | count() > 0`, divisionByZero},
	}
	for _, materialized := range []bool{false, true} {
		c := chclienttest.NewChDB(t)
		c.Seed(t, absentKeyDDL)
		c.Seed(t, arithmeticKeySeed)
		s := linklessTraces()
		if materialized {
			s.MaterializedSpanAttributeColumns = schema.DefaultMaterializedSpanAttributeColumns()
			s.MaterializedResourceAttributeColumns = schema.DefaultMaterializedResourceAttributeColumns()
		}
		client, cleanup := dialChDBSearchServerSchema(t, c, s)
		t.Cleanup(cleanup)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/#%s/%s", materialized, tc.issue, tc.query), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				if got := grpcRenderGroups(ctx, t, client, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}
