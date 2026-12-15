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
//   - an instant sort() / sort_desc() returns its vector sorted by value,
//     NaN last, ties in label order, the same on every run, and every
//     answer whose series order Prometheus defines (the sort functions,
//     range and matrix-typed queries) comes back in that order;
//   - the native predict_linear answers Prometheus's value on values near
//     1e6 and 1e9, and so does the native deriv in every window of
//     whole-second samples on the server whose aggregate fits the line with
//     Prometheus's arithmetic; elsewhere the native deriv stays within the
//     measured drift of a fit that rounds differently. The fan-out deriv and
//     predict_linear answer Prometheus's value in every window on every
//     server.
//
// Every answer is checked against the Prometheus engine evaluating the same
// samples, through the HTTP handler wired with the production native
// lowerers the connected server enables. Run locally with:
//
//	just nan-extremes-sort-integration
package prom_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/promqlanswer"
)

// nanSortCHImages are the pinned servers: the supported floor, whose max and
// min keep a first-read NaN, a 26.7 build, and a 26.8 LTS build, whose max
// and min skip it.
//
// derivFitsLikePrometheus marks the server whose timeSeriesDerivToGrid fits
// the line with Prometheus's own arithmetic (Kahan sums over x relative to
// the window's first sample): there the native deriv answers Prometheus's
// slope within the parity oracle's comparison in every window of
// whole-second samples. The 26.7 and 26.8 builds fit by Welford's method, a
// different rounding of the same slope that drifts past that comparison at
// values near 1e6 and 1e9 (cerberus issue #4820); welfordDrift is the drift
// measured on them, which the pins hold the answer to.
var nanSortCHImages = []struct {
	image                   string
	derivFitsLikePrometheus bool
}{
	{"clickhouse/clickhouse-server:26.3.17.56-alpine", true},
	{"clickhouse/clickhouse-server:26.7.13.12-alpine", false},
	{"clickhouse/clickhouse-server:26.8.10.6-alpine", false},
}

// welfordDrift bounds how far, relative to Prometheus's, the native deriv
// slope of the large-magnitude and mixed-precision fixtures sits on a server
// that fits by Welford's method: measured at up to 1.3e-8 on 26.7.13.12 and
// 26.8.10.6, near 1e9.
const welfordDrift = 2e-8

// nanSortServerTimeout bounds one server's boot plus its whole sweep.
const nanSortServerTimeout = 10 * time.Minute

func TestNaNExtremesAndSortOrder_RealCH(t *testing.T) {
	for _, server := range nanSortCHImages {
		t.Run(server.image, func(t *testing.T) {
			client := startStaleMarkerCH(t, server.image)
			ctx, cancel := context.WithTimeout(t.Context(), nanSortServerTimeout)
			defer cancel()
			if err := ddl.ApplyWithConfig(ctx, client.Conn(), ddl.Config{Database: "otel"}, []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("apply metrics DDL: %v", err)
			}
			var seed []string
			for _, series := range [][]promqlanswer.Series{promqlanswer.NaNExtremeSeries, promqlanswer.SortOrderSeries, promqlanswer.LargeMagnitudeSeries, promqlanswer.MixedPrecisionSeries} {
				seed = append(seed, promqlanswer.Inserts(series)...)
			}
			seed = append(seed, promqlanswer.ResultOrderInserts()...)
			for _, stmt := range seed {
				if err := client.Exec(ctx, stmt); err != nil {
					t.Fatalf("seed: %v\n%s", err, stmt)
				}
			}
			h := prom.New(client, schema.DefaultOTelMetrics(), nil)
			h.Lowerers, _ = chopttest.WireAllNativeLowerers(ctx, t, client)
			h.Lowerers.Deriv = promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}, Instant: true}
			h.Lowerers.PredictLinear = promql.NativePredictLinearLowerer{Fallback: promql.FanoutPredictLinearLowerer{}, Instant: true}
			handler := promqlanswer.Serve(t, h.Mount)

			t.Run("NaN extremes", func(t *testing.T) {
				promqlanswer.AssertNaNExtremesMatchPrometheus(t, handler)
			})
			t.Run("large-magnitude predict_linear", func(t *testing.T) {
				promqlanswer.AssertLargeMagnitudeMatchesPrometheus(t, handler, promqlanswer.LargeMagnitudePredictLinear)
			})
			t.Run("large-magnitude deriv", func(t *testing.T) {
				if server.derivFitsLikePrometheus {
					promqlanswer.AssertLargeMagnitudeMatchesPrometheus(t, handler, promqlanswer.LargeMagnitudeDeriv)
					return
				}
				promqlanswer.AssertLargeMagnitudeDrift(t, handler, promqlanswer.LargeMagnitudeDeriv, welfordDrift)
			})
			t.Run("mixed-precision deriv", func(t *testing.T) {
				promqlanswer.AssertMixedPrecisionMatchesPrometheus(t, handler, server.derivFitsLikePrometheus,
					max(promqlanswer.MillisecondFitDrift, welfordDrift))
			})
			fanout := prom.New(client, schema.DefaultOTelMetrics(), nil)
			fanout.Lowerers = promql.RangeLowerers{Deriv: promql.FanoutDerivLowerer{}, PredictLinear: promql.FanoutPredictLinearLowerer{}}
			fanoutHandler := promqlanswer.Serve(t, fanout.Mount)
			t.Run("fan-out regression", func(t *testing.T) {
				promqlanswer.AssertLargeMagnitudeMatchesPrometheus(t, fanoutHandler,
					slices.Concat(promqlanswer.LargeMagnitudePredictLinear, promqlanswer.LargeMagnitudeDeriv))
				promqlanswer.AssertMixedPrecisionExact(t, fanoutHandler, promqlanswer.MixedPrecisionDeriv, promqlanswer.MixedPrecisionPredictLinear)
			})
			t.Run("sort order", func(t *testing.T) {
				reference := promqlanswer.OracleSeries(promqlanswer.SortOrderSeries)
				for _, query := range promqlanswer.SortOrderQueries {
					t.Run(query, func(t *testing.T) {
						want := promqlanswer.ReferenceAnswer(t, reference, query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0)
						for range promqlanswer.SortOrderRuns {
							promqlanswer.AssertSameAnswer(t, query, promqlanswer.HandlerAnswer(t, handler, query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0), want, true)
						}
					})
				}
			})
			t.Run("result order", func(t *testing.T) {
				promqlanswer.AssertResultOrderMatchesPrometheus(t, handler)
			})
		})
	}
}
