//go:build chdb

// chDB-backed pin for the `q` narrowing of the V2 tag-discovery RPCs: the
// gRPC counterpart of api/tempo's TestTagDiscoveryConditionGroups_ChDB.
package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// conditionGroupsSeed is two traces. Trace `…a1` (service checkout) is a
// root `GET /checkout` with children carrying child.index "0" and "1".
// Trace `…a2` (service payments) is a root `GET /payments` with a child
// carrying child.index "2".
const conditionGroupsSeed = `CREATE TABLE otel_traces (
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
    (toDateTime64('2026-05-01 11:00:00.000000001', 9), 'a0000000000000000000000000000aa1', '0000000000000001', '',                 'GET /checkout', 'Server',   'checkout', map('service.name', 'checkout'), map(),                    3000000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000002', 9), 'a0000000000000000000000000000aa1', '0000000000000002', '0000000000000001', 'charge',        'Client',   'checkout', map('service.name', 'checkout'), map('child.index', '0'), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:00.000000003', 9), 'a0000000000000000000000000000aa1', '0000000000000003', '0000000000000001', 'render',        'Internal', 'checkout', map('service.name', 'checkout'), map('child.index', '1'), 1000,    'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01.000000001', 9), 'a0000000000000000000000000000aa2', '0000000000000004', '',                 'GET /payments', 'Server',   'payments', map('service.name', 'payments'), map(),                    3000000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:01.000000002', 9), 'a0000000000000000000000000000aa2', '0000000000000005', '0000000000000004', 'settle',        'Client',   'payments', map('service.name', 'payments'), map('child.index', '2'), 1000,    'Unset', '', '', '');`

