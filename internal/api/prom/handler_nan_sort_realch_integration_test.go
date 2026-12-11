//go:build integration

// Real-ClickHouse pins, on the supported floor and on the current LTS, for
// two answers ClickHouse's own behaviour changed under:
//
//   - every PromQL max / min reduction (max_over_time and min_over_time over
//     a selector and over a subquery, ts_of_max_over_time and
//     ts_of_min_over_time, the max and min aggregations, natively folded or
//     not) lets a NaN sample lose to every number and answers NaN only when
//     every sample is NaN. ClickHouse's max and min keep a first-read NaN
//     before 26.4 and skip it from 26.4 on, so the floor is where a lowering
//     that relied on them answered NaN;
//   - an instant sort() / sort_desc() returns its vector in Prometheus's
//     order, NaN last, the same on every run.
//
// Every answer is checked against the Prometheus engine evaluating the same
// samples, through the HTTP handler wired with the production native
// lowerers the connected server enables. Run locally with:
//
//	just nan-extremes-sort-integration
package prom_test

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// nanSortCHImages are the pinned servers: the supported floor, whose max and
// min keep a first-read NaN, and a 26.8 LTS build, whose max and min skip it.
var nanSortCHImages = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.10.6-alpine",
}

// nanSortServerTimeout bounds one server's boot plus its whole sweep.
const nanSortServerTimeout = 10 * time.Minute

func TestNaNExtremesAndSortOrder_RealCH(t *testing.T) {
	for _, image := range nanSortCHImages {
		t.Run(image, func(t *testing.T) {
			client := startStaleMarkerCH(t, image)
			ctx, cancel := context.WithTimeout(t.Context(), nanSortServerTimeout)
			defer cancel()
			if err := ddl.ApplyWithConfig(ctx, client.Conn(), ddl.Config{Database: "otel"}, []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("apply metrics DDL: %v", err)
			}
			for _, stmt := range append(fixtureInserts(nanExtremeSeries), fixtureInserts(sortOrderSeries)...) {
				if err := client.Exec(ctx, stmt); err != nil {
					t.Fatalf("seed: %v\n%s", err, stmt)
				}
			}
			h := prom.New(client, schema.DefaultOTelMetrics(), nil)
			h.Lowerers, _ = chopttest.WireAllNativeLowerers(ctx, t, client)
			server := oracleAnswerServer(t, h)

			t.Run("NaN extremes", func(t *testing.T) {
				assertNaNExtremesMatchPrometheus(t, server)
			})
			t.Run("sort order", func(t *testing.T) {
				reference := fixtureOracleSeries(sortOrderSeries)
				for _, query := range sortOrderQueries {
					t.Run(query, func(t *testing.T) {
						want := referenceAnswer(t, reference, query, sortOrderEval, sortOrderEval, 0)
						for range sortOrderRuns {
							assertSameAnswer(t, query, handlerAnswer(t, server, query, sortOrderEval, sortOrderEval, 0), want, true)
						}
					})
				}
			})
		})
	}
}
