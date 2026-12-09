package grpc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// tempoDefaultSizeCapMessage is reference Tempo's refusal text at its default
// max_query_expression_size_bytes (131072). Its query frontend's streaming
// handlers encode the bad request the validator returns as
// codes.InvalidArgument carrying this text (combiner.erroredResponse).
const tempoDefaultSizeCapMessage = "TraceQL expression exceeds the configured maximum size of 131072 bytes, " +
	"reduce the query expression size or contact your system administrator"

// paddedMetricsQuery returns a well-formed TraceQL metrics query exactly n
// bytes long, so its length alone decides whether the cap refuses it.
func paddedMetricsQuery(t *testing.T, n int) string {
	t.Helper()
	const head, tail = `{ .pad = "`, `" } | rate()`
	pad := n - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("paddedMetricsQuery(%d): shorter than the query's fixed text", n)
	}
	q := head + strings.Repeat("x", pad) + tail
	if len(q) != n {
		t.Fatalf("paddedMetricsQuery(%d) built %d bytes", n, len(q))
	}
	return q
}

// parsingRPCs are the streaming RPCs whose query reference Tempo's frontend
// pipelines validate and parse: Search, MetricsQueryRange and
// MetricsQueryInstant. Each call returns the frames the stream answered.
var parsingRPCs = []struct {
	name string
	call func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) (any, error)
}{
	{"Search", func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) (any, error) {
		stream, err := c.Search(ctx, &tempopb.SearchRequest{Query: query})
		if err != nil {
			return nil, err
		}
		return recvAll[tempopb.SearchResponse](t, stream)
	}},
	{"MetricsQueryRange", func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) (any, error) {
		stream, err := c.MetricsQueryRange(ctx, &tempopb.QueryRangeRequest{
			Query: query, Start: metricsFixtureStartNs, End: metricsFixtureEndNs, Step: metricsFixtureStepNs,
		})
		if err != nil {
			return nil, err
		}
		return recvAll[tempopb.QueryRangeResponse](t, stream)
	}},
	{"MetricsQueryInstant", func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) (any, error) {
		stream, err := c.MetricsQueryInstant(ctx, &tempopb.QueryInstantRequest{
			Query: query, Start: metricsFixtureStartNs, End: metricsFixtureEndNs,
		})
		if err != nil {
			return nil, err
		}
		return recvAll[tempopb.QueryInstantResponse](t, stream)
	}},
}

// TestQueryExpressionSizeCapOverGRPC pins reference Tempo's query-size cap on
// the streaming RPCs whose frontend pipelines carry its query validator —
// Search, MetricsQueryRange and MetricsQueryInstant: a query one byte longer
// than 128 KiB ends the stream with codes.InvalidArgument and Tempo's
// message, and a query of exactly 128 KiB is answered.
func TestQueryExpressionSizeCapOverGRPC(t *testing.T) {
	t.Parallel()

	maxBytes := schema.DefaultMaxQueryExpressionSizeBytes
	for _, rpc := range parsingRPCs {
		t.Run(rpc.name, func(t *testing.T) {
			t.Parallel()
			client, cleanup := newMetricsTestServer(t, &metricsFakeQuerier{})
			t.Cleanup(cleanup)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)

			_, err := rpc.call(ctx, t, client, paddedMetricsQuery(t, maxBytes+1))
			st, ok := status.FromError(err)
			if err == nil || !ok || st.Code() != codes.InvalidArgument || st.Message() != tempoDefaultSizeCapMessage {
				t.Errorf("128 KiB + 1 byte: got %v; want %s %q", err, codes.InvalidArgument, tempoDefaultSizeCapMessage)
			}
			if _, err := rpc.call(ctx, t, client, paddedMetricsQuery(t, maxBytes)); err != nil {
				t.Errorf("exactly 128 KiB: got %v; want the query answered", err)
			}
		})
	}
}
