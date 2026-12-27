//go:build chdb

package prom_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// deltaOrderSums are one delta-temporality series' stored Sums, in time
// order. Added in time order they answer another float64 than added in
// reverse.
var deltaOrderSums = []float64{0.7, 0.1, 0.2, 1000.3, 0.3, 0.6}

const (
	deltaOrderMetric = "delta_order_exp_hist"
	// deltaOrderSpacing spaces the samples; the last lands on the
	// evaluation instant.
	deltaOrderSpacing = 10 * time.Second
	// deltaOrderCount is every sample's observation count, all of it in one
	// bucket.
	deltaOrderCount = 3
)

// The table keeps its rows in the order they were inserted (`ORDER BY
// tuple()`), so the insertion order is the order ClickHouse reads them in.
const deltaOrderDDL = `
CREATE TABLE otel_metrics_exponential_histogram (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Count UInt64, Sum Float64, Scale Int32, ZeroCount UInt64,
 PositiveOffset Int32, PositiveBucketCounts Array(UInt64), NegativeOffset Int32, NegativeBucketCounts Array(UInt64),
 AggregationTemporality Int32
) ENGINE=MergeTree ORDER BY tuple();
`

// TestDeltaHistogramIncreaseAddsSamplesInTimeOrder_ChDB pins that `increase`
// and `rate` over a delta-temporality native histogram answer the same Sum
// to the last bit whatever order the rows are stored in (issue #5088), and
// that it is the Sum reference Prometheus answers for the same series stored
// as the running total a delta-to-cumulative converter writes.
func TestDeltaHistogramIncreaseAddsSamplesInTimeOrder_ChDB(t *testing.T) {
	reversed := slices.Clone(deltaOrderSums)
	slices.Reverse(reversed)
	inOrder, inReverse := 0.0, 0.0
	for i := range deltaOrderSums {
		inOrder += deltaOrderSums[i]
		inReverse += reversed[i]
	}
	if inOrder == inReverse {
		t.Fatal("the seeded Sums add to the same float64 in both orders, so the row order cannot be seen")
	}

	at := func(i int) time.Time {
		return histValuedEvalTime.Add(-time.Duration(len(deltaOrderSums)-1-i) * deltaOrderSpacing)
	}
	// The running totals, as reference Prometheus would hold the series.
	running := oracle.Series{Labels: map[string]string{"__name__": deltaOrderMetric, "series": "d"}}
	var total, count float64
	for i, sum := range deltaOrderSums {
		total += sum
		count += deltaOrderCount
		running.Points = append(running.Points, oracle.Point{
			TMillis:   at(i).UnixMilli(),
			Histogram: &oracle.Histogram{Count: count, Sum: total, PositiveBuckets: []float64{count}},
		})
	}

	var rows []string
	for i, sum := range deltaOrderSums {
		rows = append(rows, fmt.Sprintf("('%s', map('series','d'), toDateTime64('%s',9), %d, %v, 0, 0, 0, [%d], 0, [], %d)",
			deltaOrderMetric, at(i).Format(time.DateTime), deltaOrderCount, sum, deltaOrderCount, schema.AggregationTemporalityDelta))
	}
	latestFirst := slices.Clone(rows)
	slices.Reverse(latestFirst)

	for name, stored := range map[string][]string{"stored oldest first": rows, "stored latest first": latestFirst} {
		t.Run(name, func(t *testing.T) {
			client := chclienttest.NewChDB(t)
			client.Seed(t, deltaOrderDDL+
				"INSERT INTO otel_metrics_exponential_histogram (MetricName,Attributes,TimeUnix,Count,Sum,Scale,ZeroCount,PositiveOffset,PositiveBucketCounts,NegativeOffset,NegativeBucketCounts,AggregationTemporality) VALUES\n"+
				strings.Join(stored, ",\n")+";\n")
			mux := http.NewServeMux()
			prom.New(client, schema.DefaultOTelMetrics(), nil).Mount(mux)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			for _, query := range []string{
				"increase(" + deltaOrderMetric + "[1m])",
				"rate(" + deltaOrderMetric + "[1m])",
			} {
				for _, step := range []time.Duration{0, trimRangeStep} {
					t.Run(fmt.Sprintf("%s/step=%s", query, step), func(t *testing.T) {
						reference, err := oracle.Evaluate(t, []oracle.Series{running}, trimOracleQuery(query, step))
						if err != nil {
							t.Fatalf("reference: %v", err)
						}
						status, body := trimGet(t, srv, query, step)
						if status != http.StatusOK {
							t.Fatalf("status=%d body=%s", status, body)
						}
						got := trimPointsFromWire(t, body, step > 0)
						if len(got) == 0 || len(got) != len(reference) {
							t.Fatalf("wire=%+v reference=%+v", got, reference)
						}
						for i, r := range reference {
							if want := trimPointFromReference(t, r); !trimPointsIdentical(got[i], want) {
								t.Errorf("point %d: wire=%+v, want %+v", i, got[i], want)
							}
						}
					})
				}
			}
		})
	}
}
