//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// resultCacheSystemTableBuilds are the minimum supported line and the line the
// releases are measured on.
var resultCacheSystemTableBuilds = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// The result cache's window and entry lifetime: any positive values do, the
// queried window being years old.
const (
	resultCacheSystemTableLag = time.Minute
	resultCacheSystemTableTTL = 5 * time.Minute
)

// TestResultCache_UngroupedTraceQLMetricsOverAClosedWindow pins an ungrouped
// TraceQL metrics query over a window old enough for the result cache. Its
// zero grid reads `system.one`, and ClickHouse refuses to cache a statement
// that reads a system table: the query answers, uncached. The answers are
// reference Tempo's over structuralMetricsSeed: the spans in each
// left-exclusive bucket, over the step in seconds for rate().
func TestResultCache_UngroupedTraceQLMetricsOverAClosedWindow(t *testing.T) {
	for _, image := range resultCacheSystemTableBuilds {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), serverBootBudget)
			defer cancel()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Traces}); err != nil {
				t.Fatalf("%s: apply DDL: %v", image, err)
			}
			s.exec(ctx, t, structuralMetricsSeed)

			capability := s.admin.ProbeResultCacheCapability(ctx)
			set, _, err := chopt.Resolve(chopt.Config{
				Optimizations: chopt.SelectionAuto, Mode: chopt.Permissive, ResultCacheCapability: capability,
			}, s.version)
			if err != nil {
				t.Fatalf("%s: resolve: %v", image, err)
			}
			if !set.Has(chopt.FeatureResultCache) {
				t.Fatalf("%s: premise: auto resolves result_cache in (canary verdict %s)", image, capability)
			}
			rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
			rules.ResultCacheIngestLag = resultCacheSystemTableLag
			rules.ResultCacheTTL = resultCacheSystemTableTTL
			p := newProbeMux(t, s.admin, rules)

			// Spans per bucket: (00:00, 00:01] holds four, (00:01, 00:02] three.
			step := structuralMetricsStep.Seconds()
			for i, tc := range []struct {
				query string
				want  []float64
			}{
				{`{ } | rate()`, []float64{4 / step, 3 / step}},
				{`{ } | count_over_time()`, []float64{4, 3}},
				{`{ name = "absent" } | count_over_time()`, []float64{0, 0}},
			} {
				queryID := fmt.Sprintf("result-cache-system-table-%d", i)
				params := url.Values{}
				params.Set("q", tc.query)
				params.Set("start", strconv.Itoa(structuralMetricsStartUnix))
				params.Set("end", strconv.Itoa(structuralMetricsEndUnix))
				params.Set("step", structuralMetricsStep.String())
				var resp tempo.MetricsQueryRangeResponse
				serveJSON(chclient.WithQueryID(ctx, queryID), t, p.mux, "/api/metrics/query_range?"+params.Encode(), &resp)
				var got []float64
				for _, series := range resp.Series {
					for _, sample := range series.Samples {
						got = append(got, sample.Value)
					}
				}
				if fmt.Sprint(got) != fmt.Sprint(tc.want) {
					t.Errorf("%s: %s = %v; want %v", image, tc.query, got, tc.want)
				}
				s.assertEffectiveSetting(ctx, t, queryID, chclient.SettingUseQueryCache, "1")
			}

			var cached uint64
			if err := s.admin.Conn().QueryRow(ctx, "SELECT count() FROM system.query_cache").Scan(&cached); err != nil {
				t.Fatalf("%s: read system.query_cache: %v", image, err)
			}
			if cached != 0 {
				t.Errorf("%s: ClickHouse cached %d results of statements that read a system table; want none", image, cached)
			}
		})
	}
}