// TestTagDiscoveryConditionGroups_GRPC pins the values and span-scope names
// the V2 tag RPCs stream for a `q`: reference Tempo's answer, narrowed by
// the query's condition groups.
func TestTagDiscoveryConditionGroups_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, conditionGroupsSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)
	//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
	start, end := uint32(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC).Unix()), uint32(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC).Unix())

	valuesIn := func(t *testing.T, tag, q string, start, end uint32) (string, error) {
		t.Helper()
		stream, err := client.SearchTagValuesV2(context.Background(), &tempopb.SearchTagValuesRequest{TagName: tag, Query: q, Start: start, End: end})
		if err != nil {
			return "", err
		}
		var out []string
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			for _, v := range f.TagValues {
				out = append(out, v.Value)
			}
		}
		sort.Strings(out)
		return strings.Join(out, " "), nil
	}
	values := func(t *testing.T, tag, q string) (string, error) {
		t.Helper()
		return valuesIn(t, tag, q, start, end)
	}
	for _, tc := range []struct{ tag, q, want string }{
		{"span.child.index", `{ resource.service.name = "checkout" }`, "0 1"},
		{"span.child.index", `{ trace:rootName = "nonexistent" || true }`, ""},
		{"span.child.index", `{ trace:rootName = "GET /payments" }`, "2"},
		{"span.child.index", `{ resource.service.name = "payments" } | rate()`, "2"},
		{"span.child.index", `{ resource.service.name = "checkout" } >> { span.child.index = "0" }`, "0 1 2"},
		{"span.child.index", `{ !(resource.service.name = "checkout") }`, "0 1"},
		{"span.child.index", `{ span.child.index = "9" || resource.service.name = "payments" }`, "2 9"},
		{"span.child.index", `{ .service.name = "checkout" }`, "0 1 2"},
		{"span.child.index", `{ resource.service.name = "checkout" && span.x = `, "0 1"},
		{"span.child.index", `{ resource.service.name = "checkout" } | { span.x = }`, "0 1 2"},
		{"span.child.index", `{ span:id = "0000000000000002" }`, "0 1 2"},
	} {
		t.Run("values/"+tc.q, func(t *testing.T) {
			got, err := values(t, tc.tag, tc.q)
			if err != nil {
				t.Fatalf("SearchTagValuesV2: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	for _, tc := range []struct{ q, want string }{
		{`{ trace:rootName = "nonexistent" || true }`, ""},
		{`{ resource.service.name = "nonexistent" } | rate()`, ""},
	} {
		t.Run("names/"+tc.q, func(t *testing.T) {
			stream, err := client.SearchTagsV2(context.Background(), &tempopb.SearchTagsRequest{Scope: "span", Query: tc.q, Start: start, End: end})
			if err != nil {
				t.Fatalf("SearchTagsV2: %v", err)
			}
			var names []string
			for {
				f, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("recv: %v", err)
				}
				for _, s := range f.Scopes {
					if s.Name == "span" {
						names = append(names, s.Tags...)
					}
				}
			}
			sort.Strings(names)
			if got := strings.Join(names, " "); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	// A window holding no spans answers no value: reference Tempo answers a
	// literal, and fails an unscoped tag's lookup past the cap, only from a
	// block the request searches.
	t.Run("empty window", func(t *testing.T) {
		branches := make([]string, traceql.MaxConditionGroups/2+1)
		for i := range branches {
			branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
		}
		// A zero bound leaves its side open: the seed lies after the only
		// end bound, and before the only start bound.
		const emptyStart, emptyEnd = 1, 100
		const endBeforeSpans, startAfterSpans = 1777593600, 1777680000
		pastCap := "{ " + strings.Join(branches, " || ") + " }"
		for _, tc := range []struct {
			tag, q     string
			start, end uint32
		}{
			{"span.child.index", `{ span.child.index = "7" }`, emptyStart, emptyEnd},
			{"span.child.index", `{ span.child.index = "7" || resource.service.name = "payments" }`, emptyStart, emptyEnd},
			{".child.index", pastCap, emptyStart, emptyEnd},
			{"span.child.index", `{ span.child.index = "7" }`, 0, endBeforeSpans},
			{"span.child.index", `{ span.child.index = "7" }`, startAfterSpans, 0},
			{".child.index", pastCap, 0, endBeforeSpans},
			{".child.index", pastCap, startAfterSpans, 0},
		} {
			got, err := valuesIn(t, tc.tag, tc.q, tc.start, tc.end)
			if err != nil || got != "" {
				t.Errorf("%s over (%d, %d): values %q, %v; want none", tc.q, tc.start, tc.end, got, err)
			}
		}
		for _, q := range []string{`{ span.child.index = "7" }`, `{ span.child.index = "7" || resource.service.name = "nonexistent" }`} {
			got, err := values(t, "span.child.index", q)
			if err != nil || got != "7" {
				t.Errorf("%s over the seeded window: %q, %v; want the literal 7", q, got, err)
			}
		}
	})

	t.Run("cap", func(t *testing.T) {
		branches := make([]string, traceql.MaxConditionGroups+1)
		for i := range branches {
			branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
		}
		_, err := values(t, "span.child.index", "{ "+strings.Join(branches, " || ")+" }")
		var st interface{ GRPCStatus() *status.Status }
		if !errors.As(err, &st) || st.GRPCStatus().Code() != codes.InvalidArgument {
			t.Errorf("err %v, want InvalidArgument for a query past the condition-group cap", err)
		}
	})

	// An unscoped requested tag counts each group twice, once per scope,
	// and past the cap fails as reference Tempo's querier fails it: an
	// error its frontend answers with codes.Internal and the cap's message.
	t.Run("unscoped tag cap", func(t *testing.T) {
		for _, tc := range []struct {
			groups int
			ok     bool
		}{{traceql.MaxConditionGroups / 2, true}, {traceql.MaxConditionGroups/2 + 1, false}} {
			branches := make([]string, tc.groups)
			for i := range branches {
				branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
			}
			_, err := values(t, ".child.index", "{ "+strings.Join(branches, " || ")+" }")
			var st interface{ GRPCStatus() *status.Status }
			if tc.ok && err != nil {
				t.Errorf("%d groups: %v, want an answer", tc.groups, err)
			}
			if !tc.ok && (!errors.As(err, &st) || st.GRPCStatus().Code() != codes.Internal ||
				st.GRPCStatus().Message() != traceql.TooManyConditionGroupsError().Error()) {
				t.Errorf("%d groups: err %v, want Internal with the cap's message", tc.groups, err)
			}
		}
	})
}

// windowInsideTraceDDL is conditionGroupsSeed's table.
const windowInsideTraceDDL = `CREATE TABLE otel_traces (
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
`

// TestTagDiscoveryWindowInsideATrace_GRPC is the gRPC counterpart of
// api/tempo's TestTagDiscoveryWindowInsideATrace (#4682): over the window
// 11:02-11:03, which holds no span start, a literal and an unscoped tag's
// lookup past the condition-group cap answer as reference Tempo answers them
// from the block holding a trace the window overlaps — the literal, and
// codes.Internal with the cap's message — and a window between two traces
// holds none.
func TestTagDiscoveryWindowInsideATrace_GRPC(t *testing.T) {
	//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
	start, end := uint32(time.Date(2026, 5, 1, 11, 2, 0, 0, time.UTC).Unix()), uint32(time.Date(2026, 5, 1, 11, 3, 0, 0, time.UTC).Unix())
	const insideTrace = `INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-01 11:00:00', 9), 'f0000000000000000000000000000001', '0000000000000001', '',                 'root',  'Server', 'checkout', map('service.name', 'checkout'), map('child.index', '0'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:10:00', 9), 'f0000000000000000000000000000001', '0000000000000002', '0000000000000001', 'child', 'Client', 'checkout', map('service.name', 'checkout'), map('child.index', '1'), 1000, 'Unset', '', '', '');`
	const betweenTraces = `INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-01 11:00:00', 9), 'f0000000000000000000000000000001', '0000000000000001', '', 'root', 'Server', 'checkout', map('service.name', 'checkout'), map('child.index', '0'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:10:00', 9), 'f0000000000000000000000000000002', '0000000000000002', '', 'root', 'Server', 'checkout', map('service.name', 'checkout'), map('child.index', '1'), 1000, 'Unset', '', '', '');`
	branches := make([]string, traceql.MaxConditionGroups/2+1)
	for i := range branches {
		branches[i] = fmt.Sprintf(`span.a = "%d"`, i)
	}
	pastCap := "{ " + strings.Join(branches, " || ") + " }"
	for _, tc := range []struct {
		name, seed, tag, q string
		code               codes.Code
		want               string
	}{
		{"inside a trace", insideTrace, "span.child.index", `{ span.child.index = "7" }`, codes.OK, "7"},
		{"inside a trace", insideTrace, ".child.index", pastCap, codes.Internal, traceql.TooManyConditionGroupsError().Error()},
		{"between traces", betweenTraces, "span.child.index", `{ span.child.index = "7" }`, codes.OK, ""},
		{"between traces", betweenTraces, ".child.index", pastCap, codes.OK, ""},
	} {
		t.Run(tc.name+"/"+tc.tag, func(t *testing.T) {
			c := chclienttest.NewChDB(t)
			c.Seed(t, windowInsideTraceDDL+tc.seed)
			client, cleanup := dialChDBSearchServer(t, c)
			t.Cleanup(cleanup)
			stream, err := client.SearchTagValuesV2(context.Background(), &tempopb.SearchTagValuesRequest{TagName: tc.tag, Query: tc.q, Start: start, End: end})
			var values []string
			for err == nil {
				var f *tempopb.SearchTagValuesV2Response
				if f, err = stream.Recv(); err == nil {
					for _, v := range f.TagValues {
						values = append(values, v.Value)
					}
				}
			}
			if errors.Is(err, io.EOF) {
				err = nil
			}
			if got := status.Code(err); got != tc.code {
				t.Fatalf("code %v (err %v), want %v", got, err, tc.code)
			}
			if tc.code != codes.OK {
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err %v; want it to carry %q", err, tc.want)
				}
				return
			}
			sort.Strings(values)
			if got := strings.Join(values, " "); got != tc.want {
				t.Errorf("values %q, want %q", got, tc.want)
			}
		})
	}
}
