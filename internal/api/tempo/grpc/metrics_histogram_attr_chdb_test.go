//go:build chdb

// chDB-backed pin for histogram_over_time over a map-held attribute on the
// MetricsQueryRange RPC: the gRPC counterpart of api/tempo's
// TestAggregateInputCarrier_HistogramOverTime_ChDB.
package grpc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// TestMetricsQueryRange_HistogramOverMapAttribute_GRPC pins that a span
// counts in reference Tempo's bucketizeAttribute only when its attribute
// is an integer of at least 2, under the next power of two at or above it:
// 2 and 3 land in buckets 2 and 4, and "abc", "2.5", "1" and an absent
// attribute are dropped.
func TestMetricsQueryRange_HistogramOverMapAttribute_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, `CREATE TABLE otel_traces (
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
    (toDateTime64('2026-05-13 12:00:10', 9), 'e0000000000000000000000000000001', '5000000000000001', '', 'root', 'Server', 'svc', map('service.name', 'svc'), map(), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:10.001', 9), 'e0000000000000000000000000000001', '5000000000000002', '5000000000000001', 'two', 'Client', 'svc', map('service.name', 'svc'), map('child.index', '2'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:10.002', 9), 'e0000000000000000000000000000001', '5000000000000003', '5000000000000001', 'three', 'Client', 'svc', map('service.name', 'svc'), map('child.index', '3'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:10.003', 9), 'e0000000000000000000000000000001', '5000000000000004', '5000000000000001', 'text', 'Client', 'svc', map('service.name', 'svc'), map('child.index', 'abc'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:10.004', 9), 'e0000000000000000000000000000001', '5000000000000005', '5000000000000001', 'float', 'Client', 'svc', map('service.name', 'svc'), map('child.index', '2.5'), 1000, 'Unset', '', '', ''),
    (toDateTime64('2026-05-13 12:00:10.005', 9), 'e0000000000000000000000000000001', '5000000000000006', '5000000000000001', 'one', 'Client', 'svc', map('service.name', 'svc'), map('child.index', '1'), 1000, 'Unset', '', '', '');`)

	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)

	start := time.Date(2026, 5, 13, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := client.MetricsQueryRange(ctx, &tempopb.QueryRangeRequest{
		Query: "{ } | histogram_over_time(span.child.index)",
		//nolint:gosec // the fixture window is a positive 2026 timestamp.
		Start: uint64(start.UnixNano()),
		//nolint:gosec // the fixture window is a positive 2026 timestamp.
		End:  uint64(start.Add(2 * time.Minute).UnixNano()),
		Step: uint64(time.Minute),
	})
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	counts := map[string]float64{}
	for _, f := range drainRangeFrames(t, stream) {
		for _, s := range f.Series {
			var labels []string
			for _, l := range s.Labels {
				labels = append(labels, l.Key+"="+keyValueValue(l))
			}
			for _, sm := range s.Samples {
				counts[fmt.Sprint(labels)] += sm.Value
			}
		}
	}
	if want := map[string]float64{"[__bucket=2]": 1, "[__bucket=4]": 1}; fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Errorf("span count per bucket = %v, want %v", counts, want)
	}
}
